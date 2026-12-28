package docker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	containerTypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/common/types/clone"
	"github.com/kimdre/doco-cd/internal/config"
	"github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/filesystem"
	"github.com/kimdre/doco-cd/internal/git"
	"github.com/kimdre/doco-cd/internal/secretprovider"
	sourcecache "github.com/kimdre/doco-cd/internal/source/cache"
	"github.com/kimdre/doco-cd/internal/source/oci"
	"github.com/kimdre/doco-cd/internal/source/store"
)

var (
	ErrComposeScheduledMetadataUnavailable = errors.New("compose scheduled-job metadata unavailable")
	ErrComposeScheduledServiceReplicated   = errors.New("standalone scheduled compose service must have exactly one replica")
	ErrComposeOneOffPreStartUnsupported    = errors.New("pre_start hooks are not supported for Compose one_off jobs; use cd.doco.job.execution_mode=restart")
	// ErrComposeScheduledSourceUnavailable reports that a deployment source is not yet on disk.
	// This can occur before the first poll fetches it, so timer-based callers should retry rather
	// than treat it as a deployment failure.
	ErrComposeScheduledSourceUnavailable = errors.New("deployment source not available on disk")
)

type composeScheduledServiceRef struct {
	Project          string
	Service          string
	WorkingDir       string
	ConfigFiles      []string
	RepositoryURL    string
	SourceType       string
	DeploymentName   string
	ConfigTarget     string
	Reference        string
	ConfigRevision   string
	ConfigWorkingDir string
}

type ComposeOneOffOptions struct {
	RunID       string
	SourceID    string
	ScheduledAt string
	StartedAt   string
}

func RunComposeScheduledContainer(
	ctx context.Context,
	dockerCli command.Cli,
	containerID string,
	labels map[string]string,
	waitForExit bool,
	secretProvider secretprovider.SecretProvider,
	opts ScheduledComposeOptions,
) error {
	ref, err := composeScheduledServiceRefFromLabels(labels)
	if err != nil {
		return err
	}

	project, err := loadComposeScheduledProject(ctx, dockerCli, ref, secretProvider, opts)
	if err != nil {
		return err
	}

	if err := validateComposeScheduledServiceScale(project, ref); err != nil {
		return err
	}

	inspectResult, err := dockerCli.Client().ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("inspect container %s: %w", containerID, err)
	}

	// Keep prior scheduler behavior for running containers:
	// restart when already running, start when stopped.
	if inspectResult.Container.State != nil && inspectResult.Container.State.Running {
		return restartComposeScheduledContainer(ctx, dockerCli.Client(), containerID, project.Services[ref.Service], waitForExit)
	}

	service, err := newComposeService(dockerCli)
	if err != nil {
		return fmt.Errorf("create compose service: %w", err)
	}

	if err := prepareComposePreStartRunners(ctx, service, project, ref.Service); err != nil {
		return fmt.Errorf("prepare pre_start hooks for compose service %s/%s: %w", ref.Project, ref.Service, err)
	}

	var awaitExit func() error

	if waitForExit {
		var cancelWait context.CancelFunc

		awaitExit, cancelWait = subscribeComposeScheduledExit(ctx, dockerCli.Client(), containerID, containerTypes.WaitConditionNextExit)
		defer cancelWait()
	}

	if err := service.Start(ctx, ref.Project, api.StartOptions{
		Project:  project,
		Services: []string{ref.Service},
	}); err != nil {
		err = fmt.Errorf("start compose service %s/%s: %w", ref.Project, ref.Service, err)

		// A failed post_start hook leaves the container running. Wait for the job to end,
		// so the services in stop_services stay stopped while the job runs.
		if waitForExit && containerIsRunning(ctx, dockerCli.Client(), containerID) {
			return errors.Join(err, awaitExit())
		}

		return err
	}

	if waitForExit {
		return awaitExit()
	}

	return nil
}

// restartComposeScheduledContainer restarts a running restart-mode job like `docker compose restart`.
// It runs pre_stop hooks before the restart and post_start hooks after it. pre_start hooks do not run.
func restartComposeScheduledContainer(ctx context.Context, apiClient client.APIClient, containerID string, svc types.ServiceConfig, waitForExit bool) error {
	if !HasComposeHooks(svc, ComposeHookPreStop) && !HasComposeHooks(svc, ComposeHookPostStart) {
		if waitForExit {
			return RestartContainerAndWait(ctx, apiClient, containerID)
		}

		return RestartContainer(ctx, apiClient, containerID)
	}

	// Like Compose, a failed pre_stop hook cancels the restart.
	// A container that stopped in the meantime has nothing to prepare for the stop.
	if err := RunComposeHooks(ctx, apiClient, containerID, svc, ComposeHookPreStop); err != nil && !IsComposeHookContainerUnavailable(err) {
		return err
	}

	if _, err := apiClient.ContainerRestart(ctx, containerID, client.ContainerRestartOptions{}); err != nil {
		return fmt.Errorf("restart container %s: %w", containerID, err)
	}

	// The restarted job may already have exited when the restart request returns.
	// not-running includes that exit; next-exit would wait for another execution.
	var awaitExit func() error

	if waitForExit {
		var cancelWait context.CancelFunc

		awaitExit, cancelWait = subscribeComposeScheduledExit(ctx, apiClient, containerID, containerTypes.WaitConditionNotRunning)
		defer cancelWait()
	}

	hookErr := RunComposeHooks(ctx, apiClient, containerID, svc, ComposeHookPostStart)
	if !waitForExit {
		return hookErr
	}

	// The job runs even if post_start fails. Wait for it, so the services in stop_services stay stopped.
	return errors.Join(hookErr, awaitExit())
}

// subscribeComposeScheduledExit drains the wait response even when a failed start returns early.
// Canceling the subscription then closes the request instead of leaving an idle wait behind.
func subscribeComposeScheduledExit(ctx context.Context, apiClient client.APIClient, containerID string, condition containerTypes.WaitCondition) (func() error, context.CancelFunc) {
	waitCtx, cancel := context.WithCancel(ctx)
	waitResult := apiClient.ContainerWait(waitCtx, containerID, client.ContainerWaitOptions{Condition: condition})
	exited := make(chan error, 1)

	go func() {
		exited <- awaitContainerExit(waitResult, containerID)
	}()

	return func() error { return <-exited }, cancel
}

// prepareComposePreStartRunners creates fresh pre_start hook runners for an existing service container.
// Compose removes the runners after a successful start, so each start needs new runners.
// Create does not recreate the service container. It prepares no runners while the service runs.
func prepareComposePreStartRunners(ctx context.Context, service api.Compose, project *types.Project, serviceName string) error {
	if len(project.Services[serviceName].PreStart) == 0 {
		return nil
	}

	prepareComposeScheduledHookProject(project, serviceName)

	return service.Create(ctx, project, api.CreateOptions{
		Services:             []string{serviceName},
		Recreate:             api.RecreateNever,
		RecreateDependencies: api.RecreateNever,
		IgnoreOrphans:        true,
		QuietPull:            true,
	})
}

// prepareComposeScheduledHookProject sets the labels and pull policy that
// Create needs to prepare pre_start runners for an existing service container.
func prepareComposeScheduledHookProject(project *types.Project, serviceName string) {
	addComposeServiceTrackingLabels(project)

	svc, ok := project.Services[serviceName]
	if !ok {
		return
	}

	// The source container keeps its image. Pull only missing hook images, so
	// a scheduled run does not contact the registry on every execution.
	if svc.PullPolicy != types.PullPolicyNever && svc.PullPolicy != types.PullPolicyBuild {
		svc.PullPolicy = types.PullPolicyMissing
		project.Services[serviceName] = svc
	}
}

func RunComposeOneOffFromServiceDefinition(
	ctx context.Context,
	dockerCli command.Cli,
	labels map[string]string,
	secretProvider secretprovider.SecretProvider,
	opts ScheduledComposeOptions,
) error {
	return RunComposeOneOffFromServiceDefinitionWithOptions(ctx, dockerCli, labels, secretProvider, opts, ComposeOneOffOptions{})
}

// RunComposeOneOffFromServiceDefinitionWithOptions runs a Compose service as a
// retained one-off when RunID is set, allowing a replacement process to inspect
// and finalize it after a forced termination.
func RunComposeOneOffFromServiceDefinitionWithOptions(
	ctx context.Context,
	dockerCli command.Cli,
	labels map[string]string,
	secretProvider secretprovider.SecretProvider,
	opts ScheduledComposeOptions,
	runOpts ComposeOneOffOptions,
) error {
	ref, err := composeScheduledServiceRefFromLabels(labels)
	if err != nil {
		return err
	}

	project, err := loadComposeScheduledProject(ctx, dockerCli, ref, secretProvider, opts)
	if err != nil {
		return err
	}

	project, err = prepareComposeProjectForOneOffRunWithOptions(project, ref.Service, runOpts)
	if err != nil {
		return err
	}

	service, err := newComposeService(dockerCli)
	if err != nil {
		return fmt.Errorf("create compose service: %w", err)
	}

	exitCode, err := service.RunOneOffContainer(ctx, project, api.RunOptions{
		Service:     ref.Service,
		NoDeps:      true,
		AutoRemove:  runOpts.RunID == "",
		Tty:         false,
		Interactive: false,
	})
	if err != nil {
		return fmt.Errorf("run compose one-off service %s/%s: %w", ref.Project, ref.Service, err)
	}

	if exitCode != 0 {
		return &ContainerExitError{
			ContainerID: ref.Project + "/" + ref.Service,
			ExitCode:    exitCode,
		}
	}

	return nil
}

// prepareComposeProjectForOneOffRun returns a copy of project whose target
// service is marked as a scheduler-created ephemeral run. This keeps Compose
// one-off containers from being rediscovered as standalone scheduled jobs while
// preserving the rest of the service definition used to launch them.
func prepareComposeProjectForOneOffRun(project *types.Project, serviceName string) (*types.Project, error) {
	return prepareComposeProjectForOneOffRunWithOptions(project, serviceName, ComposeOneOffOptions{})
}

func prepareComposeProjectForOneOffRunWithOptions(project *types.Project, serviceName string, opts ComposeOneOffOptions) (*types.Project, error) {
	if project == nil {
		return nil, errors.New("compose project is required")
	}

	sourceSvc, ok := project.Services[serviceName]
	if !ok {
		return nil, fmt.Errorf("compose service %q not found", serviceName)
	}

	if err := validateComposeOneOffHooks(sourceSvc); err != nil {
		return nil, fmt.Errorf("service %s: %w", serviceName, err)
	}

	projectCopy := *project
	projectCopy.Services = maps.Clone(project.Services)

	svc := *clone.New(&sourceSvc)
	if svc.Labels == nil {
		svc.Labels = map[string]string{}
	}

	if svc.CustomLabels == nil {
		svc.CustomLabels = map[string]string{}
	}

	svc.CustomLabels = composeServiceTrackingLabels(svc.CustomLabels, svc.Name, &projectCopy)

	svc.Labels[DocoCDJobLabels.JobEphemeral] = "true"

	svc.CustomLabels[DocoCDJobLabels.JobEphemeral] = "true"
	if opts.RunID != "" {
		svc.Labels[DocoCDJobLabels.JobRunID] = opts.RunID
		svc.CustomLabels[DocoCDJobLabels.JobRunID] = opts.RunID
	}

	if opts.SourceID != "" {
		svc.Labels[DocoCDJobLabels.JobSourceServiceID] = opts.SourceID
		svc.CustomLabels[DocoCDJobLabels.JobSourceServiceID] = opts.SourceID
	}

	if opts.ScheduledAt != "" {
		svc.Labels[DocoCDJobLabels.JobScheduledAt] = opts.ScheduledAt
		svc.CustomLabels[DocoCDJobLabels.JobScheduledAt] = opts.ScheduledAt
	}

	if opts.StartedAt != "" {
		svc.Labels[DocoCDJobLabels.JobStartedAt] = opts.StartedAt
		svc.CustomLabels[DocoCDJobLabels.JobStartedAt] = opts.StartedAt
	}

	projectCopy.Services[serviceName] = svc

	return &projectCopy, nil
}

func loadComposeScheduledProject(
	ctx context.Context,
	dockerCli command.Cli,
	ref composeScheduledServiceRef,
	secretProvider secretprovider.SecretProvider,
	opts ScheduledComposeOptions,
) (*types.Project, error) {
	// Validate required labels before resolving/locking a source path: an incomplete ref
	// (e.g. a container missing its doco-cd labels) has no meaningful source path to lock.
	if err := validateComposeScheduledRefMetadata(ref); err != nil {
		return nil, err
	}

	// Lock the same cached-source path source.Prepare/recreateManagedProject use, plus
	// (when resolvable) the specific published artifact directory this reload reads from:
	// reloading the project here decrypts files in place and must not race a concurrent Prepare,
	// a concurrent managed-recreate/cert-rotation reload of the same revision, or a destroy of
	// the repository directory. See lockScheduledSource.
	sourceRepoPath, _, err := resolveScheduledSourceRepo(ref, opts.ComposeLoad.DataMountPath)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve cached source for project %s: %w", ref.Project, err)
	}

	unlockSource, err := lockScheduledSource(ctx, ref, opts.ComposeLoad.DataMountPath, sourceRepoPath)
	if err != nil {
		return nil, fmt.Errorf("lock scheduled source for project %s: %w", ref.Project, err)
	}
	defer unlockSource()

	project, _, err := loadComposeScheduledProjectAll(ctx, dockerCli, ref, secretProvider, opts)
	if err != nil {
		return nil, err
	}

	project, err = project.WithSelectedServices([]string{ref.Service}, types.IgnoreDependencies)
	if err != nil {
		return nil, fmt.Errorf("select compose service %s/%s: %w", ref.Project, ref.Service, err)
	}

	return project, nil
}

// validateComposeScheduledRefMetadata reports ErrComposeScheduledMetadataUnavailable if ref is
// missing labels that loadComposeScheduledProjectAll/loadComposeScheduledDeployConfig require.
// Checked here too so an incomplete ref fails before resolveScheduledSourceRepo, which needs a
// real repository URL to compute a meaningful path.
func validateComposeScheduledRefMetadata(ref composeScheduledServiceRef) error {
	if ref.WorkingDir == "" {
		return fmt.Errorf("%w: missing %q label", ErrComposeScheduledMetadataUnavailable, api.WorkingDirLabel)
	}

	if strings.TrimSpace(ref.RepositoryURL) == "" || strings.TrimSpace(ref.DeploymentName) == "" {
		return fmt.Errorf("%w: missing deployment repository and/or name label", ErrComposeScheduledMetadataUnavailable)
	}

	return nil
}

// loadComposeScheduledProjectAll reloads the deploy config referenced by ref and builds the full
// compose project (all services, not just ref.Service) with freshly re-resolved external secrets.
// It also returns the reloaded deploy config, which callers may need for the actual deploy/apply step.
//
// This is shared by the scheduled-job runner (which then selects a single service) and certificate
// rotation (which needs every service in the project reloaded to identify those consuming the
// freshly issued certificates).
//
// The project gets the content digest labels, so the Compose config hash of a recreated service
// agrees with a normal deployment. Swarm callers use loadScheduledProjectAll instead.
func loadComposeScheduledProjectAll(
	ctx context.Context,
	dockerCli command.Cli,
	ref composeScheduledServiceRef,
	secretProvider secretprovider.SecretProvider,
	opts ScheduledComposeOptions,
) (*types.Project, *deploy.Config, error) {
	project, deployConfig, err := loadScheduledProjectAll(ctx, dockerCli, ref, secretProvider, opts)
	if err != nil {
		return nil, nil, err
	}

	if err = ApplyContentDigestLabels(project, deployConfig.ExternalSecrets); err != nil {
		return nil, nil, fmt.Errorf("set content digest labels for project %s: %w", ref.Project, err)
	}

	return project, deployConfig, nil
}

// loadScheduledProjectAll is loadComposeScheduledProjectAll without the Compose-only
// content digest labels. Swarm deployments do not use these labels.
func loadScheduledProjectAll(
	ctx context.Context,
	dockerCli command.Cli,
	ref composeScheduledServiceRef,
	secretProvider secretprovider.SecretProvider,
	opts ScheduledComposeOptions,
) (*types.Project, *deploy.Config, error) {
	if ref.WorkingDir == "" {
		return nil, nil, fmt.Errorf("%w: missing %q label",
			ErrComposeScheduledMetadataUnavailable,
			api.WorkingDirLabel,
		)
	}

	deployConfig, repoPath, err := loadComposeScheduledDeployConfig(ctx, ref, secretProvider, opts)
	if err != nil {
		return nil, nil, err
	}

	// Fall back to the reloaded deploy config's compose files if the label is empty
	// (Swarm) or stale (e.g. renamed compose file not yet reflected in the label).
	configFiles := ref.ConfigFiles
	if len(configFiles) == 0 || !composeConfigFilesExist(configFiles, ref.WorkingDir) {
		configFiles = deployConfig.ComposeFiles
	}

	if len(configFiles) == 0 {
		return nil, nil, fmt.Errorf("%w: missing %q label and no compose files configured",
			ErrComposeScheduledMetadataUnavailable,
			api.ConfigFilesLabel,
		)
	}

	project, err := LoadCompose(ctx, dockerCli, repoPath, ref.WorkingDir, ref.Project, configFiles,
		deployConfig.EnvFiles, deployConfig.Profiles, deployConfig.Internal.Environment, opts.ComposeLoad)
	if err != nil {
		return nil, nil, fmt.Errorf("load compose project for scheduled service %s/%s: %w", ref.Project, ref.Service, err)
	}

	return project, deployConfig, nil
}

// composeConfigFilesExist reports whether all configFiles exist on disk, resolving
// relative paths against workingDir like LoadCompose does.
func composeConfigFilesExist(configFiles []string, workingDir string) bool {
	if len(configFiles) == 0 {
		return false
	}

	for _, f := range configFiles {
		if !filepath.IsAbs(f) {
			f = filepath.Join(workingDir, f)
		}

		if _, err := os.Stat(f); err != nil {
			return false
		}
	}

	return true
}

func validateComposeScheduledServiceScale(project *types.Project, ref composeScheduledServiceRef) error {
	scheduledService, err := project.GetService(ref.Service)
	if err != nil {
		return fmt.Errorf("get compose service %s/%s: %w", ref.Project, ref.Service, err)
	}

	if scheduledService.GetScale() != 1 {
		return fmt.Errorf("%w: service %s/%s has scale %d",
			ErrComposeScheduledServiceReplicated,
			ref.Project,
			ref.Service,
			scheduledService.GetScale(),
		)
	}

	return nil
}

func composeScheduledServiceRefFromLabels(labels map[string]string) (composeScheduledServiceRef, error) {
	if labels == nil {
		return composeScheduledServiceRef{}, fmt.Errorf("%w: missing labels", ErrComposeScheduledMetadataUnavailable)
	}

	project := strings.TrimSpace(labels[api.ProjectLabel])
	service := strings.TrimSpace(labels[api.ServiceLabel])

	if project == "" || service == "" {
		return composeScheduledServiceRef{}, fmt.Errorf("%w: missing %q and/or %q label",
			ErrComposeScheduledMetadataUnavailable,
			api.ProjectLabel,
			api.ServiceLabel,
		)
	}

	// Prefer the source URL label to reconstruct a host-qualified repository
	// path (e.g. "github.com/owner/repo") via git.GetRepoName(). It holds the
	// URL actually used to fetch/name the on-disk source, which may differ
	// from the triggering payload's browsable URL when a Git host serves
	// HTTP(S) and SSH on different hosts/ports. The source "name" label only
	// holds the short "owner/repo" form and cannot be used for this, since it
	// does not carry the host segment.
	repositoryURL := strings.TrimSpace(labels[DocoCDLabels.Source.URL])
	if repositoryURL == "" {
		repositoryURL = strings.TrimSpace(labels[DocoCDLabels.Source.Name])
	}

	ref := composeScheduledServiceRef{
		Project:          project,
		Service:          service,
		WorkingDir:       strings.TrimSpace(labels[api.WorkingDirLabel]),
		ConfigFiles:      splitCommaSeparatedLabelValues(labels[api.ConfigFilesLabel]),
		RepositoryURL:    repositoryURL,
		SourceType:       strings.TrimSpace(labels[DocoCDLabels.Source.Type]),
		DeploymentName:   strings.TrimSpace(labels[DocoCDLabels.Deployment.Name]),
		ConfigTarget:     strings.TrimSpace(labels[DocoCDLabels.Deployment.ConfigTarget]),
		Reference:        strings.TrimSpace(labels[DocoCDLabels.Deployment.TargetRef]),
		ConfigRevision:   strings.TrimSpace(labels[DocoCDLabels.Source.ConfigRevision]),
		ConfigWorkingDir: strings.TrimSpace(labels[DocoCDLabels.Source.ConfigWorkingDir]),
	}

	return ref, nil
}

// composeScheduledServiceRefFromSwarmLabels builds a composeScheduledServiceRef from a Swarm
// service's labels for cert rotation. Unlike composeScheduledServiceRefFromLabels, Swarm services
// never carry the Compose-managed com.docker.compose.* labels (docker stack deploy doesn't set them),
// so the stack name and working directory are read from doco-cd's own labels instead, and
// ConfigFiles is left empty for loadScheduledProjectAll to fall back to the reloaded
// deploy config. Service is also left empty: RotateProjectCertificates operates on the whole
// stack in Swarm mode rather than a single named service.
func composeScheduledServiceRefFromSwarmLabels(labels map[string]string) (composeScheduledServiceRef, error) {
	if labels == nil {
		return composeScheduledServiceRef{}, fmt.Errorf("%w: missing labels", ErrComposeScheduledMetadataUnavailable)
	}

	project := strings.TrimSpace(labels[DocoCDLabels.Deployment.Name])
	if project == "" {
		return composeScheduledServiceRef{}, fmt.Errorf("%w: missing %q label",
			ErrComposeScheduledMetadataUnavailable,
			DocoCDLabels.Deployment.Name,
		)
	}

	repositoryURL := strings.TrimSpace(labels[DocoCDLabels.Source.URL])
	if repositoryURL == "" {
		repositoryURL = strings.TrimSpace(labels[DocoCDLabels.Source.Name])
	}

	return composeScheduledServiceRef{
		Project:          project,
		WorkingDir:       strings.TrimSpace(labels[DocoCDLabels.Deployment.WorkingDir]),
		RepositoryURL:    repositoryURL,
		SourceType:       strings.TrimSpace(labels[DocoCDLabels.Source.Type]),
		DeploymentName:   project,
		ConfigTarget:     strings.TrimSpace(labels[DocoCDLabels.Deployment.ConfigTarget]),
		Reference:        strings.TrimSpace(labels[DocoCDLabels.Deployment.TargetRef]),
		ConfigRevision:   strings.TrimSpace(labels[DocoCDLabels.Source.ConfigRevision]),
		ConfigWorkingDir: strings.TrimSpace(labels[DocoCDLabels.Source.ConfigWorkingDir]),
	}, nil
}

// loadComposeScheduledDeployConfig reloads the deploy config that originally
// defined the scheduled Compose service and returns the repository root that
// should be used for LoadCompose interpolation and relative path resolution.
func loadComposeScheduledDeployConfig(
	ctx context.Context,
	ref composeScheduledServiceRef,
	secretProvider secretprovider.SecretProvider,
	opts ScheduledComposeOptions,
) (*deploy.Config, string, error) {
	deployConfig, configRepoPath, deploymentRepoPath, err := loadLabeledDeployConfig(ctx, ref, nil, nil, opts)
	if err != nil {
		return nil, "", err
	}

	if err = prepareComposeScheduledDeployConfig(ctx, deployConfig, configRepoPath, deploymentRepoPath, secretProvider, opts); err != nil {
		return nil, "", err
	}

	deployConfig.Internal.Hash, err = deployConfig.Hash()
	if err != nil {
		return nil, "", fmt.Errorf("hash deploy config for scheduled service %s: %w", deployConfig.Name, err)
	}

	return deployConfig, deploymentRepoPath, nil
}

// loadLabeledDeployConfig reloads the deploy config that ref's labels describe. It reads only local source
// artifacts. It does not load env files and does not resolve external secrets.
// A nil contextName means the caller only has the Docker labels, not the context that supplied them.
// inlineDeployments replaces the repository config files for deployments defined in the app config.
// It returns the config, the root of the source that contains the config, and the root of the deployed source.
func loadLabeledDeployConfig(
	ctx context.Context,
	ref composeScheduledServiceRef,
	contextName *string,
	inlineDeployments []*deploy.Config,
	opts ScheduledComposeOptions,
) (*deploy.Config, string, string, error) {
	if strings.TrimSpace(ref.RepositoryURL) == "" || strings.TrimSpace(ref.DeploymentName) == "" {
		return nil, "", "", fmt.Errorf("%w: missing deployment repository and/or name label",
			ErrComposeScheduledMetadataUnavailable)
	}

	dataMountPath := opts.ComposeLoad.DataMountPath

	sourceRepoPath, _, err := resolveScheduledSourceRepo(ref, dataMountPath)
	if err != nil {
		return nil, "", "", fmt.Errorf("resolve source repository path for scheduled service %s/%s: %w", ref.Project, ref.Service, err)
	}

	// deploy.GetConfigs would fail with a bare ENOENT here. Report the missing source as its own
	// error instead so a deployment whose source has not been fetched yet is distinguishable from
	// one whose config is genuinely broken.
	if !filesystem.IsDir(sourceRepoPath) {
		return nil, "", "", fmt.Errorf("%w: %s for scheduled service %s/%s",
			ErrComposeScheduledSourceUnavailable, sourceRepoPath, ref.Project, ref.Service)
	}

	var configRepoPath string

	primaryRevision := ""

	if ref.ConfigRevision != "" {
		// ConfigRevision comes from a container label, which a user-supplied compose file
		// can also set, so the joined path is containment-checked like every other
		// label-derived path here rather than trusted.
		configRepoPath, err = filesystem.VerifyAndSanitizePath(
			filepath.Join(sourceRepoPath, store.ArtifactsSubdir, store.ArtifactDirName(store.Revision(ref.ConfigRevision))),
			sourceRepoPath,
		)
		if err != nil {
			return nil, "", "", fmt.Errorf("resolve config artifact path for scheduled service %s/%s: %w", ref.Project, ref.Service, err)
		}

		if !filesystem.IsDir(configRepoPath) {
			return nil, "", "", fmt.Errorf("%w: config artifact %s for scheduled service %s/%s",
				ErrComposeScheduledSourceUnavailable, configRepoPath, ref.Project, ref.Service)
		}

		if config.NormalizeSourceType(config.SourceType(ref.SourceType)) == config.SourceTypeGit {
			primaryRevision = ref.ConfigRevision
		}
	} else {
		configRepoPath, primaryRevision, err = resolveScheduledComposeRepoRoot(ref.WorkingDir, dataMountPath, sourceRepoPath)
		if err != nil {
			return nil, "", "", err
		}

		if filepath.Clean(configRepoPath) == filepath.Clean(sourceRepoPath) {
			artifacts, listErr := store.ListArtifacts(sourceRepoPath)
			if listErr != nil {
				return nil, "", "", fmt.Errorf("list config source artifacts for scheduled service %s/%s: %w",
					ref.Project, ref.Service, listErr)
			}

			if len(artifacts) == 1 {
				configRepoPath = artifacts[0].Path
				if config.NormalizeSourceType(config.SourceType(ref.SourceType)) == config.SourceTypeGit {
					primaryRevision = string(artifacts[0].Revision)
				}
			}
		}
	}

	// For a Git source, sourceRepoPath is the store's base directory (mirror/ and artifacts/<revision>),
	// not a browsable repository root by itself - repoPath/primaryRevision
	// (resolved above from the artifact repoPath is nested under) let GetConfigs read the right artifact and resolve a
	// config's own Reference override, mirroring source.Prepare.
	var gitMirrorRoot string
	if primaryRevision != "" {
		gitMirrorRoot = filepath.Join(sourceRepoPath, "mirror")
	}

	gitOpts := scheduledDiscoveryGitOptions(ref, opts.ComposeLoad)
	// TargetRef describes the deployment, not the branch that supplied ConfigRevision.
	// Only the artifact's commit hash is known to resolve to primaryRevision.
	gitOpts.PrimaryReference = primaryRevision
	// The top-level config and the deployment may come from different repositories or revisions.
	// Discovery must read the deployment's materialized snapshot, not re-resolve its branch.
	snapshot := &deploy.DiscoverySnapshot{
		RepositoryRoot: configRepoPath,
		MirrorDir:      gitMirrorRoot,
		Revision:       primaryRevision,
		Reference:      ref.Reference,
	}
	if snapshot.Reference == "" {
		snapshot.Reference = deploy.DefaultReference
	}

	if artifactRoot, deploymentStore, found := artifactAndStoreFromWorkingDir(ref.WorkingDir, dataMountPath); found {
		if !filesystem.IsDir(artifactRoot) {
			return nil, "", "", fmt.Errorf("%w: deployment artifact %s for scheduled service %s/%s",
				ErrComposeScheduledSourceUnavailable, artifactRoot, ref.Project, ref.Service)
		}

		_, revision, _ := store.ArtifactRoot(deploymentStore, artifactRoot)
		snapshot.RepositoryRoot = artifactRoot
		snapshot.Revision = string(revision)
		snapshot.MirrorDir = filepath.Join(deploymentStore, store.MirrorSubdir)
	} else {
		legacyRoot, _, pathErr := resolveScheduledComposeRepoRoot(ref.WorkingDir, dataMountPath, configRepoPath)
		if pathErr != nil {
			return nil, "", "", pathErr
		}

		if filepath.Clean(legacyRoot) != filepath.Clean(configRepoPath) {
			snapshot.RepositoryRoot = legacyRoot
			snapshot.MirrorDir = ""
			snapshot.Revision = ""
		}
	}

	gitOpts.DiscoverySnapshot = snapshot

	configs, err := deploy.ResolveConfigs(ctx, inlineDeployments, ref.ConfigTarget, ref.Reference, configRepoPath,
		opts.DeployConfigBaseDir, gitMirrorRoot, primaryRevision, gitOpts)
	if err != nil {
		return nil, "", "", fmt.Errorf("load deploy config for scheduled service %s/%s: %w", ref.Project, ref.Service, err)
	}

	deployConfig, err := findComposeScheduledDeployConfig(configs, ref.DeploymentName, contextName)
	if err != nil {
		return nil, "", "", err
	}

	// deploy.GetConfigs never sets Internal.ConfigTarget on the returned config (that's normally
	// done by the webhook/poll handler after loading configs for a fresh deploy). Propagate it
	// here from the original deployment's label so any relabeling performed after this reload
	// (e.g. cert rotation redeploys) doesn't blank out the config target label on the recreated
	// service(s), which would otherwise break subsequent reloads that depend on it to pick the
	// correct deployment config file.
	deployConfig.Internal.ConfigTarget = ref.ConfigTarget
	deployConfig.Internal.ConfigSourceRevision = ref.ConfigRevision
	deployConfig.Internal.ConfigSourceWorkingDir = strings.TrimSpace(ref.ConfigWorkingDir)

	deploymentRepoPath := configRepoPath
	if artifactRoot, _, found := artifactAndStoreFromWorkingDir(ref.WorkingDir, dataMountPath); found {
		deploymentRepoPath = artifactRoot
	} else if deployConfig.RepositoryUrl != "" {
		deploymentStorePath, pathErr := filesystem.VerifyAndSanitizePath(
			filepath.Join(dataMountPath, git.GetRepoName(string(deployConfig.RepositoryUrl))),
			dataMountPath,
		)
		if pathErr != nil {
			return nil, "", "", fmt.Errorf("resolve deployment repository path for scheduled service %s/%s: %w",
				ref.Project, ref.Service, pathErr)
		}

		deploymentRepoPath, _, pathErr = resolveScheduledComposeRepoRoot(ref.WorkingDir, dataMountPath, deploymentStorePath)
		if pathErr != nil {
			return nil, "", "", pathErr
		}
	}

	return deployConfig, configRepoPath, deploymentRepoPath, nil
}

// scheduledDiscoveryGitOptions returns the Git options auto-discovery uses while reloading a scheduled
// service's deploy config. Credentials remain available, but DiscoverySnapshot prevents fetching
// while restoring a deployment.
func scheduledDiscoveryGitOptions(ref composeScheduledServiceRef, load ComposeLoadOptions) *deploy.GitOptions {
	sourceURL := ""
	// RepositoryURL falls back to the short "owner/repo" source name, which cannot be fetched.
	if strings.Contains(ref.RepositoryURL, "://") || git.IsSSH(ref.RepositoryURL) {
		sourceURL = ref.RepositoryURL
	}

	return &deploy.GitOptions{
		SSHPrivateKey:           load.SSHPrivateKey,
		SSHPrivateKeyPassphrase: load.SSHPrivateKeyPassphrase,
		SkipTLSVerification:     load.SkipTLSVerify,
		HttpProxy:               load.HttpProxy,
		GitCloneSubmodules:      load.GitCloneSubmodules,
		GitCloneDepth:           load.GitCloneDepth,
		SourceURL:               sourceURL,
		SourceBaseDir:           load.DataMountPath,
	}
}

// resolveScheduledSourceRepo finds the prepared Git or OCI source directory.
// It first uses the labeled source type to select the matching naming scheme.
// If that directory is missing, it tries the other scheme to support legacy or
// mislabeled deployments. The returned source type reflects the directory found.
func resolveScheduledSourceRepo(ref composeScheduledServiceRef, dataMountPath string) (string, config.SourceType, error) {
	labeled := config.NormalizeSourceType(config.SourceType(ref.SourceType))

	other := config.SourceTypeGit
	if labeled == config.SourceTypeGit {
		other = config.SourceTypeOCI
	}

	preferred := scheduledSourceRepoName(ref.RepositoryURL, labeled)
	alternative := scheduledSourceRepoName(ref.RepositoryURL, other)

	preferredPath, err := filesystem.VerifyAndSanitizePath(filepath.Join(dataMountPath, preferred), dataMountPath)
	if err != nil {
		return "", labeled, err
	}

	if preferred == alternative || filesystem.IsDir(preferredPath) {
		return preferredPath, labeled, nil
	}

	alternativePath, err := filesystem.VerifyAndSanitizePath(filepath.Join(dataMountPath, alternative), dataMountPath)
	if err == nil && filesystem.IsDir(alternativePath) {
		return alternativePath, other, nil
	}

	return preferredPath, labeled, nil
}

// lockScheduledSource protects a scheduled compose reload with the repository's GC gate and, when available, an
// exclusive lock on the published artifact. Legacy layouts use only the GC gate.
func lockScheduledSource(ctx context.Context, ref composeScheduledServiceRef, dataMountPath, sourceRepoPath string) (func(), error) {
	unlockGC, err := sourcecache.AcquireSharedGCPathLockContext(ctx, sourceRepoPath)
	if err != nil {
		return nil, err
	}

	artifactRoot, deploymentStore, found := artifactAndStoreFromWorkingDir(ref.WorkingDir, dataMountPath)

	var unlockDeploymentGC func()
	if found && filepath.Clean(deploymentStore) != filepath.Clean(sourceRepoPath) {
		unlockDeploymentGC, err = sourcecache.AcquireSharedGCPathLockContext(ctx, deploymentStore)
		if err != nil {
			unlockGC()

			return nil, err
		}
	}

	var unlockArtifact func()
	if found {
		unlockArtifact, err = sourcecache.AcquirePathLockContext(ctx, artifactRoot)
		if err != nil {
			if unlockDeploymentGC != nil {
				unlockDeploymentGC()
			}

			unlockGC()

			return nil, err
		}
	}

	return func() {
		if unlockArtifact != nil {
			unlockArtifact()
		}

		if unlockDeploymentGC != nil {
			unlockDeploymentGC()
		}

		unlockGC()
	}, nil
}

func artifactAndStoreFromWorkingDir(workingDir, dataMountPath string) (string, string, bool) {
	resolved, err := filepath.EvalSymlinks(workingDir)
	if err != nil {
		resolved = filepath.Clean(workingDir)
	}

	for dir := resolved; filesystem.InBasePath(dataMountPath, dir); dir = filepath.Dir(dir) {
		artifactsDir := filepath.Dir(dir)
		if filepath.Base(artifactsDir) == store.ArtifactsSubdir {
			return dir, filepath.Dir(artifactsDir), true
		}

		if dir == filepath.Clean(dataMountPath) || filepath.Dir(dir) == dir {
			break
		}
	}

	return "", "", false
}

// scheduledSourceRepoName names the data-mount-relative directory that sourceType's fetcher
// extracts repositoryURL into, mirroring source.Prepare.
func scheduledSourceRepoName(repositoryURL string, sourceType config.SourceType) string {
	if sourceType == config.SourceTypeOCI {
		return oci.RepositoryNameFromArtifact(repositoryURL)
	}

	return git.GetRepoName(repositoryURL)
}

// findComposeScheduledDeployConfig selects the deploy config matching the
// scheduled service's deployment name from the reloaded config set.
func findComposeScheduledDeployConfig(configs []*deploy.Config, deploymentName string, contextName *string) (*deploy.Config, error) {
	var otherContext bool

	for _, cfg := range configs {
		if strings.TrimSpace(cfg.Name) != deploymentName {
			continue
		}

		if contextName != nil && NormalizeContextName(cfg.Context) != NormalizeContextName(*contextName) {
			otherContext = true

			continue
		}

		return cfg, nil
	}

	if otherContext {
		return nil, fmt.Errorf("%w: deployment %q not found on docker context %q",
			ErrDeployedStackMismatch, deploymentName, DisplayContextName(*contextName))
	}

	return nil, fmt.Errorf("load deploy config for scheduled service: %w: deployment %q not found",
		ErrComposeScheduledMetadataUnavailable, deploymentName)
}

// prepareComposeScheduledDeployConfig rebuilds the interpolation environment
// used by LoadCompose from env files, deploy-config environment, and any
// external secrets that resolve to env vars at run time.
func prepareComposeScheduledDeployConfig(
	ctx context.Context,
	deployConfig *deploy.Config,
	sourceRepoPath string,
	repoPath string,
	secretProvider secretprovider.SecretProvider,
	opts ScheduledComposeOptions,
) error {
	if deployConfig == nil {
		return fmt.Errorf("%w: missing deployment config", ErrComposeScheduledMetadataUnavailable)
	}

	if deployConfig.RepositoryUrl != "" {
		if err := deploy.LoadLocalDotEnv(deployConfig, sourceRepoPath); err != nil {
			return fmt.Errorf("load local env files for scheduled service %s: %w", deployConfig.Name, err)
		}

		if err := deploy.LoadExternalSecretsFiles(deployConfig, sourceRepoPath); err != nil {
			return fmt.Errorf("load local external secrets files for scheduled service %s: %w", deployConfig.Name, err)
		}

		if err := deploy.LoadLocalDotEnv(deployConfig, filepath.Join(repoPath, deployConfig.WorkingDirectory)); err != nil {
			return fmt.Errorf("load remote env files for scheduled service %s: %w", deployConfig.Name, err)
		}

		if err := deploy.LoadExternalSecretsFiles(deployConfig, filepath.Join(repoPath, deployConfig.WorkingDirectory)); err != nil {
			return fmt.Errorf("load remote external secrets files for scheduled service %s: %w", deployConfig.Name, err)
		}
	} else {
		if err := deploy.LoadLocalDotEnv(deployConfig, filepath.Join(repoPath, deployConfig.WorkingDirectory)); err != nil {
			return fmt.Errorf("load env files for scheduled service %s: %w", deployConfig.Name, err)
		}

		if err := deploy.LoadExternalSecretsFiles(deployConfig, filepath.Join(repoPath, deployConfig.WorkingDirectory)); err != nil {
			return fmt.Errorf("load external secrets files for scheduled service %s: %w", deployConfig.Name, err)
		}
	}

	if deployConfig.Internal.Environment == nil {
		deployConfig.Internal.Environment = make(map[string]string)
	}

	maps.Copy(deployConfig.Internal.Environment, deployConfig.Environment)
	deploy.MergeExternalSecretsFromFiles(deployConfig)

	if secretProvider == nil || (len(deployConfig.ExternalSecrets) == 0 && len(deployConfig.ExternalSecretsPaths) == 0) {
		return nil
	}

	resolved, err := secretprovider.ResolveExternalSecrets(ctx, secretProvider,
		deployConfig.ExternalSecrets, deployConfig.ExternalSecretsPaths,
		secretprovider.ResolveOptions{
			InterpolateRefs:     opts.InterpolateExternalSecrets,
			InterpolateResolved: opts.InterpolateResolvedSecrets,
		}, slog.Default().With(slog.String("deployment", deployConfig.Name)))
	if err != nil {
		return fmt.Errorf("resolve external secrets for scheduled service %s: %w", deployConfig.Name, err)
	}

	deployConfig.ExternalSecrets = resolved.Refs

	maps.Copy(deployConfig.Internal.Environment, resolved.Values)

	return nil
}

// resolveScheduledComposeRepoRoot determines the repository/artifact root to
// use for LoadCompose interpolation and relative path resolution, along with
// the revision it was published at (Git artifacts only; empty otherwise).
//
// workingDir comes from a container label and is therefore a host-side path,
// which only equals the container-internal path when DATA_HOST_PATH and DATA_MOUNT_PATH match. It is resolved through
// the mount-point symlink first, because ArtifactRoot checks the container-internal fallbackRepoPath lexically.
//
// It then checks whether the resolved path is nested under
// fallbackRepoPath's own "artifacts/<revision>" layout - the case for every
// Git source since the per-revision store replaced shared checkouts. If not,
// it falls back to walking up looking for a directory containing ".git"
// (pre-store checkouts, if any survive a rolling upgrade), and finally to fallbackRepoPath itself.
func resolveScheduledComposeRepoRoot(workingDir, dataMountPath, fallbackRepoPath string) (string, string, error) {
	resolvedWorkingDir, err := filepath.EvalSymlinks(workingDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", "", fmt.Errorf("resolve scheduled compose working directory %q: %w", workingDir, err)
		}

		resolvedWorkingDir = filepath.Clean(workingDir)
	}

	for _, candidate := range [...]string{resolvedWorkingDir, workingDir} {
		if root, revision, ok := store.ArtifactRoot(fallbackRepoPath, candidate); ok {
			return root, string(revision), nil
		}
	}

	for dir := resolvedWorkingDir; filesystem.InBasePath(dataMountPath, dir); dir = filepath.Dir(dir) {
		if filesystem.IsDir(filepath.Join(dir, ".git")) {
			return dir, "", nil
		}

		if dir == filepath.Clean(dataMountPath) {
			break
		}

		if parent := filepath.Dir(dir); parent == dir {
			break
		}
	}

	if fallbackRepoPath != "" {
		return fallbackRepoPath, "", nil
	}

	return "", "", fmt.Errorf("%w: could not determine repository root for %q",
		ErrComposeScheduledMetadataUnavailable, workingDir)
}

func splitCommaSeparatedLabelValues(raw string) []string {
	var values []string

	for entry := range strings.SplitSeq(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}

		values = append(values, entry)
	}

	return values
}
