package stages

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/kimdre/doco-cd/internal/docker"
)

// Reasons for a drift check that leaves the stack to its next normal deployment.
const (
	skipReasonDriftModeMigration = "the deployment mode of the stack changes"
	skipReasonDriftFailed        = "the last deployment failed"
	skipReasonDriftUnconfirmed   = "the last deployed revision is not known after a restart"
)

// checkServiceDrift decides whether a drift check redeploys the stack. Only services that no longer
// match the deployed revision are a reason to deploy. Everything else, for example a new image or
// a changed setting, is left to the deployment that brings it.
//
// It is called while decision still holds no reasons.
func (s *StageManager) checkServiceDrift(ctx context.Context, stageLog *slog.Logger, deployed docker.LatestServiceStatus,
	staleArtifacts []staleArtifact, decision *DeploymentDecision,
) error {
	if s.DeployState.modeMigrationNeeded {
		return skipDeployment(skipReasonDriftModeMigration, "")
	}

	revision := strings.TrimSpace(s.Repository.Revision)

	// The retry settings decide when a failed deployment runs again. A canceled deployment is
	// different: its failure has no time, and no poll repeats it if it only restored a paused stack.
	lastFailure, failed := s.lastDeploymentFailure()

	interrupted := failed && lastFailure.FailedAt.IsZero() && strings.TrimSpace(lastFailure.CommitSHA) == revision
	if failed && !interrupted {
		return skipDeployment(skipReasonDriftFailed, "")
	}

	deployedCommit := strings.TrimSpace(deployed.GetDeploymentCommitSHA())
	if deployedCommit != "" && deployedCommit != revision {
		return skipDeployment(SkipReasonStale, "")
	}

	projectHash, err := measurePreDeployOperation(stageLog, "compose_load_and_hash", func() (string, error) {
		return s.loadComposeProjectHash(ctx)
	})
	if err != nil {
		return err
	}

	if skip, poisonErr := selfUpdatePoisoned(s.DeployConfig, revision, projectHash, stageLog); poisonErr != nil {
		stageLog.Warn("failed to read the self-update poison state", slog.Any("error", poisonErr))
	} else if skip {
		return skipDeployment(SkipReasonSelfUpdate, "it is not retried automatically")
	}

	mismatches, err := docker.CheckServiceMismatch(s.Docker.SwarmMode, deployed.DeployedStatus,
		s.Docker.Project.Services, docker.SwarmSelfService(s.DeployConfig))
	if err != nil {
		return fmt.Errorf("failed to check service mismatch: %w", err)
	}

	mismatches = s.dropSchedulerHeldMismatches(mismatches, stageLog)

	// An interrupted deployment already started to restore this revision, so it is finished.
	if s.unconfirmedRevision && !interrupted && (len(mismatches) > 0 || len(staleArtifacts) > 0) {
		stageLog.Warn("running services differ from the revision in their labels, which can be older than the last deployment, "+
			"waiting for the next deployment to restore them",
			slog.Any("mismatch_services", mismatches),
			slog.Any("stale_artifacts", staleArtifacts),
		)

		return skipDeployment(skipReasonDriftUnconfirmed, "")
	}

	s.DeployState.DeployedCommit = deployedCommit
	s.DeployState.latestCommit = revision

	if !interrupted && len(mismatches) == 0 && len(staleArtifacts) == 0 {
		stageLog.Debug("running services match the deployed revision")

		return skipDeployment(SkipReasonNoChanges, "")
	}

	var changes []docker.Change

	if interrupted {
		decision.add(ReasonPreviousDeploymentFailed)

		if failedDeployRetryNeedsRecreate(lastFailure, s.Docker.SwarmMode) {
			changes = append(changes, docker.Change{Type: docker.ChangeTypeFailedDeployRetry})
		}
	}

	if len(staleArtifacts) > 0 {
		changes = append(changes, staleArtifactChange(staleArtifacts))
	}

	decision.recordChanges(changes, docker.IgnoredInfo{}, s.Docker.SwarmMode, mismatches)
	s.DeployState.changedServices = changes

	stageLog.Info("running services differ from the deployed revision, restoring them",
		slog.Bool("deployment_interrupted", interrupted),
		slog.Any("mismatch_services", mismatches),
		slog.Any("stale_artifacts", staleArtifacts),
	)

	return s.prepareDeploymentRetry(ctx, stageLog)
}
