package swarm

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/docker/cli/cli/compose/convert"
	composetypes "github.com/docker/cli/cli/compose/types"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
	"gotest.tools/v3/assert"
	"gotest.tools/v3/poll"

	"github.com/kimdre/doco-cd/internal/docker/options"
	"github.com/kimdre/doco-cd/internal/test"
)

func TestSwarmPrunePortReuseIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("requires a Swarm manager")
	}

	cli := getDockerCli(t)

	api := cli.Client()
	if !resolveTestSwarmMode(t, api) {
		t.Skip("requires a Swarm manager")
	}

	ctx := t.Context()
	ns := convert.NewNamespace(test.ConvertTestName(t.Name()))
	opts := &options.Deploy{Namespace: ns.Name(), Prune: true, ResolveImage: ResolveImageNever}
	spec := swarm.ServiceSpec{
		Name:   ns.Scope("old"),
		Labels: map[string]string{convert.LabelNamespace: ns.Name()},
		TaskTemplate: swarm.TaskSpec{
			ContainerSpec: &swarm.ContainerSpec{Image: "busybox:latest"},
		},
		Mode:         swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: new(uint64)}},
		EndpointSpec: &swarm.EndpointSpec{Ports: []swarm.PortConfig{{TargetPort: 80, Protocol: "tcp"}}},
	}
	old, err := api.ServiceCreate(ctx, client.ServiceCreateOptions{Spec: spec})
	assert.NilError(t, err)

	t.Cleanup(func() {
		_, _ = api.ServiceRemove(context.Background(), old.ID, client.ServiceRemoveOptions{})
	})

	missing := ns.Scope("missing")
	cfg := &composetypes.Config{
		Services: []composetypes.ServiceConfig{{Name: "new", Image: "busybox:latest"}},
		Networks: map[string]composetypes.NetworkConfig{"default": {Name: missing, External: composetypes.External{External: true}}},
	}
	assert.ErrorContains(t, deployCompose(ctx, cli, opts, cfg), "declared as external")

	cfg.Networks = nil
	cfg.Configs = map[string]composetypes.ConfigObjConfig{"missing": {File: filepath.Join(t.TempDir(), "missing")}}
	assert.Assert(t, deployCompose(ctx, cli, opts, cfg) != nil)

	var port uint32

	poll.WaitOn(t, func(poll.LogT) poll.Result {
		live, err := api.ServiceInspect(ctx, old.ID, client.ServiceInspectOptions{})
		if err != nil {
			return poll.Error(err)
		}

		if len(live.Service.Endpoint.Ports) == 0 || live.Service.Endpoint.Ports[0].PublishedPort == 0 {
			return poll.Continue("waiting for Swarm to assign a port")
		}

		port = live.Service.Endpoint.Ports[0].PublishedPort

		return poll.Success()
	}, poll.WithTimeout(10*time.Second))

	spec.Name = ns.Scope("new")
	spec.EndpointSpec.Ports[0].PublishedPort = port
	deployed, err := deployServices(ctx, cli, map[string]swarm.ServiceSpec{"new": spec}, ns, opts)
	assert.NilError(t, err)

	id := deployed[0].id

	t.Cleanup(func() {
		_, _ = api.ServiceRemove(context.Background(), id, client.ServiceRemoveOptions{})
	})

	services, err := GetStackServices(ctx, api, ns.Name())
	assert.NilError(t, err)
	assert.Equal(t, len(services), 1)
	assert.Equal(t, services[0].ID, id)
	assert.Equal(t, services[0].Spec.EndpointSpec.Ports[0].PublishedPort, port)
}

// FakeClient is a fake NetworkAPIClient.
type FakeClient struct {
	client.NetworkAPIClient
	NetworkInspectFunc func(ctx context.Context, networkID string, options client.NetworkInspectOptions) (client.NetworkInspectResult, error)
}

// NetworkInspect fakes inspecting a network.
func (c *FakeClient) NetworkInspect(ctx context.Context, networkID string, options client.NetworkInspectOptions) (client.NetworkInspectResult, error) {
	if c.NetworkInspectFunc != nil {
		return c.NetworkInspectFunc(ctx, networkID, options)
	}

	return client.NetworkInspectResult{}, nil
}

type notFoundError struct {
	error
}

func (notFoundError) NotFound() {}

func TestValidateExternalNetworks(t *testing.T) {
	t.Parallel()

	if !resolveTestSwarmMode(t, getDockerClient(t)) {
		t.Skip("Swarm mode not enabled, skipping test")
	}

	testCases := []struct {
		inspectResponse network.Inspect
		inspectError    error
		expectedMsg     string
		network         string
	}{
		{
			inspectError: notFoundError{},
			expectedMsg:  "could not be found. You need to create a swarm-scoped network",
		},
		{
			inspectError: errors.New("unexpected"),
			expectedMsg:  "unexpected",
		},
		{
			network:     "user",
			expectedMsg: "is not in the right scope",
		},
		{
			network:         "user",
			inspectResponse: network.Inspect{Network: network.Network{Scope: "swarm"}},
		},
	}

	for _, testcase := range testCases {
		c := &FakeClient{
			NetworkInspectFunc: func(_ context.Context, _ string, _ client.NetworkInspectOptions) (client.NetworkInspectResult, error) {
				return client.NetworkInspectResult{Network: testcase.inspectResponse}, testcase.inspectError
			},
		}
		networks := []string{testcase.network}

		err := validateExternalNetworks(context.Background(), c, networks)
		if testcase.expectedMsg == "" {
			assert.NilError(t, err)
		} else {
			assert.ErrorContains(t, err, testcase.expectedMsg)
		}
	}
}
