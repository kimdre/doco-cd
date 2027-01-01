package swarm

import (
	"context"
	"io"
	"slices"
	"testing"

	"github.com/docker/cli/cli/compose/convert"
	swarmTypes "github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/docker/options"
)

type keepServicesClient struct {
	client.APIClient
	services         []swarmTypes.Service
	updated, removed []string
}

func (c *keepServicesClient) ServiceList(context.Context, client.ServiceListOptions) (client.ServiceListResult, error) {
	return client.ServiceListResult{Items: c.services}, nil
}

func (c *keepServicesClient) ServiceUpdate(_ context.Context, id string, _ client.ServiceUpdateOptions) (client.ServiceUpdateResult, error) {
	c.updated = append(c.updated, id)

	return client.ServiceUpdateResult{}, nil
}

func (c *keepServicesClient) ServiceRemove(_ context.Context, id string, _ client.ServiceRemoveOptions) (client.ServiceRemoveResult, error) {
	c.removed = append(c.removed, id)

	return client.ServiceRemoveResult{}, nil
}

func TestDeployServicesKeepServices(t *testing.T) {
	t.Parallel()

	spec := func(name string) swarmTypes.ServiceSpec {
		return swarmTypes.ServiceSpec{
			Name:         "stack_" + name,
			TaskTemplate: swarmTypes.TaskSpec{ContainerSpec: &swarmTypes.ContainerSpec{Image: "example:latest"}},
		}
	}

	apiClient := &keepServicesClient{}
	for _, name := range []string{"api", "kept", "kept-orphan", "orphan"} {
		apiClient.services = append(apiClient.services, swarmTypes.Service{ID: name, Spec: spec(name)})
	}

	services := map[string]swarmTypes.ServiceSpec{"api": spec("api"), "kept": spec("kept")}
	opts := &options.Deploy{ResolveImage: ResolveImageNever, Prune: true, KeepServices: []string{"kept", "kept-orphan"}}

	deployed, err := deployServices(t.Context(), testServiceIdentityCLI(apiClient, io.Discard, io.Discard), services, convert.NewNamespace("stack"), opts)
	if err != nil {
		t.Fatal(err)
	}

	if len(deployed) != 1 || deployed[0].id != "api" {
		t.Errorf("deployed services = %v, want only api", deployed)
	}

	if !slices.Equal(apiClient.updated, []string{"api"}) {
		t.Errorf("updated services = %v, want only api", apiClient.updated)
	}

	if !slices.Equal(apiClient.removed, []string{"orphan"}) {
		t.Errorf("removed services = %v, want only orphan", apiClient.removed)
	}
}
