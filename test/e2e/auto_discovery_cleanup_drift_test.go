//go:build e2e

package e2e

import (
	"testing"
	"time"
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

	h.WaitForRun(3*time.Minute, "initial deployment", deploymentPauseTrigger(h))
	h.WaitForLog("reconciliation event listeners ready", time.Minute)

	if h.ComposeContainerID(goneStack, "db") == "" {
		t.Fatal("the stack is not deployed")
	}

	h.RemoveFromWorktree("apps/" + goneStack)
	h.ReplaceInWorktree("apps/"+slowStack+"/compose.yaml", `DELAY: "1"`, `DELAY: "20"`)
	h.RepoPush("remove one stack and update the other one")

	mark := h.LogMark()
	h.WaitForRun(2*time.Minute, "second deployment", deploymentPauseTrigger(h))
	h.WaitForLogLineAfter(mark, time.Second, "removed obsolete auto-discovered stack", `"stack":"`+goneStack+`"`)

	for _, service := range []string{"web", "db"} {
		if h.ComposeContainerID(goneStack, service) != "" {
			t.Errorf("service %q of the removed stack is running again", service)
		}
	}
}
