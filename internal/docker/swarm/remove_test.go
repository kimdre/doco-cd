package swarm

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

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
