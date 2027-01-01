package controlplane

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kimdre/doco-cd/internal/common/id"
	"github.com/kimdre/doco-cd/internal/common/types/set"
	"github.com/kimdre/doco-cd/internal/filesystem"
	"github.com/kimdre/doco-cd/internal/logger"
)

const (
	runHistoryVersion      = 1
	runHistoryDir          = "run-history"
	runHistoryRecordSuffix = ".json"
	runHistoryOwnerSuffix  = ".lock"
)

// storedRun is the file format of a run in the data mount. During a self-update, two versions of doco-cd use the same
// files, so new fields must be optional.
type storedRun struct {
	Version int `json:"version"`
	// Owner identifies the process that wrote the file.
	Owner string `json:"owner"`
	// Interrupted is set if the run is failed only because it was cut off, see deploymentRunTracker.
	Interrupted bool `json:"interrupted,omitempty"`
	Run         Run  `json:"run"`
}

func (r storedRun) valid(jobID string) bool {
	if r.Version != runHistoryVersion || r.Run.JobID != jobID || r.Run.CreatedAt.IsZero() || r.Run.Status == "" || r.Run.Trigger == "" {
		return false
	}

	status, statusErr := NormalizeRunStatus(string(r.Run.Status))
	trigger, triggerErr := NormalizeRunTrigger(string(r.Run.Trigger))

	return statusErr == nil && triggerErr == nil && status == string(r.Run.Status) && trigger == string(r.Run.Trigger)
}

// runHistory stores one file per run in the data mount. It does not limit the number of files, see
// deploymentRunTracker for that. Callers must serialize all calls.
type runHistory struct {
	dir   string
	owner string
	// ownerLock stays locked until the process ends. Other processes use it to find out if this one still runs.
	ownerLock *os.File
	log       *slog.Logger
	// failing prevents a warning for each write while the data mount has a problem.
	failing bool
	// unusableLocks prevents a warning for each read while a lock has a problem.
	unusableLocks set.Set[string]
}

// openRunHistory registers this process as the owner of the runs that it stores.
func openRunHistory(storageDir string, log *slog.Logger) (_ *runHistory, err error) {
	h := &runHistory{
		dir:           filepath.Join(storageDir, runHistoryDir),
		owner:         id.New(),
		log:           log,
		unusableLocks: set.New[string](),
	}

	if err = os.MkdirAll(h.dir, filesystem.PermDir); err != nil {
		return nil, fmt.Errorf("create run history directory: %w", err)
	}

	h.ownerLock, err = os.CreateTemp(h.dir, ".owner-*")
	if err != nil {
		return nil, fmt.Errorf("create run history lock: %w", err)
	}

	defer func() {
		if err != nil {
			_ = os.Remove(h.ownerLock.Name())
			_ = h.ownerLock.Close()
		}
	}()

	if err = unix.Flock(int(h.ownerLock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, fmt.Errorf("lock run history: %w", err)
	}

	// The file is locked before it gets its final name, so another process never sees it unlocked and removes it.
	if err = os.Rename(h.ownerLock.Name(), filepath.Join(h.dir, h.owner+runHistoryOwnerSuffix)); err != nil {
		return nil, fmt.Errorf("publish run history lock: %w", err)
	}

	return h, nil
}

// close releases the ownership of the stored runs, as the end of the process does.
func (h *runHistory) close() error {
	return h.ownerLock.Close()
}

// runningOwners returns the other processes that still run. It removes the locks of processes that ended.
// A process counts as running if its lock cannot be checked, so its runs are not marked as failed by mistake.
func (h *runHistory) runningOwners() (set.Set[string], error) {
	entries, err := os.ReadDir(h.dir)
	if err != nil {
		return nil, fmt.Errorf("list run history: %w", err)
	}

	running := set.New[string]()

	for _, entry := range entries {
		owner, isLock := strings.CutSuffix(entry.Name(), runHistoryOwnerSuffix)
		if !isLock || owner == h.owner || strings.HasPrefix(owner, ".") {
			continue
		}

		ended, err := removeEndedOwner(filepath.Join(h.dir, entry.Name()))
		if err != nil && !h.unusableLocks.Contains(owner) {
			h.unusableLocks.Add(owner)
			h.log.Warn("cannot check or remove a run history lock, unfinished runs of its process can stay active",
				slog.String("file", entry.Name()), logger.ErrAttr(err))
		}

		if !ended {
			running.Add(owner)
		}
	}

	return running, nil
}

// removeEndedOwner reports whether the process that holds the lock has ended, even if the file cannot be removed.
func removeEndedOwner(path string) (bool, error) {
	file, err := os.OpenFile(path, os.O_RDWR, 0) // #nosec G304: the path is a directory entry of the run history.
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}

	if err != nil {
		return false, err
	}

	defer file.Close() //nolint:errcheck // Nothing was written.

	err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	if err = os.Remove(path); errors.Is(err, os.ErrNotExist) {
		err = nil
	}

	return true, err
}

// load returns the stored runs. It ignores files that it cannot use, for example from a newer version, and removes them
// once a run of the same age would have expired.
func (h *runHistory) load(expiresBefore time.Time) ([]storedRun, error) {
	entries, err := os.ReadDir(h.dir)
	if err != nil {
		return nil, fmt.Errorf("list run history: %w", err)
	}

	runs := make([]storedRun, 0, len(entries))

	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) == runHistoryOwnerSuffix {
			continue
		}

		path := filepath.Join(h.dir, entry.Name())

		run, err := readStoredRun(path)
		if err == nil {
			runs = append(runs, run)

			continue
		}

		if errors.Is(err, os.ErrNotExist) {
			continue // removed in the meantime
		}

		h.log.Debug("ignoring unusable run history file", slog.String("file", entry.Name()), logger.ErrAttr(err))

		if info, infoErr := entry.Info(); infoErr == nil && info.ModTime().Before(expiresBefore) {
			_ = os.Remove(path)
		}
	}

	return runs, nil
}

func readStoredRun(path string) (storedRun, error) {
	jobID, isRecord := strings.CutSuffix(filepath.Base(path), runHistoryRecordSuffix)
	if !isRecord || !storableJobID(jobID) {
		return storedRun{}, errors.New("not a run")
	}

	data, err := os.ReadFile(path) // #nosec G304: the path is a directory entry of the run history.
	if err != nil {
		return storedRun{}, err
	}

	var run storedRun
	if err = json.Unmarshal(data, &run); err != nil {
		return storedRun{}, fmt.Errorf("decode run: %w", err)
	}

	if !run.valid(jobID) {
		return storedRun{}, errors.New("run is incomplete or has an unknown version")
	}

	return run, nil
}

// storableJobID reports whether a job ID can be a file name. Recovered scheduled runs get their ID from a label.
func storableJobID(jobID string) bool {
	return jobID != "" && filepath.Base(jobID) == jobID && !strings.HasPrefix(jobID, ".")
}

// save stores a run. The history is not needed to deploy, so a failed write is only logged.
func (h *runHistory) save(run Run, interrupted bool) {
	err := h.write(storedRun{Version: runHistoryVersion, Owner: h.owner, Interrupted: interrupted, Run: run})
	h.report("store run", err)
}

// write replaces the file atomically, so that no process reads a partial run.
func (h *runHistory) write(run storedRun) error {
	if !storableJobID(run.Run.JobID) {
		return fmt.Errorf("job ID %q is not a valid file name", run.Run.JobID)
	}

	data, err := json.Marshal(run)
	if err != nil {
		return fmt.Errorf("encode run: %w", err)
	}

	file, err := os.CreateTemp(h.dir, ".run-*")
	if err != nil {
		return err
	}

	defer func() { _ = os.Remove(file.Name()) }()

	// Only the result must survive a crash of the host. Syncing each step would slow down deployments.
	durable := isTerminalDeploymentRunStatus(run.Run.Status)

	_, err = file.Write(data)
	if err == nil && durable {
		err = file.Sync()
	}

	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}

	if err = os.Rename(file.Name(), filepath.Join(h.dir, run.Run.JobID+runHistoryRecordSuffix)); err != nil || !durable {
		return err
	}

	// Without this, a crash can undo the rename and bring back the previous state of the run.
	dir, err := os.Open(h.dir)
	if err != nil {
		return err
	}

	return errors.Join(dir.Sync(), dir.Close())
}

func (h *runHistory) remove(jobID string) {
	if !storableJobID(jobID) {
		return
	}

	err := os.Remove(filepath.Join(h.dir, jobID+runHistoryRecordSuffix))
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}

	h.report("remove run", err)
}

// report logs the first of several consecutive errors.
func (h *runHistory) report(operation string, err error) {
	if err != nil && !h.failing {
		h.log.Warn("run history in the data mount is not up to date, runs can be missing after a restart",
			slog.String("operation", operation), logger.ErrAttr(err))
	}

	h.failing = err != nil
}
