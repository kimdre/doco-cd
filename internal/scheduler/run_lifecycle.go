package scheduler

import (
	"errors"
	"time"
)

var ErrScheduledRunPanicked = errors.New("scheduled job run panicked")

// RunExecution identifies an execution after its source job has been resolved.
type RunExecution struct {
	RunID     string
	JobName   string
	Context   string
	Stack     string
	Mode      string
	StartedAt time.Time
	// Recovered is set if the scheduler continues an execution whose original run was canceled or lost.
	Recovered bool
}

// RunReporter connects scheduler executions to the shared run history.
type RunReporter interface {
	ScheduledRunStarted(RunExecution)
	ScheduledRunFinished(string, error)
	// ScheduledRunStartTime returns the start time of a run in the history, or false if the history does not have it.
	ScheduledRunStartTime(string) (time.Time, bool)
}

// startTrackedRun records the start of a scheduled run in the shared run history.
func (s *scheduler) startTrackedRun(job scheduledJob, runID string, startedAt time.Time, recovered bool) {
	if s.runReporter != nil {
		s.runReporter.ScheduledRunStarted(RunExecution{
			RunID:     runID,
			JobName:   job.name,
			Context:   job.context,
			Stack:     getJobStackName(job),
			Mode:      string(job.mode),
			StartedAt: startedAt,
			Recovered: recovered,
		})
	}

	s.runtime.setLatestRun(job.key, runID, startedAt)
}

// trackedRunStartTime returns the start time from the shared run history, or nil if it is unknown.
func (s *scheduler) trackedRunStartTime(runID string) *time.Time {
	if s.runReporter == nil {
		return nil
	}

	startedAt, ok := s.runReporter.ScheduledRunStartTime(runID)
	if !ok {
		return nil
	}

	return &startedAt
}

// finishTrackedRun records panics before the outer worker reports them.
func (s *scheduler) finishTrackedRun(runID string, runErr *error, recovered any) {
	if recovered != nil {
		*runErr = ErrScheduledRunPanicked
	}

	if s.runReporter != nil {
		s.runReporter.ScheduledRunFinished(runID, *runErr)
	}

	if recovered != nil {
		panic(recovered)
	}
}
