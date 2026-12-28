package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/go-co-op/gocron/v2"

	"github.com/kimdre/doco-cd/internal/common/lifecycle"
	"github.com/kimdre/doco-cd/internal/config"
	"github.com/kimdre/doco-cd/internal/config/app"
	"github.com/kimdre/doco-cd/internal/config/poll"
	"github.com/kimdre/doco-cd/internal/controlplane"
	"github.com/kimdre/doco-cd/internal/notification"
	"github.com/kimdre/doco-cd/internal/selfupdate"
	"github.com/kimdre/doco-cd/internal/source"
	"github.com/kimdre/doco-cd/internal/stages"

	"github.com/kimdre/doco-cd/internal/git"
	log "github.com/kimdre/doco-cd/internal/logger"
	"github.com/kimdre/doco-cd/internal/prometheus"
	"github.com/kimdre/doco-cd/internal/source/oci"
	"github.com/kimdre/doco-cd/internal/webhook"
)

// The trigger.event log field shows why a poll started.
const (
	pollTriggerDefault = "poll"        // regular interval/startup/API-triggered poll
	pollTriggerWatch   = "poll-watch"  // triggered by the local repository filesystem watcher
	pollTriggerSignal  = "poll-signal" // triggered by a SIGHUP or SIGUSR1 process signal
)

// pollWatcherlessFallbackInterval is used when a local git poll job has no
// configured Interval and either has the watcher disabled or the watcher
// failed to start/closed unexpectedly. It's intentionally long since the job
// is expected to be event-driven, this is just a safety net against never
// polling again.
const pollWatcherlessFallbackInterval = 24 * time.Hour

// pollJobEnabled reports whether a poll configuration starts a poll job.
// interval=0 disables polling, unless a schedule is set, run_once is set, or
// the source is a local git repo, which can be driven by a filesystem watcher
// instead (see poll.Config.Watch).
func pollJobEnabled(pollConfig poll.Config) bool {
	if pollConfig.Interval != 0 || pollConfig.Schedule != "" || pollConfig.RunOnce {
		return true
	}

	return config.NormalizeSourceType(pollConfig.Source) == config.SourceTypeGit &&
		git.IsLocalFile(pollConfig.SourceUrl)
}

// StartPoll initializes PollJob with the provided configuration and starts the PollHandler goroutine.
func StartPoll(ctx context.Context, h *orchestrationHandler, pollConfig poll.Config, wg *sync.WaitGroup) error {
	if !pollJobEnabled(pollConfig) {
		h.log.Info("polling job disabled by config", "config", &pollConfig)

		return nil
	}

	pollJob := &poll.Job{
		Config:  pollConfig,
		LastRun: 0,
		NextRun: 0,
	}

	h.log.Debug("Starting poll handler", "config", &pollConfig)

	h.startupPolls.Add(1)

	pollJob.OnStartup = sync.OnceFunc(h.startupPolls.Done)

	wg.Go(func() {
		// The handler can return before it reaches its loop, for example because of an invalid schedule.
		defer pollJob.OnStartup()

		h.PollHandler(ctx, pollJob)
		h.log.Debug("PollJob handler stopped", "config", &pollConfig)
	})

	return nil
}

// PollHandler handles polling for changes in a configured source.
func (h *orchestrationHandler) PollHandler(ctx context.Context, pollJob *poll.Job) {
	sourceType := config.NormalizeSourceType(pollJob.Config.Source)
	entity := source.EntityLabel(sourceType)

	repoName := git.GetRepoName(pollJob.Config.SourceUrl)
	if sourceType == config.SourceTypeOCI {
		repoName = oci.RepositoryNameFromArtifact(pollJob.Config.SourceUrl)
	}

	logValue := repoName
	if sourceType == config.SourceTypeOCI {
		logValue = pollJob.Config.SourceUrl
	}

	logger := h.log.With(slog.String(entity, logValue))
	logger.Debug("Start poll handler")

	// run_once ignores the schedule, like it ignores the interval.
	var schedule gocron.Cron

	if !pollJob.Config.RunOnce {
		var scheduleErr error

		schedule, scheduleErr = pollJob.Config.ParseSchedule()
		if scheduleErr != nil {
			logger.Error("invalid poll schedule, poll job disabled", log.ErrAttr(scheduleErr))

			return
		}
	}

	isLocalGit := sourceType == config.SourceTypeGit && git.IsLocalFile(pollJob.Config.SourceUrl)

	// A schedule restricts polls to its occurrences, so the local repository
	// watcher, which would poll on every new commit, is not started.
	if schedule != nil && isLocalGit && pollJob.Config.Watch {
		logger.Info("local repository watcher disabled because a poll schedule is set",
			slog.String("schedule", pollJob.Config.Schedule))
	}

	// For local git repositories, start a filesystem watcher so new commits
	// trigger deployment immediately without waiting for the next interval.
	var watchCh <-chan struct{}

	if isLocalGit && pollJob.Config.Watch && !pollJob.Config.RunOnce && schedule == nil {
		var watchErr error

		watchCh, watchErr = git.WatchLocalGitRef(ctx, pollJob.Config.SourceUrl, logger)
		if watchErr != nil {
			logger.Warn("failed to start local repository watcher, falling back to interval polling",
				log.ErrAttr(watchErr))
		} else {
			logger.Info("watching local repository for changes")
		}
	}

	// If no interval is configured, rely purely on watcher-triggered runs (no
	// periodic fallback at all) as long as the watcher is running. If the
	// watcher failed to start (or is disabled) and no interval is configured,
	// fall back to a long safety-net interval instead of spinning in a tight
	// loop on time.After(0) or never polling again.
	pollInterval := pollJob.Config.Interval
	if pollInterval == 0 && schedule == nil && watchCh == nil && !pollJob.Config.RunOnce {
		logger.Warn("no watcher and no poll interval configured, falling back to safety-net poll interval",
			slog.Duration("interval", pollWatcherlessFallbackInterval))

		pollInterval = pollWatcherlessFallbackInterval
	}

	nextDelay := func(now time.Time) time.Duration {
		return pollNextDelay(schedule, pollInterval, now)
	}

	timerTrigger := "interval"
	if schedule != nil {
		timerTrigger = "schedule"
	}

	updateNextRun := func() {
		now := time.Now()
		if delay := nextDelay(now); delay > 0 {
			pollJob.NextRun = now.Add(delay).Unix()
		} else {
			// Watcher-only mode: no periodic run is scheduled.
			pollJob.NextRun = 0
		}
	}

	globalThreshold := 1
	if h.appConfig != nil {
		globalThreshold = h.appConfig.AppriseNotifyPollFailureThreshold
	}

	// One tracker lives for the whole poll job, so it counts failures across
	// runs. Manual runs through the API, MCP or signal take other paths and
	// do not use it.
	failureTracker := newPollFailureTracker(pollJob.Config.EffectiveNotifyAfterFailures(globalThreshold))

	doRun := func(trigger string) {
		logger.Debug("start poll job", slog.String("trigger", trigger))

		triggerReason := pollTriggerDefault
		if trigger == "watch" {
			triggerReason = pollTriggerWatch
		}

		_, _ = h.controlPlaneRuns.RunConfiguredPoll(withPollFailureTracker(ctx, failureTracker), pollJob.Config, h.log.Logger, triggerReason)

		pollJob.LastRun = time.Now().Unix()

		updateNextRun()
	}

	// Interval polls run immediately on startup. Scheduled polls wait for the
	// next occurrence so a restart never polls outside the schedule.
	if schedule == nil {
		doRun("startup")
	} else {
		updateNextRun()
		logger.Info("waiting for next scheduled poll",
			slog.String("schedule", pollJob.Config.Schedule),
			slog.String("next_run", time.Unix(pollJob.NextRun, 0).Format(time.RFC3339)))
	}

	if pollJob.OnStartup != nil {
		pollJob.OnStartup()
	}

	if pollJob.Config.RunOnce {
		logger.Debug("run_once is set, exiting poll handler after run")
		return
	}

	// Use a single reusable timer instead of time.After() in the loop below:
	// time.After() allocates a new timer on every iteration that lingers until
	// it fires. When pollInterval is 0 (watcher-only mode), no timer is created
	// at all and timerC stays nil, which permanently disables that select case.
	var (
		timer  *time.Timer
		timerC <-chan time.Time
	)

	if delay := nextDelay(time.Now()); delay > 0 {
		timer = time.NewTimer(delay)
		timerC = timer.C

		defer timer.Stop()
	}

	resetTimer := func(d time.Duration) {
		if d <= 0 {
			if timer != nil {
				timer.Stop()
			}

			timerC = nil

			return
		}

		if timer == nil {
			timer = time.NewTimer(d)
			timerC = timer.C

			return
		}

		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}

		timer.Reset(d)
		timerC = timer.C
	}

	for {
		select {
		case <-ctx.Done():
			logger.Debug("ctx is done in poll handler")
			return

		case <-timerC:
			doRun(timerTrigger)
			resetTimer(nextDelay(time.Now()))

		case _, ok := <-watchCh:
			if !ok {
				fallbackInterval, stop := watcherClosedFallback(ctx, logger, pollJob.Config.Interval)
				if stop {
					return
				}

				watchCh = nil
				pollInterval = fallbackInterval

				resetTimer(pollInterval)

				continue
			}

			logger.Debug("local repository watcher detected new commit(s), triggering poll")
			doRun("watch")
			resetTimer(pollInterval)
		}
	}
}

// pollNextDelay returns how long to wait before the next timer-driven poll:
// until the next schedule occurrence if a schedule is set, otherwise the
// interval. A result of 0 means no timer-driven poll (watcher-only mode or a
// schedule without further occurrences).
func pollNextDelay(schedule gocron.Cron, interval time.Duration, now time.Time) time.Duration {
	if schedule == nil {
		return interval
	}

	next := schedule.Next(now)
	if next.IsZero() {
		return 0
	}

	// Next is strictly after now, but guard against a zero or negative delay,
	// which would disable the timer.
	return max(next.Sub(now), time.Millisecond)
}

// watcherClosedFallback decides how PollHandler reacts to a closed local
// repository watcher channel. During application shutdown it returns
// stop=true so the handler exits quietly. Otherwise the watcher died
// unexpectedly: it logs a warning and returns the interval to continue
// polling with, falling back to the safety-net interval when no interval is
// configured, so the job keeps running instead of going silent until restart.
func watcherClosedFallback(ctx context.Context, logger *slog.Logger, configuredInterval time.Duration) (time.Duration, bool) {
	if ctx.Err() != nil {
		logger.Debug("ctx is done in poll handler")

		return 0, true
	}

	fallbackInterval := configuredInterval
	if fallbackInterval == 0 {
		fallbackInterval = pollWatcherlessFallbackInterval
	}

	logger.Warn("local repository watcher closed, continuing with interval polling",
		slog.Duration("interval", fallbackInterval))

	return fallbackInterval, false
}

func pollError(
	jobLog *slog.Logger, metadata notification.Metadata, err error, notifier notification.Sender, tracker *pollFailureTracker,
) {
	prometheus.PollErrors.WithLabelValues(metadata.Repository).Inc()

	if metadata.Stack != "" {
		jobLog.Error("failed to deploy stack "+metadata.Stack, log.ErrAttr(err))
	} else {
		jobLog.Error("error during poll job", log.ErrAttr(err))
	}

	failures, reached := tracker.recordFailure()

	// The stack that failed already sent its own notification with the same
	// error text, so a job-level one only says it twice.
	if notification.WasNotified(err) {
		return
	}

	if !notification.WouldSend(notifier, notification.Failure) {
		return
	}

	if !reached {
		jobLog.Debug("poll failure notification held back until the failure threshold is reached",
			slog.Int("consecutive_failures", failures),
			slog.Int("threshold", tracker.thresholdValue()))

		return
	}

	sendErr := sendPollNotification(jobLog, notifier, notification.Failure, "Poll Job failed", err.Error(), metadata, "poll error notification")
	if sendErr == nil || errors.Is(sendErr, notification.ErrNotifyPartial) {
		tracker.markNotified()
	}
}

// pollSourceRef returns the source URL that a poll deploys from and reports whether a rewrite was applied.
func pollSourceRef(pollConfig poll.Config, appConfig *app.Config) (string, bool) {
	if config.NormalizeSourceType(pollConfig.Source) != config.SourceTypeGit {
		return pollConfig.SourceUrl, false
	}

	if appConfig == nil {
		return config.NormalizeGitURL(pollConfig.SourceUrl), false
	}

	rewritten, applied := rewriteSourceURL(pollConfig.SourceUrl, appConfig.SourceURLRewrites)

	return config.NormalizeGitURL(rewritten), applied
}

// RunPoll deploys compose projects based on the provided configuration. triggerReason
// identifies what caused this run (e.g. "poll" for interval/API-triggered runs, or
// "poll-watch" when triggered by the local repository filesystem watcher) and is
// reported in the "polling <entity>" log line's trigger.event field.
func RunPoll(ctx context.Context, pollConfig poll.Config, appConfig *app.Config, logger *slog.Logger, metadata notification.Metadata,
	triggerReason string, deployment *controlplane.Deployment, notifier notification.Sender,
) error {
	startTime := time.Now()
	sourceType := config.NormalizeSourceType(pollConfig.Source)
	entity := source.EntityLabel(sourceType)
	sourceRef, sourceURLRewriteApplied := pollSourceRef(pollConfig, appConfig)

	repoName := git.GetRepoName(sourceRef)
	if sourceType == config.SourceTypeOCI {
		repoName = oci.RepositoryNameFromArtifact(sourceRef)
	}

	logValue := repoName
	if sourceType == config.SourceTypeOCI {
		logValue = sourceRef
	}

	jobLog := logger.With(
		slog.String("job_id", metadata.JobID),
		slog.String(entity, logValue),
	)

	if sourceURLRewriteApplied {
		jobLog.Debug("using configured source URL rewrite", slog.String("source_url", redactURLUserinfo(sourceRef)))
	}

	if pollConfig.CustomTarget != "" {
		jobLog = jobLog.With(slog.String("target", pollConfig.CustomTarget))
	}

	eventValue := triggerReason
	if eventValue == "" {
		eventValue = pollTriggerDefault
	}

	jobLog.Info("polling "+entity,
		slog.Group("trigger",
			slog.String("event", eventValue),
			slog.Attr{Key: "config", Value: pollConfigLogValue(pollConfig)}))

	// For OCI sources, use the tag from the artifact reference as the deployment reference
	// (e.g., "latest" from "ghcr.io/org/repo:latest") rather than pollConfig.Reference.
	pollReference := pollConfig.Reference
	if sourceType == config.SourceTypeOCI {
		pollReference = oci.TagFromArtifact(sourceRef)
	}

	deployErr := deployment.Deploy(ctx, controlplane.DeploymentRequest{
		Logger:       jobLog,
		JobTrigger:   stages.JobTriggerPoll,
		SourceType:   sourceType,
		SourceRef:    sourceRef,
		Ref:          pollReference,
		Private:      false,
		Metadata:     metadata,
		CustomTarget: pollConfig.CustomTarget,
		TestName:     "",
		PollConfig:   pollConfig,
		Payload:      webhook.ParsedPayload{},
	})

	nextRun := formatPollNextRun(pollConfig.NextRun(time.Now()))
	elapsedTime := time.Since(startTime)

	reportPollOutcome(jobLog, metadata, deployErr, notifier, pollFailureTrackerFrom(ctx), elapsedTime, nextRun)

	prometheus.PollTotal.WithLabelValues(repoName).Inc()
	prometheus.PollDuration.WithLabelValues(repoName).Observe(elapsedTime.Seconds())

	return deployErr
}

// formatPollNextRun formats the next poll time for logs. Zero means there is
// no timer-driven next run (run_once, API-triggered or watcher-only polls).
func formatPollNextRun(next time.Time) string {
	if next.IsZero() {
		return "none"
	}

	return next.Format(time.RFC3339)
}

// reportPollOutcome logs how a poll run ended and reports genuine failures.
// A run interrupted by application shutdown is expected, so it stays at debug
// level and is neither counted nor notified as a poll failure. Skipped and
// deferred runs also leave tracker unchanged, because they neither fail nor
// prove that the source is reachable again.
func reportPollOutcome(
	jobLog *slog.Logger, metadata notification.Metadata, deployErr error, notifier notification.Sender,
	tracker *pollFailureTracker, elapsedTime time.Duration, nextRun string,
) {
	elapsed := slog.String("elapsed_time", elapsedTime.Truncate(time.Millisecond).String())

	switch {
	case lifecycle.IsCanceled(deployErr):
		jobLog.Debug("poll job canceled during application shutdown", log.ErrAttr(deployErr), elapsed)
	case errors.Is(deployErr, selfupdate.ErrHandover):
		// The successor reports the result once it has proven itself healthy,
		// so this run is neither a success nor a failure.
		jobLog.Info("self-update handover in progress", elapsed, slog.String("next_run", nextRun))
	case errors.Is(deployErr, stages.ErrRetrySuppressed):
		jobLog.Debug("job skipped by deployment retry policy", slog.String("reason", deployErr.Error()), elapsed, slog.String("next_run", nextRun))
	case errors.Is(deployErr, stages.ErrSyncWindowBlocked):
		// An intentional no-op: the next poll inside a window deploys the
		// latest revision.
		jobLog.Info("job deferred by sync window", slog.String("reason", deployErr.Error()), elapsed, slog.String("next_run", nextRun))
	case errors.Is(deployErr, stages.ErrDeploymentPaused):
		jobLog.Info("job skipped by deployment pause", slog.String("reason", deployErr.Error()), elapsed, slog.String("next_run", nextRun))
	case deployErr != nil:
		pollError(jobLog, metadata, deployErr, notifier, tracker)
		jobLog.Warn("job completed with errors", log.ErrAttr(deployErr), elapsed, slog.String("next_run", nextRun))
	default:
		pollRecovered(jobLog, metadata, notifier, tracker)
		jobLog.Info("job completed successfully", elapsed, slog.String("next_run", nextRun))
	}
}

func pollConfigLogValue(pollConfig poll.Config) slog.Value {
	type deploymentLogValue struct {
		Name string `yaml:"name"`
	}

	type configLogValue struct {
		Source              config.SourceType    `yaml:"source"`
		Reference           string               `yaml:"reference"`
		Interval            time.Duration        `yaml:"interval"`
		Schedule            string               `yaml:"schedule,omitempty"`
		CustomTarget        string               `yaml:"target"`
		RunOnce             bool                 `yaml:"run_once"`
		NotifyAfterFailures int                  `yaml:"notify_after_failures,omitempty"`
		Deployments         []deploymentLogValue `yaml:"deployments"`
	}

	deployments := make([]deploymentLogValue, 0, len(pollConfig.Deployments))
	for _, deployment := range pollConfig.Deployments {
		if deployment != nil {
			deployments = append(deployments, deploymentLogValue{Name: deployment.Name})
		}
	}

	value := configLogValue{
		Source:              pollConfig.Source,
		Reference:           pollConfig.Reference,
		Interval:            pollConfig.Interval,
		Schedule:            pollConfig.Schedule,
		CustomTarget:        pollConfig.CustomTarget,
		RunOnce:             pollConfig.RunOnce,
		NotifyAfterFailures: pollConfig.NotifyAfterFailures,
		Deployments:         deployments,
	}
	if config.NormalizeSourceType(pollConfig.Source) == config.SourceTypeOCI {
		value.Reference = ""
	}

	return log.BuildLogValue(value)
}
