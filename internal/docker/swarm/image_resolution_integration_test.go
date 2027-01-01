package swarm

import (
	"context"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/docker/cli/cli/compose/convert"
	"github.com/google/go-containerregistry/pkg/registry"
	swarmTypes "github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/docker/options"
	"github.com/kimdre/doco-cd/internal/test"
)

// TestDeployServicesRegistryOutageIntegration redeploys an unchanged service
// while its registry is unreachable. The running task must stay, and a changed
// service must still roll out with the image that the node already has.
func TestDeployServicesRegistryOutageIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping swarm registry outage integration test in short mode")
	}

	dockerCli := getDockerCli(t)
	apiClient := dockerCli.Client()

	if !resolveTestSwarmMode(t, apiClient) {
		t.Skip("swarm mode is not enabled, skipping registry outage integration test")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	info, err := apiClient.Info(ctx, client.InfoOptions{})
	if err != nil {
		t.Fatalf("get Docker info: %v", err)
	}

	hostname, err := os.Hostname()
	if err != nil {
		t.Fatalf("get hostname: %v", err)
	}

	// The test registry listens on the loopback address of this host.
	if info.Info.Name != hostname {
		t.Skipf("Docker runs on %s instead of this host (%s), skipping registry outage integration test", info.Info.Name, hostname)
	}

	const source = "busybox:latest"

	server := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(server.Close)

	// Docker uses plain HTTP for registries on a loopback address.
	image := strings.TrimPrefix(server.URL, "http://") + "/app:1"
	namespace := convert.NewNamespace(test.ConvertTestName(t.Name()))
	serviceName := namespace.Scope("web")

	if _, err := apiClient.ImageInspect(ctx, source); err != nil {
		pull, err := apiClient.ImagePull(ctx, source, client.ImagePullOptions{})
		if err != nil {
			t.Fatalf("pull %s: %v", source, err)
		}

		if err = pull.Wait(ctx); err != nil {
			t.Fatalf("pull %s: %v", source, err)
		}
	}

	if _, err := apiClient.ImageTag(ctx, client.ImageTagOptions{Source: source, Target: image}); err != nil {
		t.Fatalf("tag %s: %v", image, err)
	}

	push, err := apiClient.ImagePush(ctx, image, client.ImagePushOptions{RegistryAuth: "e30="})
	if err != nil {
		t.Fatalf("push %s: %v", image, err)
	}

	if err = push.Wait(ctx); err != nil {
		t.Fatalf("push %s: %v", image, err)
	}

	// Nodes normally do not have the bare tag because Swarm pulls by digest.
	if _, err = apiClient.ImageRemove(ctx, image, client.ImageRemoveOptions{}); err != nil {
		t.Fatalf("remove %s: %v", image, err)
	}

	t.Cleanup(func() {
		_, _ = apiClient.ServiceRemove(context.Background(), serviceName, client.ServiceRemoveOptions{})
	})

	// deploy returns the image and the ID of the running task.
	deploy := func(env ...string) (string, string) {
		t.Helper()

		replicas := uint64(1)
		gracePeriod := time.Second
		spec := swarmTypes.ServiceSpec{
			Name:   serviceName,
			Labels: map[string]string{convert.LabelNamespace: namespace.Name(), convert.LabelImage: image},
			Mode:   swarmTypes.ServiceMode{Replicated: &swarmTypes.ReplicatedService{Replicas: &replicas}},
			TaskTemplate: swarmTypes.TaskSpec{ContainerSpec: &swarmTypes.ContainerSpec{
				Image: image, Command: []string{"sleep", "600"}, Env: env, StopGracePeriod: &gracePeriod,
			}, Placement: &swarmTypes.Placement{
				// Other nodes cannot reach the loopback address of this host.
				Constraints: []string{"node.id==" + info.Info.Swarm.NodeID},
			}},
		}

		_, err := deployServices(ctx, dockerCli, map[string]swarmTypes.ServiceSpec{"web": spec}, namespace,
			&options.Deploy{ResolveImage: ResolveImageAlways})
		if err != nil {
			t.Fatalf("deploy service %s: %v", serviceName, err)
		}

		inspect, err := apiClient.ServiceInspect(ctx, serviceName, client.ServiceInspectOptions{})
		if err != nil {
			t.Fatalf("inspect service %s: %v", serviceName, err)
		}

		waitCtx, waitCancel := context.WithTimeout(ctx, 45*time.Second)
		defer waitCancel()

		if err = waitOnService(waitCtx, dockerCli, inspect.Service.ID); err != nil {
			t.Fatalf("wait for service %s: %v", serviceName, err)
		}

		tasks, err := apiClient.TaskList(ctx, client.TaskListOptions{
			Filters: make(client.Filters).Add("service", serviceName).Add("desired-state", "running"),
		})
		if err != nil {
			t.Fatalf("list tasks of %s: %v", serviceName, err)
		}

		if len(tasks.Items) != 1 {
			t.Fatalf("service %s has %d tasks that should run, want 1", serviceName, len(tasks.Items))
		}

		return inspect.Service.Spec.TaskTemplate.ContainerSpec.Image, tasks.Items[0].ID
	}

	deployedImage, taskID := deploy()
	if !strings.Contains(deployedImage, "@sha256:") {
		t.Fatalf("deployed image %s has no digest", deployedImage)
	}

	server.Close()

	if gotImage, gotTask := deploy(); gotImage != deployedImage || gotTask != taskID {
		t.Fatalf("unchanged service runs %s in task %s, want %s in task %s", gotImage, gotTask, deployedImage, taskID)
	}

	if gotImage, gotTask := deploy("VERSION=2"); gotImage != deployedImage || gotTask == taskID {
		t.Fatalf("changed service runs %s in task %s, want %s in a new task", gotImage, gotTask, deployedImage)
	}
}
