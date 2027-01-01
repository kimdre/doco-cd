//go:build e2e

package e2e

import (
	"slices"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/controlplane"
)

// TestAutoDiscoveryCleanupDrift removes an auto-discovered stack from the repository in a commit that also starts a
// slow deployment of another stack. The reconciliation job of the previous revision is still active while this
// deployment runs, and must not restore the stack that the cleanup removed.
func TestAutoDiscoveryCleanupDrift(t *testing.T) {
	requireStandaloneSuite(t)
	t.Parallel()

	const (
		goneStack = "e2e-ad-drift-gone"
		slowStack = "e2e-ad-drift-slow"
	)

	h := NewHarness(t, "auto-discovery-cleanup-drift")
	h.TrackStack(goneStack)
	h.TrackStack(slowStack)
	h.EnableAPI("auto-discovery-cleanup-drift-key")
	h.SetPollDocument("- url: http://gitserver/auto-discovery-cleanup-drift.git\n  reference: refs/heads/main\n  schedule: \"@yearly\"\n")
	h.Start()

	run := h.WaitForRun(3*time.Minute, "initial deployment", deploymentPauseTrigger(h))
	if run.Status != controlplane.RunStatusSucceeded {
		t.Fatalf("initial deployment = %#v, want succeeded", run)
	}

	h.WaitForLog("reconciliation event listeners ready", time.Minute)

	if h.ComposeContainerID(goneStack, "db") == "" {
		t.Fatal("the stack is not deployed")
	}

	h.RemoveFromWorktree("apps/" + goneStack)
	h.ReplaceInWorktree("apps/"+slowStack+"/compose.yaml", `DELAY: "1"`, `DELAY: "20"`)
	h.RepoPush("remove one stack and update the other one")

	mark := h.LogMark()

	run = h.WaitForRun(2*time.Minute, "second deployment", deploymentPauseTrigger(h))
	if run.Status != controlplane.RunStatusSucceeded {
		t.Fatalf("second deployment = %#v, want succeeded", run)
	}

	h.WaitForLogLineAfter(mark, time.Second, "removed obsolete auto-discovered stack", `"stack":"`+goneStack+`"`)

	// The slow deployment keeps the older job active until after its drift check. A failed or skipped one would not.
	inspect, err := h.docker.ContainerInspect(h.ctx, h.ComposeContainerID(slowStack, "app"), client.ContainerInspectOptions{})
	if err != nil {
		t.Fatalf("inspect the slow service: %v", err)
	}

	if !slices.Contains(inspect.Container.Config.Env, "DELAY=20") {
		t.Fatalf("the slow service was not updated, environment = %v", inspect.Container.Config.Env)
	}

	if health := inspect.Container.State.Health; health == nil || health.Status != container.Healthy {
		t.Fatalf("health of the slow service = %+v, want healthy", health)
	}

	for _, service := range []string{"web", "db"} {
		if h.ComposeContainerID(goneStack, service) != "" {
			t.Errorf("service %q of the removed stack is running again", service)
		}
	}
}
