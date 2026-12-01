package deploy

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kimdre/doco-cd/internal/common/defaults"
)

func depConfig(name string, deps ...string) *Config {
	return &Config{Name: name, DependsOn: deps}
}

func destroyDepConfig(name string, deps ...string) *Config {
	c := depConfig(name, deps...)
	c.Destroy.Enabled = true

	return c
}

func TestValidateDependencies(t *testing.T) {
	t.Parallel()

	inContext := func(c *Config, ctx string) *Config {
		c.Context = ctx

		return c
	}

	tests := []struct {
		name    string
		configs []*Config
		wantErr string
	}{
		{
			name:    "no dependencies",
			configs: []*Config{depConfig("a"), depConfig("b")},
		},
		{
			name:    "chain",
			configs: []*Config{depConfig("c", "b"), depConfig("b", "a"), depConfig("a")},
		},
		{
			name:    "diamond",
			configs: []*Config{depConfig("a"), depConfig("b", "a"), depConfig("c", "a"), depConfig("d", "b", "c")},
		},
		{
			name:    "empty name",
			configs: []*Config{depConfig("a"), depConfig("b", "")},
			wantErr: "empty name",
		},
		{
			name:    "self reference",
			configs: []*Config{depConfig("a", "a")},
			wantErr: "depends on itself",
		},
		{
			name:    "duplicate entry",
			configs: []*Config{depConfig("a"), depConfig("b", "a", "a")},
			wantErr: "more than once",
		},
		{
			name:    "unknown name",
			configs: []*Config{depConfig("a"), depConfig("b", "missing")},
			wantErr: "unknown deployment missing",
		},
		{
			name:    "other context is unknown",
			configs: []*Config{inContext(depConfig("a"), "remote"), depConfig("b", "a")},
			wantErr: "unknown deployment a",
		},
		{
			name:    "default context name is normalized",
			configs: []*Config{inContext(depConfig("a"), "default"), inContext(depConfig("b", "a"), " ")},
		},
		{
			name:    "cycle",
			configs: []*Config{depConfig("a", "c"), depConfig("b", "a"), depConfig("c", "b")},
			wantErr: "dependency cycle",
		},
		{
			name:    "cycle between destroy deployments",
			configs: []*Config{destroyDepConfig("a", "b"), destroyDepConfig("b", "a")},
			wantErr: "dependency cycle",
		},
		{
			// The plain edges a -> b, a -> c, and c -> b have no cycle. The edge a -> b
			// connects two destroy deployments, so it is reversed to b -> a. Then the
			// wait order b -> a -> c -> b is a cycle.
			name: "cycle only after destroy reversal",
			configs: []*Config{
				destroyDepConfig("a", "b", "c"),
				destroyDepConfig("b"),
				depConfig("c", "b"),
			},
			wantErr: "dependency cycle",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := ValidateDependencies(tc.configs)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				return
			}

			if !errors.Is(err, ErrInvalidDependency) {
				t.Fatalf("expected ErrInvalidDependency, got %v", err)
			}

			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error to contain %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestWaitGraph(t *testing.T) {
	t.Parallel()

	t.Run("deploy order follows depends_on", func(t *testing.T) {
		t.Parallel()

		waits, err := WaitGraph([]*Config{depConfig("a"), depConfig("b", "a"), depConfig("c", "a", "b")})
		if err != nil {
			t.Fatal(err)
		}

		want := [][]int{nil, {0}, {0, 1}}
		if !slices.EqualFunc(waits, want, slices.Equal) {
			t.Fatalf("got %v, want %v", waits, want)
		}
	})

	t.Run("destroy order is reversed between destroy deployments", func(t *testing.T) {
		t.Parallel()

		waits, err := WaitGraph([]*Config{destroyDepConfig("a"), destroyDepConfig("b", "a")})
		if err != nil {
			t.Fatal(err)
		}

		want := [][]int{{1}, nil}
		if !slices.EqualFunc(waits, want, slices.Equal) {
			t.Fatalf("got %v, want %v", waits, want)
		}
	})

	t.Run("mixed destroy and deploy keeps configured order", func(t *testing.T) {
		t.Parallel()

		waits, err := WaitGraph([]*Config{depConfig("a"), destroyDepConfig("b", "a")})
		if err != nil {
			t.Fatal(err)
		}

		want := [][]int{nil, {0}}
		if !slices.EqualFunc(waits, want, slices.Equal) {
			t.Fatalf("got %v, want %v", waits, want)
		}
	})

	t.Run("dependency outside the run is ignored", func(t *testing.T) {
		t.Parallel()

		waits, err := WaitGraph([]*Config{depConfig("b", "a")})
		if err != nil {
			t.Fatal(err)
		}

		if len(waits[0]) != 0 {
			t.Fatalf("expected no waits, got %v", waits)
		}
	})

	t.Run("cycle", func(t *testing.T) {
		t.Parallel()

		_, err := WaitGraph([]*Config{depConfig("a", "b"), depConfig("b", "a")})
		if !errors.Is(err, ErrInvalidDependency) {
			t.Fatalf("expected ErrInvalidDependency, got %v", err)
		}
	})
}

func newDependencyTestConfig(t *testing.T, deps ...string) *Config {
	t.Helper()

	c := &Config{Name: "app", DependsOn: deps}
	if err := defaults.Set(c); err != nil {
		t.Fatalf("defaults: %v", err)
	}

	return c
}

func TestDependsOnHashAndValidate(t *testing.T) {
	t.Parallel()

	base := newDependencyTestConfig(t)
	withDeps := newDependencyTestConfig(t, " db ")

	hashBase, err := base.Hash()
	if err != nil {
		t.Fatal(err)
	}

	hashDeps, err := withDeps.Hash()
	if err != nil {
		t.Fatal(err)
	}

	if hashBase != hashDeps {
		t.Fatal("depends_on must not change the deployment hash")
	}

	if err = withDeps.Validate(); err != nil {
		t.Fatalf("unexpected validation error: %v", err)
	}

	if !slices.Equal(withDeps.DependsOn, []string{"db"}) {
		t.Fatalf("expected trimmed depends_on, got %q", withDeps.DependsOn)
	}

	blank := newDependencyTestConfig(t, "  ")
	if err = blank.Validate(); !errors.Is(err, ErrInvalidDependency) {
		t.Fatalf("expected ErrInvalidDependency, got %v", err)
	}
}

func TestAutoDiscoverDeployments_DependsOnOverrides(t *testing.T) {
	t.Parallel()

	repoRoot := t.TempDir()

	for _, dir := range []string{"data", "web", "independent", "worker"} {
		if err := os.MkdirAll(filepath.Join(repoRoot, dir), 0o750); err != nil {
			t.Fatal(err)
		}

		if err := createTestFile(t, filepath.Join(repoRoot, dir, "compose.yaml"), "services:\n  app:\n    image: nginx"); err != nil {
			t.Fatal(err)
		}
	}

	for dir, contents := range map[string]string{
		"data":        "name: database\n",
		"independent": "depends_on: []\n",
		"worker":      "depends_on: [web]\n",
	} {
		if err := createTestFile(t, filepath.Join(repoRoot, dir, ".doco-cd.yml"), contents); err != nil {
			t.Fatal(err)
		}
	}

	baseConfig := &Config{
		WorkingDirectory: ".",
		ComposeFiles:     []string{"compose.yaml"},
		AutoDiscovery:    AutoDiscoveryConfig{Enabled: true},
		DependsOn:        []string{"database"},
	}

	configs, err := autoDiscoverDeployments(os.DirFS(repoRoot), repoRoot, revisionKeyForRepoRoot(repoRoot), baseConfig)
	if err != nil {
		t.Fatal(err)
	}

	got := make(map[string][]string, len(configs))
	for _, c := range configs {
		got[c.Name] = c.DependsOn
	}

	for name, want := range map[string][]string{
		"database":    nil,
		"web":         {"database"},
		"independent": nil,
		"worker":      {"web"},
	} {
		if deps, exists := got[name]; !exists || !slices.Equal(deps, want) {
			t.Errorf("%s depends_on = %q, want %q", name, deps, want)
		}
	}

	if !slices.Equal(baseConfig.DependsOn, []string{"database"}) {
		t.Fatalf("base config must not change, got %q", baseConfig.DependsOn)
	}

	if err = ValidateDependencies(configs); err != nil {
		t.Fatalf("unexpected validation error: %v", err)
	}
}

func TestGetConfigs_DependsOnInDiscoverySnapshot(t *testing.T) {
	t.Parallel()

	source := newDiscoveryTestSource(t, map[string]string{
		".doco-cd.yml": `reference: main
working_dir: apps
auto_discovery: true
---
reference: feature
working_dir: databases
auto_discovery: true
`,
		"apps/web/compose.yaml": "services: {}\n",
		"apps/web/.doco-cd.yml": "depends_on: [db]\n",
	})
	source.checkout(t, "feature", true)
	source.commit(t, "add dependency", map[string]string{"databases/db/compose.yaml": "services: {}\n"})
	source.checkout(t, "main", false)

	opts := source.gitOptions()

	configs, err := GetConfigs(t.Context(), source.artifact.Path, ".", "", "main",
		source.store.MirrorDir(), string(source.revision), opts)
	if err != nil {
		t.Fatal(err)
	}

	if names := configNames(configs); !slices.Equal(names, []string{"db", "web"}) {
		t.Fatalf("deployment configs = %v, want both deployments", names)
	}

	opts.DiscoverySnapshot = &DiscoverySnapshot{
		RepositoryRoot: source.artifact.Path,
		MirrorDir:      source.store.MirrorDir(),
		Revision:       string(source.revision),
		Reference:      "main",
	}

	configs, err = GetConfigs(t.Context(), source.artifact.Path, ".", "", "main",
		source.store.MirrorDir(), string(source.revision), opts)
	if err != nil {
		t.Fatal(err)
	}

	if len(configs) != 1 || configs[0].Name != "web" || !slices.Equal(configs[0].DependsOn, []string{"db"}) {
		t.Fatalf("deployment configs = %v, want only web with its dependency intact", configNames(configs))
	}
}
