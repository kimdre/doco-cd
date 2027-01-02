package stages

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/kimdre/doco-cd/internal/config"
	deployConfig "github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/docker/swarm"
	"github.com/kimdre/doco-cd/internal/filesystem"
	"github.com/kimdre/doco-cd/internal/git"
	"github.com/kimdre/doco-cd/internal/prometheus"
	"github.com/kimdre/doco-cd/internal/secretprovider"
	sourcecache "github.com/kimdre/doco-cd/internal/source/cache"
)

const autoDiscoveryLabelChange = "auto_discovery_config_label"

// shouldSkipDeployment reports whether a deployment can be skipped because nothing changed.
//
// Changes that are excluded from recreation with recreate.ignore still require a deployment in
// Docker (Standalone) mode, since services use live copies of these files that are only updated
// by a deployment. In Swarm mode, they only require a deployment if a signal must be sent.
func shouldSkipDeployment(retryAfterFailure bool,
	composeChanged bool,
	autoDiscoveryLabelChanged bool,
	changedServices []docker.Change,
	ignoredInfo docker.IgnoredInfo,
	swarmMode bool,
	imagesChanged bool,
	mismatchServices []docker.ServiceMismatch,
) bool {
	ignoredChangesNeedDeploy := ignoredInfo.IsNeedSignal() || (!swarmMode && !ignoredInfo.IsEmpty())

	return !retryAfterFailure &&
		!composeChanged &&
		!autoDiscoveryLabelChanged &&
		len(changedServices) == 0 &&
		!ignoredChangesNeedDeploy &&
		!imagesChanged &&
		len(mismatchServices) == 0
}

// failedDeployRetryNeedsRecreate reports whether a retry after a failed deploy stage must force recreation.
// Compose readiness-only failures converge without recreation. Swarm keeps forced updates.
func failedDeployRetryNeedsRecreate(failure docker.DeploymentFailure, swarmMode bool) bool {
	return failure.Stage == string(StageDeploy) && (swarmMode || len(failure.ReadinessServices) == 0)
}

// shouldTryCachedProjectSkip reports whether the warm-skip cache may be consulted.
// A changed auto-discovery config label must recreate the stack so
// obsolete-stack cleanup reads current delete settings, and retries and mode
// migrations must run the full pre-deploy path.
func shouldTryCachedProjectSkip(autoDiscovery, retryAfterFailure, modeMigrationNeeded, autoDiscoveryConfigChanged bool) bool {
	return autoDiscovery && !retryAfterFailure && !modeMigrationNeeded && !autoDiscoveryConfigChanged
}

// autoDiscoveryConfigLabelDriftServices compares the deployed auto-discovery config label
// on each service with the expected config. It returns a list of services whose label differs
// from the expected config, and the first observed deployed label value (or empty if none).
func autoDiscoveryConfigLabelDriftServices(deployedStatus map[docker.Service]docker.ServiceStatus, expectedCfg deployConfig.AutoDiscoveryConfig) ([]string, string) {
	if len(deployedStatus) == 0 {
		return nil, ""
	}

	affected := make([]string, 0, len(deployedStatus))

	var firstObserved string

	for serviceName, status := range deployedStatus {
		actual, ok := status.Labels[docker.DocoCDLabels.Deployment.AutoDiscoveryConfig]

		actual = strings.TrimSpace(actual)
		deployedCfg := docker.ParseAutoDiscoveryConfig(actual)

		// Ignore serialization-only differences (#1818).
		if ok && docker.AutoDiscoveryConfigsEqual(deployedCfg, expectedCfg) {
			continue
		}

		// This label only steers the cleanup of obsolete auto-discovered stacks, and that
		// cleanup reads containers labeled as auto-discovered. With auto-discovery off in
		// both configs, including the legacy enabled label when the config label is absent,
		// the config label is inert, so a changed default is no reason to recreate the stack.
		legacyAutoDiscoveryEnabled, _ := strconv.ParseBool(status.Labels[docker.DocoCDLabels.Deployment.AutoDiscovery])

		if !expectedCfg.Enabled && !deployedCfg.Enabled && (ok || !legacyAutoDiscoveryEnabled) {
			continue
		}

		affected = append(affected, string(serviceName))

		if firstObserved == "" {
			firstObserved = actual
		}
	}

	if len(affected) == 0 {
		return nil, docker.MarshalAutoDiscoveryConfig(expectedCfg)
	}

	slices.Sort(affected)

	return affected, firstObserved
}

type ociComparison struct {
	digestChanged, projectChanged, missingMetadata bool
}

func compareOCI(deployedDigest, resolvedDigest, deployedProjectHash, resolvedProjectHash string) ociComparison {
	deployedDigest = strings.TrimSpace(deployedDigest)
	resolvedDigest = strings.TrimSpace(resolvedDigest)
	deployedProjectHash = strings.TrimSpace(deployedProjectHash)
	resolvedProjectHash = strings.TrimSpace(resolvedProjectHash)

	return ociComparison{
		digestChanged:   deployedDigest != resolvedDigest,
		projectChanged:  deployedProjectHash != resolvedProjectHash,
		missingMetadata: deployedDigest == "" || resolvedDigest == "" || deployedProjectHash == "" || resolvedProjectHash == "",
	}
}

func (c ociComparison) canSkip(forceRecreate bool) bool {
	return !forceRecreate && !c.missingMetadata && !c.digestChanged && !c.projectChanged
}

// shouldRecoverFromMissingDeployedCommit checks if the error indicates that the deployed commit is no longer reachable
// in the Git history. This can happen if the commit has been removed or rewritten (e.g., due to a force push).
// In such cases, we may want to recover by treating it as a full-change deployment.
func shouldRecoverFromMissingDeployedCommit(err error) bool {
	return git.IsRefUnreachableError(err)
}

// isStaleDeployment implements the latest-revision-wins guard: removing the repository-wide lock means
// two events for the same stack no longer deploy in arrival order.
// If latestHash (the revision this run resolved to) is itself an ancestor of deployedHash (what is already deployed)
// a newer deployment already won the race and this run is stale;
// deploying it would silently revert that newer state. It skips only on a proven ancestor
// relationship: any lookup or traversal failure (e.g. a shallow mirror missing one of the commits) or
// an unrelated history (force-push, rebase) must fail open so the caller falls through to its usual change comparison.
//
// Ancestry walks traverse backward from the descendant, newest commit first, until the ancestor is found
// or history is exhausted, so cost is dominated by how many commits must be visited before a match (or
// none at all). In the overwhelmingly common case (normal forward progress) deployedHash is a recent
// ancestor of latestHash, so that direction is checked first: it resolves after the commits made since
// the deployment. Only when that check comes back false (diverged history, rollback, or rebase) do we
// fall back to the expensive reverse check, which must walk deployedHash's entire reachable history to
// prove non-ancestry.
//
// cache shares the forward walk across stacks at the same latest revision,
// even when they were last deployed at different commits. The reverse walk
// starts at each stack's deployed commit, so it is not kept. Exact pairs are
// also deduplicated. cache may be nil, in which case each call walks alone.
func isStaleDeployment(
	repo *gogit.Repository, repository string, latestHash, deployedHash plumbing.Hash,
	cache *GitAncestryCache, stageLog *slog.Logger,
) bool {
	deployedIsAncestor, err := cache.isAncestor(repository, deployedHash, latestHash, func() (bool, error) {
		return cache.isAncestorFromHistory(repo, repository, deployedHash, latestHash)
	})
	if err != nil {
		stageLog.Debug("could not determine ancestry between deployed and latest commit, proceeding with deployment",
			slog.String("deployed_commit", deployedHash.String()),
			slog.String("latest_commit", latestHash.String()),
			slog.String("reason", err.Error()),
		)

		return false
	}

	if deployedIsAncestor {
		// Normal forward progress: the deployed commit already precedes latestHash, so latestHash cannot
		// also be an ancestor of deployedHash (that would require a cycle). Not stale.
		return false
	}

	isStale, err := cache.isAncestor(repository, latestHash, deployedHash, func() (bool, error) {
		return walkAncestry(repo, latestHash, deployedHash)
	})
	if err != nil {
		stageLog.Debug("could not determine ancestry between latest and deployed commit, proceeding with deployment",
			slog.String("deployed_commit", deployedHash.String()),
			slog.String("latest_commit", latestHash.String()),
			slog.String("reason", err.Error()),
		)

		return false
	}

	if isStale {
		stageLog.Info("latest revision predates the deployed commit, skipping stale deployment",
			slog.String("deployed_commit", deployedHash.String()),
			slog.String("latest_commit", latestHash.String()),
		)
	}

	return isStale
}

// IsStaleRevision reports whether revision is proven to predate deployed, both read from the Git mirror
// mirrorDir: a job that saw revision must not undo what a newer job deployed at deployed. Like
// isStaleDeployment it fails open, so a missing mirror, a non-hash revision or an unknown ancestry
// returns false. cache may be nil.
func IsStaleRevision(mirrorDir, revision, deployed string, cache *GitAncestryCache, log *slog.Logger) bool {
	revision, deployed = strings.TrimSpace(revision), strings.TrimSpace(deployed)
	if mirrorDir == "" || revision == deployed || !plumbing.IsHash(revision) || !plumbing.IsHash(deployed) {
		return false
	}

	stale, err := git.MirrorRead(mirrorDir, func(repo *gogit.Repository) (bool, error) {
		return isStaleDeployment(repo, mirrorDir, plumbing.NewHash(revision), plumbing.NewHash(deployed), cache, log), nil
	})
	if err != nil {
		log.Debug("could not read mirror to compare revisions, treating revision as current",
			slog.String("mirror", mirrorDir), slog.String("reason", err.Error()))

		return false
	}

	return stale
}

// measurePreDeployOperation is a helper function that measures
// the duration of a pre-deploy operation and logs the outcome.
func measurePreDeployOperation[T any](
	stageLog *slog.Logger,
	operation string,
	fn func() (T, error),
) (T, error) {
	startedAt := time.Now()
	value, err := fn()

	outcome := "success"
	if err != nil {
		outcome = "failure"
	}

	elapsed := time.Since(startedAt)
	prometheus.PreDeployOperationDuration.WithLabelValues(operation, outcome).Observe(elapsed.Seconds())
	stageLog.Debug("completed pre-deploy operation",
		slog.String("operation", operation),
		slog.String("outcome", outcome),
		slog.String("elapsed_time", elapsed.Truncate(time.Millisecond).String()),
	)

	return value, err
}

func (s *StageManager) RunPreDeployStage(ctx context.Context, stageLog *slog.Logger, stack *docker.LockedStack) (result error) {
	s.Stages.PreDeploy.StartedAt = time.Now()

	var decision DeploymentDecision

	defer func() {
		s.Stages.PreDeploy.FinishedAt = time.Now()
		if result != nil {
			s.DeployState.Decision = SkipDecision(result)
			return
		}

		decision.finalize()
		s.DeployState.Decision = decision
	}()

	if s.Docker.SwarmMode {
		if err := docker.WaitForSwarmSelfUpdate(ctx, s.Docker.Cmd.Client(), s.DeployConfig.Name, s.DeployConfig.Context, stageLog); err != nil {
			return err
		}
	}

	// Check for external secret changes and current deployed commit
	var (
		imagesChanged        bool     // Flag to indicate if images have changed
		imageChangedServices []string // Services whose image moved: digest drift under force_image_pull, otherwise a changed image reference
	)

	// Compare external secrets if a secret provider is configured
	if s.SecretProvider != nil && (len(s.DeployConfig.ExternalSecrets) > 0 || len(s.DeployConfig.ExternalSecretsPaths) > 0) {
		stageLog.Debug("resolving external secrets",
			slog.Any("external_secrets", s.DeployConfig.ExternalSecrets),
			slog.Any("external_secrets_paths", s.DeployConfig.ExternalSecretsPaths),
		)

		resolved, err := secretprovider.ResolveExternalSecrets(ctx, s.SecretProvider,
			s.DeployConfig.ExternalSecrets, s.DeployConfig.ExternalSecretsPaths,
			secretprovider.ResolveOptions{
				InterpolateRefs:     s.AppConfig.InterpolateExternalSecrets,
				InterpolateResolved: s.AppConfig.InterpolateResolvedSecrets,
				DeferPKIRoleRefs:    true,
			}, stageLog)
		if err != nil {
			return err
		}

		s.DeployConfig.ExternalSecrets = resolved.Refs
		s.deferredCerts = resolved.Deferred

		if s.DeployConfig.Internal.Environment == nil {
			s.DeployConfig.Internal.Environment = make(map[string]string)
		}

		maps.Copy(s.DeployConfig.Internal.Environment, resolved.Values)
	}

	var err error

	s.DeployConfig.Internal.Hash, err = s.DeployConfig.Hash()
	if err != nil {
		return fmt.Errorf("failed to hash deploy configuration: %w", err)
	}

	// Init has resolved the repository/payload identity by this point. Migrate
	// before any skip detection, otherwise an unchanged source could leave the
	// previous runtime mode alive indefinitely.
	s.DeployState.modeMigrationNeeded, err = measurePreDeployOperation(stageLog, "deployment_mode_inspection", func() (bool, error) {
		return stack.DeploymentModeMigrationRequired(
			ctx,
			s.Docker.Cmd,
			s.migrationSource(),
			s.Docker.SwarmMode,
			s.Docker.SwarmAvailable,
		)
	})
	if err != nil {
		return fmt.Errorf("failed to inspect deployment mode migration: %w", err)
	}

	deployedState, err := measurePreDeployOperation(stageLog, "deployed_state_lookup", func() (docker.LatestServiceStatus, error) {
		return docker.GetLatestDeployStatus(ctx, s.Docker.Cmd.Client(), s.Docker.SwarmMode, s.Repository.Name, s.DeployConfig.Context, s.DeployConfig.Name)
	})
	if err != nil {
		return fmt.Errorf("failed to get latest state from deployed services: %w", err)
	}

	s.DeployState.deployed = deployedState

	if s.Docker.SwarmMode {
		for _, status := range deployedState.DeployedStatus {
			name, serviceID := swarmServiceLogIdentity(status, "")

			stageLog.Debug("checked deployed swarm service status",
				slog.String("service", name),
				slog.String("service_id", serviceID),
				slog.String("mode", string(status.SwarmMode)),
				slog.Uint64("replicas", status.Replicas),
			)
		}
	}

	// A recorded failure means the last attempt of this stack did not finish.
	// The commit/hash labels then lie (compose stamps them before hooks and
	// later stages run), so the skip checks below must not trust them (#1702).
	lastFailure, retryAfterFailure := s.lastDeploymentFailure()
	if retryAfterFailure {
		stageLog.Debug("last deployment attempt failed",
			slog.String("failed_stage", lastFailure.Stage),
			slog.String("failed_commit", lastFailure.CommitSHA),
			slog.Time("failed_at", lastFailure.FailedAt),
			slog.String("error", lastFailure.Error),
			slog.Any("readiness_services", lastFailure.ReadinessServices),
		)
	}

	// Readiness-only failures can converge without resetting containers.
	// Other deploy failures can leave unfinished hooks that require recreation.
	retryForceRecreate := retryAfterFailure && failedDeployRetryNeedsRecreate(lastFailure, s.Docker.SwarmMode)

	// Services whose artifact was removed must be recreated even if nothing changed, see staleArtifactServices.
	staleArtifacts := staleArtifactServices(deployedState.DeployedStatus,
		s.Docker.DataMountPoint.Source, s.Docker.DataMountPoint.Destination, stageLog)
	for _, stale := range staleArtifacts {
		stageLog.Warn("artifact of deployed service is missing or was replaced since it was deployed, recreating service",
			slog.String("service", stale.Service),
			slog.String("artifact", stale.Artifact),
			slog.String("reason", stale.Reason),
		)
	}

	if s.driftCheck {
		return s.checkServiceDrift(ctx, stageLog, deployedState, staleArtifacts, &decision)
	}

	autoDiscoveryDriftServices, deployedAutoDiscoveryLabel := autoDiscoveryConfigLabelDriftServices(
		deployedState.DeployedStatus,
		s.DeployConfig.AutoDiscovery,
	)

	autoDiscoveryConfigChanged := len(autoDiscoveryDriftServices) > 0
	if autoDiscoveryConfigChanged {
		stageLog.Debug("auto-discovery config label changed, proceeding with deployment",
			slog.Any("affected_services", autoDiscoveryDriftServices),
			slog.Group("auto_discovery_config",
				slog.String("deployed", deployedAutoDiscoveryLabel),
				slog.String("expected", docker.MarshalAutoDiscoveryConfig(s.DeployConfig.AutoDiscovery)),
			),
		)
	}

	cachedSkip := false

	if len(staleArtifacts) == 0 && shouldTryCachedProjectSkip(s.DeployConfig.AutoDiscovery.Enabled, retryAfterFailure,
		s.DeployState.modeMigrationNeeded, autoDiscoveryConfigChanged) {
		startedAt := time.Now()
		cachedSkip = s.skipFromCachedProject(stageLog, deployedState.GetDeploymentCommitSHA(),
			deployedState.GetDeploymentComposeHash(), deployedState.DeployedStatus)

		outcome := "fallback"
		if cachedSkip {
			outcome = "skip"
		}

		prometheus.PreDeployOperationDuration.WithLabelValues("cached_project_preflight", outcome).Observe(time.Since(startedAt).Seconds())
	}

	if cachedSkip {
		s.DeployState.DeployedCommit = deployedState.GetDeploymentCommitSHA()
		s.DeployState.latestCommit = s.Repository.Revision

		return skipDeployment(SkipReasonNoChanges, "")
	}

	if s.DeployState.modeMigrationNeeded {
		decision.add(ReasonDeploymentModeChanged)
	}

	if s.DeployConfig.ForceRecreate {
		decision.add(ReasonForceRecreate)
	}

	if retryAfterFailure {
		decision.add(ReasonPreviousDeploymentFailed)
	}

	if strings.TrimSpace(deployedState.GetDeploymentCommitSHA()) == "" {
		switch {
		case len(deployedState.DeployedStatus) > 0:
			decision.add(ReasonMissingMetadata)
		case !s.DeployState.modeMigrationNeeded && !retryAfterFailure:
			decision.add(ReasonInitialDeployment)
		}
	}

	if s.Repository.Source == config.SourceTypeOCI {
		deployedDigest := deployedState.GetDeploymentCommitSHA()
		resolvedDigest := s.Repository.Revision
		deployedProjectHash := deployedState.GetDeploymentComposeHash()

		resolvedProjectHash, err := measurePreDeployOperation(stageLog, "compose_load_and_hash", func() (string, error) {
			return s.loadComposeProjectHash(ctx)
		})
		if err != nil {
			return err
		}

		var mismatchServices []docker.ServiceMismatch

		if strings.TrimSpace(deployedDigest) != "" {
			// A self-update that failed for this exact artifact must not be retried on every poll.
			if skip, poisonErr := selfUpdatePoisoned(s.DeployConfig, resolvedDigest, resolvedProjectHash, stageLog); poisonErr != nil {
				stageLog.Warn("failed to read the self-update poison state", slog.Any("error", poisonErr))
			} else if skip {
				return skipDeployment(SkipReasonSelfUpdate, "it is not retried automatically")
			}

			imageChangedServices, err = s.changedImageServices(ctx, stageLog, &decision)
			if err != nil {
				return err
			}

			s.DeployState.imageChangedServices = imageChangedServices

			mismatchServices, err = s.mismatchedServices(stageLog, deployedState.DeployedStatus)
			if err != nil {
				return err
			}
		}

		comparison := compareOCI(deployedDigest, resolvedDigest, deployedProjectHash, resolvedProjectHash)
		if !s.DeployState.modeMigrationNeeded &&
			comparison.canSkip(s.DeployConfig.ForceRecreate) &&
			!autoDiscoveryConfigChanged &&
			!retryAfterFailure &&
			len(staleArtifacts) == 0 &&
			len(imageChangedServices) == 0 &&
			len(mismatchServices) == 0 {
			s.DeployState.DeployedCommit = strings.TrimSpace(deployedDigest)

			stageLog.Debug("OCI artifact digest and compose project unchanged, skipping deployment",
				slog.String("deployed_digest", strings.TrimSpace(deployedDigest)),
				slog.String("resolved_digest", strings.TrimSpace(resolvedDigest)),
				slog.String("deployed_project_hash", strings.TrimSpace(deployedProjectHash)),
				slog.String("resolved_project_hash", strings.TrimSpace(resolvedProjectHash)),
			)

			return skipDeployment(SkipReasonNoChanges, "the artifact digest and compose project are unchanged")
		}

		stageLog.Debug("OCI deployment state changed, proceeding with deployment",
			slog.String("deployed_digest", strings.TrimSpace(deployedDigest)),
			slog.String("resolved_digest", strings.TrimSpace(resolvedDigest)),
			slog.String("deployed_project_hash", strings.TrimSpace(deployedProjectHash)),
			slog.String("resolved_project_hash", strings.TrimSpace(resolvedProjectHash)),
			slog.Bool("digest_changed", comparison.digestChanged),
			slog.Bool("project_changed", comparison.projectChanged),
			slog.Any("image_changed_services", imageChangedServices),
			slog.Any("mismatch_services", mismatchServices),
		)

		if strings.TrimSpace(deployedDigest) != "" {
			if comparison.digestChanged && strings.TrimSpace(resolvedDigest) != "" {
				decision.add(ReasonArtifactDigestChanged)
			}

			if comparison.missingMetadata {
				decision.add(ReasonMissingMetadata)
			} else if comparison.projectChanged {
				decision.add(ReasonProjectChanged)
			}
		}

		if autoDiscoveryConfigChanged {
			s.DeployState.changedServices = append(s.DeployState.changedServices, docker.Change{
				Type:     autoDiscoveryLabelChange,
				Services: autoDiscoveryDriftServices,
			})
		}

		if retryForceRecreate {
			// An empty service list force-recreates the whole project.
			s.DeployState.changedServices = append(s.DeployState.changedServices, docker.Change{
				Type: docker.ChangeTypeFailedDeployRetry,
			})
		}

		if len(staleArtifacts) > 0 {
			s.DeployState.changedServices = append(s.DeployState.changedServices, staleArtifactChange(staleArtifacts))
		}

		decision.recordChanges(s.DeployState.changedServices, docker.IgnoredInfo{}, s.Docker.SwarmMode, mismatchServices)

		return s.prepareDeploymentRetry(ctx, stageLog)
	}

	if deployedCommit := deployedState.GetDeploymentCommitSHA(); deployedCommit != "" {
		s.DeployState.DeployedCommit = deployedCommit

		// The revision stage 1 published for this stack, not whatever the shared mirror points at now:
		// a parallel run for a newer commit may have advanced the mirror since, and comparing against that would
		// both defeat the stale-deployment guard below and label this stack with a commit whose content was never deployed.
		latestCommit := strings.TrimSpace(s.Repository.Revision)
		if latestCommit == "" {
			latestCommit, err = s.latestCommitFromMirror()
			if err != nil {
				return fmt.Errorf("failed to get latest commit: %w", err)
			}
		}

		s.DeployState.latestCommit = latestCommit

		stageLog.Debug("comparing commits",
			slog.String("deployed_commit", deployedCommit),
			slog.String("latest_commit", latestCommit))

		newHash, err := measurePreDeployOperation(stageLog, "compose_load_and_hash", func() (string, error) {
			return s.loadComposeProjectHash(ctx)
		})
		if err != nil {
			return err
		}

		// A self-update that failed for this exact commit must not be retried,
		// or the failed-deploy retry would attempt it on every poll.
		if skip, poisonErr := selfUpdatePoisoned(s.DeployConfig, latestCommit, newHash, stageLog); poisonErr != nil {
			stageLog.Warn("failed to read the self-update poison state", slog.Any("error", poisonErr))
		} else if skip {
			return skipDeployment(SkipReasonSelfUpdate, "it is not retried automatically")
		}

		imageChangedServices, err = s.changedImageServices(ctx, stageLog, &decision)
		if err != nil {
			return err
		}

		imagesChanged = len(imageChangedServices) > 0

		curProjectHash := deployedState.GetDeploymentComposeHash()

		composeChanged := newHash != curProjectHash
		if composeChanged {
			if curProjectHash == "" {
				decision.add(ReasonMissingMetadata)
			} else {
				decision.add(ReasonProjectChanged)
			}

			stageLog.Debug("compose project has changed, proceeding with deployment", slog.String("new_hash", newHash), slog.String("old_hash", curProjectHash))
		}

		// Check for file changes
		deployedHash := plumbing.NewHash(deployedCommit)
		latestHash := plumbing.NewHash(latestCommit)

		var (
			changedServices []docker.Change
			ignoredInfo     docker.IgnoredInfo
		)

		if deployedHash != latestHash {
			// latest-revision-wins: removing the repository-wide lock means two
			// events for this stack no longer deploy in arrival order.
			// If the revision this run resolved to is itself an ancestor of what is
			// already deployed, a newer deployment already won the race and this
			// run is stale - deploying it would silently revert that newer state.
			// A failed last attempt makes the deployed-commit label unreliable
			// (see the comment above), so the check is skipped during that retry.
			// force_recreate is an explicit instruction to deploy the configured
			// revision, so it also bypasses the guard: the ancestry alone cannot
			// distinguish a stale concurrent event from a deliberate rollback to
			// an older reference, which must stay possible.
			gitChangedFiles := make([]git.ChangedFile, 0)

			// One scoped mirror read covers the whole comparison: the ancestry check, the
			// reachability probe for the deployed commit and the changed-file walk all read
			// the same mirror state through the same short-lived handle.
			err = s.withMirrorRead(func(repo *gogit.Repository) error {
				if !retryAfterFailure && !s.DeployConfig.ForceRecreate {
					stale, _ := measurePreDeployOperation(stageLog, "git_ancestry", func() (bool, error) {
						return isStaleDeployment(repo, s.Repository.MirrorDir, latestHash, deployedHash, s.GitAncestry, stageLog), nil
					})
					if stale {
						return skipDeployment(SkipReasonStale, MarkdownCode(shortCommit(deployedCommit))+" is newer than this commit")
					}
				}

				if _, err := measurePreDeployOperation(stageLog, "deployed_commit_lookup", func() (*object.Commit, error) {
					return repo.CommitObject(deployedHash)
				}); err != nil {
					if !shouldRecoverFromMissingDeployedCommit(err) {
						return fmt.Errorf("failed to resolve deployed commit %s: %w", deployedCommit, err)
					}

					stageLog.Warn("previous deployed commit is no longer reachable; continuing with full-change deployment comparison",
						slog.String("deployed_commit", deployedCommit),
						slog.String("latest_commit", latestCommit),
						slog.String("reason", err.Error()),
					)

					decision.add(ReasonMissingCommit)

					composeChanged = true

					return nil
				}

				gitChangedFiles, err = measurePreDeployOperation(stageLog, "git_changed_files", func() ([]git.ChangedFile, error) {
					return s.GitChanges.changedFiles(s.Repository.MirrorDir, deployedHash, latestHash, func() ([]git.ChangedFile, error) {
						return git.GetChangedFilesBetweenCommits(repo, deployedHash, latestHash)
					})
				})
				if err != nil {
					return fmt.Errorf("failed to get changed files between commits: %w", err)
				}

				return nil
			})
			if err != nil {
				return err
			}

			type projectChanges struct {
				changed []docker.Change
				ignored docker.IgnoredInfo
			}

			mappedChanges, mapErr := measurePreDeployOperation(stageLog, "project_change_mapping", func() (projectChanges, error) {
				changed, ignored, changeErr := docker.ProjectFilesHaveChanges(
					s.Repository.PathExternal, gitChangedFiles, s.Docker.Project, s.AppConfig.GitCloneSubmodules,
				)

				return projectChanges{changed: changed, ignored: ignored}, changeErr
			})
			if mapErr != nil {
				return fmt.Errorf("failed to check for changed project files: %s", mapErr)
			}

			changedServices = mappedChanges.changed
			ignoredInfo = mappedChanges.ignored
		}

		if autoDiscoveryConfigChanged {
			changedServices = append(changedServices, docker.Change{
				Type:     autoDiscoveryLabelChange,
				Services: autoDiscoveryDriftServices,
			})
		}

		if retryForceRecreate {
			// Empty service list force-recreates the whole project: the failed
			// part (e.g. a lifecycle hook) is not attributable to one service.
			changedServices = append(changedServices, docker.Change{
				Type: docker.ChangeTypeFailedDeployRetry,
			})
		}

		if len(staleArtifacts) > 0 {
			changedServices = append(changedServices, staleArtifactChange(staleArtifacts))
		}

		mismatchServices, err := s.mismatchedServices(stageLog, deployedState.DeployedStatus)
		if err != nil {
			return err
		}

		if s.DeployConfig.ForceRecreate {
			stageLog.Debug("force recreate enabled, proceeding with deployment",
				slog.String("directory", s.DeployConfig.WorkingDirectory),
			)
		} else if !s.DeployState.modeMigrationNeeded &&
			shouldSkipDeployment(retryAfterFailure, composeChanged, autoDiscoveryConfigChanged, changedServices, ignoredInfo, s.Docker.SwarmMode, imagesChanged, mismatchServices) {
			stageLog.Debug("no changes detected, skipping deployment",
				slog.String("directory", s.DeployConfig.WorkingDirectory),
			)

			if ignoredInfo.IsEmpty() {
				s.cacheUnchangedProject(stageLog, deployedCommit, newHash)
			}

			return skipDeployment(SkipReasonNoChanges, "")
		}

		decision.recordChanges(changedServices, ignoredInfo, s.Docker.SwarmMode, mismatchServices)

		// The digest comparison above only runs under force_image_pull, but a tag bump in
		// the deploy config moves images too and its services are knowable without any
		// registry round trip. Deciding to deploy is already done at this point, so this
		// only enriches the notification and must never change the outcome: an error is
		// logged and dropped rather than failing a deployment that is going ahead.
		if len(imageChangedServices) == 0 {
			refChangedServices, err := measurePreDeployOperation(stageLog, "image_reference_lookup", func() ([]string, error) {
				return docker.DeployedServicesWithChangedImageRefs(ctx, s.Docker.Cmd, s.Docker.SwarmMode, s.Docker.Project, stageLog)
			})
			if err != nil {
				stageLog.Warn("failed to compare deployed image references", slog.String("err", err.Error()))
			} else {
				imageChangedServices = refChangedServices
			}
		}

		s.DeployState.changedServices = changedServices
		s.DeployState.imageChangedServices = imageChangedServices
		s.DeployState.ignoredInfo = ignoredInfo

		stageLog.Info("changes detected, proceeding with deployment",
			slog.String("directory", s.DeployConfig.WorkingDirectory),
			slog.Bool("force_recreate", s.DeployConfig.ForceRecreate),
			slog.Group("has_changes",
				slog.Bool("compose_config", composeChanged),
				slog.Bool("auto_discovery_label", autoDiscoveryConfigChanged),
				slog.Any("files", changedServices),
				slog.Any("ignored_info", ignoredInfo),
				slog.Bool("images", imagesChanged),
				slog.Any("mismatch_services", mismatchServices),
			),
		)
	}

	return s.prepareDeploymentRetry(ctx, stageLog)
}

// changedImageServices returns the services whose deployed image digest differs from the registry.
// It only checks them under force_image_pull, and not under force_recreate, which deploys anyway.
func (s *StageManager) changedImageServices(ctx context.Context, stageLog *slog.Logger, decision *DeploymentDecision) ([]string, error) {
	if s.DeployConfig.ForceRecreate {
		stageLog.Debug("force recreate enabled, skipping pre-deploy image pull check")

		return nil, nil
	}

	if !s.DeployConfig.ForceImagePull {
		return nil, nil
	}

	stageLog.Debug("force image pull enabled, checking deployed image digests against registry")

	changed, err := measurePreDeployOperation(stageLog, "image_digest_lookup", func() ([]string, error) {
		if s.DeployConfig.Retry.Configured() {
			desired := docker.DesiredProjectImageDigests(ctx, s.Docker.Cmd, s.Docker.Project, stageLog)
			s.retryDesired = &docker.DeploymentDesiredState{ImageDigests: desired}

			return docker.DeployedServicesWithChangedDesiredImageDigests(ctx, s.Docker.Cmd, s.Docker.SwarmMode, s.Docker.Project, desired, stageLog)
		}

		return docker.DeployedServicesWithChangedImageDigests(ctx, s.Docker.Cmd, s.Docker.SwarmMode, s.Docker.Project, stageLog)
	})
	if err != nil {
		return nil, fmt.Errorf("failed to compare deployed service image digests: %w", err)
	}

	if len(changed) == 0 {
		stageLog.Debug("deployed image digests match registry")

		return nil, nil
	}

	decision.add(ReasonImageDigestChanged, changed...)
	stageLog.Debug("deployed image digests differ from registry, proceeding with deployment",
		slog.Any("services", changed))

	return changed, nil
}

// checkServiceMismatch compares the deployed services with the services of the Compose project.
// It ignores services that are no longer in the project if remove_orphans is off, because a deployment keeps them.
func (s *StageManager) checkServiceMismatch(deployed map[docker.Service]docker.ServiceStatus, services types.Services) ([]docker.ServiceMismatch, error) {
	mismatches, err := docker.CheckServiceMismatch(s.Docker.SwarmMode, deployed, services, docker.SwarmSelfService(s.DeployConfig))
	if err != nil || s.DeployConfig.RemoveOrphans {
		return mismatches, err
	}

	return slices.DeleteFunc(mismatches, func(mismatch docker.ServiceMismatch) bool {
		return slices.ContainsFunc(mismatch.Reasons, func(reason docker.ServiceMismatchReason) bool {
			return reason.Reason == docker.ServiceMismatchReasonUnnecessary
		})
	}), nil
}

// mismatchedServices returns the services that are missing or differ from the Compose project,
// for example in their replica count. Services that the job scheduler holds stopped are left out.
func (s *StageManager) mismatchedServices(stageLog *slog.Logger, deployed map[docker.Service]docker.ServiceStatus) ([]docker.ServiceMismatch, error) {
	mismatches, err := s.checkServiceMismatch(deployed, s.Docker.Project.Services)
	if err != nil {
		return nil, fmt.Errorf("failed to check service mismatch: %w", err)
	}

	mismatches = s.dropSchedulerHeldMismatches(mismatches, stageLog)

	if s.Docker.SwarmMode {
		for _, mismatch := range mismatches {
			status := deployed[docker.Service(mismatch.ServiceName)]
			name, serviceID := swarmServiceLogIdentity(status, s.DeployConfig.Name+"_"+mismatch.ServiceName)

			stageLog.Debug("swarm service status mismatch",
				slog.String("service", name),
				slog.String("service_id", serviceID),
				slog.Any("reasons", mismatch.Reasons),
			)
		}
	}

	return mismatches, nil
}

func swarmServiceLogIdentity(status docker.ServiceStatus, fallbackName string) (string, string) {
	name := status.Name
	if name == "" {
		name = fallbackName
	}

	return swarm.OrUnavailable(name), swarm.OrUnavailable(status.ID)
}

// dropSchedulerHeldMismatches removes service mismatches that doco-cd caused
// itself: a scheduled job with cd.doco.job.stop_services stops its targets
// before the job runs and starts them again afterwards. A poll tick landing
// inside that window sees zero running replicas, reports drift and deploys a
// stack that is already about to come back, which costs a full deploy cycle and
// a "Deployment completed" notification for nothing.
//
// Same suppression the reconciliation event listener already does, and with the
// same scope: holds are registered for Compose-mode jobs only, so Swarm
// deployments are left alone.
func (s *StageManager) dropSchedulerHeldMismatches(mismatches []docker.ServiceMismatch, stageLog *slog.Logger) []docker.ServiceMismatch {
	if s.Docker == nil || s.Docker.Project == nil {
		return mismatches
	}

	return s.dropSchedulerHeldProjectMismatches(mismatches, s.Docker.Project.Name, stageLog)
}

// dropSchedulerHeldProjectMismatches applies dropSchedulerHeldMismatches to a
// named project, for callers that have not loaded the Compose project.
func (s *StageManager) dropSchedulerHeldProjectMismatches(
	mismatches []docker.ServiceMismatch, projectName string, stageLog *slog.Logger,
) []docker.ServiceMismatch {
	if len(mismatches) == 0 || s.SchedulerHolds == nil {
		return mismatches
	}

	if s.Docker == nil || s.Docker.SwarmMode || projectName == "" {
		return mismatches
	}

	contextName := ""
	if s.DeployConfig != nil {
		contextName = s.DeployConfig.Context
	}

	kept := make([]docker.ServiceMismatch, 0, len(mismatches))

	var held []string

	for _, mismatch := range mismatches {
		if s.SchedulerHolds.IsSchedulerStopHeld(contextName, projectName, mismatch.ServiceName) {
			held = append(held, mismatch.ServiceName)
			continue
		}

		kept = append(kept, mismatch)
	}

	if len(held) > 0 && stageLog != nil {
		stageLog.Debug("ignoring service mismatch for services intentionally held stopped by job scheduler",
			slog.String("project", projectName),
			slog.Any("services", held),
		)
	}

	if len(kept) == 0 {
		return nil
	}

	return kept
}

func (s *StageManager) loadComposeProjectHash(ctx context.Context) (string, error) {
	if strings.Contains(s.DeployConfig.WorkingDirectory, "..") {
		return "", errors.New("invalid working directory: must not contain '..' to prevent directory traversal")
	}

	extAbsWorkingDir, err := getAbsWorkingDir(s.Repository.PathExternal, s.DeployConfig.WorkingDirectory)
	if err != nil {
		return "", fmt.Errorf("failed to get absolute path of external working directory: %w", err)
	}

	intAbsWorkingDir, err := getAbsWorkingDir(s.Repository.PathInternal, s.DeployConfig.WorkingDirectory)
	if err != nil {
		return "", fmt.Errorf("failed to get absolute path of internal working directory: %w", err)
	}

	s.DeployConfig.ComposeFiles, err = docker.CheckDefaultComposeFiles(s.DeployConfig.ComposeFiles, intAbsWorkingDir)
	if err != nil {
		return "", fmt.Errorf("failed to check for default compose files: %w", err)
	}

	composeOpts := docker.NewComposeLoadOptions(s.AppConfig)
	composeOpts.MutationLock = sourcecache.NewPathLocker(s.sourceLockKey())

	s.Docker.Project, err = docker.LoadCompose(
		ctx, s.Docker.Cmd, s.Repository.PathExternal, extAbsWorkingDir, s.DeployConfig.Name,
		s.DeployConfig.ComposeFiles, s.DeployConfig.EnvFiles,
		s.DeployConfig.Profiles, s.DeployConfig.Internal.Environment, composeOpts)
	if err != nil {
		return "", fmt.Errorf("failed to load compose project: %w", err)
	}

	// pki-role external secrets issue a fresh certificate on every resolution.
	// Hash their references instead of the resolved values to avoid redeploying
	// solely because an unchanged role issued a fresh certificate.
	normMap := docker.PKIRoleNormMap(s.DeployConfig.ExternalSecrets, s.DeployConfig.Internal.Environment)

	// The digest lets Compose detect value changes. It also covers values that
	// are not part of the project hash. Swarm does not use this label.
	if !s.Docker.SwarmMode {
		if err = docker.ApplyContentDigestLabels(s.Docker.Project, s.DeployConfig.ExternalSecrets); err != nil {
			return "", fmt.Errorf("failed to set content digest labels: %w", err)
		}
	}

	hashProject := docker.WithNormalizedEnvValues(s.Docker.Project, normMap)

	projectHash, err := docker.DeploymentProjectHash(hashProject, s.Repository.PathExternal, s.Docker.SwarmMode)
	if err != nil {
		return "", fmt.Errorf("failed to get project hash: %w", err)
	}

	s.Docker.ProjectHash = projectHash

	return projectHash, nil
}

// getAbsWorkingDir returns the absolute path of the working directory based on the repository path and the working directory specified in the deployment configuration.
func getAbsWorkingDir(repoPath, workingDir string) (string, error) {
	absRepoPath, err := filepath.Abs(repoPath)
	if err != nil {
		return "", errors.New("invalid working directory: failed to resolve allowed base directory")
	}

	absPath, err := filepath.Abs(filepath.Join(absRepoPath, workingDir))
	if err != nil || !filesystem.InBasePath(absRepoPath, absPath) {
		return absPath, errors.New("invalid working directory: resolved path is outside the allowed base directory: " + absPath)
	}

	return absPath, nil
}

// errDeferredCertificatesNotIssued stops a deployment that would start containers with pki-role
// placeholders instead of certificates.
var errDeferredCertificatesNotIssued = errors.New("pki-role certificates were not issued before deployment")

// issueDeferredCertificates issues the pki-role certificates pre-deploy left as placeholders and
// reloads the Compose project with them. It runs once the deployment is admitted, so a skipped,
// paused, or out-of-window run issues nothing. The project hash stays valid, since it normalizes
// issued certificates to the same placeholders.
func (s *StageManager) issueDeferredCertificates(ctx context.Context) error {
	if len(s.deferredCerts) == 0 {
		return nil
	}

	issued, err := secretprovider.IssueDeferred(ctx, s.SecretProvider, s.deferredCerts)
	if err != nil {
		return err
	}

	maps.Copy(s.DeployConfig.Internal.Environment, issued)
	s.deferredCerts = nil

	s.DeployConfig.Internal.Hash, err = s.DeployConfig.Hash()
	if err != nil {
		return fmt.Errorf("failed to hash deploy configuration: %w", err)
	}

	_, err = s.loadComposeProjectHash(ctx)

	return err
}

// selfUpdatePoisoned reports whether a previous self-update of this exact
// commit and project already failed, so this deploy must be skipped until a
// new commit arrives.
func selfUpdatePoisoned(dc *deployConfig.Config, latestCommit, projectHash string, stageLog *slog.Logger) (bool, error) {
	if !docker.IsSelfStack(dc) {
		return false, nil
	}

	store := docker.SelfUpdateConfig().Store
	if store == nil {
		return false, nil
	}

	poison, ok, err := store.IsPoisoned(docker.NormalizeContextName(dc.Context), dc.Name, latestCommit, projectHash)
	if err != nil || !ok {
		return false, err
	}

	stageLog.Warn("self-update poisoned, skipping until a new commit",
		slog.String("commit", latestCommit),
		slog.String("reason", poison.Reason),
		slog.Int("attempts", poison.Attempts),
	)

	return true, nil
}
