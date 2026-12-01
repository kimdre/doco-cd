//go:build e2e

package e2e

import (
	"slices"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/controlplane"
)

// TestDeploymentDependencies verifies depends_on between entries of one deploy config file.
// The web deployment must start only after the db deployment finished, and a failed db
// deployment must block the web deployment.
func TestDeploymentDependencies(t *testing.T) {
	requireStandaloneSuite(t)
	t.Parallel()

	const (
		dbStack  = "e2e-depends-db"
		webStack = "e2e-depends-web"
		// The db post_start hook sleeps 8 seconds. The margin allows for clock and inspect jitter.
		minDelay = 6 * time.Second
	)

	h := NewHarness(t, "deployment-dependencies")
	h.EnableAPI("deployment-dependencies-test-key")
	h.SetPollInterval(24 * time.Hour)
	h.Start()

	h.WaitFor(3*time.Minute, "both stacks deployed", func() bool {
		return h.ComposeContainerID(dbStack, "db") != "" && h.ComposeContainerID(webStack, "web") != ""
	})

	dbStarted := containerStartedAt(t, h, h.ComposeContainerID(dbStack, "db"))
	webID := h.ComposeContainerID(webStack, "web")

	webStarted := containerStartedAt(t, h, webID)
	if webStarted.Sub(dbStarted) < minDelay {
		t.Fatalf("web started %s after db, want at least %s (web must wait for the db deployment)",
			webStarted.Sub(dbStarted), minDelay)
	}

	h.WaitForLog("reconciliation event listeners ready", 2*time.Minute)

	// Break the db hook and change web. The web deployment must not start.
	logMark := h.LogMark()

	h.ReplaceInWorktree(".doco-cd.yml", `HOOK_EXIT: "0"`, `HOOK_EXIT: "1"`)
	h.ReplaceInWorktree("web/compose.yaml", `REVISION: "1"`, `REVISION: "2"`)
	h.RepoPush("break db and change web")

	const pollBody = `[{"url":"http://gitserver/deployment-dependencies.git","reference":"refs/heads/main"}]`

	runID := h.TriggerPollAsync(pollBody)

	run := h.WaitForRun(3*time.Minute, "database deployment fails", runID)
	if run.Status != controlplane.RunStatusFailed {
		t.Fatalf("run status = %s, want failed", run.Status)
	}

	if got := h.ComposeContainerID(webStack, "web"); got != webID {
		t.Fatalf("web container changed while its dependency failed: got %q, want %q", got, webID)
	}

	h.WaitForLogLineAfter(logMark, 2*time.Minute, "reconciliation event listeners ready", `"job_id":"`+runID+`"`)

	// Remove web to check that recovery restores revision 1, not the blocked revision 2.
	if _, err := h.docker.ContainerRemove(h.ctx, webID, client.ContainerRemoveOptions{Force: true}); err != nil {
		t.Fatalf("remove web container: %v", err)
	}

	var recoveredID string

	h.WaitFor(2*time.Minute, "web container restored", func() bool {
		recoveredID = h.ComposeContainerID(webStack, "web")
		return recoveredID != "" && recoveredID != webID
	})

	recovered, err := h.docker.ContainerInspect(h.ctx, recoveredID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatalf("inspect recovered web container: %v", err)
	}

	if recovered.Container.Config == nil || !slices.Contains(recovered.Container.Config.Env, "REVISION=1") {
		t.Fatal("reconciliation did not restore web revision 1")
	}
}

func containerStartedAt(t *testing.T, h *Harness, containerID string) time.Time {
	t.Helper()

	if containerID == "" {
		t.Fatal("container is not running")
	}

	result, err := h.docker.ContainerInspect(h.ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatalf("inspect %s: %v", containerID, err)
	}

	started, err := time.Parse(time.RFC3339Nano, result.Container.State.StartedAt)
	if err != nil {
		t.Fatalf("parse StartedAt of %s: %v", containerID, err)
	}

	return started
}
