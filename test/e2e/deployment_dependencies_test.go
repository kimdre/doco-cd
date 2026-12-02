//go:build e2e

package e2e

import (
	"slices"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/controlplane"
	"github.com/kimdre/doco-cd/internal/docker"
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
	h.SetPreCommitHook(func() {
		h.RepoPush("e2e: seed the web branch")
		h.RepoCheckout("web", true)
		h.RepoCheckout("main", false)
		h.ReplaceInWorktree(".doco-cd.yml", "working_dir: web", "working_dir: web\nreference: refs/heads/web")
	})
	h.Start()

	h.WaitFor(3*time.Minute, "both stacks deployed", func() bool {
		return h.ComposeContainerID(dbStack, "db") != "" && h.ComposeContainerID(webStack, "web") != "" &&
			h.ComposeContainerID(webStack, "worker") != ""
	})

	dbStarted := containerStartedAt(t, h, h.ComposeContainerID(dbStack, "db"))
	webID := h.ComposeContainerID(webStack, "web")
	workerID := h.ComposeContainerID(webStack, "worker")
	deployedCommit := dependencyContainerRevision(t, h, webID, "1")

	webStarted := containerStartedAt(t, h, webID)
	if webStarted.Sub(dbStarted) < minDelay {
		t.Fatalf("web started %s after db, want at least %s (web must wait for the db deployment)",
			webStarted.Sub(dbStarted), minDelay)
	}

	h.WaitForLog("reconciliation event listeners ready", 2*time.Minute)

	// Advance web independently of main, then break the db hook.
	logMark := h.LogMark()

	h.RepoCheckout("web", false)
	h.ReplaceInWorktree("web/compose.yaml", `REVISION: "1"`, `REVISION: "2"`)
	blockedCommit := h.RepoPush("change web").String()
	h.RepoCheckout("main", false)
	h.ReplaceInWorktree(".doco-cd.yml", `HOOK_EXIT: "0"`, `HOOK_EXIT: "1"`)
	h.ReplaceInWorktree("db/compose.yaml", "sleep 8", "sleep 30")
	h.RepoPush("break db")

	const pollBody = `[{"url":"http://gitserver/deployment-dependencies.git","reference":"refs/heads/main"}]`

	runID := h.TriggerPollAsync(pollBody)

	h.WaitForLogLineAfter(logMark, 2*time.Minute, "waiting for dependencies", `"job_id":"`+runID+`"`)

	recoveredWorker := restoreDependencyContainer(t, h, webStack, "worker", workerID)
	if got := dependencyContainerRevision(t, h, recoveredWorker, "1"); got != deployedCommit {
		t.Fatalf("worker restored at %s while waiting, want %s", got, deployedCommit)
	}

	run := h.WaitForRun(3*time.Minute, "database deployment fails", runID)
	if run.Status != controlplane.RunStatusFailed {
		t.Fatalf("run status = %s, want failed", run.Status)
	}

	if got := h.ComposeContainerID(webStack, "web"); got != webID {
		t.Fatalf("web container changed while its dependency failed: got %q, want %q", got, webID)
	}

	h.WaitForLogLineAfter(logMark, 2*time.Minute, "reconciliation event listeners ready", `"job_id":"`+runID+`"`)

	// The replacement listener must also restore the deployed commit.
	recoveredWeb := restoreDependencyContainer(t, h, webStack, "web", webID)
	if got := dependencyContainerRevision(t, h, recoveredWeb, "1"); got != deployedCommit {
		t.Fatalf("web restored at %s after failure, want %s", got, deployedCommit)
	}

	h.ReplaceInWorktree(".doco-cd.yml", `HOOK_EXIT: "1"`, `HOOK_EXIT: "0"`)
	h.ReplaceInWorktree("db/compose.yaml", "sleep 30", "sleep 0")
	h.RepoPush("fix db")
	runID = h.TriggerPollAsync(pollBody)

	run = h.WaitForRun(3*time.Minute, "database deployment succeeds", runID)
	if run.Status != controlplane.RunStatusSucceeded {
		t.Fatalf("run status = %s, want succeeded", run.Status)
	}

	if got := dependencyContainerRevision(t, h, h.ComposeContainerID(webStack, "web"), "2"); got != blockedCommit {
		t.Fatalf("web deployed at %s after prerequisite recovered, want %s", got, blockedCommit)
	}
}

func restoreDependencyContainer(t *testing.T, h *Harness, stack, service, oldID string) string {
	t.Helper()

	if _, err := h.docker.ContainerRemove(h.ctx, oldID, client.ContainerRemoveOptions{Force: true}); err != nil {
		t.Fatalf("remove %s container: %v", service, err)
	}

	var id string

	h.WaitFor(2*time.Minute, service+" container restored", func() bool {
		id = h.ComposeContainerID(stack, service)
		return id != "" && id != oldID
	})

	return id
}

func dependencyContainerRevision(t *testing.T, h *Harness, containerID, wantEnvRevision string) string {
	t.Helper()

	result, err := h.docker.ContainerInspect(h.ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatalf("inspect container: %v", err)
	}

	cfg := result.Container.Config
	if cfg == nil || !slices.Contains(cfg.Env, "REVISION="+wantEnvRevision) {
		t.Fatalf("container %s does not have REVISION=%s", containerID, wantEnvRevision)
	}

	revision := cfg.Labels[docker.DocoCDLabels.Deployment.CommitSHA]
	if revision == "" {
		t.Fatal("container is missing the deployed commit label")
	}

	return revision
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
