package reconciliation

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"

	deployConfig "github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/stages"
	"github.com/kimdre/doco-cd/internal/webhook"
)

func recoveredTestStack(name, revision string, reconciliationEvents ...string) RecoveredStack {
	req := eventStreamRequest(reconciliationEvents...)
	dc := req.DeployConfigs[0]
	dc.Name = name
	dc.Reconciliation.Enabled = len(reconciliationEvents) > 0

	req.DeployConfigs = nil
	req.JobTrigger = stages.JobTriggerPoll
	req.Repository.Revision = revision

	return RecoveredStack{Config: dc, Request: req, Revision: revision}
}

func TestRegisterRecovered(t *testing.T) {
	t.Parallel()

	manager := newTestManagerWithDependencies(t, Dependencies{})

	destroyed := recoveredTestStack("destroyed", "one", "die")
	destroyed.Config.Destroy.Enabled = true

	first, second := recoveredTestStack("first", "one", "die"), recoveredTestStack("second", "two", "die")

	other := recoveredTestStack("other", "three", "die")
	other.Request.ConfigTarget = "prod"

	registered := manager.RegisterRecovered([]RecoveredStack{first, other, second, destroyed, recoveredTestStack("unknown", "", "die")})
	if registered != 3 || len(manager.jobs.jobs) != 2 {
		t.Fatalf("registered %d stacks in %d jobs, want 3 stacks in 2 jobs", registered, len(manager.jobs.jobs))
	}

	j := manager.jobs.jobs["repo"]

	for _, stack := range []RecoveredStack{first, second} {
		req := j.requestFor(stack.Config)
		if req.Repository.Revision != stack.Revision || len(req.recoveryRevisions) != 1 {
			t.Errorf("%s: revision = %s, pins = %v, want only %s",
				stack.Config.Name, req.Repository.Revision, req.recoveryRevisions, stack.Revision)
		}
	}

	if registered = manager.RegisterRecovered([]RecoveredStack{recoveredTestStack("first", "old", "die")}); registered != 0 ||
		manager.jobs.jobs["repo"] != j {
		t.Error("a known stack was registered again")
	}

	// Stacks are registered one by one, because their sources can be locked for a different time.
	late := recoveredTestStack("late", "four", "die")
	if registered = manager.RegisterRecovered([]RecoveredStack{late}); registered != 1 {
		t.Fatalf("registered %d late stacks, want 1", registered)
	}

	j = manager.jobs.jobs["repo"]
	for _, stack := range []RecoveredStack{first, second, late} {
		if got := j.requestFor(stack.Config).Repository.Revision; got != stack.Revision {
			t.Errorf("%s: revision = %s after a late registration, want %s", stack.Config.Name, got, stack.Revision)
		}
	}

	manager.Close()

	if registered = manager.RegisterRecovered([]RecoveredStack{first}); registered != 0 {
		t.Error("a closed manager registered a job")
	}
}

func TestActivateRecovered(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fixture := newEventStreamFixture(t, "tcp://proxy:2375")

		// The activation redeploys the missing stack. Stack locks are global and cannot be shared
		// between synctest bubbles, so the name must be unique.
		name := "app-" + uuid.NewString()

		fixture.manager.RegisterRecovered([]RecoveredStack{recoveredTestStack(name, "deployed", "die")})
		synctest.Wait()
		fixture.requireCounts(t, 0, 0)

		canceled, cancel := context.WithCancel(t.Context())
		cancel()

		if got := fixture.manager.ActivateRecovered(canceled); got != 0 {
			t.Fatalf("activated %d jobs during shutdown", got)
		}

		if got := fixture.manager.ActivateRecovered(t.Context()); got != 1 {
			t.Fatalf("activated %d jobs, want 1", got)
		}

		if got := fixture.manager.RegisterRecovered([]RecoveredStack{recoveredTestStack("late", "deployed", "die")}); got != 0 {
			t.Fatal("a running job was replaced")
		}

		synctest.Wait()
		fixture.requireCounts(t, 1, 0)

		if got := fixture.manager.ActivateRecovered(t.Context()); got != 0 {
			t.Fatalf("activated %d running jobs again", got)
		}

		fixture.manager.Close()
	})
}

func TestActivateRecoveredSkipsReplacedAndDisabledJobs(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fixture := newEventStreamFixture(t, "tcp://proxy:2375")

		disabled := recoveredTestStack("disabled", "deployed")
		disabled.Request.ConfigTarget = "disabled"

		fixture.manager.RegisterRecovered([]RecoveredStack{recoveredTestStack("app", "deployed", "die"), disabled})
		fixture.poll(t, deployedTestRequest(eventStreamRequest("die")))
		fixture.requireCounts(t, 1, 0)

		if got := fixture.manager.ActivateRecovered(t.Context()); got != 0 {
			t.Fatalf("activated %d jobs, want 0", got)
		}

		synctest.Wait()
		fixture.requireCounts(t, 1, 0)
		fixture.manager.Close()
	})
}

func TestLateRecoveryDoesNotRestoreRemovedStack(t *testing.T) {
	t.Parallel()

	manager := newTestManagerWithDependencies(t, Dependencies{})
	defer manager.Close()

	// The startup poll removed one stack and deferred the other while recovery waited for the source lock.
	req := eventStreamRequest("die")
	manager.addJob(t.Context(), req, map[*deployConfig.Config]struct{}{req.DeployConfigs[0]: {}}, nil)

	if got := manager.RegisterRecovered([]RecoveredStack{recoveredTestStack("removed", "old", "die")}); got != 0 {
		t.Fatal("recovery restored a stack removed by the startup poll")
	}

	if got := manager.RegisterRecovered([]RecoveredStack{recoveredTestStack("app", "old", "die")}); got != 1 {
		t.Fatal("recovery skipped the stack deferred by the startup poll")
	}
}

// A stack that the first deployment defers, for example because of a sync window, must stay on its deployed revision.
func TestRecoveredJobPassesRevisionToDeferredStacks(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fixture := newEventStreamFixture(t, "tcp://proxy:2375")
		stack := recoveredTestStack("app", "deployed", "die")
		stack.Request.Payload = &webhook.ParsedPayload{FullName: "webhook/name"}
		fixture.manager.RegisterRecovered([]RecoveredStack{stack})

		req := eventStreamRequest("die")
		req.Repository.Revision = "new"

		fixture.manager.addJob(t.Context(), req, map[*deployConfig.Config]struct{}{req.DeployConfigs[0]: {}}, nil)
		synctest.Wait()

		current := fixture.manager.jobs.jobs["repo"]
		if current.recovered || len(current.info.DeployConfigs) != 1 {
			t.Fatal("the deployment did not replace the recovered job")
		}

		if got := current.requestFor(current.info.DeployConfigs[0]).Repository.Revision; got != "deployed" {
			t.Fatalf("deferred stack uses revision %q, want the deployed revision", got)
		}

		// Watch both the original webhook label and the label a poll writes on redeploy.
		fixture.requireCounts(t, 2, 0)
		fixture.manager.Close()
	})
}

func TestRecoveredJobRepositoryNames(t *testing.T) {
	t.Parallel()

	manager := newTestManagerWithDependencies(t, Dependencies{})

	first := recoveredTestStack("first", "one", "die")
	first.Request.Payload = &webhook.ParsedPayload{FullName: "webhook/name"}

	second := recoveredTestStack("second", "one", "die")
	second.Config.RepositoryUrl = "https://git.example.com/other/app.git"
	second.Request.Payload = &webhook.ParsedPayload{FullName: "other/app"}

	manager.RegisterRecovered([]RecoveredStack{first, second})

	j := manager.jobs.jobs["repo"]

	got := j.repositoryNames(j.info.DeployConfigs)
	if want := []string{"webhook/name", "owner/repo", "other/app"}; !slices.Equal(got, want) {
		t.Fatalf("repository names = %v, want %v", got, want)
	}

	j.contextCLIs = map[string]contextCLIEntry{"": {cli: manager.dockerCli, swarmMode: true}}

	if subscriptions := j.eventSubscriptions(); len(subscriptions) != 1 || !subscriptions[0].key.swarmMode {
		t.Fatalf("got %d subscriptions, want one unfiltered Swarm stream", len(subscriptions))
	}
}
