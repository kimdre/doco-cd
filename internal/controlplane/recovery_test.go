package controlplane

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/kimdre/doco-cd/internal/config"
	"github.com/kimdre/doco-cd/internal/config/app"
	"github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/config/poll"
	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/reconciliation"
	"github.com/kimdre/doco-cd/internal/webhook"
)

const (
	recoveryTestURL      = "https://git.example.com/owner/repo.git"
	recoveryTestRevision = "1111111111111111111111111111111111111111"
)

type fakeRecoveredJobs struct {
	mu         sync.Mutex
	stacks     []reconciliation.RecoveredStack
	recovering bool
	activated  atomic.Int32
}

func (f *fakeRecoveredJobs) BeginRecovery() {
	f.recovering = true
}

func (f *fakeRecoveredJobs) RegisterRecovered(stacks []reconciliation.RecoveredStack) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.stacks = append(f.stacks, stacks...)

	return len(stacks)
}

func (f *fakeRecoveredJobs) ActivateRecovered(context.Context) int {
	f.activated.Add(1)

	return len(f.stacks)
}

type fakeContextLister struct {
	names       []string
	unreachable string
}

func (f fakeContextLister) Names() ([]string, error) { return f.names, nil }

func (f fakeContextLister) Get(_ context.Context, name string) (docker.ContextClient, error) {
	if name == f.unreachable {
		return docker.ContextClient{}, errors.New("unreachable")
	}

	return docker.ContextClient{Name: name}, nil
}

func newTestRecovery(t *testing.T, pollConfigs []poll.Config, contexts fakeContextLister) (*Recovery, *fakeRecoveredJobs) {
	t.Helper()

	jobs := &fakeRecoveredJobs{}

	recovery, err := NewRecovery(RecoveryDependencies{
		AppConfig:      &app.Config{PollConfig: pollConfigs},
		Logger:         slog.New(slog.DiscardHandler),
		Contexts:       contexts,
		Jobs:           jobs,
		DataMountPoint: container.MountPoint{Source: "/host/data", Destination: "/data"},
		PollSourceRef:  func(cfg poll.Config) string { return cfg.SourceUrl },
	})
	if err != nil {
		t.Fatal(err)
	}

	return recovery, jobs
}

func TestRecoveryRegisterSkipsFailures(t *testing.T) {
	t.Parallel()

	recovery, jobs := newTestRecovery(t, nil, fakeContextLister{names: []string{"", "remote", "broken"}, unreachable: "remote"})

	recovery.listStacks = func(_ context.Context, client docker.ContextClient) ([]docker.DeployedStack, error) {
		if client.Name == "broken" {
			return nil, errors.New("list failed")
		}

		return []docker.DeployedStack{
			{Name: "missing", SourceURL: recoveryTestURL},
			{Name: "outside", SourceURL: recoveryTestURL},
			{Name: "app", SourceURL: recoveryTestURL, Confirmed: true},
		}, nil
	}
	recovery.loadSource = func(_ context.Context, stack docker.DeployedStack, _ []*deploy.Config,
		options docker.ScheduledComposeOptions,
	) (docker.DeployedStackSource, error) {
		if options.ComposeLoad.DataMountPath != "/data" {
			t.Errorf("data mount path = %q", options.ComposeLoad.DataMountPath)
		}

		loaded := docker.DeployedStackSource{
			Config: deploy.New(stack.Name, "main"), SourceType: config.SourceTypeGit,
			ConfigPath: "/data/repo/artifacts/1", ConfigRevision: recoveryTestRevision, Revision: recoveryTestRevision,
		}

		switch stack.Name {
		case "missing":
			return docker.DeployedStackSource{}, errors.New("no artifact")
		case "outside":
			loaded.ConfigPath = "/other/repo"
		}

		return loaded, nil
	}

	<-recovery.Register(t.Context())

	if len(jobs.stacks) != 1 || jobs.stacks[0].Config.Name != "app" || jobs.stacks[0].Revision != recoveryTestRevision {
		t.Fatalf("recovered %+v, want only app", jobs.stacks)
	}

	if !jobs.stacks[0].Confirmed {
		t.Error("the deployment record of app must confirm its revision")
	}
}

// A stack without containers has nothing to reconcile, and its source files can already be removed.
// The startup continues before an unreachable context times out, so its status must not wait for the other contexts.
func TestRecoveryRegisterRestoresStacksWithoutContainers(t *testing.T) {
	t.Parallel()

	recovery, jobs := newTestRecovery(t, nil, fakeContextLister{names: []string{"", "slow"}, unreachable: "none"})

	restored := make(chan string, 1)
	recovery.restoreStatus = func(stack docker.DeployedStack) { restored <- stack.Name }

	release := make(chan struct{})

	recovery.listStacks = func(_ context.Context, client docker.ContextClient) ([]docker.DeployedStack, error) {
		if client.Name == "slow" {
			<-release

			return nil, errors.New("list failed")
		}

		return []docker.DeployedStack{{Name: "parked", SourceURL: recoveryTestURL, Confirmed: true, WithoutContainers: true}}, nil
	}
	recovery.loadSource = func(_ context.Context, stack docker.DeployedStack, _ []*deploy.Config,
		_ docker.ScheduledComposeOptions,
	) (docker.DeployedStackSource, error) {
		t.Errorf("loaded the source of %s", stack.Name)

		return docker.DeployedStackSource{}, errors.New("no artifact")
	}

	finished := make(chan struct{})

	go func() {
		defer close(finished)

		recovery.register(t.Context())
	}()

	select {
	case name := <-restored:
		if name != "parked" {
			t.Errorf("restored %s, want parked", name)
		}
	case <-time.After(10 * time.Second):
		t.Error("the status was not restored while another context was slow")
	}

	close(release)
	<-finished

	if len(jobs.stacks) != 0 {
		t.Fatalf("recovered %+v, want no stack", jobs.stacks)
	}
}

func TestRecoveryDeployRequest(t *testing.T) {
	t.Parallel()

	const (
		digest   = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		artifact = "registry.example.com/team/config:v1"
	)

	configPath := filepath.Join("/data", "repo", "artifacts", "x")

	for _, tc := range []struct {
		name          string
		stack         docker.DeployedStack
		loaded        docker.DeployedStackSource
		repositoryURL string
		wantName      string
		wantReference string
		wantRevision  string
	}{
		{
			name:         "git",
			stack:        docker.DeployedStack{Name: "app", SourceName: "owner/repo", SourceURL: recoveryTestURL, ConfigTarget: "prod"},
			loaded:       docker.DeployedStackSource{SourceType: config.SourceTypeGit, ConfigRevision: recoveryTestRevision, Revision: recoveryTestRevision},
			wantName:     "git.example.com/owner/repo",
			wantRevision: recoveryTestRevision, wantReference: "main",
		},
		{
			name:          "repository_url",
			stack:         docker.DeployedStack{Name: "app", SourceName: "other/app", SourceURL: recoveryTestURL},
			loaded:        docker.DeployedStackSource{SourceType: config.SourceTypeGit, ConfigRevision: recoveryTestRevision, Revision: "3333"},
			repositoryURL: "https://git.example.com/other/app.git",
			wantName:      "git.example.com/owner/repo",
			wantRevision:  "3333", wantReference: "main",
		},
		{
			name:         "oci",
			stack:        docker.DeployedStack{Name: "app", SourceName: "registry.example.com/team/config", SourceURL: artifact, TargetRef: "v1"},
			loaded:       docker.DeployedStackSource{SourceType: config.SourceTypeOCI, ConfigRevision: digest, Revision: digest},
			wantName:     "registry.example.com/team/config",
			wantRevision: digest, wantReference: "v1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			recovery, _ := newTestRecovery(t, nil, fakeContextLister{})

			loaded := tc.loaded
			loaded.Config = deploy.New("app", "main")
			loaded.Config.RepositoryUrl = config.GitUrl(tc.repositoryURL)
			loaded.ConfigPath = configPath

			req, err := recovery.deployRequest(tc.stack, loaded, "job")
			if err != nil {
				t.Fatal(err)
			}

			repository := req.Repository
			if repository.Name != tc.wantName || req.Metadata.Repository != tc.wantName {
				t.Errorf("repository name = %q, metadata = %q, want %q", repository.Name, req.Metadata.Repository, tc.wantName)
			}

			if repository.PathInternal != configPath || repository.PathExternal != "/host/data/repo/artifacts/x" {
				t.Errorf("paths = %q, %q", repository.PathInternal, repository.PathExternal)
			}

			if repository.Revision != tc.loaded.ConfigRevision || repository.ResolvedReference != tc.wantReference ||
				loaded.Config.Reference != tc.wantReference {
				t.Errorf("revision = %q, reference = %q", repository.Revision, repository.ResolvedReference)
			}

			// An OCI artifact must be verified again, so it is never trusted here.
			isOCI := tc.loaded.SourceType == config.SourceTypeOCI
			if repository.OCITrusted == isOCI || (req.Payload.Source == webhook.PayloadSourceOCI) != isOCI {
				t.Errorf("trusted = %t, payload source = %q", repository.OCITrusted, req.Payload.Source)
			}

			if req.Payload.FullName != tc.stack.SourceName || req.ConfigTarget != tc.stack.ConfigTarget {
				t.Errorf("source name = %q, target = %q", req.Payload.FullName, req.ConfigTarget)
			}
		})
	}
}

func TestRecoveryInlineDefinition(t *testing.T) {
	t.Parallel()

	inline := deploy.New("app", "main")
	inline.DependsOn = []string{"database"}

	fingerprint, err := inline.Hash()
	if err != nil {
		t.Fatal(err)
	}

	pollConfigs := []poll.Config{{
		Source: config.SourceTypeGit, SourceUrl: recoveryTestURL,
		Deployments: []*deploy.Config{deploy.New("database", "main"), inline},
	}}

	for _, tc := range []struct {
		name       string
		stack      docker.DeployedStack
		wantInline bool
		wantErr    error
	}{
		{name: "unchanged", stack: docker.DeployedStack{SourceURL: recoveryTestURL, InlineFingerprint: fingerprint}, wantInline: true},
		{name: "same repository over ssh", stack: docker.DeployedStack{SourceURL: "git@git.example.com:owner/repo.git", InlineFingerprint: fingerprint}, wantInline: true},
		{name: "changed", stack: docker.DeployedStack{SourceURL: recoveryTestURL, InlineFingerprint: "old"}, wantErr: errInlineDefinitionUnknown},
		{name: "no label", stack: docker.DeployedStack{SourceURL: recoveryTestURL}, wantErr: errInlineDefinitionUnknown},
		{name: "other target", stack: docker.DeployedStack{SourceURL: recoveryTestURL, ConfigTarget: "prod", InlineFingerprint: fingerprint}, wantErr: errInlineDefinitionUnknown},
		{name: "config file of other target", stack: docker.DeployedStack{SourceURL: recoveryTestURL, ConfigTarget: "prod"}},
		{name: "config file of other source", stack: docker.DeployedStack{SourceURL: "https://git.example.com/owner/other.git"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			recovery, _ := newTestRecovery(t, pollConfigs, fakeContextLister{})

			got, err := recovery.inlineDefinition(tc.stack)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}

			if !tc.wantInline {
				if len(got) != 0 {
					t.Fatalf("got inline definition %q", got[0].Name)
				}

				return
			}

			if len(got) != 1 || got[0].Name != "app" || len(got[0].DependsOn) != 0 || len(inline.DependsOn) != 1 {
				t.Fatalf("unexpected inline definition: %+v", got)
			}
		})
	}
}

func TestRecoveryActivate(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		recovery, jobs := newTestRecovery(t, nil, fakeContextLister{})
		done, pending := make(chan struct{}), make(chan struct{})
		close(done)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		recovery.Activate(ctx, done, pending, done)

		if jobs.activated.Load() != 0 {
			t.Fatal("jobs were activated during shutdown")
		}

		holds := make(chan struct{})
		go recovery.Activate(t.Context(), done, holds, pending)

		time.Sleep(recoveryActivationTimeout + time.Second)
		synctest.Wait()

		if jobs.activated.Load() != 0 {
			t.Fatal("the poll timeout bypassed scheduler hold recovery")
		}

		close(holds)
		synctest.Wait()

		time.Sleep(recoveryActivationTimeout - time.Second)
		synctest.Wait()

		if jobs.activated.Load() != 0 {
			t.Fatal("jobs were activated before the startup tasks finished")
		}

		time.Sleep(time.Second)
		synctest.Wait()

		if jobs.activated.Load() != 1 {
			t.Fatal("a hanging startup task blocked the activation")
		}

		recovery.Activate(t.Context(), done, nil, done)

		if jobs.activated.Load() != 2 {
			t.Fatal("jobs were not activated after the startup tasks finished")
		}
	})
}

func TestRecoveryRegisterDoesNotBlockStartup(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		recovery, jobs := newTestRecovery(t, nil, fakeContextLister{names: []string{"default"}, unreachable: "offline"})
		recovery.listStacks = func(context.Context, docker.ContextClient) ([]docker.DeployedStack, error) {
			return []docker.DeployedStack{{Name: "locked", SourceURL: recoveryTestURL}, {Name: "app", SourceURL: recoveryTestURL}}, nil
		}

		// A self-update applier holds the source lock until the new process is healthy.
		locked := make(chan struct{})
		recovery.loadSource = func(_ context.Context, stack docker.DeployedStack, _ []*deploy.Config,
			_ docker.ScheduledComposeOptions,
		) (docker.DeployedStackSource, error) {
			if stack.Name == "locked" {
				<-locked
			}

			return docker.DeployedStackSource{
				Config: deploy.New(stack.Name, "main"), SourceType: config.SourceTypeGit,
				ConfigPath: "/data/repo/artifacts/1", ConfigRevision: recoveryTestRevision, Revision: recoveryTestRevision,
			}, nil
		}

		start := time.Now()
		registered := recovery.Register(t.Context())

		if !jobs.recovering {
			t.Fatal("startup polls can start listeners while registration is pending")
		}

		if waited := time.Since(start); waited != recoveryStartupWait {
			t.Fatalf("startup was delayed by %s, want %s", waited, recoveryStartupWait)
		}

		synctest.Wait()

		if len(jobs.stacks) != 1 || jobs.stacks[0].Config.Name != "app" {
			t.Fatalf("registered %+v while a source is locked, want only app", jobs.stacks)
		}

		go recovery.Activate(t.Context(), registered, nil, registered)

		time.Sleep(recoveryActivationTimeout + time.Second)
		synctest.Wait()

		if jobs.activated.Load() != 0 {
			t.Fatal("jobs were activated before the registration finished")
		}

		close(locked)
		synctest.Wait()

		if jobs.activated.Load() != 1 || len(jobs.stacks) != 2 {
			t.Fatal("jobs were not activated after the registration finished")
		}
	})
}
