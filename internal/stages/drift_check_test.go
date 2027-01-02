package stages

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"

	"github.com/kimdre/doco-cd/internal/config"
	"github.com/kimdre/doco-cd/internal/docker"
)

func TestDriftCheckPreDeploy(t *testing.T) {
	t.Parallel()

	revision := strings.Repeat("a", 40)
	mismatch := DeploymentReason{Code: ReasonServiceMissing, Service: "sibling"}

	for _, tc := range []struct {
		name string
		// running are the services with a running container.
		running []string
		// deployed is the revision of the running containers. It defaults to the checked revision.
		deployed      string
		held          bool
		keepOrphans   bool
		unconfirmed   bool
		failure       error
		wantReasons   []DeploymentReason
		wantDeploy    bool
		wantUnchanged bool
	}{
		{
			name: "matching services", running: []string{"app", "sibling"},
			wantReasons: []DeploymentReason{{Code: ReasonNoChanges}}, wantUnchanged: true,
		},
		{name: "missing service", running: []string{"app"}, wantDeploy: true, wantReasons: []DeploymentReason{mismatch}},
		{
			name: "missing service held by the scheduler", running: []string{"app"}, held: true,
			wantReasons: []DeploymentReason{{Code: ReasonNoChanges}}, wantUnchanged: true,
		},
		{
			name: "orphan", running: []string{"app", "sibling", "removed"}, wantDeploy: true,
			wantReasons: []DeploymentReason{{Code: ReasonServiceObsolete, Service: "removed"}},
		},
		{
			name: "kept orphan", running: []string{"app", "sibling", "removed"}, keepOrphans: true,
			wantReasons: []DeploymentReason{{Code: ReasonNoChanges}}, wantUnchanged: true,
		},
		{name: "missing service of an unconfirmed revision", running: []string{"app"}, unconfirmed: true},
		{
			name: "matching services of an unconfirmed revision", running: []string{"app", "sibling"}, unconfirmed: true,
			wantReasons: []DeploymentReason{{Code: ReasonNoChanges}}, wantUnchanged: true,
		},
		{
			name: "interrupted deployment of an unconfirmed revision", running: []string{"app"}, unconfirmed: true,
			failure: context.Canceled, wantDeploy: true, wantReasons: []DeploymentReason{{Code: ReasonPreviousDeploymentFailed}},
		},
		{name: "other revision deployed", running: []string{"app"}, deployed: strings.Repeat("b", 40)},
		{name: "failed deployment", running: []string{"app"}, failure: errors.New("broken")},
		{
			name: "interrupted deployment", running: []string{"app", "sibling"}, failure: context.Canceled, wantDeploy: true,
			wantReasons: []DeploymentReason{{Code: ReasonPreviousDeploymentFailed}},
		},
	} {
		for _, source := range []config.SourceType{config.SourceTypeGit, config.SourceTypeOCI} {
			t.Run(tc.name+"/"+string(source), func(t *testing.T) {
				t.Parallel()

				sm := newRetryTestManager(t, "drift-"+string(source)+"-"+strings.ReplaceAll(tc.name, " ", "-"))
				sm.driftCheck = true
				sm.unconfirmedRevision = tc.unconfirmed
				sm.Repository.Source = source
				sm.Repository.Revision = revision
				// Even an explicit force_recreate setting must not trigger a clean drift check.
				sm.DeployConfig.ForceRecreate = true
				sm.DeployConfig.RemoveOrphans = !tc.keepOrphans

				if tc.held {
					sm.SchedulerHolds = &fakeSchedulerHolds{held: map[string]bool{"/" + sm.DeployConfig.Name + "/sibling": true}}
				}

				sourceDir := t.TempDir()
				if err := os.WriteFile(filepath.Join(sourceDir, "compose.yaml"), []byte(
					"services:\n  app:\n    image: test\n    restart: always\n  sibling:\n    image: test\n    restart: always\n"), 0o600); err != nil {
					t.Fatal(err)
				}

				sm.Repository.PathInternal = sourceDir
				sm.Repository.PathExternal = sourceDir
				sm.Docker.Project = nil
				sm.Docker.ProjectHash = ""

				deployed := revision
				if tc.deployed != "" {
					deployed = tc.deployed
				}

				apiClient := &readinessRetryTestClient{}
				for _, service := range tc.running {
					apiClient.containers = append(apiClient.containers, container.Summary{
						ID: service, Names: []string{"/" + sm.DeployConfig.Name + "-" + service + "-1"},
						State: container.StateRunning, Image: "test",
						Labels: map[string]string{
							api.ProjectLabel:                         sm.DeployConfig.Name,
							api.ServiceLabel:                         service,
							api.ConfigHashLabel:                      "hash",
							docker.DocoCDLabels.Source.Name:          sm.Repository.Name,
							docker.DocoCDLabels.Deployment.CommitSHA: deployed,
						},
					})
				}

				sm.Docker.Cmd = destroyOwnershipTestCli{apiClient: apiClient}

				if tc.failure != nil {
					if err := sm.prepareDeploymentRetry(t.Context(), sm.Log); err != nil {
						t.Fatal(err)
					}

					sm.retryAttempt.Start()
					sm.recordDeploymentFailure(StageDeploy, tc.failure)
				}

				err := sm.RunPreDeployStage(t.Context(), sm.Log, acquireTestStack(t, sm))
				if tc.wantDeploy != (err == nil) || (err != nil && !errors.Is(err, ErrSkipDeployment)) {
					t.Fatalf("pre-deploy error = %v, want deployment %t", err, tc.wantDeploy)
				}

				decision := sm.DeployState.Decision
				for _, want := range tc.wantReasons {
					if !slices.Contains(decision.Reasons, want) {
						t.Fatalf("decision = %+v, want reason %+v", decision, want)
					}
				}

				if slices.Contains(decision.Reasons, DeploymentReason{Code: ReasonForceRecreate}) {
					t.Fatalf("decision = %+v, a drift check must not force the deployment", decision)
				}

				// A skipped check must not mark a revision as applied that it did not compare.
				if !tc.wantDeploy && !tc.wantUnchanged && sm.DeployState.DeployedCommit != "" {
					t.Fatalf("deployed commit = %q, want none", sm.DeployState.DeployedCommit)
				}
			})
		}
	}
}

func TestDriftCheckLeavesModeMigrationToDeployment(t *testing.T) {
	t.Parallel()

	sm := newRetryTestManager(t, "drift-mode-migration")
	sm.DeployState.modeMigrationNeeded = true

	err := sm.checkServiceDrift(t.Context(), sm.Log, docker.LatestServiceStatus{}, nil, &DeploymentDecision{})
	if !errors.Is(err, ErrSkipDeployment) || sm.DeployState.DeployedCommit != "" {
		t.Fatalf("drift check error = %v, want a skip without a deployed commit", err)
	}
}
