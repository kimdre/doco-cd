package stages

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"

	"github.com/kimdre/doco-cd/internal/config"
	"github.com/kimdre/doco-cd/internal/docker"
)

func TestDeploymentDecisionOCI(t *testing.T) {
	t.Parallel()

	sm := newRetryTestManager(t, "decision-oci")
	sm.Repository.Source = config.SourceTypeOCI
	sm.Repository.Revision = "sha256:current"
	sm.Repository.PathInternal = t.TempDir()

	sm.Repository.PathExternal = sm.Repository.PathInternal
	if err := os.WriteFile(filepath.Join(sm.Repository.PathInternal, "compose.yaml"),
		[]byte("services:\n  web:\n    image: test:latest\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cli := &readinessRetryTestClient{}
	sm.Docker.Cmd = destroyOwnershipTestCli{apiClient: cli}
	stack := acquireTestStack(t, sm)

	hash, err := sm.loadComposeProjectHash(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	labels := map[string]string{
		api.ProjectLabel: sm.DeployConfig.Name, api.ServiceLabel: "web",
		docker.DocoCDLabels.Source.Name:                    sm.Repository.Name,
		docker.DocoCDLabels.Deployment.CommitSHA:           "sha256:previous",
		docker.DocoCDLabels.Deployment.ComposeHash:         "previous",
		docker.DocoCDLabels.Deployment.AutoDiscoveryConfig: docker.MarshalAutoDiscoveryConfig(sm.DeployConfig.AutoDiscovery),
	}
	cli.containers = []container.Summary{{ID: "web", Labels: labels, State: container.StateRunning}}

	if err := sm.RunPreDeployStage(t.Context(), sm.Log, stack); err != nil {
		t.Fatal(err)
	}

	sm.retryAttempt.Cancel()

	want := []DeploymentReason{{Code: ReasonArtifactDigestChanged}, {Code: ReasonProjectChanged}}
	if got := sm.DeployState.Decision; got.Action != DecisionDeploy || !slices.Equal(got.Reasons, want) {
		t.Fatalf("changed OCI decision: %+v", got)
	}

	labels[docker.DocoCDLabels.Deployment.CommitSHA] = sm.Repository.Revision
	labels[docker.DocoCDLabels.Deployment.ComposeHash] = hash

	if err := sm.RunPreDeployStage(t.Context(), sm.Log, stack); !errors.Is(err, ErrSkipDeployment) {
		t.Fatalf("unchanged OCI deployment returned %v", err)
	}

	if got := sm.DeployState.Decision; got.Action != DecisionSkip || !slices.Equal(got.Reasons, []DeploymentReason{{Code: ReasonNoChanges}}) {
		t.Fatalf("unchanged OCI decision: %+v", got)
	}
}

func TestDeploymentDecisionServiceReasons(t *testing.T) {
	t.Parallel()

	changes := []docker.Change{
		{Type: docker.ChangeTypeSecrets, Services: []string{"web", "api"}},
		{Type: docker.ChangeTypeConfigs, Services: []string{"web"}},
		{Type: docker.ChangeTypeStaleArtifact, Services: []string{"api"}},
	}
	ignored := docker.IgnoredInfo{
		Ignored:        []string{"live"},
		NeedSendSignal: []docker.SignalService{{ServiceName: "proxy", Signal: "HUP"}},
	}
	drift := []docker.ServiceMismatch{
		{ServiceName: "web", Reasons: []docker.ServiceMismatchReason{{Reason: docker.ServiceMismatchReasonReplicas}}},
		{ServiceName: "worker", Reasons: []docker.ServiceMismatchReason{{Reason: docker.ServiceMismatchReasonNotDeployed}}},
	}

	var decision DeploymentDecision
	decision.add(ReasonImageDigestChanged, "web", "api", "web")
	decision.recordChanges(changes, ignored, true, drift)
	decision.finalize()

	want := []DeploymentReason{
		{ReasonConfigChanged, "web"},
		{ReasonImageDigestChanged, "api"},
		{ReasonImageDigestChanged, "web"},
		{ReasonReplicaDrift, "web"},
		{ReasonSecretChanged, "api"},
		{ReasonSecretChanged, "web"},
		{ReasonServiceMissing, "worker"},
		{ReasonSignalRequired, "proxy"},
		{ReasonStaleArtifact, "api"},
	}
	if !slices.Equal(decision.Reasons, want) {
		t.Fatalf("Swarm reasons = %+v, want %+v", decision.Reasons, want)
	}

	var standalone DeploymentDecision
	standalone.recordChanges(nil, ignored, false, nil)

	if !slices.Contains(standalone.Reasons, DeploymentReason{ReasonLiveFileChanged, "live"}) {
		t.Fatalf("missing live file update: %+v", standalone.Reasons)
	}
}

func TestSkipDecision(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		err  error
		code ReasonCode
	}{
		{skipDeployment(SkipReasonNoChanges, ""), ReasonNoChanges},
		{skipDeployment(SkipReasonStale, "revision"), ReasonStaleRevision},
		{skipDeployment(SkipReasonSelfUpdate, ""), ReasonSelfUpdateFailed},
		{NothingToDestroy(), ReasonNothingToDestroy},
		{DeploymentPaused(), ReasonPaused},
		{StackLocked("job"), ReasonStackLocked},
		{WebhookFilterMismatch("filter", nil), ReasonWebhookFiltered},
		{&SyncWindowBlockedError{}, ReasonSyncWindowBlocked},
		{&RetrySuppressedError{}, ReasonRetrySuppressed},
	} {
		got := SkipDecision(fmt.Errorf("stack: %w", tc.err))
		if got.Action != DecisionSkip || !slices.Equal(got.Reasons, []DeploymentReason{{Code: tc.code}}) {
			t.Fatalf("%s: got %+v", tc.code, got)
		}
	}

	for _, err := range []error{context.Canceled, errors.New("no changes detected")} {
		if got := SkipDecision(err); got.Action != "" || len(got.Reasons) != 0 {
			t.Fatalf("unexpected decision for %v: %+v", err, got)
		}
	}
}

func TestDeploymentDecisionAdmissionOverridesChanges(t *testing.T) {
	t.Parallel()

	sm := newRetryTestManager(t, "decision-sync-window")
	sm.DeployState.Decision = DeploymentDecision{Action: DecisionDeploy, Reasons: []DeploymentReason{{Code: ReasonProjectChanged}}}

	err := sm.runStageOrder(t.Context(), func(context.Context) (func(), error) {
		return nil, &SyncWindowBlockedError{Stacks: []string{sm.DeployConfig.Name}}
	}, retryStageOrder(sm, nil))
	if !errors.Is(err, ErrSyncWindowBlocked) {
		t.Fatalf("expected blocked deployment, got %v", err)
	}

	if got := sm.DeployState.Decision; got.Action != DecisionSkip || !slices.Equal(got.Reasons, []DeploymentReason{{Code: ReasonSyncWindowBlocked}}) {
		t.Fatalf("unexpected decision: %+v", got)
	}
}
