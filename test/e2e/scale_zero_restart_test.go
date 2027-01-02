//go:build e2e

package e2e

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/controlplane"
)

// TestScaleZeroRestart verifies that a restarted doco-cd does not deploy a Compose stack again if all its services are
// scaled to zero and nothing changed. A stack whose containers were removed while doco-cd was down has no containers
// either, but it must be deployed again. The same applies if the network of the stack without containers was removed.
func TestScaleZeroRestart(t *testing.T) {
	requireStandaloneSuite(t)
	t.Parallel()

	h := NewHarness(t, "scale-zero-restart")

	parked := "e2e-" + h.scenario
	removed := parked + "-removed"

	h.EnableAPI("scale-zero-restart-test-key")
	// The poll does not run on its own, so that only the runs below can deploy the stacks.
	h.SetPollDocument(fmt.Sprintf("- url: http://gitserver/%s.git\n  reference: refs/heads/main\n  schedule: \"@yearly\"\n", h.scenario))
	h.Start()

	deploy := func() {
		t.Helper()

		run := h.WaitForRun(3*time.Minute, "completed deployment", deploymentPauseTrigger(h))
		if run.Status == controlplane.RunStatusFailed {
			t.Fatalf("deployment run = %#v, want no failure", run)
		}
	}

	// Each deployment replaces the record with one that has a new timestamp.
	record := func() string {
		t.Helper()

		content := h.inspectDataVolume(fmt.Sprintf(`grep -h '"stack":"%s"' /data/deployment-records/*.json`, parked))
		if !strings.Contains(content, parked) {
			t.Fatalf("deployment record of %s = %q", parked, content)
		}

		return content
	}

	deploy()

	recorded := record()

	removedID := h.ComposeContainerID(removed, "app")
	if removedID == "" {
		t.Fatalf("%s has no app container after the first deployment", removed)
	}

	h.KillAndRestartDaemon(func() {
		if _, err := h.docker.ContainerRemove(h.ctx, removedID, client.ContainerRemoveOptions{Force: true}); err != nil {
			t.Fatalf("remove app of %s: %v", removed, err)
		}
	})

	deploy()

	if got := record(); got != recorded {
		t.Fatalf("%s was deployed again after the restart, record = %s, want unchanged %s", parked, got, recorded)
	}

	if h.ComposeContainerID(removed, "app") == "" {
		t.Fatalf("%s was not deployed again after its container was removed", removed)
	}

	// Compose also creates the networks of services without containers, and containers of other projects can use them.
	network := parked + "_default"

	h.KillAndRestartDaemon(func() {
		if _, err := h.docker.NetworkRemove(h.ctx, network, client.NetworkRemoveOptions{}); err != nil {
			t.Fatalf("remove network %s: %v", network, err)
		}
	})

	deploy()

	if _, err := h.docker.NetworkInspect(h.ctx, network, client.NetworkInspectOptions{}); err != nil {
		t.Fatalf("network %s was not restored after the restart: %v", network, err)
	}

	// A change must still be deployed.
	h.ReplaceInWorktree("parked/compose.yaml", "scale: 0", "scale: 1")
	h.RepoPush("start the parked service")
	h.KillAndRestartDaemon()
	deploy()

	if id := h.ComposeContainerID(parked, "app"); id == "" || !h.ContainerRunning(id) {
		t.Fatalf("app container of %s = %q, want a running one after scaling up", parked, id)
	}
}
