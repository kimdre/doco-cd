package docker

import (
	"context"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/avast/retry-go/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/moby/moby/api/types/swarm"

	"github.com/kimdre/doco-cd/internal/common/types/duration"
	"github.com/kimdre/doco-cd/internal/config/deploy"
	swarmInternal "github.com/kimdre/doco-cd/internal/docker/swarm"
	"github.com/kimdre/doco-cd/internal/source/store"
	"github.com/kimdre/doco-cd/internal/test"
	"github.com/kimdre/doco-cd/internal/webhook"
)

// TestDeploySwarmStackSecurityOpt verifies that an unchanged profile keeps the
// current tasks and that a changed profile replaces only its service's tasks.
func TestDeploySwarmStackSecurityOpt(t *testing.T) {
	ctx := t.Context()

	dockerCli, err := CreateDockerCli(true)
	if err != nil {
		t.Fatalf("failed to create docker cli: %v", err)
	}

	if !resolveTestSwarmMode(ctx, t, dockerCli.Client()) {
		t.Skip("Swarm mode is not enabled, skipping test")
	}

	stackName := test.ConvertTestName(t.Name())
	storeBase := t.TempDir()

	// The profile allows all syscalls, so the task can start on every host.
	const (
		profile        = "{\n  \"defaultAction\": \"SCMP_ACT_ALLOW\"\n}\n"
		updatedProfile = `{"defaultAction":"SCMP_ACT_ALLOW","syscalls":[{"names":["getppid"],"action":"SCMP_ACT_ERRNO"}]}`
	)

	files := map[string]string{
		"compose.yaml": `
services:
  app:
    image: alpine:3.21
    command: ["sleep", "infinity"]
    stop_grace_period: 1s
    security_opt:
      - no-new-privileges:true
      - seccomp=./profiles/seccomp.json
      - apparmor=unconfined
  other:
    image: alpine:3.21
    command: ["sleep", "infinity"]
    stop_grace_period: 1s
`,
	}

	deployConfig := &deploy.Config{Name: stackName, Timeout: duration.Duration(120 * time.Second)}
	payload := &webhook.ParsedPayload{CommitSHA: plumbing.ZeroHash, FullName: "kimdre/doco-cd_tests"}

	t.Cleanup(func() {
		if err := RemoveSwarmStack(context.Background(), dockerCli, stackName); err != nil {
			t.Logf("failed to remove swarm stack: %v", err)
		}
	})

	deployRevision := func(revision, profileJSON string) {
		t.Helper()

		root := filepath.Join(storeBase, store.ArtifactsSubdir, revision)
		files["profiles/seccomp.json"] = profileJSON
		writePinningTestFiles(t, root, files)

		project, err := LoadCompose(ctx, nil, root, root, stackName, []string{filepath.Join(root, "compose.yaml")},
			nil, nil, map[string]string{}, ComposeLoadOptions{})
		if err != nil {
			t.Fatalf("failed to load compose project of %s: %v", revision, err)
		}

		cfg, opts, err := LoadSwarmStack(dockerCli, project, deployConfig, root)
		if err != nil {
			t.Fatalf("failed to load swarm stack of %s: %v", revision, err)
		}

		addSwarmServiceLabels(cfg, project, deployConfig, payload, "", root, "dev",
			time.Now().UTC().Format(time.RFC3339), revision, "hash")

		if err = pinUnchangedSwarmServices(ctx, dockerCli.Client(), cfg, stackName, root, slog.New(slog.DiscardHandler)); err != nil {
			t.Fatalf("failed to pin services of %s: %v", revision, err)
		}

		err = retry.New(retry.Attempts(5), retry.Delay(2*time.Second), retry.Context(ctx)).Do(func() error {
			return DeploySwarmStack(ctx, dockerCli, cfg, opts)
		})
		if err != nil {
			t.Fatalf("failed to deploy %s: %v", revision, err)
		}
	}

	assertPrivileges := func(expectedProfile string) {
		t.Helper()

		services, err := swarmInternal.GetStackServices(ctx, dockerCli.Client(), stackName)
		if err != nil {
			t.Fatal(err)
		}

		pos := slices.IndexFunc(services, func(service swarm.Service) bool { return service.Spec.Name == stackName+"_app" })
		if pos < 0 {
			t.Fatal("expected the app service to exist")
		}

		containerSpec := services[pos].Spec.TaskTemplate.ContainerSpec
		if containerSpec == nil || containerSpec.Privileges == nil {
			t.Fatal("expected the service spec to have privileges")
		}

		privileges := containerSpec.Privileges

		if !privileges.NoNewPrivileges {
			t.Error("expected no-new-privileges to be set")
		}

		if privileges.Seccomp == nil || privileges.Seccomp.Mode != swarm.SeccompModeCustom ||
			string(privileges.Seccomp.Profile) != expectedProfile {
			t.Errorf("expected seccomp profile %s, got %+v", expectedProfile, privileges.Seccomp)
		}

		if privileges.AppArmor == nil || privileges.AppArmor.Mode != swarm.AppArmorModeDisabled {
			t.Errorf("expected apparmor to be disabled, got %+v", privileges.AppArmor)
		}
	}

	deployRevision("rev1", profile)
	assertPrivileges(`{"defaultAction":"SCMP_ACT_ALLOW"}`)

	first := runningServiceTaskIDs(ctx, t, dockerCli.Client(), stackName)

	deployRevision("rev2", profile)

	second := runningServiceTaskIDs(ctx, t, dockerCli.Client(), stackName)

	if len(first["app"]) == 0 || !slices.Equal(first["app"], second["app"]) {
		t.Errorf("redeploying an unchanged stack recreated its tasks: %v -> %v", first["app"], second["app"])
	}

	deployRevision("rev3", updatedProfile)
	assertPrivileges(updatedProfile)

	third := runningServiceTaskIDs(ctx, t, dockerCli.Client(), stackName)

	if len(third["app"]) == 0 || slices.Equal(second["app"], third["app"]) {
		t.Errorf("redeploying a changed profile must recreate the app tasks: %v -> %v", second["app"], third["app"])
	}

	if len(first["other"]) == 0 || !slices.Equal(first["other"], second["other"]) || !slices.Equal(second["other"], third["other"]) {
		t.Errorf("redeploying the app must keep the other service's tasks: %v -> %v -> %v", first["other"], second["other"], third["other"])
	}
}
