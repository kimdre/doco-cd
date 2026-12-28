package scheduler

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kimdre/doco-cd/internal/docker"
)

func TestNextScheduledRun_PreservesScheduleAlignment(t *testing.T) {
	t.Parallel()

	schedule, err := docker.ParseJobScheduleExpression("@every 1m")
	if err != nil {
		t.Fatalf("ParseJobScheduleExpression() failed: %v", err)
	}

	scheduledAt := time.Date(2026, time.May, 9, 12, 0, 0, 0, time.UTC)
	now := scheduledAt.Add(250 * time.Millisecond)

	got := nextScheduledRun(schedule, scheduledAt, now)

	want := scheduledAt.Add(time.Minute)
	if !got.Equal(want) {
		t.Fatalf("nextScheduledRun() = %s, want %s", got.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
	}
}

func TestNextScheduledRun_SkipsMissedRunsWithoutDrift(t *testing.T) {
	t.Parallel()

	schedule, err := docker.ParseJobScheduleExpression("@every 1m")
	if err != nil {
		t.Fatalf("ParseJobScheduleExpression() failed: %v", err)
	}

	scheduledAt := time.Date(2026, time.May, 9, 12, 0, 0, 0, time.UTC)
	now := scheduledAt.Add(3*time.Minute + 30*time.Second)

	got := nextScheduledRun(schedule, scheduledAt, now)

	want := time.Date(2026, time.May, 9, 12, 4, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("nextScheduledRun() = %s, want %s", got.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
	}
}

func TestGetNearestNextRun(t *testing.T) {
	t.Parallel()

	want := time.Date(2026, time.May, 9, 12, 1, 0, 0, time.UTC)

	got, ok := getNearestNextRun(map[string]scheduledJobState{
		"later": {
			nextRun: time.Date(2026, time.May, 9, 12, 5, 0, 0, time.UTC),
		},
		"earlier": {
			nextRun: want,
		},
		"zero": {},
	})
	if !ok {
		t.Fatalf("getNearestNextRun() reported no next run")
	}

	if !got.Equal(want) {
		t.Fatalf("getNearestNextRun() = %s, want %s", got.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
	}
}

func TestParseJobScheduleExpression_NextRunUsesLocalTimezone_Berlin(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatalf("time.LoadLocation() failed: %v", err)
	}

	originalLocal := time.Local
	time.Local = berlin

	t.Cleanup(func() {
		time.Local = originalLocal
	})

	schedule, err := docker.ParseJobScheduleExpression("0 */6 * * *")
	if err != nil {
		t.Fatalf("ParseJobScheduleExpression() failed: %v", err)
	}

	now := time.Date(2026, time.May, 11, 0, 30, 0, 0, time.Local)
	got := schedule.Next(now)
	want := time.Date(2026, time.May, 11, 6, 0, 0, 0, time.Local)

	if !got.Equal(want) {
		t.Fatalf("schedule.Next() = %s, want %s", got.Format(time.RFC3339), want.Format(time.RFC3339))
	}
}

func TestManagerHoldsRecovered(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		contexts *docker.ContextRegistry
	}{
		{name: "no contexts"},
		{name: "failed context list", contexts: func() *docker.ContextRegistry {
			registry := docker.NewContextRegistry(nil, docker.ContextRegistryOptions{})
			_ = registry.Close()

			return registry
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var wg sync.WaitGroup

			manager := NewManager(tc.contexts, slog.New(slog.DiscardHandler), &wg, nil, nil, nil, docker.ScheduledComposeOptions{})

			select {
			case <-manager.HoldsRecovered():
				t.Fatal("holds were reported as recovered before the start")
			default:
			}

			ctx, cancel := context.WithCancel(t.Context())
			manager.Start(ctx)

			select {
			case <-manager.HoldsRecovered():
			case <-time.After(5 * time.Second):
				t.Error("a scheduler without workers blocks the reconciliation")
			}

			cancel()
			wg.Wait()
		})
	}
}

type recordingStopHolds struct {
	held atomic.Int32
}

func (h *recordingStopHolds) MarkSchedulerStopHeld(string, string, string)   { h.held.Add(1) }
func (h *recordingStopHolds) UnmarkSchedulerStopHeld(string, string, string) {}

func TestSchedulerReportsRecoveredAfterStopHolds(t *testing.T) {
	t.Parallel()

	worker, _ := newRunTestWorker(t, func(_ http.ResponseWriter, r *http.Request) {
		// The recovered run does not finish, so its hold stays active.
		<-r.Context().Done()
	})
	holds := &recordingStopHolds{}
	worker.stopHoldTracker = holds
	worker.executions = newExecutionStore(t.TempDir())
	worker.wg = &sync.WaitGroup{}
	worker.recovered = make(chan struct{})

	record := worker.newExecutionRecord("active-run", testRunJob(), docker.JobScheduleConfig{ExecutionMode: docker.JobExecutionModeOneOff})

	record.Finalization.StopServices = []docker.StopServiceRef{{Service: "database"}}
	if err := worker.executions.create(&record); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		worker.run(ctx)
	}()

	select {
	case <-worker.recovered:
		if holds.held.Load() != 1 {
			t.Error("recovery was reported before the stop hold was restored")
		}
	case <-time.After(5 * time.Second):
		t.Error("worker did not report the finished recovery")
	}

	cancel()
	<-done
	worker.wg.Wait()
}
