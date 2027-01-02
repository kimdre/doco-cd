package docker

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
	"golang.org/x/sys/unix"

	"github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/filesystem"
	"github.com/kimdre/doco-cd/internal/selfupdate"
	"github.com/kimdre/doco-cd/internal/test"
	"github.com/kimdre/doco-cd/internal/webhook"
)

const (
	recordTestRepository = "example.com/owner/repo"
	recordTestOlder      = "2025-01-01T10:00:00Z"
	recordTestNewer      = "2025-01-02T10:00:00.5Z"
)

func saveTestRecord(t *testing.T, records DeploymentRecords, contextName, stack, timestamp, commit string) {
	t.Helper()

	if err := records.save(recordTestRepository, contextName, stack, deployedStackLabels(stack, "web", timestamp, commit), nil); err != nil {
		t.Fatal(err)
	}
}

func TestDeploymentRecords(t *testing.T) {
	t.Parallel()

	dataMountPath := t.TempDir()
	records := NewDeploymentRecords(dataMountPath)

	if got, err := records.List(""); err != nil || len(got) != 0 {
		t.Fatalf("List() without records = %+v, %v", got, err)
	}

	saveTestRecord(t, records, "default", "app", recordTestOlder, "old")
	saveTestRecord(t, records, "", "app", recordTestNewer, "new")
	saveTestRecord(t, records, "remote", "app", recordTestNewer, "remote")

	root := filepath.Join(dataMountPath, deploymentRecordDir)
	for name, content := range map[string]string{
		"corrupt.json": "{",
		"future.json":  `{"version":2,"stack":"future"}`,
		".record-1":    "partial",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), filesystem.PermOwner); err != nil {
			t.Fatal(err)
		}
	}

	for contextName, want := range map[string]string{"": "new", "default": "new", "remote": "remote"} {
		got, err := records.List(contextName)
		if err != nil || len(got) != 1 || got[0].Labels[DocoCDLabels.Deployment.CommitSHA] != want {
			t.Errorf("List(%q) = %+v, %v, want one record of %s", contextName, got, err, want)
		}
	}

	info, err := os.Stat(records.path("", "app"))
	if err != nil {
		t.Fatal(err)
	}

	if info.Mode().Perm() != 0o600 {
		t.Errorf("record mode = %v, want 0600", info.Mode().Perm())
	}

	labels := deployedStackLabels("app", "web", recordTestNewer, "")
	if err = records.save(recordTestRepository, "", "app", labels, nil); err == nil {
		t.Error("save() without a revision must fail")
	}

	if err = NewDeploymentRecords("").save(recordTestRepository, "", "app", labels, nil); err != nil {
		t.Errorf("save() without a data mount = %v", err)
	}
}

func TestRecordDeployment(t *testing.T) {
	t.Parallel()

	request := func(dataMountPath string) runtimeDeployRequest {
		return runtimeDeployRequest{
			request: DeployRequest{
				RepositoryName: recordTestRepository, DeployConfig: deploy.New("app", "main"),
				ComposeLoad: ComposeLoadOptions{DataMountPath: dataMountPath},
			},
			project: &types.Project{Name: "app", Services: types.Services{
				"web": {Name: "web", CustomLabels: deployedStackLabels("app", "web", recordTestNewer, "new", "secret", "value")},
			}},
			stackLog: slog.New(slog.DiscardHandler),
		}
	}

	t.Run("stores the deployment labels", func(t *testing.T) {
		t.Parallel()

		dataMountPath := t.TempDir()
		recordDeployment(request(dataMountPath))

		record, ok := NewDeploymentRecords(dataMountPath).load("", "app")
		if !ok || record.Repository != recordTestRepository || record.Labels[DocoCDLabels.Deployment.CommitSHA] != "new" {
			t.Fatalf("record = %+v, %t", record, ok)
		}

		if _, ok = record.Labels["secret"]; ok {
			t.Error("the record contains a label that does not describe the deployment")
		}
	})

	t.Run("keeps the previous record without a lock", func(t *testing.T) {
		t.Parallel()

		dataMountPath := t.TempDir()
		records := NewDeploymentRecords(dataMountPath)
		saveTestRecord(t, records, "", "app", recordTestOlder, "old")
		breakRecordLock(t, records)

		recordDeployment(request(dataMountPath))

		if record, _ := records.load("", "app"); record.Labels[DocoCDLabels.Deployment.CommitSHA] != "old" {
			t.Fatalf("record = %+v, want the previous one", record)
		}
	})

	t.Run("removes the previous record on failure", func(t *testing.T) {
		t.Parallel()

		dataMountPath := t.TempDir()
		records := NewDeploymentRecords(dataMountPath)
		saveTestRecord(t, records, "", "app", recordTestOlder, "old")

		req := request(dataMountPath)
		req.project.Services["web"].CustomLabels[DocoCDLabels.Deployment.CommitSHA] = ""
		recordDeployment(req)

		if record, ok := records.load("", "app"); ok {
			t.Fatalf("record = %+v, want none", record)
		}
	})
}

func TestConfirmDeployment(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// recordCommit and recordTimestamp describe the existing record.
		recordCommit, recordTimestamp string
		// deployed is the commit that the deployment run compared the stack with.
		deployed                      string
		labelsCommit, labelsTimestamp string
		wantCommit, wantTimestamp     string
	}{
		{
			name: "no record", deployed: "a", labelsCommit: "a", labelsTimestamp: recordTestOlder,
			wantCommit: "a", wantTimestamp: recordTestOlder,
		},
		{
			name: "no record and older labels", deployed: "b", labelsCommit: "a", labelsTimestamp: recordTestOlder,
		},
		{
			name: "record is newer than the labels", recordCommit: "b", recordTimestamp: recordTestNewer, deployed: "b",
			labelsCommit: "a", labelsTimestamp: recordTestOlder, wantCommit: "b", wantTimestamp: recordTestNewer,
		},
		{
			name: "containers recreated with old labels", recordCommit: "b", recordTimestamp: recordTestOlder, deployed: "b",
			labelsCommit: "a", labelsTimestamp: recordTestNewer, wantCommit: "b", wantTimestamp: recordTestNewer,
		},
		{
			name: "deployed by a version without records", recordCommit: "a", recordTimestamp: recordTestOlder, deployed: "b",
			labelsCommit: "b", labelsTimestamp: recordTestNewer, wantCommit: "b", wantTimestamp: recordTestNewer,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			records := NewDeploymentRecords(t.TempDir())
			if tc.recordCommit != "" {
				saveTestRecord(t, records, "", "app", tc.recordTimestamp, tc.recordCommit)
			}

			labels := deployedStackLabels("app", "web", tc.labelsTimestamp, tc.labelsCommit)
			before := maps.Clone(labels)

			err := records.ConfirmDeployment(recordTestRepository, "", "app", LatestServiceStatus{
				deploymentCommitSHA: tc.deployed, deploymentLabels: labels,
			})
			if err != nil {
				t.Fatal(err)
			}

			record, ok := records.load("", "app")
			if ok != (tc.wantCommit != "") || record.Labels[DocoCDLabels.Deployment.CommitSHA] != tc.wantCommit ||
				record.Labels[DocoCDLabels.Deployment.Timestamp] != tc.wantTimestamp {
				t.Errorf("record = %+v, want commit %q at %q", record, tc.wantCommit, tc.wantTimestamp)
			}

			if !maps.Equal(labels, before) {
				t.Error("the container labels were changed")
			}
		})
	}
}

// The compose hash also changes without a new commit, for example with an external secret.
func TestConfirmDeploymentComparesComposeHash(t *testing.T) {
	t.Parallel()

	withHash := func(timestamp, commit, hash string) map[string]string {
		return deployedStackLabels("app", "web", timestamp, commit, DocoCDLabels.Deployment.ComposeHash, hash)
	}

	for _, tc := range []struct {
		name          string
		labels        map[string]string
		wantTimestamp string
		wantHash      string
	}{
		{
			name:   "containers have the deployed hash",
			labels: withHash(recordTestNewer, "a", "new"), wantTimestamp: recordTestNewer, wantHash: "new",
		},
		{
			name:   "nothing has the deployed hash",
			labels: withHash(recordTestNewer, "a", "other"), wantTimestamp: recordTestOlder, wantHash: "old",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			records := NewDeploymentRecords(t.TempDir())
			if err := records.save(recordTestRepository, "", "app", withHash(recordTestOlder, "a", "old"), nil); err != nil {
				t.Fatal(err)
			}

			err := records.ConfirmDeployment(recordTestRepository, "", "app", LatestServiceStatus{
				deploymentCommitSHA: "a", deploymentComposeHash: "new", deploymentLabels: tc.labels,
			})
			if err != nil {
				t.Fatal(err)
			}

			record, _ := records.load("", "app")
			if got := record.Labels[DocoCDLabels.Deployment.ComposeHash]; got != tc.wantHash {
				t.Errorf("compose hash = %q, want %q", got, tc.wantHash)
			}

			if got := record.Labels[DocoCDLabels.Deployment.Timestamp]; got != tc.wantTimestamp {
				t.Errorf("timestamp = %q, want %q", got, tc.wantTimestamp)
			}
		})
	}
}

func TestListDeployedStacksUsesRecords(t *testing.T) {
	t.Parallel()

	records := NewDeploymentRecords(t.TempDir())
	saveTestRecord(t, records, "", "removed-service", recordTestNewer, "new")
	saveTestRecord(t, records, "", "current", recordTestNewer, "new")
	saveTestRecord(t, records, "", "failed-later", recordTestOlder, "old")
	saveTestRecord(t, records, "", "recreated", recordTestOlder, "new")
	saveTestRecord(t, records, "", "failed-secret-change", recordTestOlder, "new")
	saveTestRecord(t, records, "", "swarm", recordTestNewer, "new")
	saveTestRecord(t, records, "", "gone", recordTestNewer, "new")
	saveTestRecord(t, records, "remote", "gone", recordTestNewer, "new")

	cli := newDeployedStacksTestCli(t, []container.Summary{
		{Labels: deployedStackLabels("removed-service", "web", recordTestOlder, "old")},
		{Labels: deployedStackLabels("current", "web", recordTestNewer, "new")},
		{Labels: deployedStackLabels("failed-later", "web", recordTestNewer, "new")},
		{Labels: deployedStackLabels("recreated", "web", recordTestNewer, "new")},
		{Labels: deployedStackLabels("failed-secret-change", "web", recordTestNewer, "new", DocoCDLabels.Deployment.ComposeHash, "changed")},
		{Labels: deployedStackLabels("no-record", "web", recordTestNewer, "new")},
	}, []swarm.Service{
		{Spec: swarm.ServiceSpec{Annotations: swarm.Annotations{Labels: deployedStackLabels("swarm", "", recordTestOlder, "old")}}},
	})

	stacks, err := ListDeployedStacks(t.Context(), ContextClient{Name: "default", Cli: cli, SwarmMode: true}, records)
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]struct {
		commit    string
		confirmed bool
	}{
		"removed-service": {"new", true},
		"current":         {"new", true},
		"failed-later":    {"new", false},
		"recreated":       {"new", true},
		// A deployment can change the compose hash without a new commit.
		"failed-secret-change": {"new", false},
		"no-record":            {"new", false},
		"swarm":                {"old", true},
	}

	if len(stacks) != len(want) {
		t.Fatalf("got %d stacks, want %d: %+v", len(stacks), len(want), stacks)
	}

	for _, stack := range stacks {
		if got := want[stack.Name]; stack.CommitSHA != got.commit || stack.Confirmed != got.confirmed {
			t.Errorf("%s = %s, confirmed %t, want %+v", stack.Name, stack.CommitSHA, stack.Confirmed, got)
		}

		if stack.Name == "removed-service" && stack.ref.WorkingDir != "/data/repo/artifacts/new" {
			t.Errorf("working directory = %s, want the one of the record", stack.ref.WorkingDir)
		}
	}

	for contextName, want := range map[string]bool{"": false, "remote": true} {
		if _, ok := records.load(contextName, "gone"); ok != want {
			t.Errorf("record of the removed stack in context %q exists = %t, want %t", contextName, ok, want)
		}
	}
}

// A stack whose services are all scaled to zero never has containers, so only its record describes the deployment.
func TestListDeployedStacksWithoutContainers(t *testing.T) {
	t.Parallel()

	service := func(name string, scale int, extra ...string) types.ServiceConfig {
		return types.ServiceConfig{
			Name: name, Scale: &scale, CustomLabels: deployedStackLabels("app", name, recordTestNewer, "new", extra...),
		}
	}

	parked := []types.ServiceConfig{service("web", 0), service("db", 0)}
	// External networks and volumes are not created by Compose.
	networks := types.Networks{"default": {Name: "app_default"}, "proxy": {Name: "proxy", External: true}}
	volumes := types.Volumes{"data": {Name: "app_data"}, "cache": {Name: "app_cache"}, "nas": {Name: "nas", External: true}}
	created := ComposeResources{Networks: []string{"app_default"}, Volumes: []string{"app_cache", "app_data"}}
	incompleteVolumes := func(resources ComposeResources) command.Cli {
		return deployedStacksTestCli{client: incompleteVolumesClient{newDeployedStacksTestCli(t, nil, nil, resources).Client()}}
	}
	swarmService := swarm.Service{Spec: swarm.ServiceSpec{Annotations: swarm.Annotations{
		Labels: deployedStackLabels("app", "", recordTestNewer, "swarm"),
	}}}

	for _, tc := range []struct {
		name     string
		services []types.ServiceConfig
		// restarted is the daemon after the restart. It has the created resources by default.
		restarted command.Cli
		swarmMode bool
		// wantRecord is set if the record must exist after the restart, and wantStack if the stack must be restored.
		wantRecord, wantStack bool
	}{
		{name: "all services are scaled to zero", services: parked, wantRecord: true, wantStack: true},
		{name: "Compose stack on a Swarm manager", services: parked, swarmMode: true, wantRecord: true, wantStack: true},
		{name: "containers were removed", services: []types.ServiceConfig{service("web", 1)}},
		{name: "containers of one service were removed", services: []types.ServiceConfig{service("web", 0), service("db", 1)}},
		{
			name:     "scheduled job is scaled to zero",
			services: []types.ServiceConfig{service("web", 0, DocoCDJobLabels.JobSchedule, "@daily")},
		},
		{
			name: "network was removed", services: parked,
			restarted: newDeployedStacksTestCli(t, nil, nil, ComposeResources{Volumes: created.Volumes}),
		},
		{
			name: "volume was removed", services: parked,
			restarted: newDeployedStacksTestCli(t, nil, nil, ComposeResources{Networks: created.Networks, Volumes: []string{"app_data"}}),
		},
		{
			name: "other networks and volumes exist", services: parked,
			restarted: newDeployedStacksTestCli(t, nil, nil, ComposeResources{
				Networks: append([]string{"bridge"}, created.Networks...), Volumes: append([]string{"other"}, created.Volumes...),
			}),
			wantRecord: true, wantStack: true,
		},
		{
			name: "volume is missing in an incomplete list", services: parked,
			restarted: incompleteVolumes(ComposeResources{Networks: created.Networks, Volumes: []string{"app_data"}}), wantRecord: true,
		},
		{
			name: "all volumes are in an incomplete list", services: parked,
			restarted: incompleteVolumes(created), wantRecord: true, wantStack: true,
		},
		{
			name: "network was removed and the volume list is incomplete", services: parked,
			restarted: incompleteVolumes(ComposeResources{Volumes: created.Volumes}),
		},
		{
			name: "networks and volumes are unknown", services: parked,
			restarted: newDeployedStacksTestCli(t, nil, nil), wantRecord: true,
		},
		{
			name: "stack was deployed in Swarm mode", services: parked, swarmMode: true,
			restarted: newDeployedStacksTestCli(t, nil, []swarm.Service{swarmService}, created),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dataMountPath := t.TempDir()
			project := &types.Project{Name: "app", Services: types.Services{}, Networks: networks, Volumes: volumes}

			for _, svc := range tc.services {
				project.Services[svc.Name] = svc
			}

			cli := newDeployedStacksTestCli(t, nil, nil, created)

			recordDeployment(runtimeDeployRequest{
				request: DeployRequest{
					RepositoryName: recordTestRepository, DeployConfig: deploy.New("app", "main"),
					ComposeLoad: ComposeLoadOptions{DataMountPath: dataMountPath},
				},
				project: project, stackLog: slog.New(slog.DiscardHandler),
			})

			records := NewDeploymentRecords(dataMountPath)

			record, ok := records.load("", "app")
			if !ok {
				t.Fatal("the deployment was not recorded")
			}

			if got := record.WithoutContainers; got != nil && !reflect.DeepEqual(*got, created) {
				t.Errorf("recorded networks and volumes = %+v, want %+v", *got, created)
			}

			if tc.restarted != nil {
				cli = tc.restarted
			}

			// The second pass is another restart without a deployment in between.
			for range 2 {
				stacks, err := ListDeployedStacks(t.Context(), ContextClient{Name: "default", Cli: cli, SwarmMode: tc.swarmMode}, records)
				if err != nil {
					t.Fatal(err)
				}

				if _, ok := records.load("", "app"); ok != tc.wantRecord {
					t.Errorf("record exists = %t, want %t", ok, tc.wantRecord)
				}

				restored := slices.ContainsFunc(stacks, func(stack DeployedStack) bool {
					return stack.Name == "app" && stack.CommitSHA == "new" && stack.WithoutContainers
				})
				if restored != tc.wantStack {
					t.Errorf("stacks = %+v, want the recorded stack = %t", stacks, tc.wantStack)
				}
			}
		})
	}
}

// incompleteVolumesClient lists volumes like a daemon with a volume driver that does not respond.
type incompleteVolumesClient struct {
	client.APIClient
}

func (c incompleteVolumesClient) VolumeList(ctx context.Context, options client.VolumeListOptions) (client.VolumeListResult, error) {
	result, err := c.APIClient.VolumeList(ctx, options)
	result.Warnings = append(result.Warnings, "driver does not respond")

	return result, err
}

// listCountingClient counts how often the networks and volumes are listed.
type listCountingClient struct {
	client.APIClient
	networks, volumes int
}

func (c *listCountingClient) NetworkList(ctx context.Context, options client.NetworkListOptions) (client.NetworkListResult, error) {
	c.networks++

	return c.APIClient.NetworkList(ctx, options)
}

func (c *listCountingClient) VolumeList(ctx context.Context, options client.VolumeListOptions) (client.VolumeListResult, error) {
	c.volumes++

	return c.APIClient.VolumeList(ctx, options)
}

// The startup does not wait long for the recovery, so the number of requests must not depend on the number of stacks.
func TestListDeployedStacksListsResourcesOnce(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name              string
		withoutContainers *ComposeResources
		wantStacks        int
		wantLists         int
	}{
		{name: "stacks without containers", withoutContainers: &ComposeResources{Networks: []string{"shared"}}, wantStacks: 3, wantLists: 1},
		{name: "removed stacks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			records := NewDeploymentRecords(t.TempDir())

			for _, stack := range []string{"a", "b", "c"} {
				labels := deployedStackLabels(stack, "web", recordTestNewer, "new")
				if err := records.save(recordTestRepository, "", stack, labels, tc.withoutContainers); err != nil {
					t.Fatal(err)
				}
			}

			counting := &listCountingClient{
				APIClient: newDeployedStacksTestCli(t, nil, nil, ComposeResources{Networks: []string{"shared"}}).Client(),
			}

			stacks, err := ListDeployedStacks(t.Context(), ContextClient{Name: "default", Cli: deployedStacksTestCli{client: counting}}, records)
			if err != nil {
				t.Fatal(err)
			}

			if len(stacks) != tc.wantStacks || counting.networks != tc.wantLists || counting.volumes != tc.wantLists {
				t.Errorf("%d stacks with %d network and %d volume lists, want %d stacks with %d each",
					len(stacks), counting.networks, counting.volumes, tc.wantStacks, tc.wantLists)
			}
		})
	}
}

func TestDeploymentRecordWithoutContainers(t *testing.T) {
	t.Parallel()

	records := NewDeploymentRecords(t.TempDir())
	labels := deployedStackLabels("app", "web", recordTestNewer, "new")

	save := func(withoutContainers *ComposeResources) string {
		t.Helper()

		if err := records.save(recordTestRepository, "", "app", labels, withoutContainers); err != nil {
			t.Fatal(err)
		}

		content, err := os.ReadFile(records.path("", "app"))
		if err != nil {
			t.Fatal(err)
		}

		record, ok := records.load("", "app")
		if !ok || (record.WithoutContainers != nil) != (withoutContainers != nil) || record.Version != 1 {
			t.Fatalf("record = %+v, %t, want version 1 and without containers = %+v", record, ok, withoutContainers)
		}

		return string(content)
	}

	// A stack can also have no networks and volumes, for example if it only uses external ones.
	for _, resources := range []ComposeResources{{}, {Networks: []string{"app_default"}}} {
		if content := save(&resources); !strings.Contains(content, `"without_containers":{`) {
			t.Errorf("record = %s, want the without_containers field", content)
		}
	}

	// A record of a stack with containers has the same content as in versions without the field.
	if content := save(nil); strings.Contains(content, "without_containers") {
		t.Errorf("record = %s, want no without_containers field", content)
	}
}

func TestRestoreDeployStatus(t *testing.T) {
	t.Parallel()

	const repository = "example.com/owner/restore-status"

	status := func(stack string) (deployStatus, bool) {
		return getDeployStatusFromCache(&deployStatusCache, repository, "", stack)
	}

	setDeployStatusToCache(repository, "", "deployed", deployStatus{CommitSHA: "newer"})
	t.Cleanup(func() {
		for _, stack := range []string{"deployed", "recovered"} {
			deployStatusCache.Delete(getDeployStatusCacheKey(repository, "", stack))
		}
	})

	for _, name := range []string{"deployed", "recovered", "unrecorded"} {
		stack := DeployedStack{Name: name, CommitSHA: "recorded"}
		if name != "unrecorded" {
			stack.record = &DeploymentRecord{Repository: repository, Labels: map[string]string{
				DocoCDLabels.Deployment.ComposeHash: "hash", api.ProjectLabel: name,
			}}
		}

		stack.RestoreDeployStatus()
	}

	if got, _ := status("deployed"); got.CommitSHA != "newer" {
		t.Errorf("status of a stack that was already deployed = %+v", got)
	}

	if got, _ := status("recovered"); got != (deployStatus{CommitSHA: "recorded", ComposeHash: "hash"}) {
		t.Errorf("status of a recovered stack = %+v", got)
	}

	if got, ok := status("unrecorded"); ok {
		t.Errorf("status of a stack without a record = %+v", got)
	}
}

func TestDeploymentRecordsListReportsUnreadableFiles(t *testing.T) {
	t.Parallel()

	records := NewDeploymentRecords(t.TempDir())
	saveTestRecord(t, records, "", "app", recordTestNewer, "new")

	// Reading a link to a directory fails, also for root.
	if err := os.Symlink(t.TempDir(), records.path("", "unreadable")); err != nil {
		t.Fatal(err)
	}

	got, err := records.List("")
	if err == nil {
		t.Error("List() must report a file that it cannot read")
	}

	if len(got) != 1 || got[0].Stack != "app" {
		t.Errorf("List() = %+v, want the readable record", got)
	}

	// A record that was removed after listing the directory is not an error.
	if err = os.Remove(records.path("", "unreadable")); err != nil {
		t.Fatal(err)
	}

	if err = os.Symlink("missing", records.path("", "removed")); err != nil {
		t.Fatal(err)
	}

	if _, err = records.List(""); err != nil {
		t.Errorf("List() with a removed record = %v", err)
	}
}

func TestRemoveUnchangedDeploymentRecord(t *testing.T) {
	t.Parallel()

	records := NewDeploymentRecords(t.TempDir())
	saveTestRecord(t, records, "", "app", recordTestOlder, "old")

	listed, ok := records.load("", "app")
	if !ok {
		t.Fatal("record is missing")
	}

	// A deployment of another process replaces the record while the removal waits. During a self-update, two processes
	// use the same records. Only the lock file is shared between them.
	lockFile, err := os.OpenFile(records.root+".lock", os.O_CREATE|os.O_RDWR, filesystem.PermOwner)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = lockFile.Close() })

	if err = unix.Flock(int(lockFile.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)

	go func() { done <- records.removeUnchanged(listed) }()

	select {
	case err = <-done:
		t.Fatalf("removal did not wait for the other process: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	err = records.saveLocked(recordTestRepository, "", "app", deployedStackLabels("app", "web", recordTestNewer, "new"), nil)

	if err = errors.Join(err, unix.Flock(int(lockFile.Fd()), unix.LOCK_UN), <-done); err != nil {
		t.Fatal(err)
	}

	current, ok := records.load("", "app")
	if !ok || current.Labels[DocoCDLabels.Deployment.CommitSHA] != "new" {
		t.Fatalf("record = %+v, %t, want the new deployment", current, ok)
	}

	if err = records.removeUnchanged(current); err != nil {
		t.Fatal(err)
	}

	if _, ok = records.load("", "app"); ok {
		t.Error("an unchanged record must be removed")
	}
}

// breakRecordLock makes it impossible to exclude another process.
func breakRecordLock(t *testing.T, records DeploymentRecords) {
	t.Helper()

	lockPath := records.root + ".lock"
	if err := errors.Join(os.Remove(lockPath), os.Mkdir(lockPath, filesystem.PermDir)); err != nil {
		t.Fatal(err)
	}
}

// Another process can remove or replace a record at the same time, so no change is allowed without the lock.
func TestDeploymentRecordsRequireLock(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(DeploymentRecords, map[string]string) error{
		"save": func(r DeploymentRecords, labels map[string]string) error {
			return r.save(recordTestRepository, "", "app", labels, nil)
		},
		"confirm": func(r DeploymentRecords, labels map[string]string) error {
			return r.ConfirmDeployment(recordTestRepository, "", "app", LatestServiceStatus{
				deploymentCommitSHA: "new", deploymentLabels: labels,
			})
		},
		"self-update": func(r DeploymentRecords, labels map[string]string) error {
			return r.SaveSelfUpdate(selfupdate.Record{
				Stack: "app", Source: selfupdate.SourceInfo{CommitSHA: "new"}, Labels: labels,
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			records := NewDeploymentRecords(t.TempDir())
			saveTestRecord(t, records, "", "app", recordTestOlder, "old")
			breakRecordLock(t, records)

			if err := change(records, deployedStackLabels("app", "web", recordTestNewer, "new")); err == nil {
				t.Error("a change without the lock must fail")
			}

			if record, _ := records.load("", "app"); record.Labels[DocoCDLabels.Deployment.CommitSHA] != "old" {
				t.Errorf("record = %+v, want the previous one", record)
			}
		})
	}
}

func TestSaveSelfUpdateDeploymentRecord(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		recorded string // timestamp of the existing record
		labels   string // revision in the labels of the successor
		want     string
	}{
		"missing record":   {labels: "updated", want: "updated"},
		"outdated record":  {recorded: "2025-01-01T09:00:00Z", labels: "updated", want: "updated"},
		"later deployment": {recorded: recordTestNewer, labels: "updated", want: "recorded"},
		"previous labels":  {recorded: "2025-01-01T09:00:00Z", labels: "previous", want: "recorded"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			records := NewDeploymentRecords(t.TempDir())
			if tc.recorded != "" {
				saveTestRecord(t, records, "remote", "doco-cd", tc.recorded, "recorded")
			}

			err := records.SaveSelfUpdate(selfupdate.Record{
				Context: "remote", Stack: "doco-cd", Source: selfupdate.SourceInfo{CommitSHA: "updated"},
				Labels: deployedStackLabels("doco-cd", "app", recordTestOlder, tc.labels),
			})
			if err != nil {
				t.Fatal(err)
			}

			record, _ := records.load("remote", "doco-cd")
			if got := record.Labels[DocoCDLabels.Deployment.CommitSHA]; got != tc.want {
				t.Errorf("recorded revision = %q, want %q", got, tc.want)
			}

			if tc.want == "updated" && record.Repository != normalizeRepositoryForLabelMatch(record.Labels[DocoCDLabels.Source.URL]) {
				t.Errorf("repository = %q", record.Repository)
			}
		})
	}
}

func TestDeploymentRecordsRejectMisplacedRecord(t *testing.T) {
	t.Parallel()

	records := NewDeploymentRecords(t.TempDir())
	saveTestRecord(t, records, "remote", "app", recordTestNewer, "remote")

	if err := os.Rename(records.path("remote", "app"), records.path("", "app")); err != nil {
		t.Fatal(err)
	}

	labels := deployedStackLabels("app", "web", recordTestOlder, "local")
	if _, err := records.latestLabels("", labels); err == nil {
		t.Error("recreation accepted a record from another Docker context")
	}

	if got, err := records.List("remote"); err != nil || len(got) != 0 {
		t.Fatalf("recovery found a misplaced record: %+v, %v", got, err)
	}
}

func TestDeploymentRecordsLatestLabels(t *testing.T) {
	t.Parallel()

	records := NewDeploymentRecords(t.TempDir())
	saveTestRecord(t, records, "", "app", recordTestOlder, "recorded")

	if err := os.Symlink(t.TempDir(), records.path("", "unreadable")); err != nil {
		t.Fatal(err)
	}

	for stack, content := range map[string]string{
		"corrupt":    "{",
		"incomplete": `{"version":1,"stack":"incomplete"}`,
		"future":     `{"version":2,"stack":"future"}`,
	} {
		if err := os.WriteFile(records.path("", stack), []byte(content), filesystem.PermOwner); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct{ stack, timestamp, want string }{
		{"app", "2024-12-31T10:00:00Z", "recorded"},
		{"app", recordTestOlder, "recorded"},
		{"app", recordTestNewer, "container"},
		{"no-record", recordTestOlder, "container"},
	} {
		labels := deployedStackLabels(tc.stack, "web", tc.timestamp, "container")
		labels[DocoCDLabels.Deployment.Trigger] = "poll"

		got, err := records.latestLabels("", labels)
		if err != nil {
			t.Fatal(err)
		}

		if got[DocoCDLabels.Deployment.CommitSHA] != tc.want || got[DocoCDLabels.Deployment.Trigger] != "poll" {
			t.Errorf("%s at %s = %v, want revision %s and other labels unchanged", tc.stack, tc.timestamp, got, tc.want)
		}
	}

	for _, stack := range []string{"unreadable", "corrupt", "incomplete", "future"} {
		if _, err := records.latestLabels("", deployedStackLabels(stack, "web", recordTestOlder, "container")); err == nil {
			t.Errorf("latestLabels() must fail for the %s record", stack)
		}
	}
}

// With repository_url, the labels of a stack name the repository of the deploy config, and deployments use the
// deployed repository as the key of the deploy status cache.
func TestSelfUpdateRestoresStatusOfDeploymentRepository(t *testing.T) {
	const (
		configRepository = "example.com/owner/repo"
		deployRepository = "example.com/owner/app"
	)

	input := runtimeDeployRequest{
		request: DeployRequest{
			RepositoryName: deployRepository, LatestCommit: "updated", DeployConfig: deploy.New("doco-cd", "main"),
			Payload: &webhook.ParsedPayload{Name: "repo", FullName: "owner/repo", CloneURL: "https://" + configRepository},
		},
		projectHash: "hash",
	}.selfDeployInput()

	recreated := *input
	recreated.RepoKey = ""

	for _, tc := range []struct {
		name     string
		input    *SelfDeployInput
		recorded string // repository of the existing record
		want     string
	}{
		{name: "deployment", input: input, want: deployRepository},
		{name: "outdated record", input: input, recorded: configRepository, want: deployRepository},
		{name: "recreated stack", input: &recreated, recorded: deployRepository, want: deployRepository},
		{name: "older version", input: &recreated, want: configRepository},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stack := test.ConvertTestName(t.Name())

			t.Cleanup(func() {
				for _, repository := range []string{configRepository, deployRepository} {
					deployStatusCache.Delete(getDeployStatusCacheKey(repository, "", stack))
				}
			})

			records := NewDeploymentRecords(t.TempDir())
			if tc.recorded != "" {
				if err := records.save(tc.recorded, "", stack, deployedStackLabels(stack, "app", recordTestOlder, "old"), nil); err != nil {
					t.Fatal(err)
				}
			}

			err := records.SaveSelfUpdate(selfupdate.Record{
				Stack: stack, Source: selfSourceInfo(tc.input),
				Labels: deployedStackLabels(stack, "app", recordTestNewer, "updated", DocoCDLabels.Deployment.ComposeHash, "hash"),
			})
			if err != nil {
				t.Fatal(err)
			}

			record, ok := records.load("", stack)
			if !ok {
				t.Fatal("record is missing")
			}

			// The next start restores the status from the record.
			(&DeployedStack{Name: stack, CommitSHA: "updated", record: &record}).RestoreDeployStatus()

			got, ok := getDeployStatusFromCache(&deployStatusCache, tc.want, "", stack)
			if want := (deployStatus{CommitSHA: "updated", ComposeHash: "hash"}); !ok || got != want {
				t.Errorf("status of %s = %+v, %t, want %+v", tc.want, got, ok, want)
			}
		})
	}
}

// A self-update from an older version can store the repository of the deploy config.
func TestConfirmDeploymentCorrectsRepository(t *testing.T) {
	t.Parallel()

	records := NewDeploymentRecords(t.TempDir())
	saveTestRecord(t, records, "", "app", recordTestNewer, "a")

	err := records.ConfirmDeployment("example.com/owner/app", "", "app", LatestServiceStatus{
		deploymentCommitSHA: "a", deploymentLabels: deployedStackLabels("app", "web", recordTestOlder, "a"),
	})
	if err != nil {
		t.Fatal(err)
	}

	record, _ := records.load("", "app")
	if record.Repository != "example.com/owner/app" || record.Labels[DocoCDLabels.Deployment.Timestamp] != recordTestNewer {
		t.Errorf("record = %+v, want the deployed repository and the newer timestamp", record)
	}
}
