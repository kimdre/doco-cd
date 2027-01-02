//go:build e2e

package e2e

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/controlplane"
)

// TestScaleZeroRestart verifies that a restarted doco-cd does not deploy a Compose stack again if all its services are
// scaled to zero and nothing changed. A stack whose containers were removed while doco-cd was down has no containers
// either, but it must be deployed again. The same applies if a network or volume of the stack without containers was
// removed.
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

	// Compose uses the first volume although it did not create it, and no longer uses the second one.
	adopted, obsolete := parked+"-adopted", parked+"_obsolete"

	for name, labels := range map[string]map[string]string{adopted: nil, obsolete: {api.ProjectLabel: parked, api.VolumeLabel: "obsolete"}} {
		if _, err := h.docker.VolumeCreate(h.ctx, client.VolumeCreateOptions{Name: name, Labels: labels}); err != nil {
			t.Fatalf("create volume %s: %v", name, err)
		}

		h.TrackVolume(name)
	}

	removeVolume := func(name string) {
		t.Helper()

		if _, err := h.docker.VolumeRemove(h.ctx, name, client.VolumeRemoveOptions{}); err != nil {
			t.Fatalf("remove volume %s: %v", name, err)
		}
	}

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

		removeVolume(obsolete)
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

	h.KillAndRestartDaemon(func() { removeVolume(adopted) })
	deploy()

	if _, err := h.docker.VolumeInspect(h.ctx, adopted, client.VolumeInspectOptions{}); err != nil {
		t.Fatalf("volume %s was not restored after the restart: %v", adopted, err)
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
