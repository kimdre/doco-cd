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

// TestDeploySwarmStackSecurityOpt verifies that security_opt entries reach the swarm
// service spec. It also verifies that a redeploy of an unchanged stack from a new
// artifact directory keeps the tasks, because the seccomp profile bytes stay the same.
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
	const profile = `{
  "defaultAction": "SCMP_ACT_ALLOW"
}
`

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
`,
		"profiles/seccomp.json": profile,
	}

	deployConfig := &deploy.Config{Name: stackName, Timeout: duration.Duration(120 * time.Second)}
	payload := &webhook.ParsedPayload{CommitSHA: plumbing.ZeroHash, FullName: "kimdre/doco-cd_tests"}

	t.Cleanup(func() {
		if err := RemoveSwarmStack(context.Background(), dockerCli, stackName); err != nil {
			t.Logf("failed to remove swarm stack: %v", err)
		}
	})

	deployRevision := func(revision string) {
		t.Helper()

		root := filepath.Join(storeBase, store.ArtifactsSubdir, revision)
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

	deployRevision("rev1")

	services, err := swarmInternal.GetStackServices(ctx, dockerCli.Client(), stackName)
	if err != nil {
		t.Fatal(err)
	}

	if len(services) != 1 {
		t.Fatalf("expected 1 service, got %d", len(services))
	}

	containerSpec := services[0].Spec.TaskTemplate.ContainerSpec
	if containerSpec == nil || containerSpec.Privileges == nil {
		t.Fatal("expected the service spec to have privileges")
	}

	privileges := containerSpec.Privileges

	if !privileges.NoNewPrivileges {
		t.Error("expected no-new-privileges to be set")
	}

	if privileges.Seccomp == nil || privileges.Seccomp.Mode != swarm.SeccompModeCustom ||
		string(privileges.Seccomp.Profile) != `{"defaultAction":"SCMP_ACT_ALLOW"}` {
		t.Errorf("expected the custom seccomp profile, got %+v", privileges.Seccomp)
	}

	if privileges.AppArmor == nil || privileges.AppArmor.Mode != swarm.AppArmorModeDisabled {
		t.Errorf("expected apparmor to be disabled, got %+v", privileges.AppArmor)
	}

	first := runningServiceTaskIDs(ctx, t, dockerCli.Client(), stackName)

	deployRevision("rev2")

	second := runningServiceTaskIDs(ctx, t, dockerCli.Client(), stackName)

	if len(first["app"]) == 0 || !slices.Equal(first["app"], second["app"]) {
		t.Errorf("redeploying an unchanged stack recreated its tasks: %v -> %v", first["app"], second["app"])
	}
}
