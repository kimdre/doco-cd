package main

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/logger"
	"github.com/kimdre/doco-cd/internal/selfupdate"
	"github.com/kimdre/doco-cd/internal/test"
)

func TestResolveSelfUpdateRole(t *testing.T) {
	t.Parallel()

	record := selfupdate.Record{
		Predecessor: selfupdate.ContainerRef{ID: "old"},
		Successor:   selfupdate.ContainerRef{ID: "new"},
	}

	restored := selfupdate.Record{
		Predecessor: selfupdate.ContainerRef{ID: "old"},
		Restored:    selfupdate.ContainerRef{ID: "restored"},
	}

	tests := []struct {
		name   string
		record selfupdate.Record
		ownID  string
		want   selfUpdateRole
	}{
		{name: "predecessor", record: record, ownID: "old", want: rolePredecessor},
		{name: "successor", record: record, ownID: "new", want: roleSuccessor},
		{name: "restored predecessor", record: restored, ownID: "restored", want: rolePredecessor},
		// The applier creates the successor, so the record does not name it.
		{name: "unnamed successor", record: record, ownID: "created-by-the-applier", want: roleSuccessor},
		{name: "no container id", record: record, want: roleUnknown},
		{name: "record without a predecessor", record: selfupdate.Record{}, ownID: "whatever", want: roleUnknown},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := resolveSelfUpdateRole(tt.record, tt.ownID); got != tt.want {
				t.Errorf("role = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSelfUpdateFinalizationRetriesReporting(t *testing.T) {
	t.Parallel()

	store := selfupdate.NewStore(t.TempDir())

	record := selfupdate.Record{ID: "report-retry", State: selfupdate.StateFinalising}
	if err := store.Create(&record); err != nil {
		t.Fatal(err)
	}

	attempts := 0

	retrySelfUpdateFinalization(t.Context(), logger.New(slog.LevelError), store, record.ID, func(current selfupdate.Record) error {
		attempts++

		if current.State != selfupdate.StateFinalising {
			t.Fatalf("retry lost the persisted finalization state: %s", current.State)
		}

		if attempts == 1 {
			return errors.Join(errSelfUpdateReportPending, errors.New("reporting backend unavailable"))
		}

		return store.Remove(current.ID)
	})

	if attempts != 2 {
		t.Fatalf("reporting attempts = %d, want 2", attempts)
	}

	if active, err := store.Active(); err != nil || active != nil {
		t.Fatalf("acknowledged report still blocks the next handover: %+v, %v", active, err)
	}
}

// TestWaitForDrainReadsCurrentJournal checks the persisted handover state
// rather than trusting the caller's initial record, and that a timeout cannot
// authorize takeover before the predecessor records its drain.
func TestWaitForDrainReadsCurrentJournal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		initial selfupdate.State
		change  string
		ready   bool
		state   selfupdate.State
		wantErr error
	}{
		{name: "drained", change: "drain", ready: true, state: selfupdate.StateDrained},
		{name: "aborted", change: "abort", state: selfupdate.StateAborted},
		{name: "record removed", change: "remove"},
		{name: "timeout before drain", state: selfupdate.StateStarted, wantErr: context.DeadlineExceeded},
		{name: "start not yet recorded", initial: selfupdate.StateStaged, state: selfupdate.StateStaged, wantErr: context.DeadlineExceeded},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			store := selfupdate.NewStore(t.TempDir())

			record := selfupdate.Record{ID: "handover", State: cmp.Or(tt.initial, selfupdate.StateStarted)}
			if err := store.Create(&record); err != nil {
				t.Fatal(err)
			}

			switch tt.change {
			case "drain":
				updated, err := store.Update(record, selfupdate.StateHandover, selfupdate.ActorPredecessor)
				if err != nil {
					t.Fatal(err)
				}

				if _, err = store.Update(updated, selfupdate.StateDrained, selfupdate.ActorPredecessor); err != nil {
					t.Fatal(err)
				}
			case "abort":
				if _, err := store.Update(record, selfupdate.StateAborted, selfupdate.ActorPredecessor); err != nil {
					t.Fatal(err)
				}
			case "remove":
				if err := store.Remove(record.ID); err != nil {
					t.Fatal(err)
				}
			}

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
			defer cancel()

			current, ready, err := waitForDrain(ctx, logger.New(slog.LevelError), store, record)
			if !errors.Is(err, tt.wantErr) || ready != tt.ready || current.State != tt.state {
				t.Fatalf("waitForDrain() = %s, %v, %v; want %s, %v, %v",
					current.State, ready, err, tt.state, tt.ready, tt.wantErr)
			}
		})
	}
}

// TestSuccessorWaitsForRecordedStart checks that a scale-out successor which
// booted before the predecessor recorded its start waits instead of giving up.
func TestSuccessorWaitsForRecordedStart(t *testing.T) {
	t.Parallel()

	store := selfupdate.NewStore(t.TempDir())

	record := selfupdate.Record{
		ID: "handover", State: selfupdate.StateStaged, Strategy: selfupdate.StrategyScaleOut,
		Predecessor: selfupdate.ContainerRef{ID: "old"},
		Successor:   selfupdate.ContainerRef{ID: "new"},
	}
	if err := store.Create(&record); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()

	err := finalizeAsSuccessor(ctx, logger.New(slog.LevelError), &finalizerDockerClient{}, nil, store, record, "new")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("finalizeAsSuccessor() = %v, want it to keep waiting", err)
	}
}

type finalizerDockerClient struct {
	client.APIClient
	stopErr     error
	removeErr   error
	inspectErr  error
	unhealthy   bool
	stops       int
	removes     int
	removedIDs  []string
	list        []container.Summary
	listErr     error
	pruned      string
	pruneErr    error
	pruneOpts   client.ImageRemoveOptions
	beforePrune []string
}

func (c *finalizerDockerClient) ImageRemove(_ context.Context, id string, opts client.ImageRemoveOptions) (client.ImageRemoveResult, error) {
	c.pruned = id
	c.pruneOpts = opts
	c.beforePrune = slices.Clone(c.removedIDs)

	return client.ImageRemoveResult{}, c.pruneErr
}

func TestSuccessorPrunesPredecessorImage(t *testing.T) {
	const imageID = "sha256:old"

	for _, tc := range []struct {
		name      string
		state     selfupdate.State
		image     string
		listErr   error
		pruneErr  error
		wantPrune bool
	}{
		{name: "scale-out", state: selfupdate.StateDrained, image: imageID, wantPrune: true},
		{name: "applier", state: selfupdate.StateApplied, image: imageID, wantPrune: true},
		{name: "disabled or legacy", state: selfupdate.StateApplied},
		{name: "rollback", state: selfupdate.StateRolledBack, image: imageID},
		{name: "cleanup incomplete", state: selfupdate.StateApplied, image: imageID, listErr: errors.New("list failed")},
		{name: "replay", state: selfupdate.StateFinalising, image: imageID, pruneErr: errdefs.ErrNotFound, wantPrune: true},
		{name: "in use", state: selfupdate.StateApplied, image: imageID, pruneErr: errdefs.ErrConflict, wantPrune: true},
		{name: "nonfatal error", state: selfupdate.StateApplied, image: imageID, pruneErr: errors.New("denied"), wantPrune: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := selfupdate.NewStore(t.TempDir())

			record := selfupdate.Record{
				ID: "handover", State: tc.state, Stack: "self",
				Predecessor: selfupdate.ContainerRef{ID: "old"},
				Deploy:      selfupdate.DeployInfo{PruneImageID: tc.image},
			}
			if err := store.Create(&record); err != nil {
				t.Fatal(err)
			}

			current, err := store.Load(record.ID)
			if err != nil {
				t.Fatal(err)
			}

			apiClient := &finalizerDockerClient{
				list: []container.Summary{{ID: "applier"}}, listErr: tc.listErr, pruneErr: tc.pruneErr,
			}

			err = finalizeAsSuccessor(t.Context(), logger.New(slog.LevelError), apiClient, nil, store, current, "new")
			if !errors.Is(err, tc.listErr) {
				t.Fatal(err)
			}

			if !tc.wantPrune {
				if apiClient.pruned != "" {
					t.Fatalf("unexpected removal of %s", apiClient.pruned)
				}

				return
			}

			if apiClient.pruned != imageID || apiClient.pruneOpts.Force || apiClient.pruneOpts.PruneChildren ||
				!slices.Equal(apiClient.beforePrune, []string{"old", "applier"}) {
				t.Fatalf("removed %q with %+v after %v", apiClient.pruned, apiClient.pruneOpts, apiClient.beforePrune)
			}
		})
	}
}

func TestSuccessorPrunesPredecessorImageDockerIntegration(t *testing.T) {
	if os.Getenv("DOCO_CD_RUN_DOCKER_INTEGRATION_TESTS") != "1" {
		t.Skip("Docker integration tests are not enabled")
	}

	ctx := t.Context()
	stack := test.ComposeUp(ctx, t, test.WithName(test.ConvertTestName(t.Name())), test.WithYAML(`
services:
  successor:
    image: alpine:3.22
    command: sleep 300
`))
	cli := stack.Client
	successor := stack.ServiceContainerID(ctx, t, "successor")

	// Give the test its own image ID. Never prune a shared fixture image.
	image, err := cli.ContainerCommit(ctx, successor, client.ContainerCommitOptions{Comment: successor})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if _, err := cli.ImageRemove(context.Background(), image.ID, client.ImageRemoveOptions{}); err != nil && !errdefs.IsNotFound(err) {
			t.Error(err)
		}
	})

	consumer, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Image: image.ID})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if _, err := cli.ContainerRemove(context.Background(), consumer.ID, client.ContainerRemoveOptions{Force: true}); err != nil && !errdefs.IsNotFound(err) {
			t.Error(err)
		}
	})

	if _, err = cli.ContainerStart(ctx, consumer.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}

	finalize := func(wantRemoved bool) {
		t.Helper()

		store := selfupdate.NewStore(t.TempDir())

		record := selfupdate.Record{
			ID: "handover", State: selfupdate.StateFinalising, Stack: stack.Name,
			Deploy: selfupdate.DeployInfo{PruneImageID: image.ID},
		}
		if err := store.Create(&record); err != nil {
			t.Fatal(err)
		}

		if err := finalizeAsSuccessor(ctx, logger.New(slog.LevelWarn), cli, nil, store, record, successor); err != nil {
			t.Fatal(err)
		}

		if _, err := cli.ImageInspect(ctx, image.ID); (wantRemoved && !errdefs.IsNotFound(err)) || (!wantRemoved && err != nil) {
			t.Fatalf("inspect predecessor image: %v, want removed=%t", err, wantRemoved)
		}
	}

	finalize(false)

	if _, err = cli.ContainerStop(ctx, consumer.ID, client.ContainerStopOptions{}); err != nil {
		t.Fatal(err)
	}

	finalize(false)

	if _, err = cli.ContainerRemove(ctx, consumer.ID, client.ContainerRemoveOptions{}); err != nil {
		t.Fatal(err)
	}

	finalize(true)

	if _, err = cli.ContainerInspect(ctx, successor, client.ContainerInspectOptions{}); err != nil {
		t.Fatal(err)
	}
}

// ContainerStop records stop attempts for the finalizer tests.
func (c *finalizerDockerClient) ContainerStop(context.Context, string, client.ContainerStopOptions) (client.ContainerStopResult, error) {
	c.stops++

	return client.ContainerStopResult{}, c.stopErr
}

// ContainerRemove records removal attempts and returns the configured error.
func (c *finalizerDockerClient) ContainerRemove(_ context.Context, id string, _ client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	c.removes++
	c.removedIDs = append(c.removedIDs, id)

	return client.ContainerRemoveResult{}, c.removeErr
}

// ContainerList exposes configured containers or a listing error.
func (c *finalizerDockerClient) ContainerList(context.Context, client.ContainerListOptions) (client.ContainerListResult, error) {
	return client.ContainerListResult{Items: c.list}, c.listErr
}

// ContainerUpdate accepts restart-policy updates, such as lifting the applier's
// restart limit before the drain.
func (c *finalizerDockerClient) ContainerUpdate(context.Context, string, client.ContainerUpdateOptions) (client.ContainerUpdateResult, error) {
	return client.ContainerUpdateResult{}, nil
}

// ContainerInspect returns the configured successor state for recovery tests.
func (c *finalizerDockerClient) ContainerInspect(context.Context, string, client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if c.inspectErr != nil {
		return client.ContainerInspectResult{}, c.inspectErr
	}

	state := &container.State{Running: true}
	if c.unhealthy {
		state.Health = &container.Health{Status: container.Unhealthy}
	}

	return client.ContainerInspectResult{Container: container.InspectResponse{State: state}}, nil
}

// TestRemoveSelfUpdateLeftoversPreservesFailedCleanup keeps cleanup failures
// recoverable instead of discarding their journal records.
func TestRemoveSelfUpdateLeftoversPreservesFailedCleanup(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		stopErr    error
		removeErr  error
		wantErr    bool
		wantRemove bool
	}{
		{name: "stop fails", stopErr: errdefs.ErrUnavailable, wantErr: true},
		{name: "remove fails", removeErr: errdefs.ErrUnavailable, wantErr: true, wantRemove: true},
		{name: "already gone", stopErr: errdefs.ErrNotFound, removeErr: errdefs.ErrNotFound, wantRemove: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			apiClient := &finalizerDockerClient{stopErr: tt.stopErr, removeErr: tt.removeErr}
			record := selfupdate.Record{Predecessor: selfupdate.ContainerRef{ID: "old"}, Stack: "self"}

			err := removeSelfUpdateLeftovers(t.Context(), logger.New(slog.LevelError), apiClient, record)
			if (err != nil) != tt.wantErr {
				t.Fatalf("removeSelfUpdateLeftovers() error = %v; wantErr %v", err, tt.wantErr)
			}

			if got := apiClient.removes > 0; got != tt.wantRemove {
				t.Errorf("removed predecessor = %v, want %v", got, tt.wantRemove)
			}
		})
	}
}

// TestWaitForApplierDoesNotTreatTimeoutAsCompletion prevents a timed-out
// readiness wait from being mistaken for a completed apply.
func TestWaitForApplierDoesNotTreatTimeoutAsCompletion(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()

	apiClient := &finalizerDockerClient{}

	record := selfupdate.Record{ID: "applying", Applier: selfupdate.ContainerRef{ID: "clone"}}
	if err := waitForApplier(ctx, logger.New(slog.LevelError), apiClient, record); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waitForApplier() error = %v, want context deadline exceeded", err)
	}

	apiClient.inspectErr = errdefs.ErrUnavailable
	if err := waitForApplier(t.Context(), logger.New(slog.LevelError), apiClient, record); !errors.Is(err, errdefs.ErrUnavailable) {
		t.Fatalf("waitForApplier() error = %v, want Docker error", err)
	}
}

// TestPredecessorRestartRollsBackUnhealthyStartedSuccessor checks recovery
// after a successor starts but fails its health gate.
func TestPredecessorRestartRollsBackUnhealthyStartedSuccessor(t *testing.T) {
	previous := docker.SelfUpdateConfig()

	docker.ConfigureSelfUpdate(docker.SelfUpdateOptions{
		Identity: selfupdate.Identity{ContainerID: "old"},
	})
	t.Cleanup(func() { docker.ConfigureSelfUpdate(previous) })

	store := selfupdate.NewStore(t.TempDir())
	record := selfupdate.Record{
		ID:          "started",
		State:       selfupdate.StateStarted,
		Stack:       "self",
		Predecessor: selfupdate.ContainerRef{ID: "old"},
		Successor:   selfupdate.ContainerRef{ID: "unhealthy"},
		Source:      selfupdate.SourceInfo{CommitSHA: "new", ProjectHash: "changed"},
	}

	if err := store.Create(&record); err != nil {
		t.Fatal(err)
	}

	apiClient := &finalizerDockerClient{unhealthy: true}
	if err := finalizeAsPredecessor(t.Context(), logger.New(slog.LevelError), apiClient, nil, store, record); err != nil {
		t.Fatal(err)
	}

	if apiClient.stops != 0 {
		t.Errorf("stopped predecessor %d times; want 0", apiClient.stops)
	}

	for _, id := range apiClient.removedIDs {
		if id != "unhealthy" {
			t.Errorf("removed %s instead of the unhealthy successor", id)
		}
	}

	if _, err := store.Load(record.ID); !errors.Is(err, selfupdate.ErrNoRecord) {
		t.Errorf("record still active after rollback: %v", err)
	}

	if _, poisoned, err := store.IsPoisoned("", "self", "new", "changed"); err != nil || !poisoned {
		t.Errorf("failed revision not poisoned: poisoned=%v, err=%v", poisoned, err)
	}
}

// TestRemoveAbortedSuccessorDiscoversUnrecordedCandidate checks cleanup when
// the replacement container ID was never journaled.
func TestRemoveAbortedSuccessorDiscoversUnrecordedCandidate(t *testing.T) {
	t.Parallel()

	record := selfupdate.Record{
		Stack:       "self",
		Service:     "doco-cd",
		Predecessor: selfupdate.ContainerRef{ID: "old"},
	}

	apiClient := &finalizerDockerClient{list: []container.Summary{{ID: "old"}, {ID: "candidate"}}}
	if err := removeAbortedSuccessor(t.Context(), apiClient, record); err != nil {
		t.Fatal(err)
	}

	if len(apiClient.removedIDs) != 1 || apiClient.removedIDs[0] != "candidate" {
		t.Errorf("removed IDs = %v; want only the unrecorded candidate", apiClient.removedIDs)
	}

	apiClient.list = append(apiClient.list, container.Summary{ID: "another"})

	apiClient.removedIDs = nil
	if err := removeAbortedSuccessor(t.Context(), apiClient, record); err == nil {
		t.Fatal("ambiguous successor list must not remove an arbitrary container")
	}

	if len(apiClient.removedIDs) != 0 {
		t.Errorf("removed candidates despite ambiguity: %v", apiClient.removedIDs)
	}
}

// TestApplierFinished checks when Docker will not run the applier again.
func TestApplierFinished(t *testing.T) {
	t.Parallel()

	bounded := &container.HostConfig{RestartPolicy: container.RestartPolicy{
		Name: container.RestartPolicyOnFailure, MaximumRetryCount: 3,
	}}
	unbounded := &container.HostConfig{RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyOnFailure}}

	for _, tc := range []struct {
		name     string
		inspect  container.InspectResponse
		finished bool
	}{
		{name: "running", inspect: container.InspectResponse{State: &container.State{Running: true}, HostConfig: bounded}},
		{name: "restarting", inspect: container.InspectResponse{State: &container.State{Restarting: true, ExitCode: 1}, RestartCount: 3, HostConfig: bounded}},
		{name: "clean exit", inspect: container.InspectResponse{State: &container.State{}, HostConfig: bounded}, finished: true},
		{name: "dead", inspect: container.InspectResponse{State: &container.State{Dead: true}, HostConfig: bounded}, finished: true},
		{name: "failed with restarts left", inspect: container.InspectResponse{State: &container.State{ExitCode: 1}, RestartCount: 2, HostConfig: bounded}},
		{name: "failed with restarts exhausted", inspect: container.InspectResponse{State: &container.State{ExitCode: 1}, RestartCount: 3, HostConfig: bounded}, finished: true},
		{name: "failed without restart limit", inspect: container.InspectResponse{State: &container.State{ExitCode: 1}, RestartCount: 9, HostConfig: unbounded}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := applierFinished(tc.inspect); got != tc.finished {
				t.Errorf("applierFinished() = %t, want %t", got, tc.finished)
			}
		})
	}
}

// The predecessor stops before it can store the deployment, so the successor has to do it.
func TestSuccessorStoresDeploymentRecord(t *testing.T) {
	dataMountPath := t.TempDir()
	previous := docker.SelfUpdateConfig()

	docker.ConfigureSelfUpdate(docker.SelfUpdateOptions{DataMountPath: dataMountPath})
	t.Cleanup(func() { docker.ConfigureSelfUpdate(previous) })

	store := selfupdate.NewStore(dataMountPath)
	record := selfupdate.Record{
		ID: "handover", State: selfupdate.StateFinalising, Stack: "doco-cd",
		Predecessor: selfupdate.ContainerRef{ID: "old"},
		Source:      selfupdate.SourceInfo{CommitSHA: "updated"},
		Labels: map[string]string{
			docker.DocoCDLabels.Deployment.Name:      "doco-cd",
			docker.DocoCDLabels.Deployment.CommitSHA: "updated",
			docker.DocoCDLabels.Deployment.Timestamp: "2025-01-01T10:00:00Z",
		},
	}

	if err := store.Create(&record); err != nil {
		t.Fatal(err)
	}

	if err := finalizeAsSuccessor(t.Context(), logger.New(slog.LevelError), &finalizerDockerClient{}, nil, store, record, "new"); err != nil {
		t.Fatal(err)
	}

	records, err := docker.NewDeploymentRecords(dataMountPath).List("")
	if err != nil {
		t.Fatal(err)
	}

	if len(records) != 1 || records[0].Labels[docker.DocoCDLabels.Deployment.CommitSHA] != "updated" {
		t.Errorf("deployment records = %+v, want the updated revision", records)
	}
}
