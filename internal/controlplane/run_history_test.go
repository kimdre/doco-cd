package controlplane

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/docker/cli/cli/command"
	"github.com/moby/moby/api/types/container"

	"github.com/kimdre/doco-cd/internal/config/app"
	"github.com/kimdre/doco-cd/internal/config/poll"
	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/filesystem"
	"github.com/kimdre/doco-cd/internal/logger"
	"github.com/kimdre/doco-cd/internal/notification"
	"github.com/kimdre/doco-cd/internal/secretprovider"
	"github.com/kimdre/doco-cd/internal/selfupdate"
)

// startTestTracker returns the tracker of a new doco-cd process that uses storageDir. The returned function ends it.
func startTestTracker(t *testing.T, storageDir string, limits map[RunTrigger]int) (*deploymentRunTracker, func()) {
	t.Helper()

	tracker := newDeploymentRunTracker(limits)
	tracker.restoreHistory(storageDir, slog.New(slog.DiscardHandler))

	stopped := false
	stop := func() {
		if stopped || tracker.history == nil {
			return
		}

		stopped = true

		if err := tracker.history.close(); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(stop)

	return tracker, stop
}

func requireRun(t *testing.T, tracker *deploymentRunTracker, jobID string, status RunStatus) Run {
	t.Helper()

	run, ok := tracker.Get(jobID)
	if !ok || run.Status != status {
		t.Fatalf("run %s = %#v, found = %t, want status %s", jobID, run, ok, status)
	}

	return run
}

func runIDs(runs []Run) []string {
	ids := make([]string, 0, len(runs))
	for _, run := range runs {
		ids = append(ids, run.JobID)
	}

	return ids
}

func TestRunHistorySurvivesRestart(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	before, stop := startTestTracker(t, dir, nil)

	before.TrackAccepted("webhook", RunTriggerWebhook)
	before.SetMetadata("webhook", "owner/repo", "prod", "main")
	before.AddDeployment("webhook", "app", "remote")
	before.update("webhook", func(run *Run) {
		run.Deployments[0].ContainerDiagnostics = []docker.ContainerDiagnostic{{Service: "api", RestartCount: new(2)}}
	})
	before.MarkRunning("webhook")
	before.MarkFailed("webhook", "container is unhealthy")

	before.TrackAccepted("poll", RunTriggerPoll)
	before.MarkSucceeded("poll", "done")
	before.TrackAccepted("compaction", RunTriggerMirrorCompaction)
	before.MarkSkipped("compaction", "nothing to do")

	want := before.List(0, "", "")

	stop()

	after, _ := startTestTracker(t, dir, nil)
	if got := after.List(0, "", ""); !reflect.DeepEqual(got, want) {
		t.Fatalf("runs after restart = %#v, want %#v", got, want)
	}

	if got := runIDs(after.List(0, "webhook", "failed")); !reflect.DeepEqual(got, []string{"webhook"}) {
		t.Fatalf("filtered runs = %v", got)
	}
}

func TestRunHistoryMarksInterruptedRunsAsFailed(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	before, stop := startTestTracker(t, dir, nil)

	before.TrackAccepted("accepted", RunTriggerWebhook)
	before.TrackAccepted("running", RunTriggerPoll)
	before.MarkRunning("running")
	lastChange := requireRun(t, before, "running", RunStatusRunning).UpdatedAt

	stop()

	// The result must not change with further restarts.
	for range 2 {
		after, stopAgain := startTestTracker(t, dir, nil)

		for _, jobID := range []string{"accepted", "running"} {
			run := requireRun(t, after, jobID, RunStatusFailed)
			if run.Message != interruptedRunMessage || run.StartedAt == nil || run.FinishedAt == nil {
				t.Fatalf("interrupted run = %#v", run)
			}
		}

		if run := requireRun(t, after, "running", RunStatusFailed); !run.FinishedAt.Equal(lastChange) {
			t.Fatalf("finished at %s, want the last change %s", run.FinishedAt, lastChange)
		}

		stopAgain()
	}
}

// During a self-update the new process starts while runs of the old one can still finish.
func TestRunHistoryFollowsRunningPredecessor(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	predecessor, stopPredecessor := startTestTracker(t, dir, nil)

	predecessor.TrackAccepted("finishes", RunTriggerPoll)
	predecessor.MarkRunning("finishes")
	predecessor.TrackAccepted("killed", RunTriggerPoll)
	predecessor.MarkRunning("killed")

	successor, _ := startTestTracker(t, dir, nil)
	requireRun(t, successor, "finishes", RunStatusRunning)
	requireRun(t, successor, "killed", RunStatusRunning)

	successor.TrackAccepted("own", RunTriggerWebhook)
	predecessor.TrackAccepted("late", RunTriggerWebhook)
	predecessor.MarkSkipped("late", "self-update handover in progress")
	predecessor.MarkSucceeded("finishes", "done")

	if run := requireRun(t, successor, "finishes", RunStatusSucceeded); run.Message != "done" {
		t.Fatalf("message = %q, want done", run.Message)
	}

	requireRun(t, successor, "late", RunStatusSkipped)
	requireRun(t, successor, "killed", RunStatusRunning)

	stopPredecessor()

	requireRun(t, successor, "killed", RunStatusFailed)
	requireRun(t, successor, "own", RunStatusAccepted)

	if got := len(successor.List(0, "", "")); got != 4 {
		t.Fatalf("listed %d runs, want 4", got)
	}

	if successor.historyShared {
		t.Fatal("the history is still read again after the predecessor stopped")
	}
}

func TestRunHistoryContinuesRecoveredScheduledRun(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	startedAt := time.Now().Add(-time.Minute)

	before, stop := startTestTracker(t, dir, nil)
	before.TrackAccepted("recovered", RunTriggerScheduledJob)
	before.TrackScheduledRunStarted("recovered", "backup", "", "app", startedAt, false)
	before.TrackScheduledRunStarted("failed", "backup", "", "app", startedAt, false)
	before.MarkScheduledRunFinished("failed", errors.New("exit code 1"))
	stop()

	// Recovery can fail at first and succeed after another restart.
	between, stop := startTestTracker(t, dir, nil)
	requireRun(t, between, "recovered", RunStatusFailed)
	stop()

	after, _ := startTestTracker(t, dir, nil)
	after.TrackScheduledRunStarted("recovered", "backup", "", "app", startedAt, true)

	if run := requireRun(t, after, "recovered", RunStatusRunning); run.Message != "" || run.FinishedAt != nil {
		t.Fatalf("continued run = %#v", run)
	}

	after.MarkScheduledRunFinished("recovered", nil)
	requireRun(t, after, "recovered", RunStatusSucceeded)

	after.TrackScheduledRunStarted("failed", "backup", "", "app", startedAt, true)

	if run := requireRun(t, after, "failed", RunStatusFailed); run.Message != "exit code 1" {
		t.Fatalf("a finished run changed: %#v", run)
	}
}

// The scheduler keeps the record of a job that a shutdown canceled, so the next process gets the real result.
func TestRunHistoryContinuesCanceledScheduledRun(t *testing.T) {
	t.Parallel()

	const jobID = "recovered"

	canceled := errors.Join(errors.New("wait for container"), context.Canceled)
	start := func(tracker *deploymentRunTracker, recovered bool) {
		tracker.TrackScheduledRunStarted(jobID, "backup", "", "app", time.Now().Add(-time.Minute), recovered)
	}

	for _, tc := range []struct {
		name string
		// cancel ends the run in the first process.
		cancel func(t *testing.T, tracker *deploymentRunTracker)
	}{
		{"scheduled", func(_ *testing.T, tracker *deploymentRunTracker) {
			start(tracker, false)
			tracker.MarkScheduledRunFinished(jobID, canceled)
		}},
		{"triggered", func(t *testing.T, tracker *deploymentRunTracker) {
			t.Helper()

			runs := newTestControlPlaneRuns(t, testControlPlaneRunsOptions{
				tracker: tracker,
				scheduledJobs: testScheduledJobOperations{
					triggerNow: func(context.Context, string, string, string, secretprovider.SecretProvider) (string, error) {
						start(tracker, false)

						return jobID, canceled
					},
				},
			})
			if _, err := runs.TriggerScheduledJob(t.Context(), jobID, "", "backup", "app", true); !errors.Is(err, context.Canceled) {
				t.Fatalf("TriggerScheduledJob() error = %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			first, stop := startTestTracker(t, dir, nil)
			tc.cancel(t, first)
			requireRun(t, first, jobID, RunStatusFailed)
			stop()

			// The second process recovers the job and is stopped as well.
			second, stop := startTestTracker(t, dir, nil)
			start(second, true)
			requireRun(t, second, jobID, RunStatusRunning)
			second.MarkScheduledRunFinished(jobID, canceled)
			requireRun(t, second, jobID, RunStatusFailed)
			stop()

			third, stop := startTestTracker(t, dir, nil)
			start(third, true)
			third.MarkScheduledRunFinished(jobID, nil)
			requireRun(t, third, jobID, RunStatusSucceeded)
			stop()

			// A real result is final.
			fourth, _ := startTestTracker(t, dir, nil)
			start(fourth, true)
			fourth.MarkScheduledRunFinished(jobID, errors.New("exit code 1"))
			requireRun(t, fourth, jobID, RunStatusSucceeded)
		})
	}
}

// After a canceled request, recovery in the same process can start before the request reports the cancellation.
func TestCanceledScheduledRunStaysActiveDuringRecovery(t *testing.T) {
	t.Parallel()

	tracker := newDeploymentRunTracker(map[RunTrigger]int{RunTriggerScheduledJob: 1})
	runs := &Runs{tracker: tracker}

	tracker.TrackScheduledRunStarted("run", "backup", "", "app", time.Now(), false)
	tracker.TrackScheduledRunStarted("run", "backup", "", "app", time.Now(), true)
	runs.finish("run", FailedRun("canceled"), context.Canceled)
	requireRun(t, tracker, "run", RunStatusRunning)

	// An active run must not be removed for a new one.
	tracker.TrackAccepted("newer", RunTriggerScheduledJob)
	requireRun(t, tracker, "run", RunStatusRunning)
	tracker.MarkSucceeded("newer", "done")

	tracker.MarkScheduledRunFinished("run", nil)

	if run := requireRun(t, tracker, "run", RunStatusSucceeded); run.Message != "scheduled job run completed" {
		t.Fatalf("message = %q", run.Message)
	}
}

// The scheduler needs the start time from the history if Docker cannot report it.
func TestRunHistoryReturnsScheduledRunStartTime(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	startedAt := time.Now().Add(-time.Minute)

	before, stop := startTestTracker(t, dir, nil)
	before.TrackScheduledRunStarted("run", "backup", "", "app", startedAt, false)
	before.TrackAccepted("poll", RunTriggerPoll)
	stop()

	after, _ := startTestTracker(t, dir, nil)
	runs := &Runs{tracker: after}

	got, ok := runs.ScheduledRunStartTime("run")
	if !ok || !got.Equal(startedAt) {
		t.Fatalf("ScheduledRunStartTime() = %s, %t, want %s", got, ok, startedAt)
	}

	for _, jobID := range []string{"poll", "unknown"} {
		if got, ok = runs.ScheduledRunStartTime(jobID); ok {
			t.Fatalf("ScheduledRunStartTime(%s) = %s", jobID, got)
		}
	}
}

// A recovered run that the cleanup at startup removed must return to its old position in the list.
func TestRunHistoryOrdersRecoveredRun(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	startedAt := time.Now().Add(-deploymentRunTTL - time.Hour)

	before, stop := startTestTracker(t, dir, nil)
	before.TrackScheduledRunStarted("old", "backup", "", "app", startedAt, false)
	before.TrackScheduledRunStarted("new", "backup", "", "app", time.Now(), false)
	before.MarkScheduledRunFinished("new", nil)
	stop()

	after, _ := startTestTracker(t, dir, nil)
	if _, ok := after.Get("old"); ok {
		t.Fatal("expired run was not removed at startup")
	}

	after.TrackScheduledRunStarted("old", "backup", "", "app", startedAt, true)

	for _, trigger := range []RunTrigger{"", RunTriggerScheduledJob} {
		if got := runIDs(after.List(0, string(trigger), "")); !slices.Equal(got, []string{"new", "old"}) {
			t.Errorf("runs for trigger %q = %v", trigger, got)
		}

		if got := runIDs(after.List(1, string(trigger), "")); !slices.Equal(got, []string{"new"}) {
			t.Errorf("latest run for trigger %q = %v", trigger, got)
		}
	}
}

// Recovery can also finish before the canceled request marks the run as failed.
func TestCanceledScheduledRunKeepsRecoveredResult(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		err    error
		status RunStatus
	}{
		{name: "succeeded", status: RunStatusSucceeded},
		{name: "failed", err: errors.New("exit code 1"), status: RunStatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			tracker, stop := startTestTracker(t, dir, nil)
			runs := &Runs{tracker: tracker}

			tracker.TrackScheduledRunStarted("run", "backup", "", "app", time.Now(), false)
			tracker.TrackScheduledRunStarted("run", "backup", "", "app", time.Now(), true)
			tracker.MarkScheduledRunFinished("run", tc.err)
			recovered := requireRun(t, tracker, "run", tc.status)

			runs.finish("run", FailedRun("context canceled"), context.Canceled)
			stop()

			restarted, _ := startTestTracker(t, dir, nil)
			for _, tracker := range []*deploymentRunTracker{tracker, restarted} {
				if run := requireRun(t, tracker, "run", tc.status); run.Message != recovered.Message {
					t.Fatalf("message = %q, want %q", run.Message, recovered.Message)
				}
			}

			// The recovered result is final.
			restarted.TrackScheduledRunStarted("run", "backup", "", "app", time.Now(), true)
			requireRun(t, restarted, "run", tc.status)
		})
	}
}

func TestRunHistoryContinuesExpiredScheduledRun(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	startedAt := time.Now().Add(-deploymentRunTTL - time.Hour)

	tracker, _ := startTestTracker(t, dir, nil)
	tracker.TrackScheduledRunStarted("run", "backup", "", "app", startedAt, false)
	tracker.MarkScheduledRunFinished("run", context.Canceled)
	tracker.TrackScheduledRunStarted("run", "backup", "", "app", startedAt, true)

	if run := requireRun(t, tracker, "run", RunStatusRunning); !run.CreatedAt.Equal(startedAt) || !run.StartedAt.Equal(startedAt) {
		t.Fatalf("continued run = %#v", run)
	}

	if got := runIDs(tracker.List(0, "", "")); !slices.Equal(got, []string{"run"}) {
		t.Fatalf("listed runs = %v", got)
	}

	tracker.MarkScheduledRunFinished("run", nil)

	if got := runIDs(tracker.List(0, "", "")); len(got) != 0 {
		t.Fatalf("expired runs after completion = %v", got)
	}

	if _, ok := tracker.Get("run"); ok {
		t.Fatal("expired run was not removed after completion")
	}

	if _, err := os.Stat(filepath.Join(dir, runHistoryDir, "run.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stored run after completion: %v", err)
	}
}

// One lock that cannot be checked must not hide the history. Its owner may still run, so its runs stay active.
func TestRunHistoryUnusableLock(t *testing.T) {
	t.Parallel()

	storageDir := t.TempDir()
	before, stop := startTestTracker(t, storageDir, nil)
	before.TrackAccepted("finished", RunTriggerPoll)
	before.MarkSucceeded("finished", "done")
	before.TrackAccepted("interrupted", RunTriggerPoll)
	stop()

	unknown, stop := startTestTracker(t, storageDir, nil)
	unknown.TrackAccepted("unknown", RunTriggerPoll)
	stop()

	dir := filepath.Join(storageDir, runHistoryDir)

	lock := filepath.Join(dir, unknown.history.owner+runHistoryOwnerSuffix)
	if err := errors.Join(os.Remove(lock), os.Mkdir(lock, filesystem.PermDir)); err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer

	after := newDeploymentRunTracker(nil)
	after.restoreHistory(storageDir, slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { _ = after.history.close() })

	requireRun(t, after, "finished", RunStatusSucceeded)
	requireRun(t, after, "interrupted", RunStatusFailed)
	requireRun(t, after, "unknown", RunStatusAccepted)

	if got := strings.Count(logs.String(), "level=WARN"); got != 1 {
		t.Fatalf("logged %d warnings, want 1:\n%s", got, logs.String())
	}
}

func TestRunHistoryRemovesOldRuns(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	before, stop := startTestTracker(t, dir, nil)

	for _, jobID := range []string{"expired", "first", "second", "third"} {
		before.TrackAccepted(jobID, RunTriggerPoll)
		before.MarkSucceeded(jobID, "done")
	}

	before.update("expired", func(run *Run) { run.CreatedAt = run.CreatedAt.Add(-deploymentRunTTL) })
	stop()

	after, _ := startTestTracker(t, dir, map[RunTrigger]int{RunTriggerPoll: 2})
	if got := runIDs(after.List(0, "", "")); !reflect.DeepEqual(got, []string{"third", "second"}) {
		t.Fatalf("runs = %v, want the two newest", got)
	}

	files, err := filepath.Glob(filepath.Join(dir, runHistoryDir, "*"+runHistoryRecordSuffix))
	if err != nil || len(files) != 2 {
		t.Fatalf("stored runs = %v, %v, want 2", files, err)
	}
}

func TestRunHistoryIgnoresUnusableFiles(t *testing.T) {
	t.Parallel()

	storageDir := t.TempDir()
	before, stop := startTestTracker(t, storageDir, nil)
	before.TrackAccepted("valid", RunTriggerPoll)
	before.MarkSucceeded("valid", "done")
	stop()

	dir := filepath.Join(storageDir, runHistoryDir)
	valid := filepath.Join(dir, "valid"+runHistoryRecordSuffix)

	data, err := os.ReadFile(valid) // #nosec G304: the path is in a temporary test directory.
	if err != nil {
		t.Fatal(err)
	}

	if info, err := os.Stat(valid); err != nil || info.Mode().Perm() != filesystem.PermOwner {
		t.Fatalf("mode of a stored run = %v, %v, want only access for the owner", info.Mode(), err)
	}

	for name, content := range map[string][]byte{
		"empty.json":    nil,
		"partial.json":  data[:len(data)/2],
		"other-id.json": data,
		"bad-status.json": bytes.Replace(bytes.Replace(data, []byte("valid"), []byte("bad-status"), 1),
			[]byte(`"succeeded"`), []byte(`"SUCCEEDED"`), 1),
		"bad-trigger.json": bytes.Replace(bytes.Replace(data, []byte("valid"), []byte("bad-trigger"), 1),
			[]byte(`"poll"`), []byte(`" "`), 1),
		"newer.json":     bytes.Replace(bytes.Replace(data, []byte(`"version":1`), []byte(`"version":2`), 1), []byte("valid"), []byte("newer"), 1),
		".run-123":       data[:10],
		"old-temporary":  nil,
		"old-newer.json": []byte(`{"version":2}`),
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, content, filesystem.PermOwner); err != nil {
			t.Fatal(err)
		}

		if strings.HasPrefix(name, "old-") {
			old := time.Now().Add(-deploymentRunTTL - time.Hour)
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}

	after, _ := startTestTracker(t, storageDir, nil)
	if got := runIDs(after.List(0, "", "")); !reflect.DeepEqual(got, []string{"valid"}) {
		t.Fatalf("runs = %v, want only the valid one", got)
	}

	for name, want := range map[string]bool{"newer.json": true, "old-temporary": false, "old-newer.json": false} {
		if _, err := os.Stat(filepath.Join(dir, name)); (err == nil) != want {
			t.Errorf("%s exists = %t, want %t", name, err == nil, want)
		}
	}
}

// A problem with the data mount must not affect the runs in memory.
func TestRunHistoryWriteFailure(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer

	storageDir := t.TempDir()
	tracker := newDeploymentRunTracker(nil)
	tracker.restoreHistory(storageDir, slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { _ = tracker.history.close() })

	if err := os.RemoveAll(filepath.Join(storageDir, runHistoryDir)); err != nil {
		t.Fatal(err)
	}

	tracker.TrackAccepted("run", RunTriggerPoll)
	tracker.MarkRunning("run")
	tracker.MarkSucceeded("run", "done")
	requireRun(t, tracker, "run", RunStatusSucceeded)

	if got := strings.Count(logs.String(), "level=WARN"); got != 1 {
		t.Fatalf("logged %d warnings, want 1:\n%s", got, logs.String())
	}

	// A file instead of a directory cannot be opened as the history.
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, filesystem.PermOwner); err != nil {
		t.Fatal(err)
	}

	memoryOnly := newDeploymentRunTracker(nil)
	memoryOnly.restoreHistory(blocked, slog.New(slog.DiscardHandler))
	memoryOnly.TrackAccepted("run", RunTriggerPoll)
	requireRun(t, memoryOnly, "run", RunStatusAccepted)
}

func TestRunHistoryRejectsUnsafeJobIDs(t *testing.T) {
	t.Parallel()

	storageDir := t.TempDir()
	tracker, _ := startTestTracker(t, storageDir, nil)
	tracker.TrackScheduledRunStarted("../outside", "backup", "", "app", time.Now(), false)
	requireRun(t, tracker, "../outside", RunStatusRunning)

	if _, err := os.Stat(filepath.Join(storageDir, "outside.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("run was stored outside its directory: %v", err)
	}
}

// The new process reports the result of a self-update. The run that started it must not stay in the history as failed.
func TestSelfUpdatePollRunIsNotFailed(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		errs       map[string]error
		wantStatus RunStatus
	}{
		{"handover", map[string]error{"a": fmt.Errorf("deploy: %w", selfupdate.ErrHandover)}, RunStatusSkipped},
		{"handover and success", map[string]error{"a": selfupdate.ErrHandover, "b": nil}, RunStatusSkipped},
		{"handover and failure", map[string]error{"a": selfupdate.ErrHandover, "b": errors.New("failed")}, RunStatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tracker := newDeploymentRunTracker(nil)
			log := logger.New(logger.LevelCritical)
			runs := newTestControlPlaneRuns(t, testControlPlaneRunsOptions{
				appConfig: &app.Config{},
				log:       log,
				tracker:   tracker,
				pollRunner: func(_ context.Context, cfg poll.Config, _ *app.Config, _ container.MountPoint, _ command.Cli,
					_ *docker.ContextRegistry, _ *slog.Logger, _ notification.Metadata, _ secretprovider.SecretProvider, _ string,
				) error {
					return tc.errs[cfg.CustomTarget]
				},
			})

			var configs []poll.Config
			for target := range tc.errs {
				configs = append(configs, poll.Config{SourceUrl: validPollSourceURL, CustomTarget: target})
			}

			jobID, err := runs.TriggerPoll(t.Context(), configs, true, log.Logger)
			if tc.wantStatus == RunStatusSkipped {
				if !errors.Is(err, selfupdate.ErrHandover) {
					t.Fatalf("TriggerPoll() error = %v, want handover", err)
				}
			} else if failed, ok := errors.AsType[*PollRunsFailedError](err); !ok || failed.Failed != 1 {
				t.Fatalf("TriggerPoll() error = %v, want one failed poll", err)
			}

			requireRun(t, tracker, jobID, tc.wantStatus)

			if len(configs) > 1 {
				return
			}

			jobID, err = runs.RunConfiguredPoll(t.Context(), configs[0], log.Logger, "")
			if !errors.Is(err, selfupdate.ErrHandover) {
				t.Fatalf("RunConfiguredPoll() error = %v", err)
			}

			requireRun(t, tracker, jobID, tc.wantStatus)
		})
	}
}

func TestNewRunsRestoresHistory(t *testing.T) {
	t.Parallel()

	dependencies := Dependencies{
		ScheduledJobs: testScheduledJobOperations{},
		Poll: PollDependencies{
			AppConfig: &app.Config{},
			Runner: func(context.Context, poll.Config, *app.Config, container.MountPoint, command.Cli, *docker.ContextRegistry,
				*slog.Logger, notification.Metadata, secretprovider.SecretProvider, string,
			) error {
				return nil
			},
		},
		StorageDir: t.TempDir(),
	}

	before := NewRuns(t.Context(), slog.New(slog.DiscardHandler), dependencies)
	jobID := before.Accept("", RunTriggerWebhook, RunMetadata{Repository: "owner/repo"})
	before.MarkSkipped(jobID, "paused")

	after := NewRuns(t.Context(), slog.New(slog.DiscardHandler), dependencies)
	if run, ok := after.Get(jobID); !ok || run.Repository != "owner/repo" || run.Status != RunStatusSkipped {
		t.Fatalf("run = %#v, found = %t", run, ok)
	}
}
