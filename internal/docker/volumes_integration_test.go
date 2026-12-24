package docker

import (
	"fmt"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/test"
)

// A volume can retain its project label after it is declared external.
func TestRemoveMismatchedRecreatableVolumes_PreservesSharedExternalVolume(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	if err := VerifySocketConnectionContext(ctx); err != nil {
		t.Skipf("Docker unavailable: %v", err)
	}

	stack := test.ComposeUp(ctx, t, test.WithYAML(`services:
  app:
    image: alpine:3.22
    command: ["sleep", "600"]
    network_mode: none
    stop_grace_period: 1s
    volumes: [data:/data]
volumes:
  data:
    driver_opts:
      type: tmpfs
      device: tmpfs
      o: size=2m
`))
	volumeName := stack.Name + "_data"
	appID := stack.ServiceContainerID(ctx, t, "app")

	vol, err := stack.Client.VolumeInspect(ctx, volumeName, client.VolumeInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}

	if vol.Volume.Labels[api.ProjectLabel] != stack.Name || vol.Volume.Options["type"] != "tmpfs" {
		t.Fatal("expected a project-labeled tmpfs volume")
	}

	// Keep the volume in use outside the project, even if the app is removed.
	reader := test.ComposeUp(ctx, t, test.WithName(stack.Name+"-reader"), test.WithYAML(fmt.Sprintf(`services:
  reader:
    image: alpine:3.22
    command: ["sleep", "600"]
    network_mode: none
    stop_grace_period: 1s
    volumes: [data:/data:ro]
volumes:
  data:
    external: true
    name: %s
`, volumeName)))
	if code, _ := stack.Exec(ctx, t, "app", []string{"touch", "/data/marker"}); code != 0 {
		t.Fatalf("writing marker failed with exit code %d", code)
	}

	// Reuse the original key for a new volume while keeping the old one external.
	project := &types.Project{Volumes: types.Volumes{
		"data": {Name: stack.Name + "_new-data"},
		"old":  {Name: volumeName, External: true},
	}}
	if err := removeMismatchedRecreatableVolumes(ctx, stack.Client, stack.Name, project); err != nil {
		t.Errorf("preparing external volume: %v", err)
	}

	app, err := stack.Client.ContainerInspect(ctx, appID, client.ContainerInspectOptions{})
	if err != nil {
		t.Errorf("inspecting original app container: %v", err)
	} else if app.Container.State == nil || !app.Container.State.Running {
		t.Error("original app container stopped")
	}

	if code, _ := reader.Exec(ctx, t, "reader", []string{"test", "-f", "/data/marker"}); code != 0 {
		t.Errorf("shared volume marker missing, exit code %d", code)
	}
}
