package docker

import (
	"strings"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
	composetypes "github.com/docker/cli/cli/compose/types"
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
			"named":       {Name: "custom_secret"},
		},
		Configs: map[string]composetypes.ConfigObjConfig{
			"app_config": {},
		},
		Services: []composetypes.ServiceConfig{
			{
				Name: "api",
				Secrets: []composetypes.ServiceSecretConfig{
					{Source: "db_password"},
					{Source: "custom_secret"},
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
		"named":       "custom_secret_",
	} {
		got := first.Secrets[key].Name
		if !strings.HasPrefix(got, prefix) || len(got) != len(prefix)+8 {
			t.Fatalf("secret %q: expected name %s<hash8>, got %q", key, prefix, got)
		}
	}

	if got := first.Configs["app_config"].Name; !strings.HasPrefix(got, "ns_app_config_") || len(got) != len("ns_app_config_")+8 {
		t.Fatalf("expected config name ns_app_config_<hash8>, got %q", got)
	}

	// An explicit name is the service reference. It gets the same hash suffix.
	if got, want := first.Services[0].Secrets[1].Source, first.Secrets["named"].Name; got != want {
		t.Fatalf("expected service reference %q, got %q", want, got)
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
