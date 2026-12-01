package reconciliation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"testing/synctest"

	deployConfig "github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/selfupdate"
	"github.com/kimdre/doco-cd/internal/stages"
	"github.com/kimdre/doco-cd/internal/webhook"
)

func dependencyTestConfig(name string, deps ...string) *deployConfig.Config {
	return &deployConfig.Config{Name: name, DependsOn: deps}
}

// newChainWaiter returns a waiter for the chain c -> b -> a.
func newChainWaiter(t *testing.T) *dependencyWaiter {
	t.Helper()

	w, err := newDependencyWaiter([]*deployConfig.Config{
		dependencyTestConfig("a"),
		dependencyTestConfig("b", "a"),
		dependencyTestConfig("c", "b"),
	})
	if err != nil {
		t.Fatal(err)
	}

	return w
}

func TestDependencyWaiter_WaitsForDependency(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newChainWaiter(t)

		if err := w.wait(t.Context(), 0); err != nil {
			t.Fatalf("a has no dependencies, got %v", err)
		}

		result := make(chan error, 1)

		go func() {
			result <- w.wait(t.Context(), 1)
		}()

		synctest.Wait()

		select {
		case err := <-result:
			t.Fatalf("b must wait for a, got %v", err)
		default:
		}

		w.finish(0, nil)
		synctest.Wait()

		if err := <-result; err != nil {
			t.Fatalf("expected b to continue, got %v", err)
		}
	})
}

func TestDependencyWaiter_FailureBlocksDependentsTransitively(t *testing.T) {
	t.Parallel()

	w := newChainWaiter(t)

	w.finish(0, errors.New("deploy failed"))

	errB := w.wait(t.Context(), 1)
	if !errors.Is(errB, stages.ErrDependencyFailed) {
		t.Fatalf("expected ErrDependencyFailed for b, got %v", errB)
	}

	w.finish(1, errB)

	errC := w.wait(t.Context(), 2)
	if !errors.Is(errC, stages.ErrDependencyFailed) {
		t.Fatalf("expected ErrDependencyFailed for c, got %v", errC)
	}
}

func TestDependencyWaiter_NonFailureOutcomesUnblock(t *testing.T) {
	t.Parallel()

	tests := map[string]error{
		"success":      nil,
		"paused":       stages.ErrDeploymentPaused,
		"wrapped skip": fmt.Errorf("outside sync window: %w", stages.ErrSkipDeployment),
		"handover":     selfupdate.ErrHandover,
	}

	for name, outcome := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := newChainWaiter(t)
			w.finish(0, outcome)

			if err := w.wait(t.Context(), 1); err != nil {
				t.Fatalf("expected b to continue, got %v", err)
			}
		})
	}
}

func TestDependencyWaiter_ContextCancel(t *testing.T) {
	t.Parallel()

	w := newChainWaiter(t)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := w.wait(ctx, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	w.finish(0, nil)

	if err := w.wait(ctx, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("a finished dependency must not admit a canceled deployment, got %v", err)
	}
}

func TestReconciliationKeepsRevisionOfDependencyBlockedStack(t *testing.T) {
	t.Parallel()

	old := dependencyTestConfig("existing")
	existing := dependencyTestConfig("existing", "db")
	added := dependencyTestConfig("added", "db")
	free := dependencyTestConfig("free")
	previous := &job{info: syncWindowTestRequest("deployed", "", old)}
	req := syncWindowTestRequest("pending", "", existing, added, free)
	deferred := deferUnstartedStacks(nil, []stackResult{
		{config: existing, err: stages.ErrDependencyFailed, dependencyBlocked: true},
		{config: added, err: context.Canceled, dependencyBlocked: true},
		{config: free},
	})
	info, carried, pinned := reconciliationJobInfo(req, deferred, previous)
	next := &job{info: info, carried: carried}

	if !slices.Equal(info.DeployConfigs, []*deployConfig.Config{old, free}) ||
		next.requestFor(old).Repository.Revision != "deployed" || next.requestFor(free).Repository.Revision != "pending" {
		t.Fatalf("recovery must keep the deployed config for %q and adopt the new config for %q", old.Name, free.Name)
	}

	if !slices.Equal(pinned, []*deployConfig.Config{added}) {
		t.Fatalf("pinned configs = %v, want the blocked stack with no prior deployment", pinned)
	}
}

func TestDependencyWaiter_FinishOnlyOnce(t *testing.T) {
	t.Parallel()

	w := newChainWaiter(t)

	w.finish(0, nil)
	w.finish(0, errors.New("late failure"))

	if err := w.wait(t.Context(), 1); err != nil {
		t.Fatalf("the second finish call must have no effect, got %v", err)
	}
}

func TestDependencyWaiter_RejectsCycle(t *testing.T) {
	t.Parallel()

	_, err := newDependencyWaiter([]*deployConfig.Config{
		dependencyTestConfig("a", "b"),
		dependencyTestConfig("b", "a"),
	})
	if !errors.Is(err, deployConfig.ErrInvalidDependency) {
		t.Fatalf("expected ErrInvalidDependency, got %v", err)
	}
}

func TestDependencyWaiter_Dependencies(t *testing.T) {
	t.Parallel()

	w, err := newDependencyWaiter([]*deployConfig.Config{
		dependencyTestConfig("db"),
		dependencyTestConfig("cache"),
		dependencyTestConfig("web", "db", "cache", "not-in-run"),
	})
	if err != nil {
		t.Fatal(err)
	}

	if got := w.dependencies(2); !slices.Equal(got, []string{"db", "cache"}) {
		t.Fatalf("unexpected dependencies: %q", got)
	}

	if got := w.dependencies(0); len(got) != 0 {
		t.Fatalf("db has no dependencies, got %q", got)
	}
}

func TestDeployWithContexts_FilteredStackDoesNotWaitForDependencies(t *testing.T) {
	t.Parallel()

	filtered := dependencyTestConfig("filtered", "db")
	filtered.WebhookEventFilter = "^refs/heads/feature$"
	req := DeployRequest{
		Logger:     slog.New(slog.DiscardHandler),
		JobTrigger: stages.JobTriggerWebhook,
		Payload:    &webhook.ParsedPayload{Ref: "refs/heads/main"},
		DeployConfigs: []*deployConfig.Config{
			dependencyTestConfig("db"),
			filtered,
			dependencyTestConfig("web", "filtered"),
		},
	}
	dockerErr := errors.New("docker context is unavailable")
	contexts := map[string]deployContextCLI{"": {err: dockerErr}}
	m := new(Manager)

	results, err := m.deployWithContexts(t.Context(), req, contexts, nil)
	if !errors.Is(err, dockerErr) {
		t.Fatalf("run error = %v, want the Docker error", err)
	}

	want := map[string]error{"db": dockerErr, "filtered": stages.ErrWebhookFilterMismatch, "web": dockerErr}
	for _, result := range results {
		if !errors.Is(result.err, want[result.name]) {
			t.Errorf("%s error = %v, want %v", result.name, result.err, want[result.name])
		}
	}
}
