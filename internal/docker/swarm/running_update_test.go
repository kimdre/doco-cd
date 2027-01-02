package swarm

import (
	"context"
	"errors"
	"io"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/docker/cli/cli/compose/convert"
	"github.com/docker/cli/cli/compose/loader"
	composetypes "github.com/docker/cli/cli/compose/types"
	"github.com/moby/moby/api/types/network"
	swarmTypes "github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/common/types/clone"
	"github.com/kimdre/doco-cd/internal/docker/options"
	"github.com/kimdre/doco-cd/internal/test"
)

const (
	testDigestA = "@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testDigestB = "@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// runningUpdateClient keeps one service like Swarm does: an update replaces the previous spec,
// and a rollback swaps both specs.
type runningUpdateClient struct {
	client.APIClient
	service swarmTypes.Service
	// outOfSequence rejects this number of updates after a rollback.
	outOfSequence int
	// onRollback runs after a rollback.
	onRollback func(*swarmTypes.Service)
	updates    []string
}

func (c *runningUpdateClient) ServiceList(context.Context, client.ServiceListOptions) (client.ServiceListResult, error) {
	return client.ServiceListResult{Items: []swarmTypes.Service{*clone.New(&c.service)}}, nil
}

func (c *runningUpdateClient) ServiceInspect(context.Context, string, client.ServiceInspectOptions) (client.ServiceInspectResult, error) {
	return client.ServiceInspectResult{Service: *clone.New(&c.service)}, nil
}

func (c *runningUpdateClient) NetworkInspect(_ context.Context, name string, _ client.NetworkInspectOptions) (client.NetworkInspectResult, error) {
	return client.NetworkInspectResult{Network: network.Inspect{Network: network.Network{ID: "id-" + name}}}, nil
}

func (c *runningUpdateClient) ServiceUpdate(_ context.Context, _ string, opts client.ServiceUpdateOptions) (client.ServiceUpdateResult, error) {
	if opts.Version != c.service.Version {
		return client.ServiceUpdateResult{}, errors.New("unexpected service version")
	}

	if opts.Rollback == "previous" {
		c.updates = append(c.updates, "rollback")
		spec := c.service.Spec
		c.service.Spec, c.service.PreviousSpec = *c.service.PreviousSpec, &spec
		c.service.UpdateStatus = &swarmTypes.UpdateStatus{State: swarmTypes.UpdateStateRollbackStarted}
		c.service.Version.Index++

		if c.onRollback != nil {
			c.onRollback(&c.service)
		}

		return client.ServiceUpdateResult{}, nil
	}

	if c.outOfSequence > 0 && c.service.UpdateStatus.State == swarmTypes.UpdateStateRollbackStarted {
		c.outOfSequence--
		c.service.Version.Index++

		return client.ServiceUpdateResult{}, errors.New("rpc error: update out of sequence")
	}

	c.updates = append(c.updates, "update")
	previous := c.service.Spec
	c.service.PreviousSpec, c.service.Spec, c.service.UpdateStatus = &previous, opts.Spec, nil
	c.service.Version.Index++

	return client.ServiceUpdateResult{}, nil
}

func (c *runningUpdateClient) TaskList(ctx context.Context, _ client.TaskListOptions) (client.TaskListResult, error) {
	return client.TaskListResult{}, ctx.Err()
}

func (c *runningUpdateClient) NodeList(context.Context, client.NodeListOptions) (client.NodeListResult, error) {
	return client.NodeListResult{}, nil
}

func runningUpdateSpec(revision, image string) swarmTypes.ServiceSpec {
	return swarmTypes.ServiceSpec{
		Name:   "stack_web",
		Labels: map[string]string{"revision": revision, convert.LabelImage: image},
		TaskTemplate: swarmTypes.TaskSpec{
			ContainerSpec: &swarmTypes.ContainerSpec{Image: image},
			Networks:      []swarmTypes.NetworkAttachmentConfig{{Target: "id-stack_default"}},
		},
		Mode:         swarmTypes.ServiceMode{Replicated: &swarmTypes.ReplicatedService{Replicas: new(uint64(1))}},
		UpdateConfig: &swarmTypes.UpdateConfig{FailureAction: swarmTypes.UpdateFailureActionRollback, Order: swarmTypes.UpdateOrderStopFirst},
		EndpointSpec: &swarmTypes.EndpointSpec{Mode: swarmTypes.ResolutionModeVIP},
	}
}

func newRunningUpdateClient() *runningUpdateClient {
	return &runningUpdateClient{service: swarmTypes.Service{
		ID:           "web",
		Meta:         swarmTypes.Meta{Version: swarmTypes.Version{Index: 10}},
		Spec:         runningUpdateSpec("bad", "example:bad"),
		PreviousSpec: new(runningUpdateSpec("good", "example:good")),
		UpdateStatus: &swarmTypes.UpdateStatus{State: swarmTypes.UpdateStateUpdating},
	}}
}

func TestDeployServicesDuringRunningUpdate(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		image        string
		opts         options.Deploy
		change       func(*runningUpdateClient)
		wantUpdates  []string
		wantPrevious string
		wantPending  bool
		wantErr      error
	}{
		{name: "new version", image: "example:new", wantUpdates: []string{"rollback", "update"}, wantPrevious: "good"},
		{name: "same version", image: "example:bad", wantPrevious: "good", wantPending: true},
		{
			name: "pinned image while the running update has no digest", image: "example:bad" + testDigestA,
			wantUpdates: []string{"rollback", "update"}, wantPrevious: "good",
		},
		{
			name: "tag while the running update has a pinned image", image: "example:bad",
			change: func(c *runningUpdateClient) {
				c.service.Spec = runningUpdateSpec("bad", "example:bad"+testDigestA)
			},
			wantUpdates: []string{"rollback", "update"}, wantPrevious: "good",
		},
		{
			name: "same tag that Swarm resolved", image: "example:bad", wantPrevious: "good", wantPending: true,
			change: func(c *runningUpdateClient) {
				c.service.Spec.TaskTemplate.ContainerSpec.Image = "example:bad" + testDigestA
			},
		},
		{
			name: "same pinned image", image: "example:bad" + testDigestA, wantPrevious: "good", wantPending: true,
			change: func(c *runningUpdateClient) {
				c.service.Spec = runningUpdateSpec("bad", "example:bad"+testDigestA)
			},
		},
		{
			name: "rollback finishes before the new update", image: "example:new",
			change:      func(c *runningUpdateClient) { c.outOfSequence = 2 },
			wantUpdates: []string{"rollback", "update"}, wantPrevious: "good",
		},
		{
			name: "service changed after the rollback", image: "example:new",
			change: func(c *runningUpdateClient) {
				c.onRollback = func(s *swarmTypes.Service) { s.Spec = runningUpdateSpec("other", "example:other") }
			},
			wantUpdates: []string{"rollback"}, wantPrevious: "bad", wantErr: errServiceChanged,
		},
		{
			name: "finished update", image: "example:new",
			change:      func(c *runningUpdateClient) { c.service.UpdateStatus.State = swarmTypes.UpdateStateCompleted },
			wantUpdates: []string{"update"}, wantPrevious: "bad",
		},
		{
			name: "running update without rollback", image: "example:new",
			change: func(c *runningUpdateClient) {
				c.service.Spec.UpdateConfig.FailureAction = swarmTypes.UpdateFailureActionPause
			},
			wantUpdates: []string{"update"}, wantPrevious: "bad",
		},
		{
			name: "running restart", image: "example:new",
			change: func(c *runningUpdateClient) {
				c.service.PreviousSpec = clone.New(&c.service.Spec)
				c.service.Spec.TaskTemplate.ForceUpdate++
			},
			wantUpdates: []string{"update"}, wantPrevious: "bad",
		},
		{
			name: "own stack", image: "example:new", opts: options.Deploy{SelfService: "stack_doco-cd"},
			wantUpdates: []string{"update"}, wantPrevious: "bad",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			apiClient := newRunningUpdateClient()
			if tc.change != nil {
				tc.change(apiClient)
			}

			spec := runningUpdateSpec("new", tc.image)
			spec.TaskTemplate.Networks[0].Target = "stack_default"
			opts := tc.opts
			opts.ResolveImage = ResolveImageNever

			deployed, err := deployServices(t.Context(), testServiceIdentityCLI(apiClient, io.Discard, io.Discard),
				map[string]swarmTypes.ServiceSpec{"web": spec}, convert.NewNamespace("stack"), &opts)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("deployServices() error = %v, want %v", err, tc.wantErr)
			}

			if !slices.Equal(apiClient.updates, tc.wantUpdates) {
				t.Errorf("updates = %v, want %v", apiClient.updates, tc.wantUpdates)
			}

			if got := apiClient.service.PreviousSpec.Labels["revision"]; got != tc.wantPrevious {
				t.Errorf("rollback target = %q, want %q", got, tc.wantPrevious)
			}

			if tc.wantErr == nil && (len(deployed) != 1 || (deployed[0].pending != nil) != tc.wantPending) {
				t.Errorf("deployed = %+v, want pending = %v", deployed, tc.wantPending)
			}
		})
	}
}

// TestUpdateAfterRunningConcurrentChange changes the service while the deployment waits for the running update.
func TestUpdateAfterRunningConcurrentChange(t *testing.T) {
	t.Parallel()

	scale := func(spec *swarmTypes.ServiceSpec) { spec.Mode.Replicated.Replicas = new(uint64(5)) }

	for _, tc := range []struct {
		name             string
		change           func(*swarmTypes.ServiceSpec)
		preserveReplicas bool
		wantReplicas     uint64
		wantErr          error
	}{
		{name: "no change", change: func(*swarmTypes.ServiceSpec) {}, wantReplicas: 1},
		{name: "image", change: func(s *swarmTypes.ServiceSpec) { s.TaskTemplate.ContainerSpec.Image = "example:other" }, wantErr: errServiceChanged},
		{name: "service label", change: func(s *swarmTypes.ServiceSpec) { s.Labels["owner"] = "other" }, wantErr: errServiceChanged},
		{
			name: "published port", wantErr: errServiceChanged,
			change: func(s *swarmTypes.ServiceSpec) {
				s.EndpointSpec.Ports = []swarmTypes.PortConfig{{TargetPort: 80, PublishedPort: 8080}}
			},
		},
		{name: "update settings", change: func(s *swarmTypes.ServiceSpec) { s.UpdateConfig.Parallelism = 2 }, wantErr: errServiceChanged},
		{name: "replicas", change: scale, wantErr: errServiceChanged},
		{name: "preserved replicas", change: scale, preserveReplicas: true, wantReplicas: 5},
		{
			name: "preserved replicas and service label", preserveReplicas: true, wantErr: errServiceChanged,
			change: func(s *swarmTypes.ServiceSpec) {
				scale(s)
				s.Labels["owner"] = "other"
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			apiClient := newRunningUpdateClient()
			apiClient.service.Spec.TaskTemplate.Networks = nil
			cli := testServiceIdentityCLI(apiClient, io.Discard, io.Discard)

			spec := runningUpdateSpec("retry", "example:bad")
			spec.TaskTemplate.Networks = nil

			if tc.preserveReplicas {
				labels := map[string]string{PreserveReplicasLabel: "true"}
				apiClient.service.Spec.TaskTemplate.ContainerSpec.Labels = labels
				spec.TaskTemplate.ContainerSpec.Labels = labels
			}

			deployed, err := deployServices(t.Context(), cli, map[string]swarmTypes.ServiceSpec{"web": spec},
				convert.NewNamespace("stack"), &options.Deploy{ResolveImage: ResolveImageNever})
			if err != nil {
				t.Fatal(err)
			}

			if len(deployed) != 1 || deployed[0].pending == nil {
				t.Fatalf("deployed = %+v, want a pending update", deployed)
			}

			tc.change(&apiClient.service.Spec)
			apiClient.service.UpdateStatus.State = swarmTypes.UpdateStateCompleted
			apiClient.service.Version.Index++
			before := clone.New(&apiClient.service.Spec)

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			if err = updateAfterRunning(ctx, cli, deployed[0]); !errors.Is(err, tc.wantErr) {
				t.Fatalf("updateAfterRunning() error = %v, want %v", err, tc.wantErr)
			}

			got := apiClient.service.Spec

			if tc.wantErr != nil {
				if !reflect.DeepEqual(got, *before) {
					t.Errorf("service spec = %+v, want the concurrent change %+v", got, *before)
				}

				return
			}

			if got.Labels["revision"] != "retry" || *got.Mode.Replicated.Replicas != tc.wantReplicas {
				t.Errorf("revision = %q, replicas = %d, want retry and %d", got.Labels["revision"], *got.Mode.Replicated.Replicas, tc.wantReplicas)
			}
		})
	}
}

// TestSameServiceVersionIntegration compares a converted Compose service with the one that Docker stored.
func TestSameServiceVersionIntegration(t *testing.T) {
	t.Parallel()

	if testing.Short() {
		t.Skip("skipping swarm service comparison integration test in short mode")
	}

	dockerCli := getDockerCli(t)
	apiClient := dockerCli.Client()

	if !resolveTestSwarmMode(t, apiClient) {
		t.Skip("swarm mode is not enabled, skipping service comparison integration test")
	}

	data, err := loader.ParseYAML([]byte(`
version: "3.13"
services:
  web:
    image: busybox:latest
    command: ["sleep", "600"]
    hostname: web
    init: true
    stop_grace_period: 1s
    environment: {B: "2", A: "1"}
    extra_hosts: ["db:10.0.0.1"]
    cap_add: [NET_ADMIN]
    sysctls: {net.core.somaxconn: 1024}
    ulimits: {nofile: 1024}
    ports: ["80", {target: 8080, mode: host}]
    networks: {front: {aliases: [www]}, back: {}}
    volumes: ["data:/data", "/tmp:/host:ro", {type: tmpfs, target: /cache}]
    configs: [{source: settings, target: /settings, mode: 0440}]
    secrets: [token]
    logging: {driver: json-file, options: {max-size: 1m}}
    healthcheck: {test: ["CMD", "true"], interval: 1s, retries: 2}
    deploy:
      replicas: 2
      labels: {revision: old}
      placement: {constraints: [node.role == manager], preferences: [{spread: node.labels.zone}]}
      resources: {limits: {memory: 64M, cpus: "0.5"}, reservations: {memory: 8M}}
      restart_policy: {condition: on-failure, delay: 1s, max_attempts: 3, window: 2s}
      update_config: {failure_action: rollback, monitor: 1s}
networks: {front: {}, back: {}}
volumes: {data: {}}
configs: {settings: {file: ./settings}}
secrets: {token: {file: ./token}}
`))
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := loader.Load(composetypes.ConfigDetails{WorkingDir: t.TempDir(), ConfigFiles: []composetypes.ConfigFile{{Config: data}}},
		func(o *loader.Options) { o.SkipValidation = false })
	if err != nil {
		t.Fatal(err)
	}

	stack := test.ConvertTestName(t.Name())
	opts := &options.Deploy{
		Namespace: stack, ResolveImage: ResolveImageNever, Detach: true,
		ConfigValues: map[string][]byte{"settings": []byte("a")}, SecretValues: map[string][]byte{"token": []byte("b")},
	}

	t.Cleanup(func() {
		if err := RunRemove(context.Background(), dockerCli, options.Remove{Namespaces: []string{stack}}); err != nil {
			t.Errorf("remove stack: %v", err)
		}
	})

	if err = RunDeploy(t.Context(), dockerCli, opts, cfg); err != nil {
		t.Fatal(err)
	}

	services, err := GetStackServices(t.Context(), apiClient, stack)
	if err != nil || len(services) != 1 {
		t.Fatalf("services = %v, error = %v", services, err)
	}

	for _, tc := range []struct {
		name   string
		change func(*composetypes.ServiceConfig)
		want   bool
	}{
		{name: "unchanged", change: func(*composetypes.ServiceConfig) {}, want: true},
		{name: "labels", change: func(s *composetypes.ServiceConfig) { s.Deploy.Labels = composetypes.Labels{"revision": "new"} }, want: true},
		{name: "command", change: func(s *composetypes.ServiceConfig) { s.Command = []string{"sleep", "601"} }},
		{name: "replicas", change: func(s *composetypes.ServiceConfig) { s.Deploy.Replicas = new(uint64(1)) }},
		{name: "ports", change: func(s *composetypes.ServiceConfig) { s.Ports = s.Ports[:1] }},
		{name: "update order", change: func(s *composetypes.ServiceConfig) {
			updateConfig := *s.Deploy.UpdateConfig
			updateConfig.Order = "start-first"
			s.Deploy.UpdateConfig = &updateConfig
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := *cfg
			changed.Services = slices.Clone(cfg.Services)
			tc.change(&changed.Services[0])

			specs, err := convert.Services(t.Context(), convert.NewNamespace(stack), &changed, apiClient)
			if err != nil {
				t.Fatal(err)
			}

			got, err := sameServiceVersion(t.Context(), apiClient, specs["web"], services[0].Spec)
			if err != nil {
				t.Fatal(err)
			}

			if got != tc.want {
				t.Errorf("sameServiceVersion() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestSameServiceVersionImage covers images whose digest the deployment resolved before the comparison.
func TestSameServiceVersionImage(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, desired, live string
		want                bool
	}{
		{name: "same digest", desired: "example:1" + testDigestA, live: "example:1" + testDigestA, want: true},
		{name: "new digest of the same tag", desired: "example:1" + testDigestA, live: "example:1" + testDigestB},
		{name: "digest and unresolved tag", desired: "example:1" + testDigestA, live: "example:1"},
		{name: "unresolved tag and digest", desired: "example:1", live: "example:1" + testDigestB, want: true},
		{name: "other tag", desired: "example:1", live: "example:2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			desired, live := runningUpdateSpec("new", "example:1"), runningUpdateSpec("bad", "example:1")
			desired.TaskTemplate.ContainerSpec.Image, desired.TaskTemplate.Networks = tc.desired, nil
			live.TaskTemplate.ContainerSpec.Image, live.TaskTemplate.Networks = tc.live, nil

			got, err := sameServiceVersion(t.Context(), newRunningUpdateClient(), desired, live)
			if err != nil {
				t.Fatal(err)
			}

			if got != tc.want {
				t.Errorf("sameServiceVersion() = %v, want %v", got, tc.want)
			}
		})
	}
}
