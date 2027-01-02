package docker

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/common/types/duration"
	"github.com/kimdre/doco-cd/internal/config"
	"github.com/kimdre/doco-cd/internal/config/app"
	"github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/git"
	"github.com/kimdre/doco-cd/internal/source/store"
)

type deployedStacksTestCli struct {
	command.Cli
	client client.APIClient
}

func (c deployedStacksTestCli) Client() client.APIClient {
	return c.client
}

// newDeployedStacksTestCli returns a CLI for a daemon with the given objects. Without resources, listing networks and
// volumes fails.
func newDeployedStacksTestCli(t *testing.T, containers []container.Summary, services []swarm.Service, resources ...ComposeResources) command.Cli {
	t.Helper()

	named := func(names []string) []map[string]string {
		items := make([]map[string]string, 0, len(names))
		for _, name := range names {
			items = append(items, map[string]string{"Name": name})
		}

		return items
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			if r.URL.Query().Get("all") != "1" {
				t.Error("stopped containers must be listed too")
			}

			_ = json.NewEncoder(w).Encode(containers)
		case strings.HasSuffix(r.URL.Path, "/services"):
			_ = json.NewEncoder(w).Encode(services)
		case strings.HasSuffix(r.URL.Path, "/networks") && len(resources) > 0:
			_ = json.NewEncoder(w).Encode(named(resources[0].Networks))
		case strings.HasSuffix(r.URL.Path, "/volumes") && len(resources) > 0:
			_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": named(resources[0].Volumes)})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	apiClient, err := client.New(client.WithHost("tcp://" + server.Listener.Addr().String()))
	if err != nil {
		t.Fatal(err)
	}

	return deployedStacksTestCli{client: apiClient}
}

func deployedStackLabels(stack, service, timestamp, commit string, extra ...string) map[string]string {
	labels := map[string]string{
		DocoCDLabels.Metadata.Manager:      app.Name,
		DocoCDLabels.Deployment.Name:       stack,
		DocoCDLabels.Deployment.Timestamp:  timestamp,
		DocoCDLabels.Deployment.CommitSHA:  commit,
		DocoCDLabels.Deployment.WorkingDir: "/data/repo/artifacts/" + commit,
		DocoCDLabels.Source.Name:           "owner/repo",
		DocoCDLabels.Source.URL:            "https://example.com/owner/repo.git",
	}

	if service != "" {
		labels[api.ProjectLabel] = stack
		labels[api.ServiceLabel] = service
		labels[api.WorkingDirLabel] = "/data/repo/artifacts/" + commit
	}

	for i := 0; i+1 < len(extra); i += 2 {
		labels[extra[i]] = extra[i+1]
	}

	return labels
}

func TestListDeployedStacks(t *testing.T) {
	t.Parallel()

	const (
		older = "2025-01-01T10:00:00Z"
		newer = "2025-01-02T10:00:00.5Z"
	)

	containers := []container.Summary{
		// Compose keeps the old labels on a service that the last deployment did not change.
		{Labels: deployedStackLabels("app", "web", newer, "new")},
		{Labels: deployedStackLabels("app", "db", older, "old")},
		// Auxiliary containers are not part of a deployed stack.
		{Labels: deployedStackLabels("hook", "web", newer, "x", api.HookLabel, "post_start")},
		{Labels: deployedStackLabels("oneoff", "job", newer, "x", api.OneoffLabel, "True")},
		{Labels: deployedStackLabels("ephemeral", "job", newer, "x", DocoCDJobLabels.JobEphemeral, "true")},
		{Labels: deployedStackLabels("task", "web", newer, "x", swarmTaskServiceLabel, "task_web")},
		{Labels: deployedStackLabels("noservice", "", newer, "x")},
		// Two revisions with the same timestamp cannot be told apart.
		{Labels: deployedStackLabels("mixed", "web", newer, "a")},
		{Labels: deployedStackLabels("mixed", "db", newer, "b")},
	}

	service := func(labels map[string]string) swarm.Service {
		return swarm.Service{Spec: swarm.ServiceSpec{Annotations: swarm.Annotations{Labels: labels}}}
	}

	services := []swarm.Service{
		service(deployedStackLabels("swarm", "", newer, "sw", DocoCDLabels.Deployment.InlineFingerprint, "fp")),
		service(deployedStackLabels("swarmjob", "", newer, "sw", DocoCDJobLabels.JobEphemeral, "true")),
	}

	cli := newDeployedStacksTestCli(t, containers, services)

	stacks, err := ListDeployedStacks(t.Context(), ContextClient{Name: "default", Cli: cli, SwarmMode: true}, DeploymentRecords{})
	if err != nil {
		t.Fatal(err)
	}

	if len(stacks) != 3 {
		t.Fatalf("got %d stacks, want app, mixed and swarm: %+v", len(stacks), stacks)
	}

	if got := stacks[0]; got.Name != "app" || got.CommitSHA != "new" || got.SwarmMode || got.Context != "" || got.ambiguous {
		t.Errorf("unexpected compose stack: %+v", got)
	}

	if got := stacks[1]; got.Name != "mixed" || !got.ambiguous {
		t.Errorf("stack with two current revisions must be ambiguous: %+v", got)
	}

	if _, err := LoadDeployedStackSource(t.Context(), stacks[1], nil, ScheduledComposeOptions{}); !errors.Is(err, ErrDeployedStackAmbiguous) {
		t.Errorf("load of ambiguous stack: got %v", err)
	}

	if got := stacks[2]; got.Name != "swarm" || !got.SwarmMode || got.InlineFingerprint != "fp" || got.SourceName != "owner/repo" {
		t.Errorf("unexpected swarm stack: %+v", got)
	}

	standalone, err := ListDeployedStacks(t.Context(), ContextClient{Name: "remote", Cli: cli}, DeploymentRecords{})
	if err != nil {
		t.Fatal(err)
	}

	if len(standalone) != 2 || standalone[0].Context != "remote" {
		t.Errorf("standalone context must list only compose stacks: %+v", standalone)
	}
}

func TestLoadDeployedStackSource(t *testing.T) {
	t.Parallel()

	repo := newLayoutRepo(t)
	repo.write(map[string]string{
		".doco-cd.yaml": "name: app\nreference: main\n---\nname: app\nreference: main\ncontext: other\n---\nname: remote\nreference: main\ncontext: other\n---\nname: swarm\nreference: main\nswarm:\n  enabled: false\n",
		"compose.yaml":  "services: {}\n",
	})
	deployed := repo.commit("deployed").String()

	dataMountPath := t.TempDir()
	repositoryURL := "file://" + filepath.ToSlash(repo.dir)
	storeDir := filepath.Join(dataMountPath, git.GetRepoName(repositoryURL))

	gitStore, err := store.NewGitStore(store.GitStoreOptions{CloneURL: repositoryURL, BaseDir: storeDir})
	if err != nil {
		t.Fatal(err)
	}

	if _, err = gitStore.Resolve(t.Context(), "main"); err != nil {
		t.Fatal(err)
	}

	artifact, err := gitStore.Publish(t.Context(), store.Revision(deployed))
	if err != nil {
		t.Fatal(err)
	}

	repo.write(map[string]string{".doco-cd.yaml": "name: app\nreference: main\ntimeout: 999\n"})
	repo.commit("not deployed")

	if _, err = gitStore.Resolve(t.Context(), "main"); err != nil {
		t.Fatal(err)
	}

	opts := ScheduledComposeOptions{ComposeLoad: ComposeLoadOptions{DataMountPath: dataMountPath}}

	newStack := func(name string) DeployedStack {
		return DeployedStack{
			Name:      name,
			CommitSHA: deployed,
			ref: composeScheduledServiceRef{
				Project: name, Service: "web", DeploymentName: name, RepositoryURL: repositoryURL,
				SourceType: "git", Reference: "main", ConfigRevision: deployed, WorkingDir: artifact.Path,
			},
		}
	}

	t.Run("deployed revision", func(t *testing.T) {
		t.Parallel()

		stack := newStack("app")
		stack.configHash = "deployed-hash"

		loaded, err := LoadDeployedStackSource(t.Context(), stack, nil, opts)
		if err != nil {
			t.Fatal(err)
		}

		if loaded.Config.Timeout == duration.Duration(999*time.Second) {
			t.Error("config was read from a revision that is not deployed")
		}

		if loaded.Config.Internal.Hash != "deployed-hash" {
			t.Errorf("config hash = %q, want the hash from the labels", loaded.Config.Internal.Hash)
		}

		if loaded.SourceType != config.SourceTypeGit || loaded.Revision != deployed || loaded.ConfigRevision != deployed ||
			loaded.ConfigPath != artifact.Path || loaded.MirrorDir != gitStore.MirrorDir() || loaded.StoreDir != storeDir {
			t.Errorf("unexpected source: %+v", loaded)
		}
	})

	t.Run("inline definition", func(t *testing.T) {
		t.Parallel()

		inline := &deploy.Config{Name: "inline", Reference: "main", Timeout: duration.Duration(77 * time.Second)}

		loaded, err := LoadDeployedStackSource(t.Context(), newStack("inline"), []*deploy.Config{inline}, opts)
		if err != nil {
			t.Fatal(err)
		}

		if loaded.Config.Timeout != duration.Duration(77*time.Second) || loaded.Config.Internal.InlineFingerprint == "" {
			t.Errorf("inline definition was not used: %+v", loaded.Config)
		}
	})

	t.Run("same stack name on two contexts", func(t *testing.T) {
		t.Parallel()

		stack := newStack("app")
		stack.Context = "other"

		loaded, err := LoadDeployedStackSource(t.Context(), stack, nil, opts)
		if err != nil {
			t.Fatal(err)
		}

		if loaded.Config.Context != stack.Context {
			t.Fatalf("loaded context %q, want %q", loaded.Config.Context, stack.Context)
		}
	})

	t.Run("other context", func(t *testing.T) {
		t.Parallel()

		if _, err := LoadDeployedStackSource(t.Context(), newStack("remote"), nil, opts); !errors.Is(err, ErrDeployedStackMismatch) {
			t.Fatalf("got %v, want mismatch", err)
		}
	})

	t.Run("other mode", func(t *testing.T) {
		t.Parallel()

		stack := newStack("swarm")
		stack.SwarmMode, stack.swarmAvailable = true, true

		if _, err := LoadDeployedStackSource(t.Context(), stack, nil, opts); !errors.Is(err, ErrDeployedStackMismatch) {
			t.Fatalf("got %v, want mismatch", err)
		}
	})

	t.Run("artifact of another instance", func(t *testing.T) {
		t.Parallel()

		stack := newStack("app")
		stack.ref.WorkingDir = "/other/data/repo/artifacts/" + deployed

		if _, err := LoadDeployedStackSource(t.Context(), stack, nil, opts); !errors.Is(err, ErrComposeScheduledSourceUnavailable) {
			t.Fatalf("got %v, want unavailable source", err)
		}
	})

	t.Run("removed artifact", func(t *testing.T) {
		t.Parallel()

		stack := newStack("app")
		stack.ref.WorkingDir = filepath.Join(storeDir, store.ArtifactsSubdir, strings.Repeat("0", 40))

		if _, err := LoadDeployedStackSource(t.Context(), stack, nil, opts); !errors.Is(err, ErrComposeScheduledSourceUnavailable) {
			t.Fatalf("got %v, want unavailable source", err)
		}
	})
}

func TestInlineFingerprintLabels(t *testing.T) {
	t.Parallel()

	inline := &deploy.Config{Name: "inline", Reference: "main"}

	configs, err := deploy.ResolveConfigs(t.Context(), []*deploy.Config{inline}, "", "main", t.TempDir(), ".", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	want, err := inline.Hash()
	if err != nil {
		t.Fatal(err)
	}

	if got := configs[0].Internal.InlineFingerprint; got != want {
		t.Fatalf("fingerprint = %q, want the hash of the definition %q", got, want)
	}

	if inline.Internal.InlineFingerprint != "" {
		t.Error("the app config definition must not be modified")
	}
}
