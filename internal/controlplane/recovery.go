package controlplane

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/moby/moby/api/types/container"
	"golang.org/x/sync/errgroup"

	"github.com/kimdre/doco-cd/internal/common/id"
	"github.com/kimdre/doco-cd/internal/common/types/clone"
	"github.com/kimdre/doco-cd/internal/common/validation"
	"github.com/kimdre/doco-cd/internal/config"
	"github.com/kimdre/doco-cd/internal/config/app"
	"github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/config/poll"
	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/git"
	"github.com/kimdre/doco-cd/internal/logger"
	"github.com/kimdre/doco-cd/internal/notification"
	"github.com/kimdre/doco-cd/internal/reconciliation"
	"github.com/kimdre/doco-cd/internal/source"
	"github.com/kimdre/doco-cd/internal/source/oci"
	"github.com/kimdre/doco-cd/internal/stages"
	"github.com/kimdre/doco-cd/internal/webhook"
)

const (
	// recoveryStartupWait limits how long the recovery can delay the startup.
	recoveryStartupWait = 3 * time.Second
	// recoveryContextTimeout limits the wait for an unreachable Docker context.
	recoveryContextTimeout = 10 * time.Second
	// recoveryLoadTimeout limits the time to load the local deploy configs of all stacks. During a self-update,
	// the applier locks the source until this process is healthy, so the load can take longer than the files need.
	recoveryLoadTimeout = 10 * time.Minute
	// recoveryLoadConcurrency is the number of deploy configs that are loaded at the same time.
	recoveryLoadConcurrency = 4
	// recoveryActivationTimeout limits the wait for startup polls, not the scheduler's stop holds.
	recoveryActivationTimeout = 2 * time.Minute
)

// errInlineDefinitionUnknown means that no poll configuration contains the definition a stack was deployed with.
var errInlineDefinitionUnknown = errors.New("no poll configuration contains the inline deployment that created the stack")

// RecoveredJobs is the reconciliation surface used to recover the state of a previous process.
// Satisfied by *reconciliation.Manager.
type RecoveredJobs interface {
	BeginRecovery()
	RegisterRecovered(stacks []reconciliation.RecoveredStack) int
	ActivateRecovered(ctx context.Context) int
}

// ContextLister provides the configured Docker contexts. Satisfied by *docker.ContextRegistry.
type ContextLister interface {
	DockerContextResolver
	Names() ([]string, error)
}

// RecoveryDependencies configures Recovery.
type RecoveryDependencies struct {
	AppConfig      *app.Config          `validate:"required,nostructlevel"`
	Logger         *slog.Logger         `validate:"required,nostructlevel"`
	Contexts       ContextLister        `validate:"required,nostructlevel"`
	Jobs           RecoveredJobs        `validate:"required,nostructlevel"`
	DataMountPoint container.MountPoint `validate:"required"`
	// PollSourceRef returns the source URL that a poll configuration deploys from.
	PollSourceRef func(poll.Config) string `validate:"required"`
}

// Recovery rebuilds the reconciliation jobs of a previous process from Docker labels and the local source
// artifacts. Deployment records complete the labels of Compose stacks. It does not contact the sources.
type Recovery struct {
	RecoveryDependencies

	log        *slog.Logger
	listStacks func(context.Context, docker.ContextClient) ([]docker.DeployedStack, error)
	// restoreStatus restores the deploy status of a stack without containers.
	restoreStatus func(docker.DeployedStack)
	loadSource    func(context.Context, docker.DeployedStack, []*deploy.Config, docker.ScheduledComposeOptions) (docker.DeployedStackSource, error)
}

// NewRecovery validates dependencies and creates a Recovery.
func NewRecovery(dependencies RecoveryDependencies) (*Recovery, error) {
	if err := validation.Validate(dependencies); err != nil {
		return nil, fmt.Errorf("validate recovery dependencies: %w", err)
	}

	records := docker.NewDeploymentRecords(dependencies.DataMountPoint.Destination)

	return &Recovery{
		RecoveryDependencies: dependencies,
		log:                  dependencies.Logger.With(slog.String("component", "reconciliation_recovery")),
		listStacks: func(ctx context.Context, client docker.ContextClient) ([]docker.DeployedStack, error) {
			return docker.ListDeployedStacks(ctx, client, records)
		},
		restoreStatus: func(stack docker.DeployedStack) { stack.RestoreDeployStatus() },
		loadSource:    docker.LoadDeployedStackSource,
	}, nil
}

// Register finds the deployed stacks and registers their reconciliation jobs. The jobs stay inactive until
// Activate is called. Call it before the first deployment of this process, so that a stack that is deferred
// by this deployment keeps its deployed revision.
//
// Register returns after a short time, even if it is not finished. A locked source or an unreachable Docker context
// must not delay the health check endpoint. The returned channel is closed when the registration is finished.
func (r *Recovery) Register(ctx context.Context) <-chan struct{} {
	r.Jobs.BeginRecovery()

	registered := make(chan struct{})

	go func() {
		defer close(registered)

		r.register(ctx)
	}()

	timeout := time.NewTimer(recoveryStartupWait)
	defer timeout.Stop()

	select {
	case <-registered:
	case <-timeout.C:
		r.log.Info("reconciliation recovery continues in the background")
	}

	return registered
}

// register skips a stack that cannot be recovered, so a problem with one stack does not affect the others.
func (r *Recovery) register(ctx context.Context) {
	deployed := r.deployedStacks(ctx)
	if len(deployed) == 0 {
		return
	}

	loadCtx, cancel := context.WithTimeout(ctx, recoveryLoadTimeout)
	defer cancel()

	var (
		group     errgroup.Group
		recovered atomic.Int64
		jobID     = id.New()
		options   = docker.NewScheduledComposeOptions(r.AppConfig)
	)

	// The artifacts are read from this mount, also if the app config has no data mount path.
	options.ComposeLoad.DataMountPath = r.DataMountPoint.Destination

	group.SetLimit(recoveryLoadConcurrency)

	for _, stack := range deployed {
		group.Go(func() error {
			result, err := r.recoverStack(loadCtx, stack, options, jobID)
			if err != nil {
				r.log.Warn("cannot resume reconciliation of deployed stack before its next deployment",
					slog.String("stack", stack.Name),
					slog.String("context", docker.DisplayContextName(stack.Context)),
					logger.ErrAttr(err))

				return nil
			}

			// Register each stack immediately, so that a locked source does not delay the other stacks.
			recovered.Add(int64(r.Jobs.RegisterRecovered([]reconciliation.RecoveredStack{*result})))

			return nil
		})
	}

	_ = group.Wait()

	r.log.Info("recovered reconciliation state of deployed stacks",
		slog.Int64("recovered", recovered.Load()), slog.Int("deployed", len(deployed)))
}

// Activate waits for registration and scheduler holds. Only startup polls may time out.
func (r *Recovery) Activate(ctx context.Context, registered, holdsRecovered, pollsDone <-chan struct{}) {
	select {
	case <-ctx.Done():
		return
	case <-registered:
	}

	if holdsRecovered != nil {
		select {
		case <-ctx.Done():
			return
		case <-holdsRecovered:
		}
	}

	select {
	case <-ctx.Done():
		return
	case <-pollsDone:
	case <-time.After(recoveryActivationTimeout):
		r.log.Warn("startup polls are still running, resuming reconciliation anyway")
	}

	r.Jobs.ActivateRecovered(ctx)
}

// deployedStacks lists the deployed stacks of all reachable Docker contexts that reconciliation can watch.
// It restores the deploy status of the other stacks, which have no containers because all their services are scaled to
// zero, so that the next run does not deploy them again. This does not wait for the other contexts, because the startup
// continues before an unreachable context times out.
func (r *Recovery) deployedStacks(ctx context.Context) []docker.DeployedStack {
	names, err := r.Contexts.Names()
	if err != nil {
		r.log.Error("failed to list docker contexts", logger.ErrAttr(err))

		return nil
	}

	var (
		wg      sync.WaitGroup
		results = make([][]docker.DeployedStack, len(names))
	)

	for i, name := range names {
		wg.Go(func() {
			contextCtx, cancel := context.WithTimeout(ctx, recoveryContextTimeout)
			defer cancel()

			client, err := r.Contexts.Get(contextCtx, name)
			if err == nil {
				results[i], err = r.listStacks(contextCtx, client)
				results[i] = slices.DeleteFunc(results[i], func(stack docker.DeployedStack) bool {
					if stack.WithoutContainers {
						r.restoreStatus(stack)
					}

					return stack.WithoutContainers
				})
			}

			if err != nil {
				r.log.Warn("cannot recover reconciliation state of docker context",
					slog.String("context", docker.DisplayContextName(name)), logger.ErrAttr(err))
			}
		})
	}

	wg.Wait()

	var stacks []docker.DeployedStack
	for _, result := range results {
		stacks = append(stacks, result...)
	}

	return stacks
}

func (r *Recovery) recoverStack(ctx context.Context, stack docker.DeployedStack, options docker.ScheduledComposeOptions,
	jobID string,
) (*reconciliation.RecoveredStack, error) {
	inline, err := r.inlineDefinition(stack)
	if err != nil {
		return nil, err
	}

	loaded, err := r.loadSource(ctx, stack, inline, options)
	if err != nil {
		return nil, err
	}

	request, err := r.deployRequest(stack, loaded, jobID)
	if err != nil {
		return nil, err
	}

	stack.RestoreDeployStatus()

	return &reconciliation.RecoveredStack{
		Config: loaded.Config, Request: request, Revision: loaded.Revision, Confirmed: stack.Confirmed,
	}, nil
}

// inlineDefinition returns the poll deployment that created the stack, or nil if the source contains the deploy config.
// The current definition is used only if it is unchanged. A changed definition must be deployed first.
func (r *Recovery) inlineDefinition(stack docker.DeployedStack) ([]*deploy.Config, error) {
	sourceHasInline := false

	for i := range r.AppConfig.PollConfig {
		pollConfig := &r.AppConfig.PollConfig[i]
		if len(pollConfig.Deployments) == 0 || strings.TrimSpace(pollConfig.CustomTarget) != stack.ConfigTarget ||
			!r.isPollSource(*pollConfig, stack.SourceURL) {
			continue
		}

		sourceHasInline = true

		if stack.InlineFingerprint == "" {
			break
		}

		for _, definition := range pollConfig.Deployments {
			fingerprint, err := definition.Hash()
			if err != nil {
				return nil, fmt.Errorf("fingerprint inline deployment %q: %w", definition.Name, err)
			}

			if fingerprint != stack.InlineFingerprint {
				continue
			}

			// Only this stack is loaded, so its dependencies on other definitions cannot be validated.
			single := clone.New(definition)
			single.DependsOn = nil

			return []*deploy.Config{single}, nil
		}
	}

	// Without the label it is unknown if an older version deployed the stack from the poll configuration.
	if sourceHasInline || stack.InlineFingerprint != "" {
		return nil, errInlineDefinitionUnknown
	}

	return nil, nil
}

// isPollSource reports whether pollConfig deploys from sourceURL. A webhook deployment can use the inline
// definitions of a poll configuration with another URL for the same repository.
func (r *Recovery) isPollSource(pollConfig poll.Config, sourceURL string) bool {
	name := func(url string) string { return git.GetRepoName(config.NormalizeGitURL(url)) }
	if config.NormalizeSourceType(pollConfig.Source) == config.SourceTypeOCI {
		name = oci.RepositoryNameFromArtifact
	}

	repository := name(sourceURL)

	return repository == name(pollConfig.SourceUrl) || repository == name(r.PollSourceRef(pollConfig))
}

// deployRequest returns the request that restores the stack from the local artifacts of its deployed revision.
func (r *Recovery) deployRequest(stack docker.DeployedStack, loaded docker.DeployedStackSource, jobID string) (reconciliation.DeployRequest, error) {
	hostPath, err := r.hostPath(loaded.ConfigPath)
	if err != nil {
		return reconciliation.DeployRequest{}, err
	}

	deployConfig := loaded.Config
	isOCI := loaded.SourceType == config.SourceTypeOCI

	repoName := git.GetRepoName(stack.SourceURL)
	if isOCI {
		repoName = oci.RepositoryNameFromArtifact(stack.SourceURL)
	}

	// A normal deployment replaces the reference of an OCI deploy config with the artifact tag.
	if isOCI && deployConfig.RepositoryUrl == "" && stack.TargetRef != "" {
		deployConfig.Reference = stack.TargetRef
	}

	deployConfig.Internal.ConfigTarget = stack.ConfigTarget
	if origin := deployConfig.Internal.AutoDiscoveryOrigin; origin != nil {
		origin.ConfigTarget = stack.ConfigTarget
	}

	payload := webhook.ParsedPayload{
		Source:   webhook.PayloadSourceGit,
		Ref:      deployConfig.Reference,
		Name:     repoName,
		FullName: cmp.Or(stack.SourceName, git.GetFullName(stack.SourceURL)),
		CloneURL: stack.SourceURL,
		WebURL:   stack.SourceURL,
	}

	if isOCI {
		payload.Source = webhook.PayloadSourceOCI
		payload.FullName = cmp.Or(stack.SourceName, repoName)
		payload.CloneURL = ""
		payload.Artifact = stack.SourceURL
		payload.Digest = loaded.ConfigRevision
	} else {
		payload.CommitSHA = plumbing.NewHash(loaded.ConfigRevision)
	}

	jobLog := r.Logger.With(slog.String("job_id", jobID), slog.String(source.EntityLabel(loaded.SourceType), repoName))
	if stack.ConfigTarget != "" {
		jobLog = jobLog.With(slog.String("target", stack.ConfigTarget))
	}

	return reconciliation.DeployRequest{
		Logger: jobLog,
		Metadata: notification.Metadata{
			Repository: repoName,
			Stack:      stack.Name,
			Context:    stack.Context,
			Target:     stack.ConfigTarget,
			Revision:   notification.GetRevision(deployConfig.Reference, loaded.Revision),
			JobID:      jobID,
		},
		// The webhook filter was already checked when the stack was deployed.
		JobTrigger: stages.JobTriggerPoll,
		Repository: stages.RepositoryData{
			Source:            loaded.SourceType,
			SourceUrl:         stack.SourceURL,
			ConfigSourceUrl:   stack.SourceURL,
			Name:              repoName,
			PathInternal:      loaded.ConfigPath,
			PathExternal:      hostPath,
			MirrorDir:         loaded.MirrorDir,
			Revision:          loaded.ConfigRevision,
			ResolvedReference: deployConfig.Reference,
			ConfigRevision:    loaded.ConfigRevision,
			ConfigPath:        hostPath,
			// The trust policy can have changed, so the artifact is verified again before it is deployed.
			OCITrusted: !isOCI,
		},
		ConfigTarget: stack.ConfigTarget,
		Payload:      &payload,
	}, nil
}

// hostPath translates a path in the data mount to the path on the Docker host.
func (r *Recovery) hostPath(containerPath string) (string, error) {
	relative, err := filepath.Rel(r.DataMountPoint.Destination, containerPath)
	if err != nil || !filepath.IsLocal(relative) {
		return "", fmt.Errorf("path %s is not in the data mount", containerPath)
	}

	return filepath.Join(r.DataMountPoint.Source, relative), nil
}
