package controlplane

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kimdre/doco-cd/internal/common/types/clone"
	"github.com/kimdre/doco-cd/internal/docker"
)

type (
	// RunStatus is the lifecycle state recorded for a control-plane run.
	RunStatus string
	// RunTrigger identifies the entry point that created a control-plane run.
	RunTrigger string
)

type (
	deploymentRunStatus  = RunStatus
	deploymentRunTrigger = RunTrigger
)

const (
	// RunStatusAccepted indicates that a run has been admitted but not started.
	RunStatusAccepted RunStatus = "accepted"
	// RunStatusRunning indicates that a run is executing.
	RunStatusRunning RunStatus = "running"
	// RunStatusSucceeded indicates that a run completed successfully.
	RunStatusSucceeded RunStatus = "succeeded"
	// RunStatusFailed indicates that a run completed with an error.
	RunStatusFailed RunStatus = "failed"
	// RunStatusSkipped indicates that a run intentionally performed no work.
	RunStatusSkipped RunStatus = "skipped"
)

const (
	deploymentRunStatusAccepted  = RunStatusAccepted
	deploymentRunStatusRunning   = RunStatusRunning
	deploymentRunStatusSucceeded = RunStatusSucceeded
	deploymentRunStatusFailed    = RunStatusFailed
	deploymentRunStatusSkipped   = RunStatusSkipped
)

const (
	// RunTriggerWebhook identifies runs accepted from webhook requests.
	RunTriggerWebhook RunTrigger = "webhook"
	// RunTriggerPoll identifies runs accepted from poll operations.
	RunTriggerPoll RunTrigger = "poll"
	// RunTriggerScheduledJob identifies runs accepted from scheduled-job requests.
	RunTriggerScheduledJob RunTrigger = "scheduled_job"
	// RunTriggerMirrorCompaction identifies runs accepted from Git mirror compaction requests.
	RunTriggerMirrorCompaction RunTrigger = "mirror_compaction"
)

const (
	deploymentRunTriggerWebhook      = RunTriggerWebhook
	deploymentRunTriggerPoll         = RunTriggerPoll
	deploymentRunTriggerScheduledJob = RunTriggerScheduledJob
)

const deploymentRunTTL = 7 * 24 * time.Hour

var (
	// ErrInvalidRunStatus indicates an unsupported run status filter.
	ErrInvalidRunStatus = errors.New("invalid deployment run status")
	// ErrInvalidRunTrigger indicates an unsupported run trigger filter.
	ErrInvalidRunTrigger = errors.New("invalid deployment run trigger")
)

// Run is the serializable lifecycle record for one control-plane operation.
type Run struct {
	JobID       string      `json:"job_id"`
	Trigger     RunTrigger  `json:"trigger"`
	Status      RunStatus   `json:"status"`
	Repository  string      `json:"repository,omitempty"`
	Target      string      `json:"target,omitempty"`
	Revision    string      `json:"revision,omitempty"`
	Deployments []RunTarget `json:"deployments,omitempty"`
	Message     string      `json:"message,omitempty"`
	CreatedAt   time.Time   `json:"created_at"`
	StartedAt   *time.Time  `json:"started_at,omitempty"`
	FinishedAt  *time.Time  `json:"finished_at,omitempty"`
	UpdatedAt   time.Time   `json:"updated_at"`
}

type deploymentRun = Run

// RunTarget identifies a stack deployment observed during a run.
type RunTarget struct {
	Stack                string                       `json:"stack,omitempty"`
	Context              string                       `json:"context"`
	ContainerDiagnostics []docker.ContainerDiagnostic `json:"container_diagnostics,omitempty"`
}

type deploymentRunTarget = RunTarget

// deploymentRunTracker is a thread-safe, in-memory registry for tracking deployment runs.
// Runs are stored by jobID and organized by trigger type (webhook, poll, scheduled_job, mirror_compaction).
// Memory is bounded for terminal runs by: max entries per type + 7-day TTL expiration.
// Active (accepted/running) runs are never evicted until they reach a terminal status.
// All methods are safe to call on a nil tracker and act as no-ops.
type deploymentRunTracker struct {
	mu                sync.RWMutex
	runs              map[string]deploymentRun
	orderByTrigger    map[deploymentRunTrigger][]string
	maxEntriesPerType map[deploymentRunTrigger]int
	ttl               time.Duration
}

// newDeploymentRunTracker creates a new deployment run tracker with per-type limits.
// Defaults to 50 entries per trigger type (webhook, poll, scheduled_job, mirror_compaction) if not specified.
// Terminal runs older than 7 days are automatically evicted.
func newDeploymentRunTracker(maxPerType map[deploymentRunTrigger]int) *deploymentRunTracker {
	if maxPerType == nil {
		maxPerType = make(map[deploymentRunTrigger]int)
	}

	// Set defaults for missing types
	if maxPerType[deploymentRunTriggerWebhook] < 1 {
		maxPerType[deploymentRunTriggerWebhook] = 50
	}

	if maxPerType[deploymentRunTriggerPoll] < 1 {
		maxPerType[deploymentRunTriggerPoll] = 50
	}

	if maxPerType[deploymentRunTriggerScheduledJob] < 1 {
		maxPerType[deploymentRunTriggerScheduledJob] = 50
	}

	if maxPerType[RunTriggerMirrorCompaction] < 1 {
		maxPerType[RunTriggerMirrorCompaction] = 50
	}

	return &deploymentRunTracker{
		runs:              make(map[string]deploymentRun),
		orderByTrigger:    make(map[deploymentRunTrigger][]string),
		maxEntriesPerType: maxPerType,
		ttl:               deploymentRunTTL,
	}
}

// TrackAccepted records a new deployment run in accepted state.
// This is called when a deployment is initiated (webhook, API trigger, or scheduled).
// Triggers cleanup of expired runs before insertion.
func (t *deploymentRunTracker) TrackAccepted(jobID string, trigger deploymentRunTrigger) {
	if t == nil {
		return
	}

	now := time.Now().UTC()

	t.cleanup(now)

	t.upsert(deploymentRun{
		JobID:     jobID,
		Trigger:   trigger,
		Status:    deploymentRunStatusAccepted,
		CreatedAt: now,
		UpdatedAt: now,
	})
}

// TrackScheduledRunStarted creates or updates a resolved execution, preserving admission timestamps.
func (t *deploymentRunTracker) TrackScheduledRunStarted(jobID, jobName, contextName, stackName string, startedAt time.Time) {
	if t == nil || jobID == "" {
		return
	}

	now := time.Now().UTC()
	if startedAt.IsZero() {
		startedAt = now
	}

	startedAt = startedAt.UTC()

	t.mu.Lock()
	defer t.mu.Unlock()

	run, exists := t.runs[jobID]
	if exists && isTerminalDeploymentRunStatus(run.Status) {
		return
	}

	t.cleanupLocked(now)

	if !exists {
		run = deploymentRun{
			JobID:     jobID,
			Trigger:   deploymentRunTriggerScheduledJob,
			CreatedAt: startedAt,
		}
		t.orderByTrigger[run.Trigger] = append(t.orderByTrigger[run.Trigger], jobID)
	}

	run.Status = deploymentRunStatusRunning
	run.Repository = "scheduled:" + strings.TrimSpace(jobName)
	run.Target = strings.TrimSpace(stackName)
	run.Deployments = []deploymentRunTarget{{
		Stack:   run.Target,
		Context: docker.DisplayContextName(contextName),
	}}

	run.UpdatedAt = now
	if run.StartedAt == nil {
		run.StartedAt = &startedAt
	}

	t.runs[jobID] = run
	t.pruneTerminalRuns(run.Trigger)
}

// MarkScheduledRunFinished leaves already-terminal records unchanged, including during recovery retries.
func (t *deploymentRunTracker) MarkScheduledRunFinished(jobID string, err error) {
	if t == nil {
		return
	}

	t.update(jobID, func(run *deploymentRun) {
		if isTerminalDeploymentRunStatus(run.Status) {
			return
		}

		now := time.Now().UTC()
		run.Status = deploymentRunStatusSucceeded

		run.Message = "scheduled job run completed"
		if err != nil {
			run.Status = deploymentRunStatusFailed
			run.Message = strings.TrimSpace(err.Error())
		}

		run.UpdatedAt = now

		run.FinishedAt = &now
		if run.StartedAt == nil {
			run.StartedAt = &now
		}
	})
}

// MarkRunning updates a run to running state and records the start time.
func (t *deploymentRunTracker) MarkRunning(jobID string) {
	if t == nil {
		return
	}

	now := time.Now().UTC()

	t.update(jobID, func(r *deploymentRun) {
		r.Status = deploymentRunStatusRunning

		r.UpdatedAt = now
		if r.StartedAt == nil {
			r.StartedAt = &now
		}
	})
}

// MarkSucceeded marks a run as succeeded with an optional message.
func (t *deploymentRunTracker) MarkSucceeded(jobID, message string) {
	if t == nil {
		return
	}

	now := time.Now().UTC()

	t.update(jobID, func(r *deploymentRun) {
		r.Status = deploymentRunStatusSucceeded
		r.Message = strings.TrimSpace(message)
		r.UpdatedAt = now

		r.FinishedAt = &now
		if r.StartedAt == nil {
			r.StartedAt = &now
		}
	})
}

// MarkFailed marks a run as failed with an error message.
func (t *deploymentRunTracker) MarkFailed(jobID, message string) {
	if t == nil {
		return
	}

	now := time.Now().UTC()

	t.update(jobID, func(r *deploymentRun) {
		r.Status = deploymentRunStatusFailed
		r.Message = strings.TrimSpace(message)
		r.UpdatedAt = now

		r.FinishedAt = &now
		if r.StartedAt == nil {
			r.StartedAt = &now
		}
	})
}

// MarkSkipped marks a run as skipped with an optional reason message.
func (t *deploymentRunTracker) MarkSkipped(jobID, message string) {
	if t == nil {
		return
	}

	now := time.Now().UTC()

	t.update(jobID, func(r *deploymentRun) {
		r.Status = deploymentRunStatusSkipped
		r.Message = strings.TrimSpace(message)
		r.UpdatedAt = now

		r.FinishedAt = &now
		if r.StartedAt == nil {
			r.StartedAt = &now
		}
	})
}

// SetMetadata updates run metadata (repository, deployment target, git revision).
func (t *deploymentRunTracker) SetMetadata(jobID, repository, target, revision string) {
	if t == nil {
		return
	}

	repository = strings.TrimSpace(repository)
	target = strings.TrimSpace(target)
	revision = strings.TrimSpace(revision)

	t.update(jobID, func(r *deploymentRun) {
		if repository != "" {
			r.Repository = repository
		}

		if target != "" {
			r.Target = target
		}

		if revision != "" {
			r.Revision = revision
		}

		r.UpdatedAt = time.Now().UTC()
	})
}

func (t *deploymentRunTracker) AddDeployment(jobID, stack, contextName string) {
	if t == nil {
		return
	}

	stack = strings.TrimSpace(stack)
	target := deploymentRunTarget{
		Stack:   stack,
		Context: docker.DisplayContextName(contextName),
	}

	t.update(jobID, func(r *deploymentRun) {
		if slices.ContainsFunc(r.Deployments, func(existing RunTarget) bool {
			return existing.Stack == target.Stack && existing.Context == target.Context
		}) {
			return
		}

		r.Deployments = append(r.Deployments, target)
		slices.SortFunc(r.Deployments, func(a, b deploymentRunTarget) int {
			if order := strings.Compare(a.Context, b.Context); order != 0 {
				return order
			}

			return strings.Compare(a.Stack, b.Stack)
		})
		r.UpdatedAt = time.Now().UTC()
	})
}

// DeploymentFailureObserver records details before poll and webhook handlers summarize failures.
func (c *Runs) DeploymentFailureObserver(jobID string) func(string, string, error) {
	return func(stack, contextName string, err error) {
		failure, ok := errors.AsType[*docker.ContainerStartError](err)
		if !ok || c.tracker == nil {
			return
		}

		c.tracker.update(jobID, func(run *deploymentRun) {
			if isTerminalDeploymentRunStatus(run.Status) {
				return
			}

			for i, target := range run.Deployments {
				if target.Stack == strings.TrimSpace(stack) && target.Context == docker.DisplayContextName(contextName) {
					clone.Deep(&run.Deployments[i].ContainerDiagnostics, &failure.Diagnostics)
					run.UpdatedAt = time.Now().UTC()

					return
				}
			}
		})
	}
}

// Get retrieves a run by its jobID. Returns the run and a boolean indicating if it was found.
func (t *deploymentRunTracker) Get(jobID string) (deploymentRun, bool) {
	if t == nil {
		return deploymentRun{}, false
	}

	t.mu.RLock()
	defer t.mu.RUnlock()

	r, ok := t.runs[jobID]
	if ok {
		r = cloneDeploymentRun(r)
	}

	return r, ok
}

// List returns recent runs, optionally filtered by trigger type and status.
// Runs are returned in reverse chronological order (newest first).
// Limit defaults to 50 if not specified. Triggers automatic cleanup of expired runs.
func (t *deploymentRunTracker) List(limit int, trigger string, status string) []deploymentRun {
	if t == nil {
		return []deploymentRun{}
	}

	if limit < 1 {
		limit = 50
	}

	const maxLimit = 200
	if limit > maxLimit {
		limit = maxLimit
	}

	t.cleanup(time.Now().UTC())

	t.mu.RLock()
	defer t.mu.RUnlock()

	runs := make([]deploymentRun, 0, min(limit, len(t.runs)))

	// If trigger filter is specified, use that type's order; otherwise collect all in reverse order
	if trigger != "" {
		triggerType := deploymentRunTrigger(trigger)

		order := t.orderByTrigger[triggerType]
		for _, o := range slices.Backward(order) {
			if len(runs) >= limit {
				break
			}

			r := t.runs[o]

			if status != "" && string(r.Status) != status {
				continue
			}

			runs = append(runs, cloneDeploymentRun(r))
		}
	} else {
		// Collect all runs across all trigger types, newest first
		allJobs := make([]string, 0, len(t.runs))
		for _, jobIDs := range t.orderByTrigger {
			allJobs = append(allJobs, jobIDs...)
		}

		// Sort by creation time (newest first) to get consistent ordering
		slices.SortFunc(allJobs, func(a, b string) int {
			runA, okA := t.runs[a]

			runB, okB := t.runs[b]
			if !okA || !okB {
				return 0
			}

			return runB.CreatedAt.Compare(runA.CreatedAt)
		})

		for _, jobID := range allJobs {
			if len(runs) >= limit {
				break
			}

			r := t.runs[jobID]

			if status != "" && string(r.Status) != status {
				continue
			}

			runs = append(runs, cloneDeploymentRun(r))
		}
	}

	return runs
}

// NormalizeRunStatus validates and canonicalizes a run status filter.
func NormalizeRunStatus(value string) (string, error) {
	value = strings.TrimSpace(strings.ToLower(value))
	if value == "" {
		return "", nil
	}

	valid := []string{
		string(deploymentRunStatusAccepted),
		string(deploymentRunStatusRunning),
		string(deploymentRunStatusSucceeded),
		string(deploymentRunStatusFailed),
		string(deploymentRunStatusSkipped),
	}

	if !slices.Contains(valid, value) {
		return "", ErrInvalidRunStatus
	}

	return value, nil
}

// NormalizeRunTrigger validates and canonicalizes a run trigger filter.
func NormalizeRunTrigger(value string) (string, error) {
	value = strings.TrimSpace(strings.ToLower(value))
	if value == "" {
		return "", nil
	}

	valid := []string{
		string(deploymentRunTriggerWebhook),
		string(deploymentRunTriggerPoll),
		string(deploymentRunTriggerScheduledJob),
		string(RunTriggerMirrorCompaction),
	}

	if !slices.Contains(valid, value) {
		return "", ErrInvalidRunTrigger
	}

	return value, nil
}

// cleanup removes runs that have exceeded their 7-day TTL.
// Called during run admission and listing to enforce time-based expiration.
func (t *deploymentRunTracker) cleanup(now time.Time) {
	if t == nil {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	t.cleanupLocked(now)
}

// cleanupLocked performs the actual cleanup of expired runs. Assumes the caller holds the write lock.
func (t *deploymentRunTracker) cleanupLocked(now time.Time) {
	cutoffTime := now.Add(-t.ttl)

	for trigger, jobIDs := range t.orderByTrigger {
		newOrder := make([]string, 0, len(jobIDs))
		for _, jobID := range jobIDs {
			run, ok := t.runs[jobID]
			if ok && (run.CreatedAt.After(cutoffTime) || !isTerminalDeploymentRunStatus(run.Status)) {
				newOrder = append(newOrder, jobID)
			} else if ok {
				delete(t.runs, jobID)
			}
		}

		t.orderByTrigger[trigger] = newOrder
	}
}

// upsert adds or updates a run and prunes terminal history above the per-type limit.
func (t *deploymentRunTracker) upsert(run deploymentRun) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if existing, ok := t.runs[run.JobID]; ok {
		if run.CreatedAt.IsZero() {
			run.CreatedAt = existing.CreatedAt
		}

		t.runs[run.JobID] = run
		t.pruneTerminalRuns(run.Trigger)

		return
	}

	t.runs[run.JobID] = run
	order := t.orderByTrigger[run.Trigger]
	t.orderByTrigger[run.Trigger] = append(order, run.JobID)
	t.pruneTerminalRuns(run.Trigger)
}

func (t *deploymentRunTracker) pruneTerminalRuns(trigger deploymentRunTrigger) {
	maxForType := t.maxEntriesPerType[trigger]
	if maxForType < 1 {
		maxForType = 50
	}

	for len(t.orderByTrigger[trigger]) > maxForType {
		terminalIndex := slices.IndexFunc(t.orderByTrigger[trigger], func(jobID string) bool {
			run, ok := t.runs[jobID]

			return ok && isTerminalDeploymentRunStatus(run.Status)
		})
		if terminalIndex < 0 {
			return
		}

		jobID := t.orderByTrigger[trigger][terminalIndex]
		t.orderByTrigger[trigger] = slices.Delete(t.orderByTrigger[trigger], terminalIndex, terminalIndex+1)
		delete(t.runs, jobID)
	}
}

// update modifies an existing run using the provided callback function.
// No-op if the run does not exist. Thread-safe with write lock.
func (t *deploymentRunTracker) update(jobID string, fn func(*deploymentRun)) {
	t.mu.Lock()
	defer t.mu.Unlock()

	run, ok := t.runs[jobID]
	if !ok {
		return
	}

	fn(&run)
	t.runs[jobID] = run
	t.pruneTerminalRuns(run.Trigger)
}

// isTerminalDeploymentRunStatus checks if a run status is terminal (succeeded, failed, or skipped).
func isTerminalDeploymentRunStatus(status deploymentRunStatus) bool {
	return status == deploymentRunStatusSucceeded || status == deploymentRunStatusFailed || status == deploymentRunStatusSkipped
}

// cloneDeploymentRun creates a deep copy of a deployment run, converting timestamps to local time.
func cloneDeploymentRun(run deploymentRun) deploymentRun {
	run.Deployments = *clone.New(&run.Deployments)
	run.CreatedAt = run.CreatedAt.In(time.Local)
	run.UpdatedAt = run.UpdatedAt.In(time.Local)
	run.StartedAt = localTimestamp(run.StartedAt)
	run.FinishedAt = localTimestamp(run.FinishedAt)

	return run
}

// localTimestamp converts a timestamp to local time. Returns nil if the input is nil.
func localTimestamp(timestamp *time.Time) *time.Time {
	if timestamp == nil {
		return nil
	}

	return new(timestamp.In(time.Local))
}
