package docker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/cli/cli/command"
	composetypes "github.com/docker/cli/cli/compose/types"

	"github.com/kimdre/doco-cd/internal/config/deploy"
)

func TestSwarmObjectValues(t *testing.T) {
	t.Parallel()

	secrets, configs, err := swarmObjectValues(contentDigestTestProject())
	if err != nil {
		t.Fatalf("swarmObjectValues: %v", err)
	}

	wantSecrets := map[string]string{
		"db_password": "secret-1",
		"api_token":   "token-1",
	}
	if len(secrets) != len(wantSecrets) {
		t.Fatalf("expected %d secret values, got %d: %v", len(wantSecrets), len(secrets), secrets)
	}

	for key, want := range wantSecrets {
		if got := string(secrets[key]); got != want {
			t.Errorf("secret %q: expected %q, got %q", key, want, got)
		}
	}

	if len(configs) != 1 || string(configs["app_config"]) != "debug: false" {
		t.Fatalf("expected only app_config value, got %v", configs)
	}
}

func TestSwarmObjectValues_ContentWinsOverEnvironment(t *testing.T) {
	t.Parallel()

	project := &types.Project{
		Environment: types.Mapping{"APP_CONFIG": "from-env"},
		Secrets: types.Secrets{
			"db_password": {Environment: "APP_CONFIG", Content: "from-content"},
		},
		Configs: types.Configs{
			"app_config": {Environment: "APP_CONFIG", Content: "from-content"},
		},
	}

	secrets, configs, err := swarmObjectValues(project)
	if err != nil {
		t.Fatalf("swarmObjectValues: %v", err)
	}

	if got := string(secrets["db_password"]); got != "from-content" {
		t.Fatalf("expected secret content to win, got %q", got)
	}

	if got := string(configs["app_config"]); got != "from-content" {
		t.Fatalf("expected config content to win, got %q", got)
	}
}

func TestSwarmObjectValues_EmptyEnvironmentValue(t *testing.T) {
	t.Parallel()

	project := &types.Project{
		Environment: types.Mapping{"EMPTY": ""},
		Configs: types.Configs{
			"app_config": {Environment: "EMPTY"},
		},
	}

	_, configs, err := swarmObjectValues(project)
	if err != nil {
		t.Fatalf("swarmObjectValues: %v", err)
	}

	value, ok := configs["app_config"]
	if !ok || len(value) != 0 {
		t.Fatalf("expected an empty value for a set but empty variable, got %q (present=%t)", value, ok)
	}
}

func TestSwarmObjectValues_RejectsDriverWithEnvironment(t *testing.T) {
	t.Parallel()

	project := &types.Project{
		Secrets: types.Secrets{"db_password": {Environment: "DB_PASSWORD", Driver: "vault"}},
	}

	_, _, err := swarmObjectValues(project)
	if err == nil || !strings.Contains(err.Error(), `secret "db_password" cannot use a driver with an environment or content source`) {
		t.Fatalf("expected a conflicting source error, got %v", err)
	}
}

func TestSwarmObjectValues_UnsetVariable(t *testing.T) {
	t.Parallel()

	const value = "do-not-leak"

	for _, tt := range []struct {
		name    string
		project *types.Project
		want    string
	}{
		{
			name: "secret",
			project: &types.Project{
				Environment: types.Mapping{"OTHER": value},
				Secrets:     types.Secrets{"db_password": {Environment: "DB_PASSWORD"}},
			},
			want: `secret "db_password" uses environment variable "DB_PASSWORD"`,
		},
		{
			name: "config",
			project: &types.Project{
				Environment: types.Mapping{"OTHER": value},
				Configs:     types.Configs{"app_config": {Environment: "APP_CONFIG"}},
			},
			want: `config "app_config" uses environment variable "APP_CONFIG"`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, _, err := swarmObjectValues(tt.project)
			if err == nil {
				t.Fatal("expected an error for an unset variable")
			}

			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("expected error to contain %q, got %v", tt.want, err)
			}

			if strings.Contains(err.Error(), value) {
				t.Fatalf("error must not contain a value: %v", err)
			}
		})
	}
}

func TestSwarmObjectValues_NoMemoryObjects(t *testing.T) {
	t.Parallel()

	secrets, configs, err := swarmObjectValues(nil)
	if err != nil || secrets != nil || configs != nil {
		t.Fatalf("expected nil results for a nil project, got %v, %v, %v", secrets, configs, err)
	}

	project := &types.Project{
		Secrets: types.Secrets{
			"tls_key":  {File: "/repo/tls.key"},
			"external": {External: true, Environment: "IGNORED"},
		},
		Configs: types.Configs{
			"file_cfg": {File: "/repo/app.yaml"},
		},
	}

	secrets, configs, err = swarmObjectValues(project)
	if err != nil {
		t.Fatalf("swarmObjectValues: %v", err)
	}

	if secrets != nil || configs != nil {
		t.Fatalf("expected nil maps without memory objects, got %v and %v", secrets, configs)
	}
}

func memoryObjectStack() *composetypes.Config {
	return &composetypes.Config{
		Secrets: map[string]composetypes.SecretConfig{
			"db_password": {},
			"named":       {Name: "named"},
		},
		Configs: map[string]composetypes.ConfigObjConfig{
			"app_config": {Name: "app_config"},
		},
		Services: []composetypes.ServiceConfig{
			{
				Name: "api",
				Secrets: []composetypes.ServiceSecretConfig{
					{Source: "db_password"},
					{Source: "named"},
				},
				Configs: []composetypes.ServiceConfigObjConfig{
					{Source: "app_config"},
				},
			},
		},
	}
}

func TestSetHashPrefixes_MemoryValues(t *testing.T) {
	t.Parallel()

	load := func(t *testing.T, secretValue, configValue string) *composetypes.Config {
		t.Helper()

		stack := memoryObjectStack()

		secretValues := map[string][]byte{
			"db_password": []byte(secretValue),
			"named":       []byte(secretValue),
		}
		if err := setSecretHashPrefixes(stack, "ns", secretValues); err != nil {
			t.Fatalf("setSecretHashPrefixes: %v", err)
		}

		configValues := map[string][]byte{"app_config": []byte(configValue)}
		if err := setConfigHashPrefixes(stack, "ns", configValues); err != nil {
			t.Fatalf("setConfigHashPrefixes: %v", err)
		}

		return stack
	}

	first := load(t, "secret-1", "debug: false")

	for key, prefix := range map[string]string{
		"db_password": "ns_db_password_",
		"named":       "named_",
	} {
		got := first.Secrets[key].Name
		if !strings.HasPrefix(got, prefix) || len(got) != len(prefix)+8 {
			t.Fatalf("secret %q: expected name %s<hash8>, got %q", key, prefix, got)
		}
	}

	if got := first.Configs["app_config"].Name; !strings.HasPrefix(got, "app_config_") || len(got) != len("app_config_")+8 {
		t.Fatalf("expected config name app_config_<hash8>, got %q", got)
	}

	if got := first.Services[0].Secrets[1].Source; got != "named" {
		t.Fatalf("secret reference must keep the Compose key, got %q", got)
	}

	if got := first.Services[0].Configs[0].Source; got != "app_config" {
		t.Fatalf("config reference must keep the Compose key, got %q", got)
	}

	same := load(t, "secret-1", "debug: false")
	if first.Secrets["db_password"].Name != same.Secrets["db_password"].Name ||
		first.Configs["app_config"].Name != same.Configs["app_config"].Name {
		t.Fatal("expected stable names for the same values")
	}

	changed := load(t, "secret-2", "debug: true")
	if first.Secrets["db_password"].Name == changed.Secrets["db_password"].Name {
		t.Fatal("expected the secret name to change when the value changes")
	}

	if first.Configs["app_config"].Name == changed.Configs["app_config"].Name {
		t.Fatal("expected the config name to change when the value changes")
	}
}

func TestSetHashPrefixes_FileObjectsStillReadFile(t *testing.T) {
	t.Parallel()

	stack := &composetypes.Config{
		Secrets: map[string]composetypes.SecretConfig{
			"from_file": {File: "/nonexistent/doco-cd/secret.txt"},
		},
	}

	err := setSecretHashPrefixes(stack, "ns", map[string][]byte{"other": []byte("x")})
	if err == nil || !strings.Contains(err.Error(), "failed to read secret file") {
		t.Fatalf("expected a file read error for a file-based secret, got %v", err)
	}
}

func TestLoadSwarmStack_MemorySourceOverrides(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeSwarmFixture(t, dir, "compose.yaml", `services:
  app:
    image: alpine:3.22
    secrets: [password]
    configs: [settings]
secrets:
  password:
    environment: NOT_NEEDED
configs:
  settings:
    content: replaced
`)
	writeSwarmFixture(t, dir, "override.yaml", `secrets:
  password: !override
    file: ./password.txt
configs:
  settings: !override
    file: ./settings.txt
`)
	writeSwarmFixture(t, dir, "password.txt", "test-password")
	writeSwarmFixture(t, dir, "settings.txt", "test-settings")

	cli, project := loadSwarmFixture(t, dir, nil, "compose.yaml", "override.yaml")

	stack, opts, err := LoadSwarmStack(cli, project, &deploy.Config{Name: "test"}, dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(opts.SecretValues) != 0 || len(opts.ConfigValues) != 0 {
		t.Fatal("file overrides must not resolve memory values")
	}

	if got, want := stack.Secrets["password"].File, filepath.Join(dir, "password.txt"); got != want {
		t.Fatalf("secret file = %q, want %q", got, want)
	}

	if got, want := stack.Configs["settings"].File, filepath.Join(dir, "settings.txt"); got != want {
		t.Fatalf("config file = %q, want %q", got, want)
	}
}

func TestLoadSwarmStack_MemorySourceExternalOverride(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeSwarmFixture(t, dir, "compose.yaml", `services:
  app:
    image: alpine:3.22
    secrets: [password, token]
secrets:
  password:
    environment: NOT_NEEDED
  token:
    environment: NOT_NEEDED
`)
	writeSwarmFixture(t, dir, "override.yaml", `secrets:
  password: !override
    external: true
  token: !override
    external: true
    name: shared_token
`)

	cli, project := loadSwarmFixture(t, dir, nil, "compose.yaml", "override.yaml")

	stack, opts, err := LoadSwarmStack(cli, project, &deploy.Config{Name: "test"}, dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(opts.SecretValues) != 0 {
		t.Fatal("external overrides must not resolve memory values")
	}

	// External objects keep their name without a hash suffix.
	for key, want := range map[string]string{"password": "password", "token": "shared_token"} {
		secret := stack.Secrets[key]
		if !secret.External.External || secret.Name != want {
			t.Fatalf("secret %q = %+v, want external with name %q", key, secret, want)
		}
	}
}

func TestLoadSwarmStack_IncludedMemoryObjects(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeSwarmFixture(t, dir, "compose.yaml", "include: [included.yaml]\n")
	writeSwarmFixture(t, dir, "included.yaml", `services:
  app:
    image: alpine:3.22
    secrets: [password]
    configs: [settings]
secrets:
  password:
    name: password
    environment: TEST_VALUE
configs:
  settings:
    name: settings
    content: "value=${TEST_VALUE}"
`)

	const testValue = "synthetic-include-value"

	cli, project := loadSwarmFixture(t, dir, map[string]string{"TEST_VALUE": testValue}, "compose.yaml")

	stack, opts, err := LoadSwarmStack(cli, project, &deploy.Config{Name: "test"}, dir)
	if err != nil {
		t.Fatal(err)
	}

	if got := string(opts.SecretValues["password"]); got != testValue {
		t.Fatalf("secret value = %q, want %q", got, testValue)
	}

	if got, want := string(opts.ConfigValues["settings"]), "value="+testValue; got != want {
		t.Fatalf("config value = %q, want %q", got, want)
	}

	if !strings.HasPrefix(stack.Secrets["password"].Name, "password_") || !strings.HasPrefix(stack.Configs["settings"].Name, "settings_") {
		t.Fatal("included objects must keep their explicit names with a hash suffix")
	}

	if svc := stack.Services[0]; svc.Secrets[0].Source != "password" || svc.Configs[0].Source != "settings" {
		t.Fatal("service references must keep their Compose keys")
	}

	resolved, err := marshalResolvedSwarmCompose(project, opts.SecretValues, opts.ConfigValues)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(resolved), testValue) {
		t.Fatal("resolved YAML must not contain memory object values")
	}
}

func writeSwarmFixture(t *testing.T, dir, name, content string) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func loadSwarmFixture(t *testing.T, dir string, env map[string]string, files ...string) (command.Cli, *types.Project) {
	t.Helper()

	cli, err := command.NewDockerCli()
	if err != nil {
		t.Fatal(err)
	}

	project, err := LoadCompose(t.Context(), cli, dir, dir, "test", files, nil, nil, env, ComposeLoadOptions{})
	if err != nil {
		t.Fatal(err)
	}

	return cli, project
}

func TestDeploymentProjectHash_SwarmMemoryObjectValues(t *testing.T) {
	t.Parallel()

	project := func(secretValue, configValue string) *types.Project {
		return &types.Project{
			Environment: types.Mapping{
				"DB_PASSWORD": secretValue,
				"APP_CONFIG":  configValue,
			},
			Secrets: types.Secrets{
				"db_password": {Environment: "DB_PASSWORD", Content: secretValue},
			},
			Configs: types.Configs{
				"app_config": {Environment: "APP_CONFIG", Content: configValue},
			},
			Services: types.Services{
				"api": {
					Name:    "api",
					Image:   "nginx:1",
					Secrets: []types.ServiceSecretConfig{{Source: "db_password"}},
					Configs: []types.ServiceConfigObjConfig{{Source: "app_config"}},
				},
			},
		}
	}

	for _, tt := range []struct {
		name          string
		secret        string
		config        string
		swarmMode     bool
		wantDifferent bool
	}{
		{name: "Swarm secret change", secret: "secret-2", config: "cfg-1", swarmMode: true, wantDifferent: true},
		{name: "Swarm config change", secret: "secret-1", config: "cfg-2", swarmMode: true, wantDifferent: true},
		{name: "Swarm same values", secret: "secret-1", config: "cfg-1", swarmMode: true},
		{name: "standalone ignores values", secret: "secret-2", config: "cfg-2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			previous, err := DeploymentProjectHash(project("secret-1", "cfg-1"), "", tt.swarmMode)
			if err != nil {
				t.Fatal(err)
			}

			current, err := DeploymentProjectHash(project(tt.secret, tt.config), "", tt.swarmMode)
			if err != nil {
				t.Fatal(err)
			}

			if (previous != current) != tt.wantDifferent {
				t.Fatalf("hash changed = %t, want %t", previous != current, tt.wantDifferent)
			}
		})
	}
}
