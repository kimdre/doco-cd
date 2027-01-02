package controlplane

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/docker/cli/cli/command"
	"github.com/docker/cli/cli/config/configfile"
	"github.com/docker/cli/cli/streams"
	"github.com/google/uuid"
	swarmTypes "github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/lock"
)

var errStackActionDocker = errors.New("docker call")

// stackActionClient records calls and fails the ones that a test does not need to complete.
type stackActionClient struct {
	client.APIClient

	mu       sync.Mutex
	calls    []string
	services []swarmTypes.Service
	// onTaskList runs while a scale action waits for its service.
	onTaskList func()
	// onServiceList runs when an action looks up the services of the stack.
	onServiceList func()
	// waited are the services that a scale action waits for.
	waited []string
}

func (c *stackActionClient) record(call string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.calls = append(c.calls, call)
}

func (c *stackActionClient) recorded() []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return slices.Clone(c.calls)
}

func (c *stackActionClient) ServiceList(context.Context, client.ServiceListOptions) (client.ServiceListResult, error) {
	c.record("list services")

	services := c.services

	if c.onServiceList != nil {
		c.onServiceList()
	}

	return client.ServiceListResult{Items: services}, nil
}

func (c *stackActionClient) ServiceInspect(_ context.Context, service string, _ client.ServiceInspectOptions) (client.ServiceInspectResult, error) {
	for _, candidate := range c.services {
		if candidate.ID == service || candidate.Spec.Name == service {
			return client.ServiceInspectResult{Service: candidate}, nil
		}
	}

	return client.ServiceInspectResult{}, errStackActionDocker
}

func (c *stackActionClient) ServiceUpdate(context.Context, string, client.ServiceUpdateOptions) (client.ServiceUpdateResult, error) {
	c.record("update service")

	return client.ServiceUpdateResult{}, nil
}

func (c *stackActionClient) ServiceRemove(context.Context, string, client.ServiceRemoveOptions) (client.ServiceRemoveResult, error) {
	c.record("remove service")

	return client.ServiceRemoveResult{}, nil
}

func (c *stackActionClient) TaskList(_ context.Context, opts client.TaskListOptions) (client.TaskListResult, error) {
	c.waited = append(c.waited, slices.Collect(maps.Keys(opts.Filters["service"]))...)

	if c.onTaskList != nil {
		c.onTaskList()
	}

	return client.TaskListResult{}, errStackActionDocker
}

func (c *stackActionClient) ClientVersion() string { return "1.52" }

func (c *stackActionClient) NetworkList(context.Context, client.NetworkListOptions) (client.NetworkListResult, error) {
	return client.NetworkListResult{}, nil
}

func (c *stackActionClient) SecretList(context.Context, client.SecretListOptions) (client.SecretListResult, error) {
	return client.SecretListResult{}, nil
}

func (c *stackActionClient) ConfigList(context.Context, client.ConfigListOptions) (client.ConfigListResult, error) {
	return client.ConfigListResult{}, nil
}

func (c *stackActionClient) ContainerList(context.Context, client.ContainerListOptions) (client.ContainerListResult, error) {
	c.record("list containers")

	return client.ContainerListResult{}, errStackActionDocker
}

type stackActionCLI struct {
	command.Cli
	client client.APIClient
}

func (c stackActionCLI) Client() client.APIClient           { return c.client }
func (c stackActionCLI) ConfigFile() *configfile.ConfigFile { return configfile.New("") }
func (c stackActionCLI) Out() *streams.Out                  { return streams.NewOut(nopWriter{}) }
func (c stackActionCLI) Err() *streams.Out                  { return streams.NewOut(nopWriter{}) }
func (c stackActionCLI) In() *streams.In                    { return streams.NewIn(nil) }

type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }

func newStackActionCLI(stack string, mode swarmTypes.ServiceMode) (*stackActionClient, command.Cli) {
	apiClient := &stackActionClient{services: []swarmTypes.Service{{ID: "web", Spec: swarmTypes.ServiceSpec{
		Name: stack + "_web", Mode: mode, TaskTemplate: swarmTypes.TaskSpec{ContainerSpec: &swarmTypes.ContainerSpec{}},
	}}}}

	return apiClient, stackActionCLI{client: apiClient}
}

// TestStackActionsWaitForStackLock verifies that actions do not change a stack
// while a deployment or a scheduled job holds its lock.
func TestStackActionsWaitForStackLock(t *testing.T) {
	t.Parallel()

	replicated := swarmTypes.ServiceMode{Replicated: &swarmTypes.ReplicatedService{}}
	stackAction := func(action string) func(context.Context, command.Cli, string, string) error {
		return func(ctx context.Context, cli command.Cli, contextName, stack string) error {
			_, err := RunStackAction(ctx, cli, contextName, stack, action, "", 2, false, slog.New(slog.DiscardHandler))

			return err
		}
	}

	for _, tc := range []struct {
		name     string
		mode     swarmTypes.ServiceMode
		run      func(ctx context.Context, cli command.Cli, contextName, stack string) error
		wantCall string
	}{
		{name: "scale", mode: replicated, run: stackAction("scale"), wantCall: "update service"},
		{name: "restart", mode: replicated, run: stackAction("restart"), wantCall: "update service"},
		{name: "run", mode: swarmTypes.ServiceMode{ReplicatedJob: &swarmTypes.ReplicatedJob{}}, run: stackAction("run"), wantCall: "update service"},
		{name: "remove stack", mode: replicated, run: func(ctx context.Context, cli command.Cli, contextName, stack string) error {
			return RemoveStack(ctx, cli, contextName, stack, slog.New(slog.DiscardHandler))
		}, wantCall: "remove service"},
		{name: "destroy project", run: func(ctx context.Context, cli command.Cli, contextName, stack string) error {
			_, err := DestroyProject(ctx, cli, contextName, stack, 1, false, false, slog.New(slog.DiscardHandler))

			return err
		}, wantCall: "list containers"},
	} {
		for _, contextName := range []string{"", "remote"} {
			t.Run(tc.name+" in context "+contextName, func(t *testing.T) {
				t.Parallel()

				stack := "stack-" + uuid.NewString()
				apiClient, cli := newStackActionCLI(stack, tc.mode)
				key := lock.StackKey(contextName, stack)

				lock.LockStack(key)

				ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
				defer cancel()

				if err := tc.run(ctx, cli, contextName, stack); !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("error while the stack is locked = %v, want %v", err, context.DeadlineExceeded)
				}

				if calls := apiClient.recorded(); len(calls) != 0 {
					t.Errorf("docker calls while the stack is locked = %v, want none", calls)
				}

				lock.UnlockStack(key)

				if err := tc.run(t.Context(), cli, contextName, stack); err != nil && !errors.Is(err, errStackActionDocker) {
					t.Errorf("unexpected error: %v", err)
				}

				if calls := apiClient.recorded(); !slices.Contains(calls, tc.wantCall) {
					t.Errorf("docker calls = %v, want %q", calls, tc.wantCall)
				}

				if holder, held := lock.StackLockHolder(key); held {
					t.Errorf("stack is still locked by %s", holder)
				}
			})
		}
	}
}

// A scaled service can take forever to converge, for example if no node can run it.
// This must not block the deployment that fixes it.
func TestScaleReleasesStackLockWhileWaiting(t *testing.T) {
	t.Parallel()

	stack := "stack-" + uuid.NewString()
	apiClient, cli := newStackActionCLI(stack, swarmTypes.ServiceMode{Replicated: &swarmTypes.ReplicatedService{}})
	waited := false

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	apiClient.onTaskList = func() {
		waited = true

		defer cancel()

		if holder, held := lock.StackLockHolder(stack); held {
			t.Errorf("stack is locked by %s while the service converges", holder)
		}
	}

	_, err := RunStackAction(ctx, cli, "", stack, "scale", "", 2, true, slog.New(slog.DiscardHandler))
	if err == nil {
		t.Error("expected an error for a service that does not converge")
	}

	if !waited {
		t.Error("expected the action to wait for the service")
	}
}

// A deployment that runs between the lookup and the changes could replace the services of the stack.
func TestStackActionKeepsStackLockUntilAllServicesChanged(t *testing.T) {
	t.Parallel()

	replicated := swarmTypes.ServiceMode{Replicated: &swarmTypes.ReplicatedService{}}

	for _, tc := range []struct {
		action string
		mode   swarmTypes.ServiceMode
	}{
		{action: "scale", mode: replicated},
		{action: "restart", mode: replicated},
		{action: "run", mode: swarmTypes.ServiceMode{ReplicatedJob: &swarmTypes.ReplicatedJob{}}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			t.Parallel()

			stack := "stack-" + uuid.NewString()
			apiClient, cli := newStackActionCLI(stack, tc.mode)

			second := apiClient.services[0]
			second.ID, second.Spec.Name = "api", stack+"_api"
			apiClient.services = append(apiClient.services, second)

			deployed := make(chan struct{})
			apiClient.onServiceList = func() {
				go func() {
					defer close(deployed)

					lock.LockStack(stack)
					apiClient.record("deploy")
					lock.UnlockStack(stack)
				}()

				// Let the deployment wait for the lock.
				time.Sleep(50 * time.Millisecond)
			}

			if _, err := RunStackAction(t.Context(), cli, "", stack, tc.action, "", 2, false, slog.New(slog.DiscardHandler)); err != nil {
				t.Fatal(err)
			}

			<-deployed

			want := []string{"list services", "update service", "update service", "deploy"}
			if calls := apiClient.recorded(); !slices.Equal(calls, want) {
				t.Errorf("calls = %v, want %v", calls, want)
			}
		})
	}
}

// Other tools do not use the stack lock, so they can replace a service after the action looked it up.
func TestScaleWaitsForReplacedService(t *testing.T) {
	t.Parallel()

	stack := "stack-" + uuid.NewString()
	apiClient, cli := newStackActionCLI(stack, swarmTypes.ServiceMode{Replicated: &swarmTypes.ReplicatedService{}})

	replaced := apiClient.services[0]
	replaced.ID = "replacement"
	apiClient.onServiceList = func() { apiClient.services = []swarmTypes.Service{replaced} }

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	apiClient.onTaskList = cancel

	_, _ = RunStackAction(ctx, cli, "", stack, "scale", "", 2, true, slog.New(slog.DiscardHandler))

	if want := []string{"replacement"}; !slices.Equal(apiClient.waited, want) {
		t.Errorf("waited for %v, want %v", apiClient.waited, want)
	}
}

// A service that does not converge must not hide the services that the action also changed.
func TestScaleReportsServicesIfOneDoesNotConverge(t *testing.T) {
	t.Parallel()

	stack := "stack-" + uuid.NewString()
	apiClient, cli := newStackActionCLI(stack, swarmTypes.ServiceMode{Replicated: &swarmTypes.ReplicatedService{}})

	second := apiClient.services[0]
	second.ID, second.Spec.Name = "api", stack+"_api"
	apiClient.services = append(apiClient.services, second)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	apiClient.onTaskList = cancel

	results, err := RunStackAction(ctx, cli, "", stack, "scale", "", 2, true, slog.New(slog.DiscardHandler))
	if actionErr, ok := errors.AsType[*StackServiceActionError](err); !ok || actionErr.Service != stack+"_web" {
		t.Errorf("error = %v, want the service that did not converge", err)
	}

	if want := []StackActionResult{{Service: stack + "_api", Status: "ok"}}; !slices.Equal(results, want) {
		t.Errorf("results = %+v, want %+v", results, want)
	}
}
