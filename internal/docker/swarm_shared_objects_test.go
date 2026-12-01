package docker

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	composetypes "github.com/docker/cli/cli/compose/types"
	swarmTypes "github.com/moby/moby/api/types/swarm"
	mobyclient "github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/config/app"
	"github.com/kimdre/doco-cd/internal/config/deploy"
	swarmInternal "github.com/kimdre/doco-cd/internal/docker/swarm"
	"github.com/kimdre/doco-cd/internal/test"
	"github.com/kimdre/doco-cd/internal/webhook"
)

func TestLoadSwarmStack_SharedObjects(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeSwarmFixture(t, dir, "compose.yaml", `services:
  app:
    image: alpine:3.22
    secrets: [password]
    configs: [settings]
secrets:
  password:
    name: shared_password
    environment: TEST_VALUE
    labels:
      cd.doco.swarm.shared: "true"
configs:
  settings:
    name: shared_settings
    content: "value=${TEST_VALUE}"
    labels:
      cd.doco.swarm.shared: "true"
`)

	cli, project := loadSwarmFixture(t, dir, map[string]string{"TEST_VALUE": "synthetic-shared-value"}, "compose.yaml")

	stack, _, err := LoadSwarmStack(cli, project, &deploy.Config{Name: "test"}, dir)
	if err != nil {
		t.Fatal(err)
	}

	if name := stack.Secrets["password"].Name; !strings.HasPrefix(name, "shared_password_") {
		t.Fatalf("secret name = %q, want explicit name with hash suffix", name)
	}

	if name := stack.Configs["settings"].Name; !strings.HasPrefix(name, "shared_settings_") {
		t.Fatalf("config name = %q, want explicit name with hash suffix", name)
	}

	if got := stack.Secrets["password"].Labels[swarmInternal.SharedObjectLabel]; got != "true" {
		t.Fatalf("secret shared label = %q, want true", got)
	}
}

func TestLoadSwarmStack_SharedObjectValidation(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name    string
		secret  string
		wantErr string
	}{
		{
			name: "invalid label value",
			secret: `    name: shared_password
    environment: TEST_VALUE
    labels:
      cd.doco.swarm.shared: "yes"`,
			wantErr: "must be true or false",
		},
		{
			name: "external secret",
			secret: `    name: shared_password
    external: true
    labels:
      cd.doco.swarm.shared: "true"`,
			wantErr: "an external secret cannot use",
		},
		{
			name: "file source",
			secret: `    name: shared_password
    file: ./password.txt
    labels:
      cd.doco.swarm.shared: "true"`,
			wantErr: "needs an environment or content source",
		},
		{
			name: "missing name",
			secret: `    environment: TEST_VALUE
    labels:
      cd.doco.swarm.shared: "true"`,
			wantErr: "needs an explicit name",
		},
		{
			name: "default name",
			secret: `    name: test_password
    environment: TEST_VALUE
    labels:
      cd.doco.swarm.shared: "true"`,
			wantErr: "needs an explicit name",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			writeSwarmFixture(t, dir, "compose.yaml", `services:
  app:
    image: alpine:3.22
    secrets: [password]
secrets:
  password:
`+tt.secret+"\n")
			writeSwarmFixture(t, dir, "password.txt", "test-password")

			cli, project := loadSwarmFixture(t, dir, map[string]string{"TEST_VALUE": "synthetic-shared-value"}, "compose.yaml")

			_, _, err := LoadSwarmStack(cli, project, &deploy.Config{Name: "test"}, dir)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("LoadSwarmStack() error = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestAddSwarmObjectLabels_Shared(t *testing.T) {
	t.Parallel()

	stack := &composetypes.Config{
		Secrets: map[string]composetypes.SecretConfig{
			"shared": {Labels: map[string]string{swarmInternal.SharedObjectLabel: "true", "team": "ops"}},
			"single": {},
		},
		Configs: map[string]composetypes.ConfigObjConfig{
			"shared": {Labels: map[string]string{swarmInternal.SharedObjectLabel: "true"}},
			"single": {Labels: map[string]string{swarmInternal.SharedObjectLabel: "false"}},
		},
	}
	deployConfig := &deploy.Config{Name: "test"}
	payload := &webhook.ParsedPayload{FullName: "owner/repo"}

	addSwarmSecretLabels(stack, deployConfig, payload, "", "/repo", "dev", "now", "abc")
	addSwarmConfigLabels(stack, deployConfig, payload, "", "/repo", "dev", "now", "abc")

	wantShared := map[string]string{
		swarmInternal.SharedObjectLabel: "true",
		DocoCDLabels.Metadata.Manager:   app.Name,
		DocoCDLabels.Metadata.Version:   "dev",
	}

	if got := stack.Configs["shared"].Labels; !maps.Equal(got, wantShared) {
		t.Fatalf("shared config labels = %v, want %v", got, wantShared)
	}

	wantShared["team"] = "ops"
	if got := stack.Secrets["shared"].Labels; !maps.Equal(got, wantShared) {
		t.Fatalf("shared secret labels = %v, want %v", got, wantShared)
	}

	for name, labels := range map[string]map[string]string{
		"secret": stack.Secrets["single"].Labels,
		"config": stack.Configs["single"].Labels,
	} {
		if labels[DocoCDLabels.Deployment.Name] != "test" || labels[DocoCDLabels.Source.Name] != "owner/repo" {
			t.Fatalf("single-owner %s labels = %v, want deployment metadata", name, labels)
		}
	}
}

// TestSwarmSharedMemoryObjects deploys two stacks that share a secret and a config.
// It checks that prune and remove of one stack never remove an object that the
// other stack still uses.
func TestSwarmSharedMemoryObjects(t *testing.T) {
	dockerCli, err := CreateDockerCli(false)
	if err != nil {
		t.Fatalf("failed to create Docker CLI: %v", err)
	}

	if !resolveTestSwarmMode(t.Context(), t, dockerCli.Client()) {
		t.Skip("Swarm mode is not enabled, skipping test")
	}

	ctx := t.Context()
	apiClient := dockerCli.Client()
	prefix := test.ConvertTestName(t.Name())
	stackA, stackB := prefix+"-a", prefix+"-b"
	secretName, configName := prefix+"_password", prefix+"_settings"

	dir := t.TempDir()
	writeSwarmFixture(t, dir, "compose.yaml", `services:
  app:
    image: alpine:3.22
    command: ["sleep", "600"]
    secrets: [password]
    configs: [settings]
secrets:
  password:
    name: `+secretName+`
    environment: TEST_VALUE
    labels:
      cd.doco.swarm.shared: "true"
configs:
  settings:
    name: `+configName+`
    content: "value=${TEST_VALUE}"
    labels:
      cd.doco.swarm.shared: "true"
`)

	t.Cleanup(func() {
		cleanupCtx := context.Background()

		for _, stack := range []string{stackA, stackB} {
			if err := RemoveSwarmStack(cleanupCtx, dockerCli, stack); err != nil {
				t.Logf("cleanup: failed to remove stack %s: %v", stack, err)
			}
		}

		for _, s := range sharedTestSecrets(cleanupCtx, t, apiClient, secretName) {
			if _, err := apiClient.SecretRemove(cleanupCtx, s.ID, mobyclient.SecretRemoveOptions{}); err != nil && !errdefs.IsNotFound(err) {
				t.Logf("cleanup: failed to remove secret %s: %v", s.Spec.Name, err)
			}
		}

		for _, c := range sharedTestConfigs(cleanupCtx, t, apiClient, configName) {
			if _, err := apiClient.ConfigRemove(cleanupCtx, c.ID, mobyclient.ConfigRemoveOptions{}); err != nil && !errdefs.IsNotFound(err) {
				t.Logf("cleanup: failed to remove config %s: %v", c.Spec.Name, err)
			}
		}
	})

	deployStack := func(stack, value string) {
		t.Helper()

		project, err := LoadCompose(ctx, nil, dir, dir, stack, []string{"compose.yaml"}, nil, nil, map[string]string{"TEST_VALUE": value}, ComposeLoadOptions{})
		if err != nil {
			t.Fatal(err)
		}

		deployConfig := &deploy.Config{Name: stack}
		payload := &webhook.ParsedPayload{Name: stack, FullName: "kimdre/doco-cd_tests"}

		cfg, opts, err := LoadSwarmStack(dockerCli, project, deployConfig, dir)
		if err != nil {
			t.Fatal(err)
		}

		timestamp := time.Now().UTC().Format(time.RFC3339)
		addSwarmConfigLabels(cfg, deployConfig, payload, "", dir, "dev", timestamp, "")
		addSwarmSecretLabels(cfg, deployConfig, payload, "", dir, "dev", timestamp, "")

		if err = DeploySwarmStack(ctx, dockerCli, cfg, opts); err != nil {
			t.Fatalf("failed to deploy stack %s: %v", stack, err)
		}

		if err = PruneStackSecrets(ctx, apiClient, stack, 0, cfg.Secrets); err != nil {
			t.Fatalf("failed to prune secrets of stack %s: %v", stack, err)
		}

		if err = PruneStackConfigs(ctx, apiClient, stack, 0, cfg.Configs); err != nil {
			t.Fatalf("failed to prune configs of stack %s: %v", stack, err)
		}
	}

	// owners maps each secret and config revision to its owner stacks.
	owners := func() map[string][]string {
		t.Helper()

		result := make(map[string][]string)

		for _, s := range sharedTestSecrets(ctx, t, apiClient, secretName) {
			result["secret "+s.Spec.Name] = sharedTestOwners(s.Spec.Labels)
		}

		for _, c := range sharedTestConfigs(ctx, t, apiClient, configName) {
			result["config "+c.Spec.Name] = sharedTestOwners(c.Spec.Labels)
		}

		return result
	}

	assertOwners := func(step string, want map[string][]string) {
		t.Helper()

		got := owners()
		if len(got) != len(want) {
			t.Fatalf("%s: objects = %v, want %d objects", step, got, len(want))
		}

		for name, wantOwners := range want {
			if !slices.Equal(got[name], wantOwners) {
				t.Fatalf("%s: owners of %s = %v, want %v (all objects: %v)", step, name, got[name], wantOwners, got)
			}
		}
	}

	objectNames := func(value string) (string, string) {
		t.Helper()

		secretHash, err := generateShortHash(strings.NewReader(value))
		if err != nil {
			t.Fatal(err)
		}

		configHash, err := generateShortHash(strings.NewReader("value=" + value))
		if err != nil {
			t.Fatal(err)
		}

		return "secret " + secretName + "_" + secretHash, "config " + configName + "_" + configHash
	}

	secretV1, configV1 := objectNames("synthetic-value-1")
	secretV2, configV2 := objectNames("synthetic-value-2")
	secretV3, configV3 := objectNames("synthetic-value-3")

	// Both stacks use the same objects.
	deployStack(stackA, "synthetic-value-1")
	deployStack(stackB, "synthetic-value-1")
	assertOwners("deploy both stacks", map[string][]string{
		secretV1: {stackA, stackB},
		configV1: {stackA, stackB},
	})

	if a, b := stackSecretIDs(ctx, t, apiClient, stackA), stackSecretIDs(ctx, t, apiClient, stackB); !slices.Equal(a, b) {
		t.Fatalf("stacks use different secrets: %v and %v", a, b)
	}

	// A new value creates a new revision. The previous spec of stack A still uses
	// the first revision, so prune keeps it.
	deployStack(stackA, "synthetic-value-2")
	assertOwners("change value in stack A", map[string][]string{
		secretV1: {stackA, stackB},
		configV1: {stackA, stackB},
		secretV2: {stackA},
		configV2: {stackA},
	})

	// Stack A no longer uses the first revision. Prune releases it, and stack B keeps it.
	deployStack(stackA, "synthetic-value-3")
	assertOwners("change value in stack A again", map[string][]string{
		secretV1: {stackB},
		configV1: {stackB},
		secretV2: {stackA},
		configV2: {stackA},
		secretV3: {stackA},
		configV3: {stackA},
	})

	if err = RemoveSwarmStack(ctx, dockerCli, stackA); err != nil {
		t.Fatalf("failed to remove stack %s: %v", stackA, err)
	}

	assertOwners("remove stack A", map[string][]string{
		secretV1: {stackB},
		configV1: {stackB},
	})

	if err = RemoveSwarmStack(ctx, dockerCli, stackB); err != nil {
		t.Fatalf("failed to remove stack %s: %v", stackB, err)
	}

	assertOwners("remove stack B", map[string][]string{})
}

func sharedTestSecrets(ctx context.Context, t *testing.T, apiClient mobyclient.APIClient, name string) []swarmTypes.Secret {
	t.Helper()

	secrets, err := GetLabeledSecrets(ctx, apiClient, swarmInternal.SharedObjectLabel, "true")
	if err != nil {
		t.Fatalf("failed to list shared secrets: %v", err)
	}

	return slices.DeleteFunc(secrets, func(s swarmTypes.Secret) bool {
		return !strings.HasPrefix(s.Spec.Name, name+"_")
	})
}

func sharedTestConfigs(ctx context.Context, t *testing.T, apiClient mobyclient.APIClient, name string) []swarmTypes.Config {
	t.Helper()

	configs, err := GetLabeledConfigs(ctx, apiClient, swarmInternal.SharedObjectLabel, "true")
	if err != nil {
		t.Fatalf("failed to list shared configs: %v", err)
	}

	return slices.DeleteFunc(configs, func(c swarmTypes.Config) bool {
		return !strings.HasPrefix(c.Spec.Name, name+"_")
	})
}

func sharedTestOwners(labels map[string]string) []string {
	const ownerPrefix = "cd.doco.swarm.owner."

	var owners []string

	for key, value := range labels {
		if stack, ok := strings.CutPrefix(key, ownerPrefix); ok && value == "true" {
			owners = append(owners, stack)
		}
	}

	slices.Sort(owners)

	return owners
}

func stackSecretIDs(ctx context.Context, t *testing.T, apiClient mobyclient.APIClient, stack string) []string {
	t.Helper()

	services, err := swarmInternal.GetStackServices(ctx, apiClient, stack)
	if err != nil {
		t.Fatalf("failed to list services of stack %s: %v", stack, err)
	}

	var ids []string

	for _, svc := range services {
		for _, ref := range svc.Spec.TaskTemplate.ContainerSpec.Secrets {
			ids = append(ids, ref.SecretID)
		}
	}

	slices.Sort(ids)

	return ids
}
