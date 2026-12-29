//go:build e2e

package e2e

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/controlplane"
	"github.com/kimdre/doco-cd/internal/docker"
)

// TestReconciliationReconnect verifies that doco-cd restores a service that was removed while it had no
// connection to the Docker daemon. The daemon restarts afterwards, so it cannot replay the event.
func TestReconciliationReconnect(t *testing.T) {
	t.Parallel()

	const stack = "e2e-reconciliation-reconnect"

	h := NewHarness(t, "reconciliation-reconnect")
	h.EnableRemoteContext()
	h.EnableAPI("reconciliation-reconnect-test-key")
	// The poll does not run on its own, so only reconciliation can restore the service.
	h.SetPollDocument(fmt.Sprintf("- url: http://gitserver/%s.git\n  reference: refs/heads/main\n  schedule: \"@yearly\"\n", h.scenario))
	h.Start()

	run := h.WaitForRun(3*time.Minute, "completed deployment", deploymentPauseTrigger(h))
	if run.Status == controlplane.RunStatusFailed {
		t.Fatalf("deployment run = %#v, want no failure", run)
	}

	h.WaitForLog("reconciliation event listeners ready", time.Minute)

	remoteID := h.remoteDaemon.GetContainerID()

	// The published port changes with each restart, so the test talks to the daemon from inside its container.
	remoteCLI := func(args ...string) (string, error) {
		output, err := docker.ExecContext(h.ctx, h.docker, remoteID, append([]string{"docker", "-H", "tcp://127.0.0.1:2375"}, args...)...)

		return strings.TrimSpace(output), err
	}

	waitService := func(service string) string {
		t.Helper()

		var id string

		h.WaitFor(3*time.Minute, service+" container on the remote daemon", func() bool {
			output, err := remoteCLI("ps", "-q", "--no-trunc", "--filter", "label=com.docker.compose.project="+stack,
				"--filter", "label=com.docker.compose.service="+service)
			id = output

			return err == nil && id != ""
		})

		return id
	}

	removedID, siblingID := waitService("app"), waitService("sibling")

	timeout := 20
	if _, err := h.docker.ContainerStop(h.ctx, remoteID, client.ContainerStopOptions{Timeout: &timeout}); err != nil {
		t.Fatalf("stop the remote daemon: %v", err)
	}

	if _, err := h.docker.NetworkDisconnect(h.ctx, h.net.Name, client.NetworkDisconnectOptions{Container: remoteID}); err != nil {
		t.Fatalf("disconnect the remote daemon: %v", err)
	}

	if _, err := h.docker.ContainerStart(h.ctx, remoteID, client.ContainerStartOptions{}); err != nil {
		t.Fatalf("start the remote daemon: %v", err)
	}

	waitService("app")

	if output, err := remoteCLI("rm", "-f", removedID); err != nil {
		t.Fatalf("remove the app container: %v: %s", err, output)
	}

	if _, err := h.docker.ContainerRestart(h.ctx, remoteID, client.ContainerRestartOptions{Timeout: &timeout}); err != nil {
		t.Fatalf("restart the remote daemon: %v", err)
	}

	if _, err := h.docker.NetworkConnect(h.ctx, h.net.Name, client.NetworkConnectOptions{
		Container:      remoteID,
		EndpointConfig: &network.EndpointSettings{Aliases: []string{"remote-docker"}},
	}); err != nil {
		t.Fatalf("connect the remote daemon: %v", err)
	}

	if id := waitService("app"); id == removedID {
		t.Fatal("the app container was not removed")
	}

	if id := waitService("sibling"); id != siblingID {
		t.Fatalf("sibling container = %s, want unchanged %s", id, siblingID)
	}
}
