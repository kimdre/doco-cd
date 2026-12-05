package selfupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/common/lifecycle"
	"github.com/kimdre/doco-cd/internal/common/types/clone"
)

type swarmConfigClient struct {
	client.APIClient
	mu     sync.Mutex
	config *swarm.Config
}

func (c *swarmConfigClient) ConfigCreate(_ context.Context, opts client.ConfigCreateOptions) (client.ConfigCreateResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.config != nil {
		return client.ConfigCreateResult{}, errdefs.ErrConflict
	}

	c.config = &swarm.Config{ID: "config-id", Spec: *clone.New(&opts.Spec)}
	c.config.Version.Index = 10

	return client.ConfigCreateResult{ID: c.config.ID}, nil
}

func (c *swarmConfigClient) ConfigInspect(_ context.Context, id string, _ client.ConfigInspectOptions) (client.ConfigInspectResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.config == nil || (id != c.config.ID && id != c.config.Spec.Name) {
		return client.ConfigInspectResult{}, errdefs.ErrNotFound
	}

	return client.ConfigInspectResult{Config: *clone.New(c.config)}, nil
}

func (c *swarmConfigClient) ConfigUpdate(_ context.Context, id string, opts client.ConfigUpdateOptions) (client.ConfigUpdateResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.config == nil || c.config.ID != id {
		return client.ConfigUpdateResult{}, errdefs.ErrNotFound
	}

	if c.config.Version != opts.Version {
		return client.ConfigUpdateResult{}, errdefs.ErrConflict
	}

	if string(opts.Spec.Data) != string(c.config.Spec.Data) || opts.Spec.Name != c.config.Spec.Name {
		return client.ConfigUpdateResult{}, errors.New("only labels can change")
	}

	c.config.Spec = *clone.New(&opts.Spec)
	c.config.Version.Index += 7

	return client.ConfigUpdateResult{}, nil
}

func (c *swarmConfigClient) ConfigRemove(_ context.Context, id string, _ client.ConfigRemoveOptions) (client.ConfigRemoveResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.config == nil || c.config.ID != id {
		return client.ConfigRemoveResult{}, errdefs.ErrNotFound
	}

	c.config = nil

	return client.ConfigRemoveResult{}, nil
}

func testSwarmHandover(t *testing.T) (SwarmHandover, swarm.Service, swarm.Task) {
	t.Helper()

	spec := swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: "busybox:latest", Command: []string{"sleep", "600"}}}

	hash, err := SwarmTaskSpecHash(spec)
	if err != nil {
		t.Fatal(err)
	}

	handover := SwarmHandover{
		Record:    Record{ID: "handover", Stack: "self", Deploy: DeployInfo{TimeoutSeconds: 60}},
		ServiceID: "service-id", PredecessorTaskID: "old-task", ServiceVersion: 5,
		TaskTemplateHash: hash, TaskTemplateHashVersion: SwarmTaskSpecHashVersion, DesiredImage: spec.ContainerSpec.Image,
	}
	service := swarm.Service{ID: handover.ServiceID, Spec: swarm.ServiceSpec{
		Name: "self_app", Labels: map[string]string{SwarmHandoverLabel: handover.Record.ID}, TaskTemplate: spec,
	}}
	service.Version.Index = 10
	task := swarm.Task{
		ID: "new-task", ServiceID: handover.ServiceID, Spec: *clone.New(&spec),
		DesiredState: swarm.TaskStateRunning, Status: swarm.TaskStatus{State: swarm.TaskStateRunning},
	}

	return handover, service, task
}

func TestSwarmHandoverPersistence(t *testing.T) {
	t.Parallel()

	apiClient := &swarmConfigClient{}
	handover, _, _ := testSwarmHandover(t)
	// #nosec G101: dummy URL credentials verify that reporting metadata is sanitized.
	handover.Record.Source.CommitStatus = &CommitStatusInfo{
		SourceURL: "https://user:do-not-persist@example.com/owner/repo.git?token=do-not-persist",
		CommitSHA: "original-sha", Context: "original-context", Summary: "original-summary",
	}
	originalURL := handover.Record.Source.CommitStatus.SourceURL

	if err := CreateSwarmHandover(t.Context(), apiClient, &handover); err != nil {
		t.Fatal(err)
	}

	if handover.Config.Spec.Labels[swarmStackNamespaceLabel] != "" {
		t.Fatal("handover config can be pruned with the stack")
	}

	if strings.Contains(string(handover.Config.Spec.Data), "do-not-persist") {
		t.Fatal("URL credentials were stored")
	}

	if originalURL == handover.Record.Source.CommitStatus.SourceURL {
		t.Fatal("reporting URL was not sanitized")
	}

	current, err := LoadSwarmHandover(t.Context(), apiClient, handover.ServiceID)
	if err != nil {
		t.Fatal(err)
	}

	if current.TaskTemplateHashVersion != SwarmTaskSpecHashVersion {
		t.Fatalf("hash version = %d, want %d", current.TaskTemplateHashVersion, SwarmTaskSpecHashVersion)
	}

	if current.Record.Strategy != StrategySwarm || current.Record.Source.CommitStatus.CommitSHA != "original-sha" ||
		current.Record.Source.CommitStatus.Context != "original-context" || current.Record.Source.CommitStatus.Summary != "original-summary" {
		t.Fatalf("reporting context changed: %+v", current.Record)
	}

	if err := CreateSwarmHandover(t.Context(), apiClient, &handover); !errdefs.IsConflict(err) {
		t.Fatalf("second handover = %v, want conflict", err)
	}

	cause := lifecycle.MarkTimedOut(errors.New("convergence timed out"))
	if err := ClaimSwarmHandover(t.Context(), apiClient, *current, "successor-task", cause); err != nil {
		t.Fatal(err)
	}

	if err := ClaimSwarmHandover(t.Context(), apiClient, *current, "another-task", nil); !errdefs.IsConflict(err) {
		t.Fatalf("stale claim = %v, want conflict", err)
	}

	claimed, err := LoadSwarmHandover(t.Context(), apiClient, handover.ServiceID)
	if err != nil {
		t.Fatal(err)
	}

	if claimed.OwnerTaskID != "successor-task" || claimed.Record.State != StateFinalising ||
		!claimed.Record.TimedOut || claimed.Record.Error != cause.Error() {
		t.Fatalf("claim was not durable: %+v", claimed)
	}

	if err := RemoveSwarmHandover(t.Context(), apiClient, *claimed); err != nil {
		t.Fatal(err)
	}

	if pending, err := LoadSwarmHandover(t.Context(), apiClient, handover.ServiceID); err != nil || pending != nil {
		t.Fatalf("removed handover = %v, %v", pending, err)
	}
}

func TestSwarmSuccessorCorrelation(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"success", "rollback", "paused", "superseded", "wrong task", "old image", "draining task", "changed spec", "resolved image", "changed pinned digest"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			handover, service, task := testSwarmHandover(t)
			wantUpdateErr := false
			wantMatch := name == "success" || name == "resolved image"

			switch name {
			case "rollback":
				service.UpdateStatus = &swarm.UpdateStatus{State: swarm.UpdateStateRollbackCompleted}
				wantUpdateErr = true
			case "paused":
				service.UpdateStatus = &swarm.UpdateStatus{State: swarm.UpdateStatePaused}
				wantUpdateErr = true
			case "superseded":
				service.Spec.Labels[SwarmHandoverLabel] = "another-handover"
				wantUpdateErr = true
			case "wrong task":
				task.ServiceID = "another-service"
			case "old image":
				task.Spec.ContainerSpec.Image = "busybox:old"
			case "draining task":
				task.DesiredState = swarm.TaskStateShutdown
			case "changed spec":
				service.Spec.TaskTemplate.ContainerSpec.Env = []string{"VALUE=changed"}
				wantUpdateErr = true
			case "resolved image":
				service.Spec.TaskTemplate.ContainerSpec.Image += "@sha256:" + strings.Repeat("a", 64)
				service.Spec.TaskTemplate.Placement = &swarm.Placement{Platforms: []swarm.Platform{{Architecture: "amd64", OS: "linux"}}}
				task.Spec = *clone.New(&service.Spec.TaskTemplate)
			case "changed pinned digest":
				handover.DesiredImage += "@sha256:" + strings.Repeat("a", 64)
				service.Spec.TaskTemplate.ContainerSpec.Image += "@sha256:" + strings.Repeat("b", 64)
				wantUpdateErr = true
			}

			if err := SwarmUpdateError(t.Context(), handover, service, nil); (err != nil) != wantUpdateErr {
				t.Fatalf("update error = %v, want error %v", err, wantUpdateErr)
			}

			if !wantUpdateErr {
				matches, err := SwarmTaskMatches(handover, service, task)
				if err != nil || matches != wantMatch {
					t.Fatalf("task matches = %v, %v, want %v", matches, err, wantMatch)
				}
			}
		})
	}
}

func TestSwarmHandoverRejectsInvalidData(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"malformed", "wrong identity", "unknown state"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			apiClient := &swarmConfigClient{}

			handover, _, _ := testSwarmHandover(t)
			if err := CreateSwarmHandover(t.Context(), apiClient, &handover); err != nil {
				t.Fatal(err)
			}

			switch name {
			case "malformed":
				apiClient.config.Spec.Data = []byte("{")
			case "wrong identity":
				apiClient.config.Spec.Labels[SwarmHandoverLabel] = "wrong"
			case "unknown state":
				apiClient.config.Spec.Labels[swarmStateLabel] = "unexpected"
			}

			if _, err := LoadSwarmHandover(t.Context(), apiClient, handover.ServiceID); err == nil {
				t.Fatal("invalid handover was accepted")
			}
		})
	}
}

func TestSwarmHandoverRemovesExactConfig(t *testing.T) {
	t.Parallel()

	apiClient := &swarmConfigClient{}

	handover, _, _ := testSwarmHandover(t)
	if err := CreateSwarmHandover(t.Context(), apiClient, &handover); err != nil {
		t.Fatal(err)
	}

	apiClient.config.ID = "new-config-id"
	if err := RemoveSwarmHandover(t.Context(), apiClient, handover); err != nil {
		t.Fatal(err)
	}

	if apiClient.config == nil {
		t.Fatal("cleanup removed a later handover")
	}
}

func TestSwarmHandoverJSONContainsNoTaskConfiguration(t *testing.T) {
	t.Parallel()

	handover, service, _ := testSwarmHandover(t)
	service.Spec.TaskTemplate.ContainerSpec.Env = []string{"PRIVATE_VALUE=do-not-persist"}

	hash, err := SwarmTaskSpecHash(service.Spec.TaskTemplate)
	if err != nil {
		t.Fatal(err)
	}

	handover.TaskTemplateHash = hash
	handover.Record.CreatedAt = time.Now()

	data, err := json.Marshal(handover)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(data), "do-not-persist") || strings.Contains(string(data), "PRIVATE_VALUE") {
		t.Fatal("task environment was stored instead of its fingerprint")
	}
}

// swarmRoundTripSpecs returns a desired specification and the same specification as Docker returns it.
func swarmRoundTripSpecs() (desired, stored swarm.TaskSpec) {
	delay := 10 * time.Second
	volumeOptions := &mount.VolumeOptions{Labels: map[string]string{"backup": "true"}}

	desired = swarm.TaskSpec{
		ContainerSpec: &swarm.ContainerSpec{
			Image: "busybox:latest", Command: []string{"sleep", "600"},
			Mounts: []mount.Mount{
				{Type: mount.TypeBind, Source: "/tmp", Target: "/host-tmp", BindOptions: &mount.BindOptions{}},
				{Source: "/srv", Target: "/srv", Consistency: mount.ConsistencyCached, BindOptions: &mount.BindOptions{CreateMountpoint: true}},
				{Type: mount.TypeBind, Source: "/opt", Target: "/opt", BindOptions: &mount.BindOptions{NonRecursive: true, ReadOnlyNonRecursive: true}},
				{Type: mount.TypeBind, Source: "/mnt", Target: "/mnt", BindOptions: &mount.BindOptions{Propagation: "RSHARED"}},
				{Type: mount.TypeVolume, Source: "data", Target: "/data", VolumeOptions: volumeOptions},
			},
		},
		RestartPolicy: &swarm.RestartPolicy{Delay: &delay},
		Networks: []swarm.NetworkAttachmentConfig{
			{Target: "self_default", Aliases: []string{"app"}},
			{Target: "proxy", DriverOpts: map[string]string{"mtu": "1400"}},
		},
	}

	stored = *clone.New(&desired)
	stored.ContainerSpec.Mounts = []mount.Mount{
		{Type: mount.TypeBind, Source: "/tmp", Target: "/host-tmp"},
		{Type: mount.TypeBind, Source: "/srv", Target: "/srv"},
		{Type: mount.TypeBind, Source: "/opt", Target: "/opt", BindOptions: &mount.BindOptions{Propagation: mount.PropagationRPrivate, NonRecursive: true}},
		{Type: mount.TypeBind, Source: "/mnt", Target: "/mnt", BindOptions: &mount.BindOptions{Propagation: mount.PropagationRShared}},
		{Type: mount.TypeVolume, Source: "data", Target: "/data", VolumeOptions: volumeOptions},
	}
	storedDelay := delay
	stored.RestartPolicy = &swarm.RestartPolicy{Condition: swarm.RestartPolicyConditionAny, Delay: &storedDelay, MaxAttempts: new(uint64)}
	stored.Networks[0].Target = "default-network-id"
	stored.Networks[1].Target = "proxy-network-id"

	return desired, stored
}

func swarmTestNetworks() map[string]network.Network {
	defaultNetwork := network.Network{ID: "default-network-id", Name: "self_default"}
	proxyNetwork := network.Network{ID: "proxy-network-id", Name: "proxy"}

	return map[string]network.Network{
		defaultNetwork.ID: defaultNetwork, defaultNetwork.Name: defaultNetwork,
		proxyNetwork.ID: proxyNetwork, proxyNetwork.Name: proxyNetwork,
	}
}

func TestSwarmTaskSpecHashIgnoresDockerChanges(t *testing.T) {
	t.Parallel()

	desired, stored := swarmRoundTripSpecs()

	apiClient := &swarmNetworkClient{networks: swarmTestNetworks()}

	unresolved := desired
	if err := ResolveSwarmTaskNetworkIDs(t.Context(), apiClient, &desired); err != nil {
		t.Fatal(err)
	}

	desiredHash, err := SwarmTaskSpecHash(desired)
	if err != nil {
		t.Fatal(err)
	}

	storedHash, err := SwarmTaskSpecHash(stored)
	if err != nil {
		t.Fatal(err)
	}

	if desiredHash != storedHash {
		t.Fatal("Docker changes to the stored specification changed the hash")
	}

	if desired.Networks[0].Target != stored.Networks[0].Target || unresolved.Networks[0].Target != "self_default" ||
		desired.RestartPolicy.MaxAttempts != nil ||
		desired.ContainerSpec.Mounts[1].Type != "" || desired.ContainerSpec.Mounts[3].BindOptions.Propagation != "RSHARED" {
		t.Fatal("hash changed the specification")
	}
}

func TestSwarmTaskSpecHashDetectsChanges(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*swarm.TaskSpec){
		"environment":   func(spec *swarm.TaskSpec) { spec.ContainerSpec.Env = []string{"VALUE=changed"} },
		"restart delay": func(spec *swarm.TaskSpec) { *spec.RestartPolicy.Delay = time.Minute },
		"restart condition": func(spec *swarm.TaskSpec) {
			spec.RestartPolicy.Condition = swarm.RestartPolicyConditionOnFailure
		},
		"maximum attempts": func(spec *swarm.TaskSpec) { *spec.RestartPolicy.MaxAttempts = 3 },
		"network alias":    func(spec *swarm.TaskSpec) { spec.Networks[0].Aliases = []string{"other"} },
		"network order":    func(spec *swarm.TaskSpec) { spec.Networks[0], spec.Networks[1] = spec.Networks[1], spec.Networks[0] },
		"network identity": func(spec *swarm.TaskSpec) { spec.Networks[0].Target = "recreated-network-id" },
		"added network": func(spec *swarm.TaskSpec) {
			spec.Networks = append(spec.Networks, swarm.NetworkAttachmentConfig{Target: "backend-network-id"})
		},
		"mount source": func(spec *swarm.TaskSpec) { spec.ContainerSpec.Mounts[0].Source = "/var" },
		"mount propagation": func(spec *swarm.TaskSpec) {
			spec.ContainerSpec.Mounts[3].BindOptions.Propagation = mount.PropagationSlave
		},
		"read-only mount": func(spec *swarm.TaskSpec) { spec.ContainerSpec.Mounts[0].ReadOnly = true },
		"volume options": func(spec *swarm.TaskSpec) {
			spec.ContainerSpec.Mounts[4].VolumeOptions = &mount.VolumeOptions{NoCopy: true}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			desired, stored := swarmRoundTripSpecs()
			change(&stored)

			handover := SwarmHandover{TaskTemplateHashVersion: SwarmTaskSpecHashVersion}

			if err := ResolveSwarmTaskNetworkIDs(t.Context(), &swarmNetworkClient{networks: swarmTestNetworks()}, &desired); err != nil {
				t.Fatal(err)
			}

			hash, err := SwarmTaskSpecHash(desired)
			if err != nil {
				t.Fatal(err)
			}

			handover.TaskTemplateHash = hash

			if matches, err := swarmTaskSpecMatches(t.Context(), handover, stored, nil); err != nil || matches {
				t.Fatalf("changed specification matches = %v, %v", matches, err)
			}
		})
	}
}

// legacySwarmHash computes the hash stored by releases before the hash version was added.
func legacySwarmHash(t *testing.T, spec swarm.TaskSpec) string {
	t.Helper()

	canonical, err := swarmTaskSpecForHash(spec)
	if err != nil {
		t.Fatal(err)
	}

	hash, err := hashSwarmTaskSpec(canonical)
	if err != nil {
		t.Fatal(err)
	}

	return hash
}

func TestLegacySwarmTaskSpecMatches(t *testing.T) {
	t.Parallel()

	networkNames := map[string]string{"default-network-id": "self_default", "proxy-network-id": "proxy"}

	// Older releases hashed the specification from docker/cli. It has no Compose-only mount fields.
	legacySpecs := func() (desired, stored swarm.TaskSpec) {
		desired, stored = swarmRoundTripSpecs()
		desired.ContainerSpec.Mounts = desired.ContainerSpec.Mounts[:1]
		stored.ContainerSpec.Mounts = stored.ContainerSpec.Mounts[:1]

		return desired, stored
	}

	for _, name := range []string{
		"stored specification", "explicit restart policy", "no restart policy",
		"network IDs", "mixed network targets and bind options", "many mixed bind mounts",
		"unknown network", "changed specification", "versioned hash",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			desired, stored := legacySpecs()
			names := networkNames
			want := true

			switch name {
			case "explicit restart policy":
				desired.RestartPolicy.Condition = swarm.RestartPolicyConditionAny
				desired.RestartPolicy.MaxAttempts = new(uint64)
			case "no restart policy":
				desired.RestartPolicy = nil
				stored.RestartPolicy = nil
			case "network IDs":
				desired.Networks = stored.Networks
			case "mixed network targets and bind options":
				desired.Networks[0].Target = stored.Networks[0].Target
				plainMount := mount.Mount{Type: mount.TypeBind, Source: "/opt", Target: "/opt"}
				desired.ContainerSpec.Mounts = append(desired.ContainerSpec.Mounts, plainMount)
				stored.ContainerSpec.Mounts = append(stored.ContainerSpec.Mounts, plainMount)
			case "many mixed bind mounts":
				desired.Networks[0].Target = stored.Networks[0].Target

				for i := range 8 {
					desiredMount := desired.ContainerSpec.Mounts[0]
					storedMount := stored.ContainerSpec.Mounts[0]

					if i%2 == 0 {
						desiredMount.BindOptions = nil
					}

					desiredMount.Target += strconv.Itoa(i)
					storedMount.Target = desiredMount.Target
					desired.ContainerSpec.Mounts = append(desired.ContainerSpec.Mounts, desiredMount)
					stored.ContainerSpec.Mounts = append(stored.ContainerSpec.Mounts, storedMount)
				}
			case "unknown network":
				names = map[string]string{"default-network-id": "self_default"}
				want = false
			case "changed specification":
				stored.ContainerSpec.Env = []string{"VALUE=changed"}
				want = false
			}

			handover := SwarmHandover{TaskTemplateHash: legacySwarmHash(t, desired)}
			if name == "versioned hash" {
				// A versioned handover does not accept the hash format of older releases.
				handover.TaskTemplateHashVersion = SwarmTaskSpecHashVersion
				want = false
			}

			lookup := func(context.Context) (map[string]string, error) { return names, nil }

			matches, err := swarmTaskSpecMatches(t.Context(), handover, stored, lookup)
			if err != nil || matches != want {
				t.Fatalf("legacy matches = %v, %v, want %v", matches, err, want)
			}
		})
	}
}

func TestLegacySwarmTaskSpecHonorsDeadline(t *testing.T) {
	t.Parallel()

	desired, stored := swarmRoundTripSpecs()
	handover := SwarmHandover{TaskTemplateHash: legacySwarmHash(t, desired)}

	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()

	lookup := func(context.Context) (map[string]string, error) {
		t.Fatal("network lookup started after the deadline")

		return nil, nil
	}

	if matches, err := swarmTaskSpecMatches(ctx, handover, stored, lookup); matches || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("legacy matches = %v, %v, want deadline exceeded", matches, err)
	}
}

func TestSwarmTaskSpecRejectsUnknownHashVersion(t *testing.T) {
	t.Parallel()

	handover, service, _ := testSwarmHandover(t)
	handover.TaskTemplateHashVersion++

	err := SwarmUpdateError(t.Context(), handover, service, nil)
	if err == nil || !strings.Contains(err.Error(), "unsupported Swarm task spec hash version") {
		t.Fatalf("unexpected hash version error: %v", err)
	}
}

func TestSwarmHandoverWithoutHashVersion(t *testing.T) {
	t.Parallel()

	var handover SwarmHandover
	if err := json.Unmarshal([]byte(`{"service_id":"service-id","task_template_hash":"hash"}`), &handover); err != nil {
		t.Fatal(err)
	}

	if handover.TaskTemplateHashVersion != 0 {
		t.Fatalf("hash version = %d, want 0", handover.TaskTemplateHashVersion)
	}
}

type swarmNetworkClient struct {
	client.APIClient
	mu       sync.Mutex
	networks map[string]network.Network
	inspects []string
}

func (c *swarmNetworkClient) NetworkInspect(_ context.Context, id string, opts client.NetworkInspectOptions) (client.NetworkInspectResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.inspects = append(c.inspects, id)

	if opts.Scope != "swarm" {
		return client.NetworkInspectResult{}, fmt.Errorf("inspect scope = %q, want swarm", opts.Scope)
	}

	if id == "broken-network-id" {
		return client.NetworkInspectResult{}, errors.New("daemon unavailable")
	}

	nw, ok := c.networks[id]
	if !ok {
		return client.NetworkInspectResult{}, errdefs.ErrNotFound
	}

	return client.NetworkInspectResult{Network: network.Inspect{Network: nw}}, nil
}

func TestResolveSwarmTaskNetworkIDsRejectsUnresolvedNetworks(t *testing.T) {
	t.Parallel()

	for _, target := range []string{"missing-network", "network-without-id"} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()

			desired, _ := swarmRoundTripSpecs()
			desired.Networks[1].Target = target
			networks := swarmTestNetworks()
			networks["network-without-id"] = network.Network{Name: "network-without-id"}
			apiClient := &swarmNetworkClient{networks: networks}

			if err := ResolveSwarmTaskNetworkIDs(t.Context(), apiClient, &desired); err == nil || !strings.Contains(err.Error(), target) {
				t.Fatalf("network resolution error = %v", err)
			}

			if desired.Networks[0].Target != "self_default" || desired.Networks[1].Target != target {
				t.Fatalf("failed resolution changed the network targets: %+v", desired.Networks)
			}
		})
	}
}

func TestSwarmNetworkNames(t *testing.T) {
	t.Parallel()

	t.Run("missing and repeated networks", func(t *testing.T) {
		t.Parallel()

		_, stored := swarmRoundTripSpecs()
		stored.Networks = append(stored.Networks, stored.Networks[0], swarm.NetworkAttachmentConfig{Target: "removed-network-id"})
		apiClient := &swarmNetworkClient{networks: swarmTestNetworks()}

		names, err := SwarmNetworkNames(t.Context(), apiClient, stored)
		if err != nil {
			t.Fatal(err)
		}

		want := map[string]string{"default-network-id": "self_default", "proxy-network-id": "proxy"}
		if len(names) != len(want) || names["default-network-id"] != want["default-network-id"] || names["proxy-network-id"] != want["proxy-network-id"] {
			t.Fatalf("names = %v, want %v", names, want)
		}

		if len(apiClient.inspects) != 3 {
			t.Fatalf("network inspects = %v, want each network once", apiClient.inspects)
		}
	})

	t.Run("inspect error", func(t *testing.T) {
		t.Parallel()

		spec := swarm.TaskSpec{Networks: []swarm.NetworkAttachmentConfig{{Target: "broken-network-id"}}}

		if _, err := SwarmNetworkNames(t.Context(), &swarmNetworkClient{}, spec); err == nil {
			t.Fatal("network inspect error was ignored")
		}
	})
}
