package reconciliation

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/docker/compose/v5/pkg/api"
	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"

	"github.com/kimdre/doco-cd/internal/config"
	deployConfig "github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/lock"
	"github.com/kimdre/doco-cd/internal/stages"
)

// driftCheckLog counts the drift checks that a job started.
type driftCheckLog struct {
	slog.Handler

	mu       sync.Mutex
	messages []string
}

func newDriftCheckLog() *driftCheckLog {
	return &driftCheckLog{Handler: slog.DiscardHandler}
}

func (*driftCheckLog) Enabled(context.Context, slog.Level) bool { return true }

func (l *driftCheckLog) WithAttrs([]slog.Attr) slog.Handler { return l }

func (l *driftCheckLog) WithGroup(string) slog.Handler { return l }

func (l *driftCheckLog) Handle(_ context.Context, record slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.messages = append(l.messages, record.Message)

	return nil
}

// count returns the number of log messages with the given prefix.
func (l *driftCheckLog) count(prefix string) int {
	l.mu.Lock()
	defer l.mu.Unlock()

	count := 0

	for _, message := range l.messages {
		if strings.HasPrefix(message, prefix) {
			count++
		}
	}

	return count
}

func (l *driftCheckLog) require(t *testing.T, want int) {
	t.Helper()
	synctest.Wait()

	if got := l.count("checking stacks for drift"); got != want {
		t.Fatalf("drift checks = %d, want %d", got, want)
	}
}

// driftCheckRequest returns a request without a known deployment. A check then only looks at the runtime.
// Stack locks are global and cannot be shared between synctest bubbles, so each test needs its own stack.
func driftCheckRequest(log *driftCheckLog, stack string) DeployRequest {
	req := eventStreamRequest("destroy")
	req.DeployConfigs[0].Name = stack
	req.Logger = slog.New(log)
	req.Metadata.Repository = req.Repository.Name

	return req
}

func TestDriftCheckRegistry(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var registry driftCheckRegistry

		target := driftCheckTarget{stack: "app"}
		start := time.Now()

		requireNext := func(want time.Duration) {
			t.Helper()

			if next, _ := registry.next(); next.Sub(start) != want {
				t.Fatalf("next check after %s, want %s", next.Sub(start), want)
			}
		}

		// Repeated requests must not delay a check forever.
		registry.request(driftCheckTarget{contextName: "default", stack: "app"}, start.Add(time.Second))
		registry.request(target, start.Add(time.Minute))
		requireNext(time.Second)

		time.Sleep(time.Second)

		// A request during the check asks for another one.
		version := registry.startDue()[target]
		registry.request(target, start.Add(time.Minute))
		registry.finish(target, version)
		registry.postpone(target, version, time.Hour)
		requireNext(time.Minute)

		time.Sleep(time.Minute)

		version = registry.startDue()[target]
		registry.postpone(target, version, time.Second)
		requireNext(time.Minute + 2*time.Second)

		time.Sleep(time.Second)
		registry.finish(target, registry.startDue()[target])

		if next, _ := registry.next(); !next.IsZero() {
			t.Fatal("a finished check is still scheduled")
		}
	})
}

func TestDriftCheckAfterReconnect(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fixture, log, stack := newEventStreamFixture(t, "tcp://proxy:2375"), newDriftCheckLog(), "app-"+uuid.NewString()
		defer fixture.manager.Close()

		disconnect := func() {
			fixture.client.last().errs <- errors.New("connection reset by peer")

			synctest.Wait()
		}

		fixture.poll(t, driftCheckRequest(log, stack))
		time.Sleep(time.Hour)
		log.require(t, 0)

		disconnect()
		time.Sleep(eventStreamReconnectDelay)
		log.require(t, 0)
		time.Sleep(driftCheckDelay)
		log.require(t, 1)

		// A stream that disconnects often must not cause a check each time, and replacing the job must not reset this.
		for range 5 {
			disconnect()
			fixture.poll(t, driftCheckRequest(log, stack))
			time.Sleep(30 * time.Second)
		}

		log.require(t, 1)
		time.Sleep(driftCheckReconnectInterval)
		log.require(t, 2)
		time.Sleep(time.Hour)
		log.require(t, 2)

		// The stream ends with a fatal error. The next job opens a new one.
		fixture.client.last().errs <- errors.New("dial unix /var/run/docker.sock: no such file or directory")

		time.Sleep(time.Minute)
		fixture.poll(t, driftCheckRequest(log, stack))
		time.Sleep(driftCheckDelay)
		log.require(t, 3)
	})
}

func TestDriftCheckAcrossShortConnections(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fixture, log := newEventStreamFixture(t, "tcp://proxy:2375"), newDriftCheckLog()
		defer fixture.manager.Close()

		fixture.poll(t, driftCheckRequest(log, "app-"+uuid.NewString()))

		// The Docker API is reachable, but each event subscription ends before the settle delay.
		for range 4 {
			fixture.client.last().errs <- errors.New("connection reset by peer")

			time.Sleep(eventStreamReconnectDelay + time.Second)
			synctest.Wait()
		}

		log.require(t, 1)
	})
}

func TestDriftCheckRequestedAfterJobReplacement(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fixture, log, stack := newEventStreamFixture(t, "tcp://proxy:2375"), newDriftCheckLog(), "app-"+uuid.NewString()
		defer fixture.manager.Close()

		fixture.poll(t, driftCheckRequest(log, stack))
		previous := fixture.manager.jobs.jobs["repo"]
		fixture.poll(t, driftCheckRequest(log, stack))

		// The old handler learns that its stack was locked after its successor started waiting.
		previous.requestLockedDriftChecks([]stackResult{{name: stack, err: stages.ErrStackLocked}}, false)
		time.Sleep(driftCheckDelay)
		log.require(t, 1)
	})
}

func TestDriftCheckAfterDroppedEvent(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		busy func(m *Manager, stack string) func()
	}{
		{name: "deployment in progress", busy: func(m *Manager, stack string) func() {
			m.deployments.start("", stack)

			return func() { m.deployments.finish("", stack) }
		}},
		{name: "reconciliation in progress", busy: func(m *Manager, stack string) func() {
			stackLock := m.jobs.jobs["repo"].reconciliationLock("", stack)
			if !stackLock.TryLock("test") {
				panic("stack is locked")
			}

			return stackLock.Unlock
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				fixture, log, stack := newEventStreamFixture(t, "tcp://proxy:2375"), newDriftCheckLog(), "app-"+uuid.NewString()
				defer fixture.manager.Close()

				fixture.poll(t, driftCheckRequest(log, stack))

				release := tc.busy(fixture.manager, stack)
				fixture.client.last().messages <- events.Message{
					Type: events.ContainerEventType, Action: events.ActionDestroy,
					Actor: events.Actor{ID: "container", Attributes: map[string]string{docker.DocoCDLabels.Deployment.Name: stack}},
				}

				time.Sleep(time.Minute)
				log.require(t, 0)
				release()
				time.Sleep(driftCheckDelay)
				log.require(t, 1)
				time.Sleep(time.Hour)
				log.require(t, 1)
			})
		})
	}
}

// Webhook runs report the repository as owner/repo, but the source is host/owner/repo.
func TestDeploymentInProgressForWebhookJob(t *testing.T) {
	t.Parallel()

	for _, action := range []events.Action{events.ActionDestroy, events.ActionHealthStatusUnhealthy} {
		t.Run(string(action), func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				fixture, log, stack := newEventStreamFixture(t, "tcp://proxy:2375"), newDriftCheckLog(), "app-"+uuid.NewString()
				defer fixture.manager.Close()

				req := driftCheckRequest(log, stack)
				req.DeployConfigs[0].Reconciliation.Events = []string{"destroy", "unhealthy"}
				req.Repository.Name = "git.example.com/owner/repo"
				req.Metadata.Repository = "owner/repo"
				fixture.poll(t, req)

				fixture.manager.deployments.start("default", stack)

				fixture.client.last().messages <- events.Message{
					Type: events.ContainerEventType, Action: action,
					Actor: events.Actor{ID: "container", Attributes: map[string]string{docker.DocoCDLabels.Deployment.Name: stack}},
				}

				time.Sleep(time.Minute)
				synctest.Wait()

				if got := log.count("suppressing reconciliation event while stack deployment is in progress"); got != 1 {
					t.Errorf("suppressed events = %d, want 1", got)
				}

				log.require(t, 0)
				fixture.manager.deployments.finish("default", stack)
				time.Sleep(driftCheckDelay)
				log.require(t, 1)
			})
		})
	}
}

func TestDriftCheckAtStartup(t *testing.T) {
	t.Parallel()

	t.Run("one unhealthy scan for a recovered stack", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fixture := newEventStreamFixture(t, "tcp://proxy:2375")
			defer fixture.manager.Close()

			queries := &heldStackQueries{}
			fixture.manager.runtimeQueries = queries
			stack := recoveredTestStack("app-"+uuid.NewString(), "deployed", "unhealthy")

			fixture.manager.BeginRecovery()
			fixture.manager.RegisterRecovered([]RecoveredStack{stack})
			fixture.manager.ActivateRecovered(t.Context())
			time.Sleep(time.Minute)
			synctest.Wait()

			if len(queries.scans) != 1 {
				t.Fatalf("container lists = %v, want a single scan", queries.scans)
			}
		})
	})

	t.Run("recovered stack", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fixture, log, stack := newEventStreamFixture(t, "tcp://proxy:2375"), newDriftCheckLog(), "app-"+uuid.NewString()
			defer fixture.manager.Close()

			recovered := recoveredTestStack(stack, "deployed", "destroy")
			recovered.Request.Logger = slog.New(log)

			fixture.manager.BeginRecovery()
			fixture.manager.RegisterRecovered([]RecoveredStack{recovered})
			fixture.manager.ActivateRecovered(t.Context())
			time.Sleep(time.Minute)
			log.require(t, 1)
		})
	})

	t.Run("unchanged OCI startup poll", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fixture := newEventStreamFixture(t, "tcp://proxy:2375")
			defer fixture.manager.Close()

			log := newDriftCheckLog()
			req := driftCheckRequest(log, "app-"+uuid.NewString())
			req.Repository.Source = config.SourceTypeOCI
			req.Repository.Revision = "sha256:deployed"
			req = deployedTestRequest(req)
			req.unchangedRevisions = req.recoveryRevisions

			fixture.manager.BeginRecovery()
			fixture.poll(t, req)
			fixture.manager.ActivateRecovered(t.Context())
			time.Sleep(time.Minute)
			log.require(t, 1)

			fixture.poll(t, req)
			time.Sleep(time.Minute)
			log.require(t, 1)
		})
	})

	t.Run("deferred stack", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			fixture, log, stack := newEventStreamFixture(t, "tcp://proxy:2375"), newDriftCheckLog(), "app-"+uuid.NewString()
			defer fixture.manager.Close()

			req := driftCheckRequest(log, stack)
			req.Repository.Revision = "deployed"
			fixture.poll(t, deployedTestRequest(req))
			time.Sleep(time.Minute)
			log.require(t, 0)

			req.Repository.Revision = "new"
			fixture.manager.addJob(t.Context(), req, map[*deployConfig.Config]struct{}{req.DeployConfigs[0]: {}}, nil)
			time.Sleep(time.Minute)
			log.require(t, 1)
		})
	})
}

func TestDriftCheckSurvivesUnreachableDockerAndJobReplacement(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fixture, log, stack := newEventStreamFixture(t, "tcp://proxy:2375"), newDriftCheckLog(), "app-"+uuid.NewString()
		defer fixture.manager.Close()

		fixture.poll(t, driftCheckRequest(log, stack))

		// Docker does not answer, so the check cannot run.
		gate := make(chan struct{})
		fixture.queries.setGate(gate)

		fixture.client.last().errs <- errors.New("connection reset by peer")

		time.Sleep(eventStreamReconnectDelay + driftCheckDelay + driftCheckProbeTimeout)
		log.require(t, 0)

		// A new job replaces the job during the next attempt. The check must not get lost.
		time.Sleep(driftCheckUnreachableDelay + time.Second)
		fixture.poll(t, driftCheckRequest(log, stack))
		close(gate)
		log.require(t, 1)
		time.Sleep(time.Hour)
		log.require(t, 1)
	})
}

func TestDriftCheckRestoresEachDeployedRequest(t *testing.T) {
	t.Parallel()

	manager := newEventStreamFixture(t, "tcp://proxy:2375").manager
	defer manager.Close()

	suffix := uuid.NewString()
	newConfig := func(name string, eventNames ...string) *deployConfig.Config {
		dc := deployConfig.New(name+suffix, "main")
		dc.Reconciliation.Enabled = true
		dc.Reconciliation.Events = eventNames

		return dc
	}

	restored, unknown, unhealthy := newConfig("restored", "destroy"), newConfig("unknown", "destroy"), newConfig("unhealthy", "unhealthy")
	removed := newConfig("removed", "destroy")
	removed.Destroy.Enabled = true

	req := eventStreamRequest("destroy")
	req.Repository.Revision = "deployed"
	req.DeployConfigs = []*deployConfig.Config{restored, unknown, unhealthy, removed}
	j := newDeployedTestJob(manager, req)
	delete(j.deployed, lock.StackKey("", unknown.Name))

	configs := j.driftCheckConfigs(driftCheckScope{})
	if got, want := configs.names().ToSlice(), []string{restored.Name, unknown.Name, unhealthy.Name}; !slices.Equal(sorted(got), sorted(want)) {
		t.Fatalf("checked stacks = %v, want %v", got, want)
	}

	// Only restarts are configured for the unhealthy stack, so the check must not redeploy it.
	results := j.redeployDrifted(t.Context(), req.Logger, driftCheckScope{}, configs.redeploy, "trace")
	if len(results) != 1 || results[0].name != restored.Name {
		t.Fatalf("redeployed stacks = %+v, want only %s", results, restored.Name)
	}

	if results[0].config.ForceRecreate || results[0].config == restored {
		t.Fatal("drift check must use an independent copy without changing the deployed force_recreate setting")
	}
}

func sorted(names []string) []string {
	return slices.Sorted(slices.Values(names))
}

func TestDriftCheckUsesProbedContainers(t *testing.T) {
	t.Parallel()

	apiClient := &restartHookClient{}
	stack := "app-" + uuid.NewString()
	queries := &heldStackQueries{}
	queries.containers = []container.Summary{{ID: "web-1", Labels: map[string]string{
		docker.DocoCDLabels.Deployment.Name:           stack,
		docker.DocoCDLabels.Deployment.LifecycleHooks: "",
		api.ProjectLabel: stack,
		api.ServiceLabel: "web",
	}}}
	manager := &Manager{runtimeQueries: queries, notifier: &recordingNotifier{}}
	req := eventStreamRequest("unhealthy")
	req.DeployConfigs[0].Name = stack
	j := newJob(manager, req, getDeployConfigGroupByEvent(req.DeployConfigs))
	j.contextCLIs = map[string]contextCLIEntry{"": {cli: swarmEventNameCLI{client: apiClient}}}
	j.driftChecks.request(driftCheckTarget{stack: stack}, time.Now())
	j.runDueDriftChecks(t.Context(), req.Logger)

	if calls := apiClient.recorded(); !slices.Equal(calls, []string{"restart web-1"}) || len(queries.scans) != 1 {
		t.Fatalf("calls = %v, container lists = %v, want one restart from one list", calls, queries.scans)
	}
}

func TestDriftCheckOnlyForLockedDeployment(t *testing.T) {
	t.Parallel()

	manager := newTestManagerWithDependencies(t, Dependencies{})
	defer manager.Close()

	j := newDeployedTestJob(manager, eventStreamRequest("destroy"))
	j.requestLockedDriftChecks([]stackResult{
		{name: "failed", err: errors.New("broken")},
		{name: "dependent", dependencyBlocked: true, err: stages.ErrDependencyFailed},
		{name: "deployed"},
	}, false)

	if next, _ := j.driftChecks.next(); !next.IsZero() {
		t.Fatal("only a lock conflict should schedule a follow-up, not a failure or a blocked dependent")
	}

	j.requestLockedDriftChecks([]stackResult{{name: "app", err: stages.ErrStackLocked}}, false)

	if next, _ := j.driftChecks.next(); next.IsZero() {
		t.Fatal("a locked stack is not checked again")
	}
}

func TestRecoveredRevisionNeedsConfirmation(t *testing.T) {
	t.Parallel()

	manager := newTestManagerWithDependencies(t, Dependencies{})
	defer manager.Close()

	stack := recoveredTestStack("app", "old", "destroy")

	manager.BeginRecovery()
	manager.RegisterRecovered([]RecoveredStack{stack})

	recovered := manager.jobs.jobs[stack.Request.key()]
	key := lock.StackKey("", "app")

	req := eventStreamRequest("destroy")
	req.DeployConfigs[0].Name = "app"
	req.Repository.Revision = "new"
	dc := req.DeployConfigs[0]

	for _, tc := range []struct {
		name          string
		result        stackResult
		wantRecovered bool
		wantRevision  string
	}{
		{name: "failed deployment", result: stackResult{err: errors.New("broken")}, wantRecovered: true, wantRevision: "old"},
		{name: "unchanged stack", result: stackResult{unchangedRevision: "old"}, wantRevision: "old"},
		{name: "unchanged stack at another revision", result: stackResult{unchangedRevision: "other"}, wantRecovered: true, wantRevision: "old"},
		{name: "deployment", result: stackResult{appliedRevision: "new"}, wantRevision: "new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tc.result.config, tc.result.name = dc, dc.Name
			results := []stackResult{tc.result}

			next := req
			next.recoveryRevisions = appliedStackRevisions(results)
			next.unchangedRevisions = unchangedStackRevisions(results)

			// The state must survive further jobs that do not deploy the stack.
			job := newReconciliationJob(manager, next, nil, recovered)
			job = newReconciliationJob(manager, req, nil, job)

			got := job.deployed[key]
			if got.recovered != tc.wantRecovered || got.request.Repository.Revision != tc.wantRevision {
				t.Fatalf("recovered = %t at revision %q, want %t at %q",
					got.recovered, got.request.Repository.Revision, tc.wantRecovered, tc.wantRevision)
			}

			if !recovered.deployed[key].recovered {
				t.Fatal("the new job changed the state of the previous job")
			}
		})
	}
}

func TestRecordedRevisionNeedsNoConfirmation(t *testing.T) {
	t.Parallel()

	manager := newTestManagerWithDependencies(t, Dependencies{})
	defer manager.Close()

	confirmed, unconfirmed := recoveredTestStack("confirmed", "last", "destroy"), recoveredTestStack("unconfirmed", "old", "destroy")
	confirmed.Confirmed = true

	manager.BeginRecovery()
	manager.RegisterRecovered([]RecoveredStack{confirmed, unconfirmed})

	deployed := manager.jobs.jobs[confirmed.Request.key()].deployed
	if deployed[lock.StackKey("", "confirmed")].recovered || !deployed[lock.StackKey("", "unconfirmed")].recovered {
		t.Fatalf("deployed stacks = %+v, want only the unconfirmed stack to need a confirmation", deployed)
	}
}
