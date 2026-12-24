package reconciliation

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/docker/cli/cli/command"
	dockerContext "github.com/docker/cli/cli/context/docker"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"

	deployConfig "github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/stages"
)

// fakeEventConnection is one open /events request.
type fakeEventConnection struct {
	options  client.EventsListOptions
	messages chan events.Message
	errs     chan error
	aborted  bool
}

// fakeEventClient records every /events request and whether the caller aborted it.
type fakeEventClient struct {
	client.APIClient

	mu          sync.Mutex
	connections []*fakeEventConnection
}

// Info reports a daemon that is not in Swarm mode.
func (c *fakeEventClient) Info(context.Context, client.InfoOptions) (client.SystemInfoResult, error) {
	return client.SystemInfoResult{Info: system.Info{}}, nil
}

// Close does nothing, because the fake client holds no connection.
func (c *fakeEventClient) Close() error { return nil }

// Events records the request and marks it as aborted when ctx is canceled.
func (c *fakeEventClient) Events(ctx context.Context, options client.EventsListOptions) client.EventsResult {
	connection := &fakeEventConnection{
		options:  options,
		messages: make(chan events.Message),
		errs:     make(chan error, 1),
	}

	c.mu.Lock()
	c.connections = append(c.connections, connection)
	c.mu.Unlock()

	context.AfterFunc(ctx, func() {
		c.mu.Lock()
		defer c.mu.Unlock()

		connection.aborted = true
	})

	return client.EventsResult{Messages: connection.messages, Err: connection.errs}
}

// counts returns the number of opened and aborted /events requests.
func (c *fakeEventClient) counts() (opened, aborted int) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, connection := range c.connections {
		if connection.aborted {
			aborted++
		}
	}

	return len(c.connections), aborted
}

// last returns the most recently opened /events request.
func (c *fakeEventClient) last() *fakeEventConnection {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.connections[len(c.connections)-1]
}

type fakeEventCLI struct {
	command.Cli

	client *fakeEventClient
	host   string
}

// Client returns the fake event client.
func (c *fakeEventCLI) Client() client.APIClient { return c.client }

// DockerEndpoint returns the configured host, which decides whether streams are reusable.
func (c *fakeEventCLI) DockerEndpoint() dockerContext.Endpoint {
	return dockerContext.Endpoint{Host: c.host}
}

// fakeRuntimeQueries reports no containers and no services.
// A non-nil gate blocks the recovery until the gate is closed.
type fakeRuntimeQueries struct {
	mu   sync.Mutex
	gate chan struct{}
}

// setGate makes further startup recoveries wait until gate is closed.
func (q *fakeRuntimeQueries) setGate(gate chan struct{}) {
	q.mu.Lock()
	defer q.mu.Unlock()

	q.gate = gate
}

// wait blocks until the gate is closed or ctx is done. It returns at once without a gate.
func (q *fakeRuntimeQueries) wait(ctx context.Context) error {
	q.mu.Lock()
	gate := q.gate
	q.mu.Unlock()

	if gate == nil {
		return nil
	}

	select {
	case <-gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ListManagedRepositoryContainers returns no containers after the gate is open.
func (q *fakeRuntimeQueries) ListManagedRepositoryContainers(ctx context.Context, _ client.APIClient, _ string, _ bool) ([]container.Summary, error) {
	return nil, q.wait(ctx)
}

// InspectContainerState always fails, because the fake has no containers to inspect.
func (q *fakeRuntimeQueries) InspectContainerState(context.Context, client.APIClient, string) (*container.State, error) {
	return nil, errors.New("not implemented")
}

// ListManagedRepositoryServices returns no services after the gate is open.
func (q *fakeRuntimeQueries) ListManagedRepositoryServices(ctx context.Context, _ client.APIClient, _ string) ([]swarm.Service, error) {
	return nil, q.wait(ctx)
}

type eventStreamFixture struct {
	manager *Manager
	client  *fakeEventClient
	queries *fakeRuntimeQueries
}

// newEventStreamFixture creates a manager whose Docker client connects to a fake daemon at host.
func newEventStreamFixture(t *testing.T, host string) *eventStreamFixture {
	t.Helper()

	fixture := &eventStreamFixture{client: &fakeEventClient{}, queries: &fakeRuntimeQueries{}}
	fixture.manager = newTestManagerWithDependencies(t, Dependencies{
		DockerCLI:      &fakeEventCLI{client: fixture.client, host: host},
		RuntimeQueries: fixture.queries,
	})

	return fixture
}

// eventStreamRequest returns a request with one stack that reconciles on the given events.
func eventStreamRequest(reconciliationEvents ...string) DeployRequest {
	dc := deployConfig.New("app", "main")
	dc.Reconciliation.Enabled = true
	dc.Reconciliation.Events = reconciliationEvents

	return DeployRequest{
		Logger:        slog.New(slog.DiscardHandler),
		Repository:    stages.RepositoryData{Name: "repo", SourceUrl: "https://git.example.com/owner/repo.git"},
		DeployConfigs: []*deployConfig.Config{dc},
	}
}

// poll replaces the reconciliation job like a poll without changes does.
func (f *eventStreamFixture) poll(t *testing.T, req DeployRequest) {
	t.Helper()

	f.manager.addJob(t.Context(), req, nil, nil)
	synctest.Wait()
}

// requireCounts fails the test if the number of opened or aborted /events requests differs.
func (f *eventStreamFixture) requireCounts(t *testing.T, wantOpened, wantAborted int) {
	t.Helper()

	if opened, aborted := f.client.counts(); opened != wantOpened || aborted != wantAborted {
		t.Fatalf("event requests: opened = %d, aborted = %d, want %d and %d", opened, aborted, wantOpened, wantAborted)
	}
}

// TestEventStreamAcrossJobReplacement checks when a new job keeps, replaces, or closes the stream of the old job.
func TestEventStreamAcrossJobReplacement(t *testing.T) {
	t.Parallel()

	const proxyHost = "tcp://proxy:2375"

	for _, tc := range []struct {
		name        string
		host        string
		first       DeployRequest
		next        DeployRequest
		wantOpened  int
		wantAborted int
	}{
		{
			name:       "unchanged config keeps the stream",
			host:       proxyHost,
			first:      eventStreamRequest("die", "destroy", "unhealthy"),
			next:       eventStreamRequest("unhealthy", "die", "destroy"),
			wantOpened: 1,
		},
		{
			name:        "changed events replace the stream",
			host:        proxyHost,
			first:       eventStreamRequest("die"),
			next:        eventStreamRequest("die", "unhealthy"),
			wantOpened:  2,
			wantAborted: 1,
		},
		{
			name:        "job without events closes the stream",
			host:        proxyHost,
			first:       eventStreamRequest("die"),
			next:        eventStreamRequest(),
			wantOpened:  1,
			wantAborted: 1,
		},
		{
			name:        "SSH connection is renewed",
			host:        "ssh://user@remote",
			first:       eventStreamRequest("die"),
			next:        eventStreamRequest("die"),
			wantOpened:  5,
			wantAborted: 4,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				fixture := newEventStreamFixture(t, tc.host)

				fixture.poll(t, tc.first)

				for range 4 {
					time.Sleep(time.Minute)
					fixture.poll(t, tc.next)
				}

				fixture.requireCounts(t, tc.wantOpened, tc.wantAborted)

				if current := fixture.manager.jobs.jobs["repo"]; current != nil {
					select {
					case <-current.readyChan:
					default:
						t.Fatal("current job is not ready")
					}
				}

				fixture.manager.Close()
				synctest.Wait()
				fixture.requireCounts(t, tc.wantOpened, tc.wantOpened)
			})
		})
	}
}

// TestEventStreamSurvivesJobReplacedDuringRecovery checks that a job replaced
// before it attaches leaves the stream open for its successor.
func TestEventStreamSurvivesJobReplacedDuringRecovery(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fixture := newEventStreamFixture(t, "tcp://proxy:2375")
		fixture.poll(t, eventStreamRequest("die"))

		gate := make(chan struct{})
		fixture.queries.setGate(gate)
		fixture.poll(t, eventStreamRequest("die"))
		fixture.poll(t, eventStreamRequest("die"))
		close(gate)
		synctest.Wait()

		fixture.requireCounts(t, 1, 0)
	})
}

// TestEventStreamReconnect checks the start time of a reconnect and that a new
// job replaces a stream that ended with a fatal error.
func TestEventStreamReconnect(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fixture := newEventStreamFixture(t, "tcp://proxy:2375")
		fixture.poll(t, eventStreamRequest("die"))
		time.Sleep(time.Hour)

		// The new job attaches while the stream waits to reconnect. Its startup
		// recovery covers all older events, so the stream must not request them.
		fixture.client.last().errs <- errors.New("connection reset by peer")

		synctest.Wait()
		fixture.poll(t, eventStreamRequest("die"))

		wantSince := strconv.FormatInt(time.Now().Add(-reconciliationSinceSafetySkew).Unix(), 10)

		time.Sleep(eventStreamReconnectDelay)
		synctest.Wait()
		fixture.requireCounts(t, 2, 1)

		if since := fixture.client.last().options.Since; since != wantSince {
			t.Fatalf("since = %q, want %q", since, wantSince)
		}

		// A fatal error ends the stream. The next job must open a new one.
		fixture.client.last().errs <- errors.New("dial unix /var/run/docker.sock: no such file or directory")

		time.Sleep(time.Minute)
		synctest.Wait()
		fixture.requireCounts(t, 2, 2)
		fixture.poll(t, eventStreamRequest("die"))
		fixture.requireCounts(t, 3, 2)
	})
}

// TestEventStreamHandsOverEvents checks that a new job gets recent and live
// events once, and that a replaced job cannot take the stream back.
func TestEventStreamHandsOverEvents(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fixture := newEventStreamFixture(t, "tcp://proxy:2375")
		registry := &fixture.manager.eventStreams
		subscriptions := []eventSubscription{{
			key:      newEventStreamKey(fixture.client, "", false, "owner/repo", []string{"die"}),
			reusable: true,
		}}

		attach := func() (*job, *eventInbox) {
			j := newJob(fixture.manager, eventStreamRequest("die"), nil)
			inbox := newEventInbox()
			registry.attach(t.Context(), j, subscriptions, inbox)
			synctest.Wait()

			return j, inbox
		}

		send := func(id string) {
			fixture.client.last().messages <- events.Message{Actor: events.Actor{ID: id}, TimeNano: time.Now().UnixNano()}

			synctest.Wait()
		}

		requireEvents := func(inbox *eventInbox, want ...string) {
			t.Helper()

			var got []string

			for event, ok := inbox.pop(); ok; event, ok = inbox.pop() {
				got = append(got, event.event.Actor.ID)
			}

			if !slices.Equal(got, want) {
				t.Fatalf("events = %v, want %v", got, want)
			}
		}

		oldJob, oldInbox := attach()

		send("handled")
		requireEvents(oldInbox, "handled")
		time.Sleep(time.Minute)

		oldJob.close()
		send("during recovery")
		time.Sleep(10 * time.Second)
		send("just before attach")

		newJob, newInbox := attach()

		send("live")
		requireEvents(newInbox, "just before attach", "live")

		// A replaced job that finishes its recovery late must not take the stream back.
		if streams := registry.attach(t.Context(), oldJob, subscriptions, oldInbox); streams != nil {
			t.Fatalf("replaced job attached to %d streams, want none", len(streams))
		}

		send("after late attach")
		requireEvents(newInbox, "after late attach")
		fixture.requireCounts(t, 1, 0)

		newJob.close()
	})
}
