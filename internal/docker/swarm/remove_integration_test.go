package swarm

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/docker/cli/cli/command"
	"github.com/docker/cli/cli/compose/convert"
	swarmTypes "github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
	"gotest.tools/v3/assert"

	"github.com/kimdre/doco-cd/internal/docker/options"
	"github.com/kimdre/doco-cd/internal/test"
)

// TestRunRemoveAfterScaling verifies that a stack can be removed while Swarm still
// creates or stops its tasks. Swarm refuses to remove a network until the tasks of
// the removed services are marked for removal.
func TestRunRemoveAfterScaling(t *testing.T) {
	t.Parallel()

	dockerCLI := getDockerCli(t)
	apiClient := dockerCLI.Client()

	if !resolveTestSwarmMode(t, apiClient) {
		t.Skip("requires a Swarm manager")
	}

	// Swarm only refuses the removal in some attempts and when it is busy, so
	// change several stacks at the same time.
	for i := range 12 {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()

			testRunRemoveAfterScaling(t, dockerCLI)
		})
	}
}

func testRunRemoveAfterScaling(t *testing.T, dockerCLI command.Cli) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	apiClient := dockerCLI.Client()
	stack := test.ConvertTestName(t.Name())
	labels := map[string]string{convert.LabelNamespace: stack}

	t.Cleanup(func() {
		cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), time.Minute)
		defer cancelCleanup()

		if t.Failed() {
			_ = RunRemove(cleanupCtx, dockerCLI, options.Remove{Namespaces: []string{stack}, Detach: true})
		}

		// The node removes its part of the network after the containers stopped.
		for {
			networks, err := getStackNetworks(cleanupCtx, apiClient, stack)
			if err != nil {
				t.Error(err)

				return
			}

			if len(networks) == 0 {
				return
			}

			time.Sleep(100 * time.Millisecond)
		}
	})

	_, err := apiClient.NetworkCreate(ctx, stack+"_default", client.NetworkCreateOptions{Driver: "overlay", Labels: labels})
	assert.NilError(t, err)

	replicas, gracePeriod := uint64(0), time.Duration(0)
	_, err = apiClient.ServiceCreate(ctx, client.ServiceCreateOptions{Spec: swarmTypes.ServiceSpec{
		Annotations: swarmTypes.Annotations{Name: stack + "_app", Labels: labels},
		Mode:        swarmTypes.ServiceMode{Replicated: &swarmTypes.ReplicatedService{Replicas: &replicas}},
		TaskTemplate: swarmTypes.TaskSpec{
			ContainerSpec: &swarmTypes.ContainerSpec{
				Image: "busybox:latest", Command: []string{"sleep", "600"}, StopGracePeriod: &gracePeriod,
			},
			Networks: []swarmTypes.NetworkAttachmentConfig{{Target: stack + "_default"}},
		},
	}})
	assert.NilError(t, err)

	for _, count := range []uint64{1, 0, 1, 0, 1} {
		_, err = ScaleService(ctx, dockerCLI, stack+"_app", count, false, false)
		assert.NilError(t, err)
	}

	assert.NilError(t, RunRemove(ctx, dockerCLI, options.Remove{Namespaces: []string{stack}, Detach: true}))
}
