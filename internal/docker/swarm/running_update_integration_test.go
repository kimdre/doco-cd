package swarm

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/docker/cli/cli/command"
	composetypes "github.com/docker/cli/cli/compose/types"
	swarmTypes "github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/docker/options"
	"github.com/kimdre/doco-cd/internal/test"
)

const (
	runningUpdateMonitor = 10 * time.Second
	runningUpdateGood    = "sleep 600"
	// The task fails within the monitor period, but after the deployment that started it timed out.
	runningUpdateBad = "sleep 6; exit 1"
)

// runningUpdateStack deploys a stack with one service through RunDeploy.
type runningUpdateStack struct {
	cli      command.Cli
	name     string
	replicas uint64
}

func newRunningUpdateStack(t *testing.T, replicas uint64) *runningUpdateStack {
	t.Helper()

	if testing.Short() {
		t.Skip("skipping swarm running update integration test in short mode")
	}

	dockerCli := getDockerCli(t)
	if !resolveTestSwarmMode(t, dockerCli.Client()) {
		t.Skip("swarm mode is not enabled, skipping running update integration test")
	}

	s := &runningUpdateStack{cli: dockerCli, name: test.ConvertTestName(t.Name()), replicas: replicas}

	t.Cleanup(func() {
		if err := RunRemove(context.Background(), dockerCli, options.Remove{Namespaces: []string{s.name}}); err != nil {
			t.Errorf("remove stack: %v", err)
		}
	})

	return s
}

func (s *runningUpdateStack) deploy(t *testing.T, revision, script string, timeout time.Duration, constraints ...string) error {
	t.Helper()

	grace := composetypes.Duration(time.Second)

	return RunDeploy(t.Context(), s.cli, &options.Deploy{Namespace: s.name, ResolveImage: ResolveImageNever, Timeout: timeout}, &composetypes.Config{
		Version: "3.13",
		Services: composetypes.Services{{
			Name:            "web",
			Image:           "busybox:latest",
			Command:         composetypes.ShellCommand{"sh", "-c", script},
			StopGracePeriod: &grace,
			Deploy: composetypes.DeployConfig{
				Replicas:  &s.replicas,
				Labels:    composetypes.Labels{"revision": revision},
				Placement: composetypes.Placement{Constraints: constraints},
				UpdateConfig: &composetypes.UpdateConfig{
					FailureAction: string(swarmTypes.UpdateFailureActionRollback),
					Monitor:       composetypes.Duration(runningUpdateMonitor),
				},
			},
		}},
	})
}

func (s *runningUpdateStack) mustDeploy(t *testing.T, revision, script string) {
	t.Helper()

	if err := s.deploy(t, revision, script, time.Minute); err != nil {
		t.Fatalf("deploy %s: %v", revision, err)
	}
}

// startUpdate deploys a revision with a timeout that ends while Swarm still updates the service.
func (s *runningUpdateStack) startUpdate(t *testing.T, revision, script string, constraints ...string) {
	t.Helper()

	if err := s.deploy(t, revision, script, 2*time.Second, constraints...); err == nil {
		t.Fatalf("deploy %s: expected a timeout", revision)
	}

	service := s.service(t)
	if service.UpdateStatus == nil || service.UpdateStatus.State != swarmTypes.UpdateStateUpdating {
		t.Fatalf("expected a running update, got %+v", service.UpdateStatus)
	}
}

func (s *runningUpdateStack) service(t *testing.T) swarmTypes.Service {
	t.Helper()

	result, err := s.cli.Client().ServiceInspect(t.Context(), s.name+"_web", client.ServiceInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}

	return result.Service
}

// runningTasks returns the IDs of the tasks that Swarm wants to run.
func (s *runningUpdateStack) runningTasks(t *testing.T) []string {
	t.Helper()

	result, err := s.cli.Client().TaskList(t.Context(), client.TaskListOptions{
		Filters: make(client.Filters).Add("service", s.name+"_web").Add("desired-state", "running"),
	})
	if err != nil {
		t.Fatal(err)
	}

	ids := make([]string, 0, len(result.Items))
	for _, task := range result.Items {
		ids = append(ids, task.ID)
	}

	slices.Sort(ids)

	return ids
}

func (s *runningUpdateStack) assertDeployed(t *testing.T, revision, script string) {
	t.Helper()

	spec := s.service(t).Spec
	if got := spec.Labels["revision"]; got != revision {
		t.Errorf("deployed revision = %q, want %q", got, revision)
	}

	if got := spec.TaskTemplate.ContainerSpec.Args; !slices.Contains(got, script) {
		t.Errorf("deployed command = %v, want %q", got, script)
	}
}

func assertRollbackError(t *testing.T, err error) {
	t.Helper()

	if err == nil || !strings.Contains(err.Error(), "rollback state") {
		t.Errorf("deploy error = %v, want a rollback", err)
	}
}

// Swarm rolls back to the spec before the last update. An update that starts while
// another one still runs must not make the unverified version the rollback target.
func TestRunDeployDuringRunningUpdateIntegration(t *testing.T) {
	t.Parallel()

	t.Run("failing new version", func(t *testing.T) {
		t.Parallel()

		s := newRunningUpdateStack(t, 3)
		s.mustDeploy(t, "good", runningUpdateGood)
		s.startUpdate(t, "bad", runningUpdateBad)

		assertRollbackError(t, s.deploy(t, "worse", "sleep 1; exit 1", time.Minute))
		s.assertDeployed(t, "good", runningUpdateGood)
	})

	t.Run("working new version", func(t *testing.T) {
		t.Parallel()

		s := newRunningUpdateStack(t, 1)
		s.mustDeploy(t, "good", runningUpdateGood)
		s.startUpdate(t, "bad", runningUpdateBad)
		s.mustDeploy(t, "fixed", "sleep 601")
		s.assertDeployed(t, "fixed", "sleep 601")

		if previous := s.service(t).PreviousSpec; previous == nil || previous.Labels["revision"] != "good" {
			t.Errorf("rollback target = %+v, want the good version", previous)
		}
	})

	// Swarm never ends this update, so a fix must not wait for it.
	t.Run("version without a suitable node", func(t *testing.T) {
		t.Parallel()

		s := newRunningUpdateStack(t, 1)
		s.mustDeploy(t, "good", runningUpdateGood)
		s.startUpdate(t, "unplaceable", runningUpdateGood, "node.labels.missing==true")
		s.mustDeploy(t, "fixed", "sleep 601")
		s.assertDeployed(t, "fixed", "sleep 601")
	})

	t.Run("retry of a failing version", func(t *testing.T) {
		t.Parallel()

		s := newRunningUpdateStack(t, 1)
		s.mustDeploy(t, "good", runningUpdateGood)
		s.startUpdate(t, "bad", runningUpdateBad)

		assertRollbackError(t, s.deploy(t, "bad-retry", runningUpdateBad, time.Minute))
		s.assertDeployed(t, "good", runningUpdateGood)
	})

	t.Run("retry of a working version", func(t *testing.T) {
		t.Parallel()

		s := newRunningUpdateStack(t, 1)
		s.mustDeploy(t, "good", runningUpdateGood)
		s.startUpdate(t, "slow", "sleep 602")

		// The new task starts after the old one stopped.
		var tasks []string
		for len(tasks) == 0 {
			time.Sleep(100 * time.Millisecond)

			tasks = s.runningTasks(t)
		}

		s.mustDeploy(t, "slow-retry", "sleep 602")
		s.assertDeployed(t, "slow-retry", "sleep 602")

		if got := s.runningTasks(t); !slices.Equal(got, tasks) {
			t.Errorf("running tasks = %v, want the tasks of the running update %v", got, tasks)
		}
	})
}
