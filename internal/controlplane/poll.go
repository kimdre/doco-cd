package controlplane

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/docker/cli/cli/command"
	"github.com/moby/moby/api/types/container"

	"github.com/kimdre/doco-cd/internal/common/id"
	"github.com/kimdre/doco-cd/internal/config"
	"github.com/kimdre/doco-cd/internal/config/app"
	"github.com/kimdre/doco-cd/internal/config/poll"
	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/git"
	"github.com/kimdre/doco-cd/internal/logger"
	"github.com/kimdre/doco-cd/internal/notification"
	"github.com/kimdre/doco-cd/internal/secretprovider"
	"github.com/kimdre/doco-cd/internal/selfupdate"
	"github.com/kimdre/doco-cd/internal/source/oci"
	"github.com/kimdre/doco-cd/internal/stages"
	"github.com/kimdre/doco-cd/internal/syncwindow"
)

var (
	// ErrNoPollConfiguration indicates an empty poll-trigger request.
	ErrNoPollConfiguration = errors.New("no poll configuration provided in request body")
	// ErrTooManyPollConfigurations indicates that a request exceeds MaxTriggerPollConfigs.
	ErrTooManyPollConfigurations = errors.New("too many poll configurations: maximum is 32")
	// ErrPollRunPanicked is recorded when a poll callback panics.
	ErrPollRunPanicked = errors.New("poll run panicked")
)

const (
	// MaxTriggerPollConfigs limits the number of poll configurations accepted per request.
	MaxTriggerPollConfigs           = 32
	defaultConcurrentPollExecutions = 4
	defaultPollTrigger              = "poll"
)

// PollConfigValidationError identifies a malformed poll configuration by request index.
type PollConfigValidationError struct {
	Index int
	Err   error
}

// Error identifies the invalid poll configuration by request index.
func (e *PollConfigValidationError) Error() string {
	return fmt.Sprintf("invalid poll configuration at index %d: %v", e.Index, e.Err)
}

// Unwrap exposes the underlying poll configuration validation error.
func (e *PollConfigValidationError) Unwrap() error {
	return e.Err
}

// PollRunsFailedError summarizes failures from a batch of poll configurations.
type PollRunsFailedError struct {
	Failed int
	Total  int
	Cause  error
}

// Error reports the number of failed poll runs.
func (e *PollRunsFailedError) Error() string {
	return fmt.Sprintf("%d/%d poll jobs failed", e.Failed, e.Total)
}

// Unwrap exposes the first poll-run failure.
func (e *PollRunsFailedError) Unwrap() error {
	return e.Cause
}

// PollRunner executes one validated poll configuration with application dependencies.
type PollRunner func(ctx context.Context, pollConfig poll.Config, appConfig *app.Config, dataMountPoint container.MountPoint,
	dockerCli command.Cli, contexts *docker.ContextRegistry, logger *slog.Logger, metadata notification.Metadata, secretProvider secretprovider.SecretProvider,
	triggerReason string,
) error

// PollDependencies contains the services required to execute poll configurations.
type PollDependencies struct {
	AppConfig      *app.Config `validate:"required,nostructlevel"`
	DataMountPoint container.MountPoint
	DockerCLI      command.Cli
	Contexts       *docker.ContextRegistry
	Runner         PollRunner `validate:"required"`
}

type controlPlanePoll struct {
	appConfig      *app.Config
	dataMountPoint container.MountPoint
	dockerCli      command.Cli
	contexts       *docker.ContextRegistry
	secretProvider secretprovider.SecretProvider
	run            PollRunner
}

func newControlPlanePoll(
	appConfig *app.Config,
	dataMountPoint container.MountPoint,
	dockerCli command.Cli,
	contexts *docker.ContextRegistry,
	secretProvider secretprovider.SecretProvider,
	run PollRunner,
) *controlPlanePoll {
	if appConfig == nil {
		panic("poll application config is required")
	}

	if run == nil {
		panic("poll runner is required")
	}

	return &controlPlanePoll{
		appConfig:      appConfig,
		dataMountPoint: dataMountPoint,
		dockerCli:      dockerCli,
		contexts:       contexts,
		secretProvider: secretProvider,
		run:            run,
	}
}

// triggerPollOptions controls how triggerPolls accepts and runs a batch.
type triggerPollOptions struct {
	mode RunMode
	// triggerReason is passed to the poll runner as the trigger event.
	triggerReason string
	// maxConfigs limits the batch size. Zero means no limit.
	maxConfigs int
}

// TriggerPoll validates and executes a bounded batch of one-shot poll configurations.
// If sync windows deferred every configuration of a synchronous batch, it
// returns a *stages.SyncWindowBlockedError and the run is marked skipped.
func (c *Runs) TriggerPoll(ctx context.Context, configs []poll.Config, wait bool, jobLog *slog.Logger) (string, error) {
	mode := RunAsynchronous
	if wait {
		mode = RunSynchronous
	}

	return c.triggerPolls(ctx, configs, triggerPollOptions{
		mode:          mode,
		triggerReason: defaultPollTrigger,
		maxConfigs:    MaxTriggerPollConfigs,
	}, jobLog)
}

// TriggerConfiguredPolls runs the configured polls (POLL_CONFIG) once and waits for the result.
// The run is a manual deployment, the same as a poll triggered through the API.
// There is no batch size limit, because the operator controls the poll configuration.
// The run uses the application lifecycle so it can finish during a self-update handover.
// An empty triggerReason uses the default poll trigger.
// The function changes the configurations in place, so callers must pass copies.
func (c *Runs) TriggerConfiguredPolls(ctx context.Context, configs []poll.Config, triggerReason string, jobLog *slog.Logger) (string, error) {
	if triggerReason == "" {
		triggerReason = defaultPollTrigger
	}

	return c.triggerPolls(ctx, configs, triggerPollOptions{
		mode:          RunSynchronousDetached,
		triggerReason: triggerReason,
	}, jobLog)
}

func (c *Runs) triggerPolls(ctx context.Context, configs []poll.Config, opts triggerPollOptions, jobLog *slog.Logger) (string, error) {
	jobID := id.New()
	if len(configs) == 0 {
		return jobID, ErrNoPollConfiguration
	}

	if opts.maxConfigs > 0 && len(configs) > opts.maxConfigs {
		return jobID, ErrTooManyPollConfigurations
	}

	jobLog = jobLog.With(slog.String("job_id", jobID))

	for i := range configs {
		configs[i].RunOnce = true
		configs[i].Interval = 0
		configs[i].Schedule = ""

		if err := configs[i].Validate(); err != nil {
			return jobID, &PollConfigValidationError{Index: i, Err: err}
		}
	}

	repository := "multiple"
	target := ""

	if len(configs) == 1 {
		repository = pollRepositoryName(configs[0])
		target = configs[0].CustomTarget
	}

	c.Accept(jobID, deploymentRunTriggerPoll, RunMetadata{
		Repository: repository,
		Target:     target,
	})

	err := c.Execute(ctx, jobID, RunExecution{
		Mode:         opts.mode,
		PanicContext: "poll run",
		PanicError:   ErrPollRunPanicked,
	}, func(runCtx context.Context) (RunResult, error) {
		// Polls triggered through the API, MCP, or a process signal are manual
		// deployments, which sync windows with manual_sync let through.
		runCtx = WithDeploymentOrigin(runCtx, syncwindow.OriginManual)

		workerCount := defaultConcurrentPollExecutions
		if c.poll.appConfig.MaxConcurrentDeployments > 0 {
			workerCount = int(min(c.poll.appConfig.MaxConcurrentDeployments, uint(len(configs))))
		}

		workerCount = min(workerCount, len(configs))

		jobs := make(chan poll.Config)
		errs := make(chan error, len(configs))

		var wg sync.WaitGroup

		for range workerCount {
			wg.Go(func() {
				for cfg := range jobs {
					metadata := notification.Metadata{
						Repository:                pollRepositoryName(cfg),
						Target:                    cfg.CustomTarget,
						Revision:                  notification.GetRevision(cfg.Reference, ""),
						JobID:                     jobID,
						DeploymentTargetObserver:  c.DeploymentTargetObserver(jobID),
						DeploymentFailureObserver: c.DeploymentFailureObserver(jobID),
					}
					errs <- c.runProtected(jobLog, "poll run", ErrPollRunPanicked, func() error {
						return c.poll.run(
							runCtx,
							cfg,
							c.poll.appConfig,
							c.poll.dataMountPoint,
							c.poll.dockerCli,
							c.poll.contexts,
							jobLog,
							metadata,
							c.poll.secretProvider,
							opts.triggerReason,
						)
					})
				}
			})
		}

		for _, cfg := range configs {
			jobs <- cfg
		}

		close(jobs)

		wg.Wait()
		close(errs)

		failedRuns := 0
		handover := false

		var (
			lifecycleErr error
			deferred     []*stages.SyncWindowBlockedError
			suppressed   []*stages.RetrySuppressedError
			paused       []error
		)

		for runErr := range errs {
			if runErr == nil {
				continue
			}

			if errors.Is(runErr, stages.ErrDeploymentPaused) {
				retryErr, retrySuppressed := errors.AsType[*stages.RetrySuppressedError](runErr)
				if !retrySuppressed {
					paused = append(paused, runErr)

					continue
				}

				// Split the joined run error so that each outcome is reported only once.
				// The retry and sync window parts are merged with the other runs below.
				suppressed = append(suppressed, retryErr)

				if blocked, windowBlocked := errors.AsType[*stages.SyncWindowBlockedError](runErr); windowBlocked {
					deferred = append(deferred, blocked)
				}

				if skipped, ok := errors.AsType[*stages.SkippedRunError](runErr); ok {
					paused = append(paused, skipped)
				} else {
					paused = append(paused, runErr)
				}

				continue
			}

			retryErr, retrySuppressed := errors.AsType[*stages.RetrySuppressedError](runErr)
			if retrySuppressed {
				suppressed = append(suppressed, retryErr)
			}

			blocked, windowBlocked := errors.AsType[*stages.SyncWindowBlockedError](runErr)
			if windowBlocked {
				deferred = append(deferred, blocked)
			}

			if retrySuppressed || windowBlocked {
				continue
			}

			if errors.Is(runErr, selfupdate.ErrHandover) {
				handover = true

				continue
			}

			failedRuns++

			if lifecycleErr == nil && IsLifecycleCancellation(runErr) {
				lifecycleErr = runErr
			}
		}

		if failedRuns > 0 {
			err := &PollRunsFailedError{Failed: failedRuns, Total: len(configs), Cause: lifecycleErr}

			return FailedRun(err.Error()), err
		}

		// The successor reports the result. Synchronous callers need the same reason as the run history.
		if handover {
			return SkippedRun(selfupdate.ErrHandover.Error()), selfupdate.ErrHandover
		}

		if len(suppressed) > 0 {
			retryErr := stages.MergeRetrySuppressed(suppressed)

			outcomes := append([]error{retryErr}, paused...)
			if len(deferred) > 0 {
				outcomes = append(outcomes, stages.MergeSyncWindowBlocked(deferred))
			}

			err := errors.Join(outcomes...)

			return SkippedRun(err.Error()), err
		}

		// The error tells synchronous callers that nothing was deployed; the
		// run itself is skipped, not failed.
		if len(deferred) == len(configs) {
			blocked := stages.MergeSyncWindowBlocked(deferred)

			return SkippedRun(blocked.Error()), blocked
		}

		if len(paused) > 0 && len(paused)+len(deferred) == len(configs) {
			if len(deferred) > 0 {
				paused = append(paused, stages.MergeSyncWindowBlocked(deferred))
			}

			err := errors.Join(paused...)

			return SkippedRun(err.Error()), err
		}

		return SucceededRun("poll jobs complete"), nil
	})

	return jobID, err
}

// RunConfiguredPoll executes one prevalidated scheduled poll under the shared lifecycle.
func (c *Runs) RunConfiguredPoll(
	ctx context.Context,
	pollConfig poll.Config,
	log *slog.Logger,
	triggerReason string,
) (string, error) {
	jobID := c.Accept("", deploymentRunTriggerPoll, RunMetadata{
		Repository: pollRepositoryName(pollConfig),
		Target:     pollConfig.CustomTarget,
		Revision:   notification.GetRevision(pollConfig.Reference, ""),
	})
	metadata := notification.Metadata{
		Repository:                pollRepositoryName(pollConfig),
		Target:                    pollConfig.CustomTarget,
		Revision:                  notification.GetRevision(pollConfig.Reference, ""),
		JobID:                     jobID,
		DeploymentTargetObserver:  c.DeploymentTargetObserver(jobID),
		DeploymentFailureObserver: c.DeploymentFailureObserver(jobID),
	}

	err := c.Execute(ctx, jobID, RunExecution{
		Mode:         RunSynchronous,
		PanicContext: "poll run",
		PanicError:   ErrPollRunPanicked,
	}, func(runCtx context.Context) (RunResult, error) {
		err := c.poll.run(
			runCtx,
			pollConfig,
			c.poll.appConfig,
			c.poll.dataMountPoint,
			c.poll.dockerCli,
			c.poll.contexts,
			log,
			metadata,
			c.poll.secretProvider,
			triggerReason,
		)
		if errors.Is(err, stages.ErrSyncWindowBlocked) || errors.Is(err, stages.ErrRetrySuppressed) ||
			errors.Is(err, stages.ErrDeploymentPaused) {
			return SkippedRun(err.Error()), nil
		}

		// The new doco-cd process reports the result of a self-update.
		if errors.Is(err, selfupdate.ErrHandover) {
			return SkippedRun(selfupdate.ErrHandover.Error()), err
		}

		if err != nil {
			return FailedRun(err.Error()), err
		}

		return SucceededRun("poll completed successfully"), nil
	})

	return jobID, err
}

// runProtected converts a callback panic into the supplied stable error.
func (c *Runs) runProtected(log *slog.Logger, panicContext string, panicError error, run func() error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			logger.LogRecoveredPanic(log, panicContext, recovered)

			err = panicError
		}
	}()

	return run()
}

// pollRepositoryName returns a stable repository identifier for Git and OCI poll sources.
func pollRepositoryName(cfg poll.Config) string {
	sourceType := config.NormalizeSourceType(cfg.Source)
	if sourceType == config.SourceTypeOCI {
		return oci.RepositoryNameFromArtifact(cfg.SourceUrl)
	}

	return git.GetRepoName(cfg.SourceUrl)
}
