package reconciliation

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/docker/cli/cli/streams"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	deployConfig "github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/lock"
	"github.com/kimdre/doco-cd/internal/stages"
	"github.com/kimdre/doco-cd/internal/syncwindow"
	"github.com/kimdre/doco-cd/internal/test"
)

func TestCleanupRevisionContains(t *testing.T) {
	t.Parallel()

	mirror, older, newer := newTestRepoWithTwoCommits(t)
	for _, tt := range []struct {
		name, mirror, scanned, deployed string
		want, wantErr                   bool
	}{
		{"same revision", "", older, older, true, false},
		{"forward progress", mirror, newer, older, true, false},
		{"older scan", mirror, older, newer, false, false},
		{"missing mirror", "", newer, older, false, true},
		{"unreadable mirror", t.TempDir(), newer, older, false, true},
		{"missing deployed revision", mirror, newer, "", false, true},
		{"missing scanned revision", mirror, "", older, false, true},
		{"unknown commit", mirror, newer, cleanupTestRevision, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := stages.RevisionContains(tt.mirror, tt.scanned, tt.deployed, stages.NewGitAncestryCache())
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Fatalf("RevisionContains() = %v, %v; want %v, error=%v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestCleanupEmptyScopeKeepsCurrentPolicy(t *testing.T) {
	t.Parallel()

	for _, enabled := range []bool{false, true} {
		req := cleanupTestRequest()
		req.ConfigTarget = "test"
		req.AutoDiscoveryOrigins = []deployConfig.AutoDiscoveryOrigin{{
			WorkingDirectory: "services", ConfigTarget: "test", Context: "remote",
			Revision: cleanupTestRevision,
			Settings: deployConfig.AutoDiscoveryConfig{Enabled: true, Delete: enabled},
		}}
		stack := cleanupTestStack("old", "services/old", map[string]string{
			docker.DocoCDLabels.Deployment.ConfigTarget: "test",
			docker.DocoCDLabels.Deployment.AutoDiscoveryConfig: docker.MarshalAutoDiscoveryConfig(
				deployConfig.AutoDiscoveryConfig{Enabled: true, Delete: true}),
		})
		cleanup := newObsoleteStackCleanup(slog.Default(), nil, false, "remote", req, nil)

		_, remove := cleanup.removalPolicy(slog.Default(), map[docker.Service]map[string]string{"old": stack.Labels})
		if remove != enabled {
			t.Fatalf("empty scope delete=%v: removable=%v", enabled, remove)
		}
	}
}

func TestCleanupUnknownRevisionKeepsStackPending(t *testing.T) {
	t.Parallel()

	for _, missing := range []string{
		docker.DocoCDLabels.Source.ConfigRevision,
		docker.DocoCDLabels.Deployment.CommitSHA,
	} {
		t.Run(missing, func(t *testing.T) {
			t.Parallel()

			stack := cleanupTestStack("old", "services/old", nil)
			stack.Labels[docker.DocoCDLabels.Source.ConfigRevision] = ""

			stack.Labels[missing] = ""
			if missing == docker.DocoCDLabels.Source.ConfigRevision {
				stack.Labels[docker.DocoCDLabels.Deployment.WorkingDir] = "/another/source/artifacts/abc/old"
			}

			cleanup := newObsoleteStackCleanup(slog.Default(), nil, false, "", cleanupTestRequest(), nil)
			stack.Labels[docker.DocoCDLabels.Deployment.AutoDiscoveryConfig] = docker.MarshalAutoDiscoveryConfig(
				deployConfig.AutoDiscoveryConfig{Enabled: true, Delete: true})

			_, remove := cleanup.removalPolicy(slog.Default(), map[docker.Service]map[string]string{"old": stack.Labels})
			if remove || !cleanup.pending {
				t.Fatalf("unknown revision: removable=%v, pending=%v", remove, cleanup.pending)
			}
		})
	}
}

func TestCleanupUnknownOwnershipKeepsStackPending(t *testing.T) {
	t.Parallel()

	stack := cleanupTestStack("old", "services/old", map[string]string{
		docker.DocoCDLabels.Source.URL: "",
	})
	cleanup := newObsoleteStackCleanup(slog.Default(), nil, false, "", cleanupTestRequest(), nil)

	_, remove := cleanup.removalPolicy(slog.Default(), map[docker.Service]map[string]string{"old": stack.Labels})
	if remove || !cleanup.pending {
		t.Fatalf("unknown ownership: removable=%v, pending=%v", remove, cleanup.pending)
	}
}

func TestCleanupFingerprintIncludesOwnership(t *testing.T) {
	t.Parallel()

	for _, label := range []string{
		docker.DocoCDLabels.Source.URL, docker.DocoCDLabels.Source.ConfigRevision,
		docker.DocoCDLabels.Deployment.ConfigTarget, docker.DocoCDLabels.Deployment.AutoDiscoveryConfig,
	} {
		original := cleanupTestStack("old", "services/old", nil)
		changed := maps.Clone(original.Labels)

		changed[label] = "changed"
		if deploymentFingerprint(map[docker.Service]map[string]string{"old": original.Labels}) ==
			deploymentFingerprint(map[docker.Service]map[string]string{"old": changed}) {
			t.Fatalf("fingerprint ignores ownership label %s", label)
		}
	}
}

func TestCleanupRechecksRemovalPredicateUnderStackLock(t *testing.T) {
	t.Parallel()

	stack := cleanupTestStack("old", "services/old", map[string]string{
		docker.DocoCDLabels.Deployment.AutoDiscoveryConfig: docker.MarshalAutoDiscoveryConfig(
			deployConfig.AutoDiscoveryConfig{Enabled: true, Delete: true}),
	})
	cleanup := newObsoleteStackCleanup(slog.Default(),
		cleanupTestCLI{apiClient: &cleanupTestClient{containers: []container.Summary{stack}}},
		false, "", cleanupTestRequest(), nil)
	called := false
	cleanup.allowRemoval = func(_ *slog.Logger, _ string) bool {
		called = true
		return false
	}

	err := cleanup.remove(t.Context(), slog.Default(), "old",
		map[docker.Service]map[string]string{"/old-app": stack.Labels},
		deployConfig.AutoDiscoveryConfig{Delete: true}, nil)
	if err != nil || !called || !cleanup.pending {
		t.Fatalf("locked removal check: called=%v, pending=%v, err=%v", called, cleanup.pending, err)
	}
}

func TestCleanupSkipsStackLockedByAnotherOperation(t *testing.T) {
	t.Parallel()

	const (
		stackName = "cleanup-busy-lock-test"
		holder    = "scheduled job backup (run 1)"
	)

	stack := cleanupTestStack(stackName, "services/"+stackName, map[string]string{
		docker.DocoCDLabels.Deployment.AutoDiscoveryConfig: docker.MarshalAutoDiscoveryConfig(
			deployConfig.AutoDiscoveryConfig{Enabled: true, Delete: true}),
	})
	cleanup := newObsoleteStackCleanup(slog.Default(),
		cleanupTestCLI{apiClient: &cleanupTestClient{containers: []container.Summary{stack}}},
		false, "", cleanupTestRequest(), nil)
	called := false
	cleanup.allowRemoval = func(_ *slog.Logger, _ string) bool {
		called = true
		return true
	}

	key := lock.StackKey("", stackName)
	if ok, _ := lock.TryLockStack(key, holder); !ok {
		t.Fatal("TryLockStack() failed")
	}

	t.Cleanup(func() { lock.UnlockStack(key) })

	err := cleanup.remove(t.Context(), slog.New(slog.DiscardHandler), stackName,
		map[docker.Service]map[string]string{"/" + stackName + "-app": stack.Labels},
		deployConfig.AutoDiscoveryConfig{Delete: true}, nil)
	if err != nil || called || !cleanup.pending {
		t.Fatalf("busy lock: called=%v, pending=%v, err=%v; want a pending skip", called, cleanup.pending, err)
	}

	if got, locked := lock.StackLockHolder(key); !locked || got != holder {
		t.Fatalf("StackLockHolder() = %q, %v; cleanup changed the lock", got, locked)
	}
}

func TestStackLockedIsNotUnchangedOutcome(t *testing.T) {
	t.Parallel()

	if isUnchangedOutcome(stages.StackLocked("scheduled job backup")) {
		t.Fatal("a skipped locked stack was treated as proof of an unchanged deployed state")
	}
}

// removalTestClient is a Swarm API client with the services of one stack.
type removalTestClient struct {
	client.APIClient
	services []swarm.Service
	// keepServices ignores removals, like a service that Docker did not remove yet.
	keepServices bool
}

// ClientVersion returns a version without support for secrets and configs.
func (*removalTestClient) ClientVersion() string { return "1.24" }

func (c *removalTestClient) ServiceList(context.Context, client.ServiceListOptions) (client.ServiceListResult, error) {
	return client.ServiceListResult{Items: slices.Clone(c.services)}, nil
}

func (c *removalTestClient) ServiceRemove(context.Context, string, client.ServiceRemoveOptions) (client.ServiceRemoveResult, error) {
	if !c.keepServices {
		c.services = nil
	}

	return client.ServiceRemoveResult{}, nil
}

func (*removalTestClient) NetworkList(context.Context, client.NetworkListOptions) (client.NetworkListResult, error) {
	return client.NetworkListResult{}, nil
}

func (*removalTestClient) TaskList(context.Context, client.TaskListOptions) (client.TaskListResult, error) {
	return client.TaskListResult{}, nil
}

type removalTestCLI struct {
	cleanupTestCLI
}

func (removalTestCLI) Out() *streams.Out { return streams.NewOut(io.Discard) }

func (removalTestCLI) Err() *streams.Out { return streams.NewOut(io.Discard) }

func TestCleanupRemovalBlocksRecoveryByOlderJob(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name         string
		keepServices bool
		wantBlocked  bool
	}{
		{name: "removed stack", wantBlocked: true},
		{name: "incomplete removal", keepServices: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			const contextName = "remote"

			stackName := test.ConvertTestName(t.Name())
			dc := &deployConfig.Config{
				Name: stackName, Context: contextName,
				Reconciliation: deployConfig.ReconciliationConfig{Enabled: true},
			}
			manager := &Manager{}

			oldReq := cleanupTestRequest()
			oldReq.DeployConfigs = []*deployConfig.Config{dc}
			oldReq.pauseGeneration = manager.observePause(oldReq)
			oldReq.Origin = syncwindow.OriginReconciliation
			// The older job knows the deployed revision, so only the removal can block it.
			oldReq.recoveryRevisions = map[string]string{lock.StackKey(contextName, stackName): cleanupTestRevision}
			rev := &stackRevision{revision: cleanupTestRevision, own: true}

			newReq := cleanupTestRequest()
			newReq.pauseGeneration = manager.observePause(newReq)

			if err := manager.admitPause(oldReq, dc, rev); err != nil {
				t.Fatalf("recovery before the removal: %v", err)
			}

			stack := cleanupTestStack(stackName, "services/"+stackName, map[string]string{
				docker.DocoCDLabels.Deployment.AutoDiscoveryConfig: docker.MarshalAutoDiscoveryConfig(
					deployConfig.AutoDiscoveryConfig{Enabled: true, Delete: true}),
			})
			apiClient := &removalTestClient{
				keepServices: tt.keepServices,
				services: []swarm.Service{{Spec: swarm.ServiceSpec{
					Annotations: swarm.Annotations{Name: stackName + "_app", Labels: stack.Labels},
				}}},
			}

			_, err := cleanupObsoleteAutoDiscoveredContainersResult(t.Context(), slog.New(slog.DiscardHandler),
				removalTestCLI{cleanupTestCLI{apiClient: apiClient}}, true, contextName, newReq, nil, nil, nil,
				manager.removalRecorder(newReq, contextName))
			if (err != nil) != tt.keepServices {
				t.Fatalf("cleanup error = %v, want error=%v", err, tt.keepServices)
			}

			err = manager.admitPause(oldReq, dc, rev)
			if errors.Is(err, stages.ErrSkipDeployment) != tt.wantBlocked {
				t.Fatalf("recovery after the cleanup = %v, want blocked=%v", err, tt.wantBlocked)
			}

			// Another run can start before the job of newReq replaces the older job.
			nextReq := cleanupTestRequest()
			nextReq.pauseGeneration = manager.observePause(nextReq)

			err = manager.admitPause(oldReq, dc, rev)
			if errors.Is(err, stages.ErrSkipDeployment) != tt.wantBlocked {
				t.Fatalf("recovery after the next run started = %v, want blocked=%v", err, tt.wantBlocked)
			}

			// A later commit can add the stack again.
			addedReq := cleanupTestRequest()
			addedReq.DeployConfigs = []*deployConfig.Config{dc}
			addedReq.pauseGeneration = manager.observePause(addedReq)
			addedReq.Origin = syncwindow.OriginReconciliation

			if err := manager.admitPause(addedReq, dc, rev); err != nil {
				t.Fatalf("recovery of the stack added again: %v", err)
			}
		})
	}
}

// Cleanups outside of a run must release the results of their removals themselves.
func TestCleanupOutsideOfRunReleasesCompletions(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"retry", "event"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			manager := newTestManager(t)
			stackName := test.ConvertTestName(t.Name())
			stack := cleanupTestStack(stackName, "services/"+stackName, map[string]string{
				docker.DocoCDLabels.Deployment.AutoDiscoveryConfig: docker.MarshalAutoDiscoveryConfig(
					deployConfig.AutoDiscoveryConfig{Enabled: true, Delete: true}),
			})
			apiClient := &removalTestClient{services: []swarm.Service{{Spec: swarm.ServiceSpec{
				Annotations: swarm.Annotations{Name: stackName + "_app", Labels: stack.Labels},
			}}}}
			cli := removalTestCLI{cleanupTestCLI{apiClient: apiClient}}

			req := cleanupTestRequest()
			req.Logger = slog.New(slog.DiscardHandler)
			req.Repository.Name = "repo"

			recorded := 0

			switch name {
			case "retry":
				req.RefreshCleanup = func(context.Context) (DeployRequest, func(), error) { return req, nil, nil }
				req = seedCleanupRetry(t, manager, req)
				cleanup := func(ctx context.Context, fresh DeployRequest, _ *syncWindowGate) (bool, error) {
					pending, err := cleanupObsoleteAutoDiscoveredContainersResult(ctx, fresh.Logger, cli, true, "", fresh,
						nil, nil, nil, manager.removalRecorder(fresh, ""))
					recorded = len(manager.pauses.completed["repo"])

					return pending, err
				}

				if !manager.runDueCleanupRetry(t.Context(), time.Now(), cleanup) {
					t.Fatal("due cleanup was not attempted")
				}

				if recorded != 1 {
					t.Fatalf("the cleanup recorded %d results, want 1", recorded)
				}
			case "event":
				req.pauseGeneration = manager.observePause(req)
				j := newJob(manager, req, nil)
				j.contextCLIs = map[string]contextCLIEntry{"": {cli: cli, swarmMode: true}}
				j.cleanupObsoleteStacks(t.Context(), req.Logger, "", true)
			}

			if len(apiClient.services) != 0 {
				t.Fatal("the obsolete stack was not removed")
			}

			if len(manager.pauses.completed) != 0 {
				t.Fatalf("recorded results remain: %v", manager.pauses.completed)
			}
		})
	}
}
