package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/kimdre/doco-cd/internal/common/id"
	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/logger"
	"github.com/kimdre/doco-cd/internal/notification"
	"github.com/kimdre/doco-cd/internal/prometheus"
	"github.com/kimdre/doco-cd/internal/secretprovider"
)

// listJobs returns all jobs discovered on this worker's Docker context,
// optionally filtered by stack name.
func (s *scheduler) listJobs(ctx context.Context, stackName string) ([]JobInfo, error) {
	discoveredAt := time.Now()

	jobs, err := s.discoverJobs(ctx, false)
	if err != nil {
		return nil, fmt.Errorf("failed to discover scheduled jobs: %w", err)
	}

	s.runtime.pruneLatestRuns(s.contextName, s.mode, jobs, discoveredAt)

	now := schedulerNow()
	stackName = strings.TrimSpace(stackName)
	result := make([]JobInfo, 0, len(jobs))
	states := s.runtime.statesSnapshot()
	runStatuses := s.runtime.runStatusesSnapshot()
	runningStates := s.runtime.runningStatesSnapshot()
	latestRuns := s.runtime.latestRunsSnapshot()

	for _, job := range jobs {
		stack := getJobStackName(job)
		if stackName != "" && stack != stackName {
			continue
		}

		info := JobInfo{
			LatestRunID: latestRuns[job.key].id,
			Name:        job.name,
			Context:     docker.DisplayContextName(job.context),
			Stack:       stack,
			Mode:        string(job.mode),
			Repository:  job.labels[docker.DocoCDLabels.Source.Name],
			Valid:       true,

			LastRunAt:      parseRFC3339Time(job.labels[docker.DocoCDJobLabels.JobLastRun]),
			LabelNextRunAt: parseRFC3339Time(job.labels[docker.DocoCDJobLabels.JobNextRun]),
		}

		// A run is active if either an execution is currently observed (e.g. a
		// running one_off ephemeral container) or the in-process scheduler is
		// mid-run for this job.
		running := job.running || runningStates[job.key]

		cfg, enabled, parseErr := parseJobConfig(job)
		if parseErr != nil {
			info.Valid = false
			info.ScheduleError = parseErr.Error()
			info.Status = formatRunStatus(job.containerState, job.containerStatus)
			result = append(result, info)

			continue
		}

		info.Enabled = enabled
		if !enabled {
			info.Status = statusForScheduledJob(job, cfg, runStatuses[job.key], running)
			result = append(result, info)

			continue
		}

		info.Schedule = cfg.Schedule
		info.ExecutionMode = cfg.ExecutionMode
		info.SkipRunning = cfg.SkipRunning
		info.NotifyOn = cfg.NotifyOn
		info.Replicas = cfg.SwarmReplicas
		info.StopServices = formatStopServiceRefs(cfg.StopServices)

		if cfg.Timeout > 0 {
			info.Timeout = cfg.Timeout.String()
		}

		schedule, scheduleErr := docker.ParseJobScheduleExpression(cfg.Schedule)
		if scheduleErr != nil {
			info.Valid = false
			info.ScheduleError = scheduleErr.Error()
			info.Status = statusForScheduledJob(job, cfg, runStatuses[job.key], running)
			result = append(result, info)

			continue
		}

		nextRun := schedule.Next(now)

		if state, ok := states[job.key]; ok {
			if !state.lastRun.IsZero() {
				info.LastRunAt = new(state.lastRun)
			}

			if !state.nextRun.IsZero() {
				nextRun = state.nextRun
			}
		}

		info.NextRunAt = &nextRun
		info.Status = statusForScheduledJob(job, cfg, runStatuses[job.key], running)

		result = append(result, info)
	}

	return result, nil
}

// triggerNow executes one configured scheduled job immediately on this
// worker's Docker context. Job selection matches by container/service name
// and optional stack name.
func (s *scheduler) triggerNow(ctx context.Context, runID, jobName, stackName string) (string, error) {
	if strings.TrimSpace(jobName) == "" {
		return "", errors.New("job name is required")
	}

	jobs, err := s.discoverJobs(ctx, false)
	if err != nil {
		return "", fmt.Errorf("failed to discover scheduled jobs: %w", err)
	}

	job, cfg, err := findRunnableJob(jobs, strings.TrimSpace(jobName), strings.TrimSpace(stackName))
	if err != nil {
		return "", err
	}

	ownsRun := runID == ""
	if ownsRun {
		runID = id.New()
	}

	stack := getJobStackName(job)
	metricLabels := getScheduledRunMetricLabels(job, cfg, stack)

	runLog := s.log.With(
		slog.String("job_id", runID),
		slog.String("job", job.name),
		slog.String("stack", stack),
		slog.String("mode", string(job.mode)),
		slog.String("execution_mode", string(cfg.ExecutionMode)),
	)

	runLog.Info("triggered scheduled job now")

	runStart := time.Now()
	s.startTrackedRun(job, runID, runStart, false)

	var runErr error

	if ownsRun {
		defer func() {
			s.finishTrackedRun(runID, &runErr, recover())
		}()
	}

	runFailed := false
	recordTerminalMetrics := true

	prometheus.ScheduledRunsActive.WithLabelValues(metricLabels...).Inc()
	defer prometheus.ScheduledRunsActive.WithLabelValues(metricLabels...).Dec()
	defer func() {
		if recordTerminalMetrics {
			prometheus.ScheduledRunDuration.WithLabelValues(metricLabels...).Observe(time.Since(runStart).Seconds())
		}
	}()
	defer func() {
		if recordTerminalMetrics {
			prometheus.ScheduledRunsTotal.WithLabelValues(metricLabels...).Inc()
		}

		if recordTerminalMetrics && runFailed {
			prometheus.ScheduledRunErrorsTotal.WithLabelValues(metricLabels...).Inc()
		}
	}()

	// Lock the job's own stack plus any stacks referenced by stop_services (see lockStacks).
	lockedStacks := append([]string{stack}, resolveStopServiceStacks(cfg.StopServices, stack)...)

	unlockStacks, err := lockStacks(ctx, s.contextName, scheduledRunLockHolder(job.name, runID), lockedStacks...)
	if err != nil {
		// The lock wait only ends early when ctx ends, which is not a run failure.
		recordTerminalMetrics = false
		runErr = err

		return runID, runErr
	}

	defer unlockStacks()

	s.setRunInProgress(job.key, true)
	defer s.setRunInProgress(job.key, false)

	var record *executionRecord

	if cfg.ExecutionMode == docker.JobExecutionModeOneOff {
		if !s.claimRecovery(runID) {
			runErr = fmt.Errorf("scheduled run %s is already active", runID)
			return runID, runErr
		}

		defer s.releaseRecovery(runID)

		newRecord := s.newExecutionRecord(runID, job, cfg)
		if err := s.executions.create(&newRecord); err != nil {
			runErr = fmt.Errorf("persist scheduled execution before launch: %w", err)
			return runID, runErr
		}

		record = &newRecord
	}

	err = s.executeScheduledRun(ctx, job, cfg, record, schedulerNow(), runStart)
	runErr = err

	if ctx.Err() != nil {
		recordTerminalMetrics = false

		runErr = errors.Join(err, ctx.Err())

		return runID, runErr
	}

	s.runtime.updateRunStatus(job, cfg, err)
	s.runtime.setLastRun(job.key, schedulerNow())

	if err != nil {
		runFailed = true

		runLog.Error("scheduled run failed", logger.ErrAttr(err))
		s.sendRunNotification(job, cfg, runID, false, "Scheduled job failed", fmt.Sprintf("scheduled job '%s' failed to run: %v", job.name, err))

		s.completeExecutionRecord(ctx, record)

		return runID, err
	}

	runLog.Info("scheduled run completed")
	s.sendRunNotification(job, cfg, runID, true, "Scheduled job completed", fmt.Sprintf("scheduled job '%s' completed successfully", job.name))

	s.completeExecutionRecord(ctx, record)

	return runID, nil
}

// listJobsForModes lists all jobs for the given modes across the provided Docker context client.
func listJobsForModes(ctx context.Context, modes []scheduledJobMode, cc docker.ContextClient, log *slog.Logger, secretProvider secretprovider.SecretProvider, notifier notification.Sender, runtime *runtimeStore, stackName string, composeOptions docker.ScheduledComposeOptions) ([]JobInfo, error) {
	var result []JobInfo

	for _, mode := range modes {
		jobs, err := newSchedulerForMode(cc, mode, log, nil, secretProvider, notifier, nil, runtime, composeOptions).listJobs(ctx, stackName)
		if err != nil {
			return nil, err
		}

		result = append(result, jobs...)
	}

	return result, nil
}

// triggerNowForModes triggers a scheduled job immediately for the given modes across the provided Docker context client.
func triggerNowForModes(ctx context.Context, modes []scheduledJobMode, cc docker.ContextClient, log *slog.Logger, runID, jobName, stackName string, secretProvider secretprovider.SecretProvider, notifier notification.Sender, stopHoldTracker ServiceStopHoldTracker, runtime *runtimeStore, composeOptions docker.ScheduledComposeOptions, reporter RunReporter) (string, error) {
	workers := make(map[scheduledJobMode]*scheduler, len(modes))

	var jobs []scheduledJob

	for _, mode := range modes {
		worker := newSchedulerForMode(cc, mode, log, nil, secretProvider, notifier, stopHoldTracker, runtime, composeOptions)
		worker.runReporter = reporter

		discovered, err := worker.discoverJobs(ctx, false)
		if err != nil {
			return "", fmt.Errorf("failed to discover scheduled jobs: %w", err)
		}

		workers[mode] = worker

		jobs = append(jobs, discovered...)
	}

	job, _, err := findRunnableJob(jobs, strings.TrimSpace(jobName), strings.TrimSpace(stackName))
	if err != nil {
		return "", err
	}

	worker, ok := workers[job.mode]
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrScheduledJobNotFound, jobName)
	}

	return worker.triggerNow(ctx, runID, jobName, stackName)
}

// findRunnableJob searches for a scheduled job by name and optional stack name, returning the job and its configuration if found and enabled.
func findRunnableJob(jobs []scheduledJob, jobName, stackName string) (scheduledJob, docker.JobScheduleConfig, error) {
	var (
		matchedJob scheduledJob
		matchedCfg docker.JobScheduleConfig
		matches    int
	)

	for _, job := range jobs {
		if job.name != jobName {
			continue
		}

		if stackName != "" && getJobStackName(job) != stackName {
			continue
		}

		cfg, enabled, err := parseJobConfig(job)
		if err != nil {
			return scheduledJob{}, docker.JobScheduleConfig{}, fmt.Errorf("job %q has invalid schedule labels: %w", jobName, err)
		}

		if !enabled {
			return scheduledJob{}, docker.JobScheduleConfig{}, ErrScheduledJobDisabled
		}

		matchedJob = job
		matchedCfg = cfg
		matches++
	}

	if matches == 0 {
		return scheduledJob{}, docker.JobScheduleConfig{}, ErrScheduledJobNotFound
	}

	if matches > 1 {
		return scheduledJob{}, docker.JobScheduleConfig{}, ErrScheduledJobAmbiguous
	}

	return matchedJob, matchedCfg, nil
}
