//go:build e2e

package e2e

import (
	"fmt"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/controlplane"
)

// TestReconciliationRestartCompose verifies that a restarted doco-cd restores Compose stacks that were
// stopped while doco-cd was down, that it reacts to new events, and that it does not restore an
// outdated revision of a single service that was removed while doco-cd was down. No poll runs after the restart,
// and the source has a newer revision that must not be deployed.
func TestReconciliationRestartCompose(t *testing.T) {
	requireStandaloneSuite(t)
	t.Parallel()

	h := NewHarness(t, "reconciliation-restart-compose")

	testReconciliationRestart(t, h, func(stack, service string) string {
		return h.ComposeContainerID(stack, service)
	}, func(stack string) error {
		_, err := h.docker.ContainerRemove(h.ctx, h.ComposeContainerID(stack, "app"), client.ContainerRemoveOptions{Force: true})

		return err
	}, func(stack string) {
		for _, service := range []string{"app", "sibling"} {
			timeout := 0
			if _, err := h.docker.ContainerStop(h.ctx, h.ComposeContainerID(stack, service), client.ContainerStopOptions{Timeout: &timeout}); err != nil {
				t.Fatalf("stop %s of %s: %v", service, stack, err)
			}
		}
	})
}

// TestReconciliationRestartSwarm verifies that a restarted doco-cd restores a removed Swarm service in a
// remote Docker context.
func TestReconciliationRestartSwarm(t *testing.T) {
	t.Parallel()

	h := NewHarness(t, "reconciliation-restart-swarm")
	h.EnableRemoteSwarmContext()

	testReconciliationRestart(t, h, func(stack, service string) string {
		return h.containerID(h.remoteDocker, true, stack, service)
	}, func(stack string) error {
		_, err := h.remoteDocker.ServiceRemove(h.ctx, stack+"_app", client.ServiceRemoveOptions{})

		return err
	}, nil)
}

// testReconciliationRestart restarts doco-cd and then removes the app service of an active and of a paused
// stack. It then removes the services again while doco-cd is down. Swarm restores them after the restart.
// Compose waits for the next deployment.
// stopWhileDown is optional and runs for each stack when no daemon is running.
func testReconciliationRestart(t *testing.T, h *Harness, containerID func(stack, service string) string,
	removeApp func(stack string) error, stopWhileDown func(stack string),
) {
	t.Helper()

	stack := "e2e-" + h.scenario
	stacks := []string{stack, stack + "-paused"}

	h.EnableAPI("reconciliation-restart-test-key")
	// The poll does not run on its own, like in a setup that only uses webhooks.
	h.SetPollDocument(fmt.Sprintf("- url: http://gitserver/%s.git\n  reference: refs/heads/main\n  schedule: \"@yearly\"\n", h.scenario))
	h.Start()

	dockerClient := h.docker
	if h.remoteDocker != nil {
		dockerClient = h.remoteDocker
	}

	// waitVersion waits for a running app container that is not oldID. It must have the given version.
	waitVersion := func(stack, oldID, want string) string {
		t.Helper()

		var id string

		h.WaitFor(3*time.Minute, stack+" app container", func() bool {
			id = containerID(stack, "app")

			return id != "" && id != oldID && h.containerRunning(dockerClient, id)
		})

		result, err := dockerClient.ContainerInspect(h.ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatalf("inspect app container of %s: %v", stack, err)
		}

		if version := deploymentPauseVersion(result.Container.Config.Env); version != want {
			t.Fatalf("%s runs version %q, want the deployed version %s", stack, version, want)
		}

		return id
	}

	waitDeployed := func(stack, oldID string) string {
		t.Helper()

		return waitVersion(stack, oldID, "1")
	}

	deploy := func() {
		t.Helper()

		run := h.WaitForRun(3*time.Minute, "completed deployment", deploymentPauseTrigger(h))
		if run.Status == controlplane.RunStatusFailed {
			t.Fatalf("deployment run = %#v, want no failure", run)
		}
	}

	deploy()

	for _, name := range stacks {
		waitDeployed(name, "")
	}

	h.ReplaceInWorktree(".doco-cd.yml", "pause: false", "pause: true")
	h.ReplaceInWorktree("paused/compose.yaml", `VERSION: "1"`, `VERSION: "2"`)
	h.RepoPush("pause the second stack and update it")
	deploy()

	h.ReplaceInWorktree("app/compose.yaml", `VERSION: "1"`, `VERSION: "2"`)
	h.RepoPush("update that is not deployed")

	h.KillAndRestartDaemon(func() {
		if stopWhileDown == nil {
			return
		}

		for _, name := range stacks {
			stopWhileDown(name)
		}
	})

	// The new container has its own log, so this line is from the recovered job.
	h.WaitForLog("reconciliation event listeners ready", 2*time.Minute)

	for _, name := range stacks {
		waitDeployed(name, "")

		var removedID string

		// A replayed stop event can replace the container before it is removed here.
		h.WaitFor(time.Minute, name+" app removed", func() bool {
			removedID = containerID(name, "app")

			return removedID != "" && removeApp(name) == nil
		})

		waitDeployed(name, removedID)
	}

	if stopWhileDown != nil {
		h.WaitForLog("detected missing containers on startup", time.Second)
	}

	// Compose does not update the labels of the unchanged sibling, so they describe an older revision than this
	// deployment. Swarm updates the labels of all services.
	outdatedLabels := h.remoteDocker == nil
	if outdatedLabels {
		previousID := containerID(stack, "app")

		deploy()
		waitVersion(stack, previousID, "2")
	}

	// The other service keeps running, so only a comparison with the deployed revision finds the missing one.
	siblings, removed := make(map[string]string), make(map[string]string)

	for _, name := range stacks {
		siblings[name] = containerID(name, "sibling")
		removed[name] = containerID(name, "app")
	}

	h.KillAndRestartDaemon(func() {
		for _, name := range stacks {
			if err := removeApp(name); err != nil {
				t.Fatalf("remove app of %s: %v", name, err)
			}
		}

		// The new daemon requests events from a few seconds before its start. Without this wait,
		// it would see the removal and not need to compare the stack.
		time.Sleep(20 * time.Second)
	})

	if outdatedLabels {
		// Restoring the revision in the labels would downgrade the app service to version 1.
		for _, name := range stacks {
			h.WaitForLogLineAfter(0, time.Minute, "waiting for the next deployment to restore them", `"stack":"`+name+`"`)

			if id := containerID(name, "app"); id != "" {
				t.Fatalf("app container of %s = %s, want none before the next deployment", name, id)
			}
		}

		deploy()
		waitVersion(stack, removed[stack], "2")
	} else {
		for _, name := range stacks {
			waitDeployed(name, removed[name])
		}
	}

	for _, name := range stacks {
		if id := containerID(name, "sibling"); id != siblings[name] {
			t.Fatalf("sibling container of %s = %s, want unchanged %s", name, id, siblings[name])
		}
	}
}
