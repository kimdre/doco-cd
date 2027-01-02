package swarm

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
	"gotest.tools/v3/assert"
)

type removeTaskClient struct {
	client.APIClient
	snapshots [][]swarm.Task
	calls     int
}

func (c *removeTaskClient) TaskList(context.Context, client.TaskListOptions) (client.TaskListResult, error) {
	c.calls++
	if c.calls > len(c.snapshots) {
		return client.TaskListResult{}, errors.New("unexpected task poll")
	}

	return client.TaskListResult{Items: c.snapshots[c.calls-1]}, nil
}

func TestWaitOnTasks(t *testing.T) {
	t.Parallel()

	task := func(state swarm.TaskState) swarm.Task {
		return swarm.Task{Status: swarm.TaskStatus{State: state}}
	}
	mixed := []swarm.Task{task(swarm.TaskStateShutdown), task(swarm.TaskStateRunning)}

	for _, tt := range []struct {
		name      string
		snapshots [][]swarm.Task
	}{
		{name: "tasks disappear", snapshots: [][]swarm.Task{mixed, nil}},
		{name: "task is still running", snapshots: [][]swarm.Task{mixed, mixed, {task(swarm.TaskStateShutdown), task(swarm.TaskStateComplete)}}},
		{name: "removed tasks are terminal", snapshots: [][]swarm.Task{{task(swarm.TaskStateRemove), task(swarm.TaskStateOrphaned)}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				apiClient := &removeTaskClient{snapshots: tt.snapshots}
				assert.NilError(t, waitOnTasks(t.Context(), apiClient, "stack"))
				assert.Equal(t, apiClient.calls, len(tt.snapshots))
			})
		})
	}
}

type removeNetworkClient struct {
	client.APIClient
	errs  []error
	calls int
}

func (c *removeNetworkClient) NetworkRemove(context.Context, string, client.NetworkRemoveOptions) (client.NetworkRemoveResult, error) {
	c.calls++

	return client.NetworkRemoveResult{}, c.errs[min(c.calls, len(c.errs))-1]
}

func TestRemoveNetwork(t *testing.T) {
	t.Parallel()

	usedByTask := errors.New("rpc error: code = FailedPrecondition desc = network net is in use by task task-id")
	usedByService := errors.New("rpc error: code = FailedPrecondition desc = network net is in use by service service-id")

	for _, tt := range []struct {
		name      string
		errs      []error
		wantErr   error
		wantCalls int
		wantTime  time.Duration
	}{
		{name: "removed at once", errs: []error{nil}, wantCalls: 1},
		{name: "task is released", errs: []error{usedByTask, usedByTask, nil}, wantCalls: 3, wantTime: 2 * networkRemoveInterval},
		{name: "task is never released", errs: []error{usedByTask}, wantErr: usedByTask, wantCalls: 101, wantTime: networkRemoveTimeout},
		{name: "other service uses the network", errs: []error{usedByService}, wantErr: usedByService, wantCalls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				apiClient := &removeNetworkClient{errs: tt.errs}
				start := time.Now()

				assert.ErrorIs(t, removeNetwork(t.Context(), apiClient, "net"), tt.wantErr)
				assert.Equal(t, apiClient.calls, tt.wantCalls)
				assert.Equal(t, time.Since(start), tt.wantTime)
			})
		})
	}

	t.Run("canceled", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		err := removeNetwork(ctx, &removeNetworkClient{errs: []error{usedByTask}}, "net")
		assert.ErrorIs(t, err, context.Canceled)
		assert.ErrorIs(t, err, usedByTask)
	})
}
