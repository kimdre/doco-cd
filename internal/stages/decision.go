package stages

import (
	"cmp"
	"errors"
	"slices"
	"strings"

	"github.com/kimdre/doco-cd/internal/docker"
)

type (
	DecisionAction string
	ReasonCode     string
)

const (
	DecisionDeploy DecisionAction = "deploy"
	DecisionSkip   DecisionAction = "skip"

	ReasonInitialDeployment        ReasonCode = "initial_deployment"
	ReasonMissingMetadata          ReasonCode = "missing_deployment_metadata"
	ReasonMissingCommit            ReasonCode = "deployed_commit_unavailable"
	ReasonProjectChanged           ReasonCode = "project_changed"
	ReasonArtifactDigestChanged    ReasonCode = "artifact_digest_changed"
	ReasonImageDigestChanged       ReasonCode = "image_digest_changed"
	ReasonConfigChanged            ReasonCode = "config_changed"
	ReasonSecretChanged            ReasonCode = "secret_changed"
	ReasonFileChanged              ReasonCode = "file_changed"
	ReasonLiveFileChanged          ReasonCode = "live_file_changed"
	ReasonSignalRequired           ReasonCode = "signal_required"
	ReasonAutoDiscoveryChanged     ReasonCode = "auto_discovery_changed"
	ReasonStaleArtifact            ReasonCode = "stale_artifact"
	ReasonServiceMissing           ReasonCode = "service_missing"
	ReasonServiceObsolete          ReasonCode = "service_obsolete"
	ReasonServiceModeChanged       ReasonCode = "service_mode_changed"
	ReasonReplicaDrift             ReasonCode = "replica_drift"
	ReasonContainerDrift           ReasonCode = "container_drift"
	ReasonDeploymentModeChanged    ReasonCode = "deployment_mode_changed"
	ReasonForceRecreate            ReasonCode = "force_recreate"
	ReasonPreviousDeploymentFailed ReasonCode = "previous_deployment_failed"

	ReasonNoChanges         ReasonCode = "no_changes"
	ReasonStaleRevision     ReasonCode = "stale_revision"
	ReasonSelfUpdateFailed  ReasonCode = "self_update_failed"
	ReasonWebhookFiltered   ReasonCode = "webhook_filtered"
	ReasonNothingToDestroy  ReasonCode = "nothing_to_destroy"
	ReasonPaused            ReasonCode = "paused"
	ReasonStackLocked       ReasonCode = "stack_locked"
	ReasonSyncWindowBlocked ReasonCode = "sync_window_blocked"
	ReasonRetrySuppressed   ReasonCode = "retry_suppressed"
)

// DeploymentDecision describes the choice to deploy, not whether deployment succeeded.
// Its zero value means no decision was reached.
type DeploymentDecision struct {
	Action  DecisionAction
	Reasons []DeploymentReason
}

type DeploymentReason struct {
	Code    ReasonCode
	Service string
}

// SkipDecision uses the original per-stack error, before reconciliation merges outcomes.
func SkipDecision(err error) DeploymentDecision {
	var code ReasonCode

	switch {
	case errors.Is(err, ErrSyncWindowBlocked):
		code = ReasonSyncWindowBlocked
	case errors.Is(err, ErrRetrySuppressed):
		code = ReasonRetrySuppressed
	case errors.Is(err, ErrStackLocked):
		code = ReasonStackLocked
	case errors.Is(err, ErrDeploymentPaused):
		code = ReasonPaused
	case errors.Is(err, ErrWebhookFilterMismatch):
		code = ReasonWebhookFiltered
	default:
		if skip, ok := errors.AsType[*SkipError](err); ok {
			switch skip.Reason {
			case SkipReasonNoChanges:
				code = ReasonNoChanges
			case SkipReasonStale:
				code = ReasonStaleRevision
			case SkipReasonSelfUpdate:
				code = ReasonSelfUpdateFailed
			case SkipReasonNothingDestroy:
				code = ReasonNothingToDestroy
			}
		}
	}

	if code == "" {
		return DeploymentDecision{}
	}

	return DeploymentDecision{Action: DecisionSkip, Reasons: []DeploymentReason{{Code: code}}}
}

func (d *DeploymentDecision) add(code ReasonCode, services ...string) {
	if len(services) == 0 {
		d.Reasons = append(d.Reasons, DeploymentReason{Code: code})
	}

	for _, service := range services {
		d.Reasons = append(d.Reasons, DeploymentReason{Code: code, Service: service})
	}
}

func (d *DeploymentDecision) recordChanges(changes []docker.Change, ignored docker.IgnoredInfo, swarm bool, mismatches []docker.ServiceMismatch) {
	for _, change := range changes {
		code := ReasonFileChanged

		switch change.Type {
		case docker.ChangeTypeConfigs:
			code = ReasonConfigChanged
		case docker.ChangeTypeSecrets:
			code = ReasonSecretChanged
		case docker.ChangeTypeStaleArtifact:
			code = ReasonStaleArtifact
		case docker.ChangeTypeFailedDeployRetry:
			// Retry admission also covers readiness failures without forced recreation.
			continue
		case autoDiscoveryLabelChange:
			code = ReasonAutoDiscoveryChanged
		}

		d.add(code, change.Services...)
	}

	if !swarm {
		for _, service := range ignored.Ignored {
			d.add(ReasonLiveFileChanged, service)
		}
	}

	for _, signal := range ignored.NeedSendSignal {
		d.add(ReasonSignalRequired, signal.ServiceName)
	}

	for _, mismatch := range mismatches {
		for _, reason := range mismatch.Reasons {
			var code ReasonCode

			switch reason.Reason {
			case docker.ServiceMismatchReasonNotDeployed:
				code = ReasonServiceMissing
			case docker.ServiceMismatchReasonUnnecessary:
				code = ReasonServiceObsolete
			case docker.ServiceMismatchReasonSwarmMode:
				code = ReasonServiceModeChanged
			case docker.ServiceMismatchReasonReplicas:
				code = ReasonReplicaDrift
			case docker.ServiceMismatchReasonContainers:
				code = ReasonContainerDrift
			default:
				continue
			}

			d.add(code, mismatch.ServiceName)
		}
	}
}

func (d *DeploymentDecision) finalize() {
	d.Action = DecisionDeploy
	slices.SortFunc(d.Reasons, func(a, b DeploymentReason) int {
		return cmp.Or(cmp.Compare(a.Code, b.Code), strings.Compare(a.Service, b.Service))
	})
	d.Reasons = slices.Compact(d.Reasons)
}
