package docker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/cli/cli/command"
	composetypes "github.com/docker/cli/cli/compose/types"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/config"
	"github.com/kimdre/doco-cd/internal/config/app"
	"github.com/kimdre/doco-cd/internal/config/deploy"
	swarmInternal "github.com/kimdre/doco-cd/internal/docker/swarm"
	"github.com/kimdre/doco-cd/internal/lock"
	"github.com/kimdre/doco-cd/internal/logger"
	"github.com/kimdre/doco-cd/internal/secretprovider"
	"github.com/kimdre/doco-cd/internal/webhook"
)

// certRotationTrigger is the value stamped into DocoCDLabels.Deployment.Trigger by rotation-driven
// redeploys, distinguishing them from webhook, poll, or scheduled-job triggered redeploys.
const certRotationTrigger = "cert.rotation"

// ErrCertificateRotationPaused marks a rotation intentionally skipped by admission.
var ErrCertificateRotationPaused = errors.New("certificate rotation paused")

// ErrCertificateRotationStale means the scanned deployment changed before rotation.
var ErrCertificateRotationStale = errors.New("certificate rotation target changed")

// certificateRotationLockHolder names certificate rotation as stack lock holder.
const certificateRotationLockHolder = "certificate rotation"

// GetRotatableSwarmServices returns the labels of all Swarm services with a rotatable certificate.
//
// Services with an older deployment timestamp than another service of their stack are returned as
// outdated. Swarm restores the old labels of a service when it rolls back an update, and stacks
// deployed with remove_orphans: false keep removed services. RotateProjectCertificates rejects such
// services as stale, because their labels would redeploy the whole stack from an older revision.
func GetRotatableSwarmServices(ctx context.Context, cli client.APIClient) (current, outdated map[Service]map[string]string, err error) {
	// The newest service of a stack does not need to have a certificate, so list all of them.
	services, err := swarmInternal.GetServicesByLabelKey(ctx, cli, DocoCDLabels.Deployment.Name)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get services with label %s: %w", DocoCDLabels.Deployment.Name, err)
	}

	newest := make(map[string]string)

	for _, service := range services {
		labels := SwarmServiceLabels(service)
		if labels[DocoCDJobLabels.JobEphemeral] == "true" {
			continue
		}

		stack, timestamp := labels[DocoCDLabels.Deployment.Name], labels[DocoCDLabels.Deployment.Timestamp]
		if deploymentTimestampAtLeast(timestamp, newest[stack]) {
			newest[stack] = timestamp
		}
	}

	current = make(map[Service]map[string]string)
	outdated = make(map[Service]map[string]string)

	for _, service := range services {
		labels := SwarmServiceLabels(service)
		if labels[DocoCDJobLabels.JobEphemeral] == "true" || labels[DocoCDLabels.Deployment.CertRotatable] != "true" {
			continue
		}

		target := outdated
		if deploymentTimestampAtLeast(labels[DocoCDLabels.Deployment.Timestamp], newest[labels[DocoCDLabels.Deployment.Name]]) {
			target = current
		}

		target[Service(service.Spec.Name)] = labels
	}

	return current, outdated, nil
}

// RotateProjectCertificates reloads the deploy config for a rotatable deployment (identified by
// its doco-cd labels, see DocoCDLabels.Deployment.CertRotatable), re-resolves its external secrets
// (reissuing any pki-role certificates through the configured secret provider), and redeploys so
// the fresh values take effect.
//
// contextName identifies the Docker context dockerCli was created for (empty for the local
// default context, see NormalizeContextName/DisplayContextName); it namespaces the per-stack
// scheduler/deploy lock (see lock.StackKey) and identifies the target to opts.Admission.
// Discovered resources need no extra "context" label: the caller (certrotation.Watcher) already
// knows which context's client produced labels, since it scans one context's resources at a time.
//
// Compose deployments only recreate the services actually consuming a rotated certificate/key.
// Swarm stacks redeploy the whole stack, but Swarm's own spec diffing (see
// stableSwarmMetadataLabels) still limits recreation to the affected services.
func RotateProjectCertificates(
	ctx context.Context,
	contextName string,
	dockerCli command.Cli,
	labels map[string]string,
	secretProvider secretprovider.SecretProvider,
	swarmMode bool,
	opts CertificateRotationOptions,
) error {
	if swarmMode {
		return rotateSwarmProjectCertificates(ctx, contextName, dockerCli, labels, secretProvider, opts)
	}

	ref, err := composeScheduledServiceRefFromLabels(labels)
	if err != nil {
		return fmt.Errorf("parse deployment labels for cert rotation: %w", err)
	}

	stackName := strings.TrimSpace(labels[DocoCDLabels.Deployment.Name])
	if stackName == "" {
		stackName = ref.Project
	}

	stackLockKey := lock.StackKey(contextName, stackName)

	if err := lock.LockStackContext(ctx, stackLockKey, certificateRotationLockHolder); err != nil {
		return fmt.Errorf("acquire stack lock for cert rotation: %w", err)
	}

	defer lock.UnlockStack(stackLockKey)

	labels, err = certRotationLabels(ctx, contextName, dockerCli, ref.Project, labels, opts)
	if err != nil {
		return err
	}

	ref, err = composeScheduledServiceRefFromLabels(labels)
	if err != nil {
		return fmt.Errorf("parse labels of the last deployment for cert rotation: %w", err)
	}

	// The last deployment can come from another source than the container with the certificate.
	if opts.Admission != nil && !opts.Admission(contextName, labels) {
		return ErrCertificateRotationPaused
	}

	// Lock the same cached-source path source.Prepare/recreateManagedProject use: reloading
	// the project here decrypts files in place and must not race a concurrent Prepare or
	// managed-recreate for the same repository.
	sourceRepoPath, _, err := resolveScheduledSourceRepo(ref, opts.Scheduled.ComposeLoad.DataMountPath)
	if err != nil {
		return fmt.Errorf("%w: cannot resolve cached source for project %s: %v",
			ErrComposeSourceRevisionConflict, ref.Project, err)
	}

	unlockSource, err := lockScheduledSource(ctx, ref, opts.Scheduled.ComposeLoad.DataMountPath, sourceRepoPath)
	if err != nil {
		return fmt.Errorf("%w: lock cached source for project %s: %v",
			ErrComposeSourceRevisionConflict, ref.Project, err)
	}
	defer unlockSource()

	project, deployConfig, err := loadComposeScheduledProjectAll(ctx, dockerCli, ref, secretProvider, opts.Scheduled)
	if err != nil {
		return fmt.Errorf("reload deploy config for cert rotation of %s: %w", ref.Project, err)
	}

	// Only recreate the services that actually consume a pki-role-backed certificate or private
	// key, so unrelated services in the same project aren't disrupted by a rotation they have no
	// part in. If we can't determine any affected service (e.g. an unexpected project structure),
	// fall back to recreating every service rather than silently doing nothing after certificates
	// have already been reissued.
	serviceNames := servicesUsingRotatableCerts(project, deployConfig)
	if len(serviceNames) == 0 {
		serviceNames = make([]string, 0, len(project.Services))
		for name := range project.Services {
			serviceNames = append(serviceNames, name)
		}
	}

	selectedProject, err := project.WithSelectedServices(serviceNames, types.IgnoreDependencies)
	if err != nil {
		return fmt.Errorf("select certificate-consuming services for rotation of %s: %w", ref.Project, err)
	}

	payload := certRotationPayload(labels, resolvedSourceType(ref, opts.Scheduled))

	timestamp := time.Now().UTC().Format(time.RFC3339Nano)
	latestCommit := strings.TrimSpace(labels[DocoCDLabels.Deployment.CommitSHA])
	projectHash := strings.TrimSpace(labels[DocoCDLabels.Deployment.ComposeHash])
	sourceURL := strings.TrimSpace(labels[DocoCDLabels.Source.URL])

	addComposeServiceLabels(selectedProject, deployConfig, payload, sourceURL, ref.WorkingDir, app.Version, timestamp, ComposeVersion, latestCommit, projectHash)

	deployOpts := composeDeployOptions{ArtifactRoot: artifactRootFromWorkingDir(ref.WorkingDir, deployConfig.WorkingDirectory)}

	if err = deployCompose(ctx, dockerCli, selectedProject, deployConfig, api.RecreateForce, serviceNames, nil, func(string) {},
		SelfDeployInputFromLabels(labels, deployConfig), deployOpts); err != nil {
		return fmt.Errorf("redeploy project %s for cert rotation: %w", ref.Project, err)
	}

	return nil
}

// certRotationLabels returns the labels of the last deployment of a Compose project. The container with the
// certificate can have the labels of an older revision. Its project does not contain the services that were added
// since then, so Compose would remove them as orphans. The caller must hold the stack lock.
func certRotationLabels(ctx context.Context, contextName string, dockerCli command.Cli, project string,
	labels map[string]string, opts CertificateRotationOptions,
) (map[string]string, error) {
	containers, err := GetLabeledContainers(ctx, dockerCli.Client(), api.ProjectLabel, project, true)
	if err != nil {
		return nil, fmt.Errorf("list containers of project %s for cert rotation: %w", project, err)
	}

	summaries := make([]api.ContainerSummary, 0, len(containers))

	found := false

	for _, cont := range containers {
		if IsComposeReplica(cont.Labels) {
			found = found || maps.Equal(cont.Labels, labels)
			summaries = append(summaries, api.ContainerSummary{Labels: cont.Labels})
		}
	}

	// A deployment can remove the project while the watcher waits for the stack lock.
	if !found {
		return nil, ErrCertificateRotationStale
	}

	if latest := recreateProjectLabels(summaries); latest[DocoCDLabels.Deployment.Name] != "" {
		labels = latest
	}

	return NewDeploymentRecords(opts.Scheduled.ComposeLoad.DataMountPath).latestLabels(contextName, labels)
}

// rotateSwarmProjectCertificates reissues certificates for a Docker Swarm deployment and
// redeploys the stack. Unlike the standalone Compose path, no selection of the certificate
// consumers is needed: Swarm only recreates the tasks of services whose spec actually changed, so
// only the services consuming the rotated certificate values end up being redeployed. Services that
// are older than the latest deployment, for example after a rollback, are left unchanged.
//
// contextName namespaces the per-stack lock and identifies the target to certOpts.Admission,
// as in RotateProjectCertificates.
func rotateSwarmProjectCertificates(
	ctx context.Context,
	contextName string,
	dockerCli command.Cli,
	labels map[string]string,
	secretProvider secretprovider.SecretProvider,
	certOpts CertificateRotationOptions,
) error {
	ref, err := composeScheduledServiceRefFromSwarmLabels(labels)
	if err != nil {
		return fmt.Errorf("parse deployment labels for cert rotation: %w", err)
	}

	stackLockKey := lock.StackKey(contextName, ref.Project)

	if err := lock.LockStackContext(ctx, stackLockKey, certificateRotationLockHolder); err != nil {
		return fmt.Errorf("acquire stack lock for cert rotation: %w", err)
	}

	defer lock.UnlockStack(stackLockKey)

	services, err := GetDeploymentServices(ctx, dockerCli.Client(), true, ref.Project)
	if err != nil {
		return fmt.Errorf("list services of stack %s for cert rotation: %w", ref.Project, err)
	}

	// Swarm redeploys the whole stack. A partial deployment can leave the scanned
	// service in place while another service already runs a newer revision.
	found := false

	for _, current := range services {
		if !deploymentTimestampAtLeast(labels[DocoCDLabels.Deployment.Timestamp], current[DocoCDLabels.Deployment.Timestamp]) {
			return ErrCertificateRotationStale
		}

		found = found || maps.Equal(current, labels)
	}

	if !found {
		return ErrCertificateRotationStale
	}

	if certOpts.Admission != nil && !certOpts.Admission(contextName, labels) {
		return ErrCertificateRotationPaused
	}

	sourceRepoPath, _, err := resolveScheduledSourceRepo(ref, certOpts.Scheduled.ComposeLoad.DataMountPath)
	if err != nil {
		return fmt.Errorf("%w: cannot resolve cached source for project %s: %v",
			ErrComposeSourceRevisionConflict, ref.Project, err)
	}

	unlockSource, err := lockScheduledSource(ctx, ref, certOpts.Scheduled.ComposeLoad.DataMountPath, sourceRepoPath)
	if err != nil {
		return fmt.Errorf("%w: lock cached source for project %s: %v",
			ErrComposeSourceRevisionConflict, ref.Project, err)
	}
	defer unlockSource()

	project, deployConfig, err := loadScheduledProjectAll(ctx, dockerCli, ref, secretProvider, certOpts.Scheduled)
	if err != nil {
		return fmt.Errorf("reload deploy config for cert rotation of %s: %w", ref.Project, err)
	}

	payload := certRotationPayload(labels, resolvedSourceType(ref, certOpts.Scheduled))

	timestamp := time.Now().UTC().Format(time.RFC3339Nano)
	latestCommit := strings.TrimSpace(labels[DocoCDLabels.Deployment.CommitSHA])
	projectHash := strings.TrimSpace(labels[DocoCDLabels.Deployment.ComposeHash])
	sourceURL := strings.TrimSpace(labels[DocoCDLabels.Source.URL])

	cfg, opts, err := LoadSwarmStack(dockerCli, project, deployConfig, ref.WorkingDir)
	if err != nil {
		return fmt.Errorf("load swarm stack for cert rotation of %s: %w", ref.Project, err)
	}

	opts.Logger = slog.Default().With(slog.String("stack", ref.Project))

	// A stack with the same name in another context does not contain this instance.
	if NormalizeContextName(contextName) == "" {
		opts.SelfService = SwarmSelfService(deployConfig)
	}

	// Rotation updates the metadata of unchanged siblings too. Recover their stale
	// mounts in that same update before the new timestamp can hide the replacement.
	opts.ForceUpdateServices, err = staleSwarmArtifactServices(ctx, dockerCli.Client(), ref.Project, certOpts.Scheduled.ComposeLoad)
	if err != nil {
		return fmt.Errorf("check swarm artifacts for cert rotation of %s: %w", ref.Project, err)
	}

	// Do not repeat an update that Swarm rolled back.
	opts.KeepServices = outdatedSwarmServices(services, ref.Project, labels[DocoCDLabels.Deployment.Timestamp])

	addSwarmServiceLabels(cfg, project, deployConfig, payload, sourceURL, ref.WorkingDir, app.Version, timestamp, latestCommit, projectHash)
	addSwarmVolumeLabels(cfg, deployConfig, payload)
	addSwarmConfigLabels(cfg, deployConfig, payload, sourceURL, ref.WorkingDir, app.Version, timestamp, latestCommit)
	addSwarmSecretLabels(cfg, deployConfig, payload, sourceURL, ref.WorkingDir, app.Version, timestamp, latestCommit)

	artifactRoot := artifactRootFromWorkingDir(ref.WorkingDir, deployConfig.WorkingDirectory)
	if err = pinUnchangedSwarmServices(ctx, dockerCli.Client(), cfg, ref.Project, artifactRoot, slog.Default()); err != nil {
		slog.Warn("failed to keep unchanged services on their current artifact",
			slog.String("project", ref.Project), logger.ErrAttr(err))
	}

	// Swarm can roll back a service at any time, also while this rotation holds the stack lock.
	opts.CheckServices = func(current []swarm.Service) error {
		if !sameSwarmDeployment(services, current) {
			return ErrCertificateRotationStale
		}

		return nil
	}

	opts.PrepareVolumes = func(ctx context.Context) error {
		current, err := swarmInternal.GetStackServices(ctx, dockerCli.Client(), ref.Project)
		if err != nil {
			return fmt.Errorf("list services of stack %s for cert rotation: %w", ref.Project, err)
		}

		if err := opts.CheckServices(current); err != nil {
			return err
		}

		// Recreating a volume stops the containers that use it, which can belong to a service that must be kept.
		// The latest deployment already prepared the volumes for the services that are updated.
		if len(opts.KeepServices) > 0 {
			return nil
		}

		if err := removeMismatchedRecreatableVolumes(ctx, dockerCli.Client(), ref.Project, project); err != nil {
			return fmt.Errorf("remove mismatched recreatable volumes for cert rotation of %s: %w", ref.Project, err)
		}

		return nil
	}

	if err = DeploySwarmStack(ctx, dockerCli, cfg, opts); err != nil {
		return fmt.Errorf("redeploy swarm stack %s for cert rotation: %w", ref.Project, err)
	}

	pruneSwarmStackRevisions(ctx, dockerCli, ref.Project, deployConfig, certOpts, cfg)

	return nil
}

// sameSwarmDeployment reports whether the services of a stack still are from the same deployments as
// in the scanned list. It only compares the timestamps, because the scheduler changes other labels.
func sameSwarmDeployment(scanned map[Service]map[string]string, current []swarm.Service) bool {
	count := 0

	for _, service := range current {
		labels := SwarmServiceLabels(service)
		if labels[DocoCDLabels.Deployment.Name] == "" || labels[DocoCDJobLabels.JobEphemeral] == "true" {
			continue
		}

		previous, ok := scanned[Service(service.Spec.Name)]
		if !ok || previous[DocoCDLabels.Deployment.Timestamp] != labels[DocoCDLabels.Deployment.Timestamp] {
			return false
		}

		count++
	}

	return count == len(scanned)
}

// outdatedSwarmServices returns the names, without the stack namespace, of the services that are older
// than the deployment with the given timestamp.
func outdatedSwarmServices(services map[Service]map[string]string, stack, timestamp string) []string {
	var outdated []string

	for name, labels := range services {
		if !deploymentTimestampAtLeast(labels[DocoCDLabels.Deployment.Timestamp], timestamp) {
			outdated = append(outdated, strings.TrimPrefix(string(name), stack+"_"))
		}
	}

	slices.Sort(outdated)

	return outdated
}

// pruneSwarmStackRevisions removes superseded config/secret revisions left behind by the
// rotation redeploy, honoring the same retention settings as a normal Swarm deploy. Prune
// failures are only logged, not returned, since the certificate has already been redeployed
// successfully by the time this runs.
func pruneSwarmStackRevisions(ctx context.Context, dockerCli command.Cli, stackName string, deployConfig *deploy.Config, opts CertificateRotationOptions, cfg *composetypes.Config) {
	if retention := deployConfig.ResolveSwarmConfigRetention(opts.SwarmRetention.Config); retention >= 0 {
		if err := PruneStackConfigs(ctx, dockerCli.Client(), stackName, retention, cfg.Configs); err != nil {
			slog.Warn("failed to prune swarm stack configs after cert rotation",
				slog.String("project", stackName), logger.ErrAttr(err))
		}
	}

	if retention := deployConfig.ResolveSwarmSecretRetention(opts.SwarmRetention.Secret); retention >= 0 {
		if err := PruneStackSecrets(ctx, dockerCli.Client(), stackName, retention, cfg.Secrets); err != nil {
			slog.Warn("failed to prune swarm stack secrets after cert rotation",
				slog.String("project", stackName), logger.ErrAttr(err))
		}
	}
}

// resolvedSourceType reports the source type whose on-disk layout ref's repository actually
// matches, falling back to the labeled one when neither directory is present.
func resolvedSourceType(ref composeScheduledServiceRef, opts ScheduledComposeOptions) config.SourceType {
	_, sourceType, err := resolveScheduledSourceRepo(ref, opts.ComposeLoad.DataMountPath)
	if err != nil {
		return config.NormalizeSourceType(config.SourceType(ref.SourceType))
	}

	return sourceType
}

// certRotationPayload builds a synthetic payload for relabeling rotated services.
// Trigger identifies the rotation-driven redeploy, while CommitSHA remains unset.
// sourceType reflects the source that actually resolved rather than a potentially stale label,
// keeping recreated services consistent with the rest of the deployment.
func certRotationPayload(labels map[string]string, sourceType config.SourceType) *webhook.ParsedPayload {
	return &webhook.ParsedPayload{
		Source:   webhook.PayloadSource(SourceTypeLabelValue(string(sourceType), labels[DocoCDLabels.Source.Type])),
		Trigger:  certRotationTrigger,
		FullName: strings.TrimSpace(labels[DocoCDLabels.Source.Name]),
		WebURL:   strings.TrimSpace(labels[DocoCDLabels.Source.URL]),
	}
}
