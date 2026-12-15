package poll

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/kimdre/doco-cd/internal/config"
	"github.com/kimdre/doco-cd/internal/config/deploy"
)

func TestConfig_Validate(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		config   Config
		expected error
		wantRef  string
		wantURL  string
	}{
		{
			name: "Valid git config",
			config: Config{
				Source:    config.SourceTypeGit,
				SourceUrl: "https://example.com/repo.git",
				Reference: "main",
				Interval:  10 * time.Second,
			},
			expected: nil,
			wantRef:  "main",
		},
		{
			name: "Valid git config - SSH scp-style URL",
			config: Config{
				Source:    config.SourceTypeGit,
				SourceUrl: "git@github.com:owner/repo.git",
				Reference: "main",
				Interval:  10 * time.Second,
			},
			expected: nil,
			wantRef:  "main",
		},
		{
			name: "Valid git config - native Git URL",
			config: Config{
				Source:    config.SourceTypeGit,
				SourceUrl: "git://example.com:19418/repo.git",
				Reference: "main",
				Interval:  10 * time.Second,
			},
			wantRef: "main",
			wantURL: "git://example.com:19418/repo.git",
		},
		{
			name: "Invalid config - native Git credentials",
			config: Config{ // #nosec G101 -- Invalid URL fixture, not credentials.
				SourceUrl: "git://user:password@example.com/repo.git",
				Interval:  10 * time.Second,
			},
			expected: ErrInvalidConfig,
		},
		{
			name: "Valid git config - local filesystem file:// URL",
			config: Config{
				Source:    config.SourceTypeGit,
				SourceUrl: "file:///data/local-repos/my-app",
				Reference: "main",
				Interval:  10 * time.Second,
			},
			expected: nil,
			wantRef:  "main",
			wantURL:  "file:///data/local-repos/my-app",
		},
		{
			name: "Valid git config - local filesystem absolute path",
			config: Config{
				Source:    config.SourceTypeGit,
				SourceUrl: "/data/local-repos/my-app",
				Reference: "main",
				Interval:  10 * time.Second,
			},
			expected: nil,
			wantRef:  "main",
			wantURL:  "file:///data/local-repos/my-app",
		},
		{
			name: "Valid OCI config",
			config: Config{
				Source:    config.SourceTypeOCI,
				SourceUrl: "ghcr.io/example/app-config:main",
				Interval:  10 * time.Second,
			},
			expected: nil,
			wantRef:  "main",
		},
		{
			name: "Valid OCI config - tagged reference",
			config: Config{
				Source:    config.SourceTypeOCI,
				SourceUrl: "ghcr.io/example/app-config:v1.0.0",
				Interval:  10 * time.Second,
			},
			expected: nil,
			wantRef:  "v1.0.0",
		},
		{
			name: "Invalid config - empty SourceUrl for git",
			config: Config{
				Source:    config.SourceTypeGit,
				SourceUrl: "",
				Reference: "main",
				Interval:  10 * time.Second,
			},
			expected: deploy.ErrKeyNotFound,
		},
		{
			name: "Valid git config - empty Reference defaults to main",
			config: Config{
				Source:    config.SourceTypeGit,
				SourceUrl: "https://example.com/repo.git",
				Reference: "",
				Interval:  10 * time.Second,
			},
			expected: nil,
			wantRef:  "refs/heads/main",
		},
		{
			name: "Invalid config - empty SourceUrl for OCI",
			config: Config{
				Source:    config.SourceTypeOCI,
				SourceUrl: "",
				Interval:  10 * time.Second,
			},
			expected: deploy.ErrKeyNotFound,
		},
		{
			name: "Invalid config - invalid git URL scheme",
			config: Config{
				Source:    config.SourceTypeGit,
				SourceUrl: "ftp://example.com/repo.git",
				Reference: "main",
				Interval:  10 * time.Second,
			},
			expected: ErrInvalidConfig,
			wantRef:  "main",
		},
		{
			name: "Invalid config - negative Interval",
			config: Config{
				Source:    config.SourceTypeGit,
				SourceUrl: "https://example.com/repo.git",
				Reference: "main",
				Interval:  -5 * time.Second,
			},
			expected: ErrIntervalTooLow,
			wantRef:  "main",
		},
		{
			name: "Invalid config - 5s Interval",
			config: Config{
				Source:    config.SourceTypeGit,
				SourceUrl: "https://example.com/repo.git",
				Reference: "main",
				Interval:  5 * time.Second,
			},
			expected: ErrIntervalTooLow,
			wantRef:  "main",
		},
		{
			name: "Valid config - zero Interval (disabled)",
			config: Config{
				Source:    config.SourceTypeGit,
				SourceUrl: "https://example.com/repo.git",
				Reference: "main",
				Interval:  0,
			},
			expected: nil,
			wantRef:  "main",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := tc.config.Validate()
			if !errors.Is(err, tc.expected) {
				t.Errorf("expected %v, got %v", tc.expected, err)
				return
			}

			if tc.wantRef != "" && tc.config.Reference != tc.wantRef {
				t.Errorf("expected reference %q, got %q", tc.wantRef, tc.config.Reference)
			}

			if tc.wantURL != "" && tc.config.SourceUrl != tc.wantURL {
				t.Errorf("expected source URL %q, got %q", tc.wantURL, tc.config.SourceUrl)
			}
		})
	}
}

func TestConfig_String(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		config   Config
		expected string
	}{
		{
			name: "Git config",
			config: Config{
				Source:    config.SourceTypeGit,
				SourceUrl: "https://example.com/repo.git",
				Reference: "main",
				Interval:  10 * time.Second,
			},
			expected: "Config{Source: git, SourceUrl: https://example.com/repo.git, Reference: main, Interval: 10s}",
		},
		{
			name: "OCI config",
			config: Config{
				Source:    config.SourceTypeOCI,
				SourceUrl: "ghcr.io/example/app-config:main",
				Reference: "main",
				Interval:  10 * time.Second,
			},
			expected: "Config{Source: oci, SourceUrl: ghcr.io/example/app-config:main, Reference: main, Interval: 10s}",
		},
		{
			name: "Basic config",
			config: Config{
				Source:    config.SourceTypeGit,
				SourceUrl: "https://example.com/repo.git",
				Reference: "main",
				Interval:  180 * time.Second,
			},
			expected: "Config{Source: git, SourceUrl: https://example.com/repo.git, Reference: main, Interval: 3m0s}",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			result := tc.config.String()
			if result != tc.expected {
				t.Errorf("expected %s, got %s", tc.expected, result)
			}
		})
	}
}

func TestParsePollInterval(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    any
		expected time.Duration
		wantErr  bool
	}{
		{name: "int", input: 300, expected: 300 * time.Second},
		{name: "float64 whole number", input: float64(90), expected: 90 * time.Second},
		{name: "numeric string", input: "300", expected: 300 * time.Second},
		{name: "duration string", input: "5m", expected: 5 * time.Minute},
		{name: "composite duration string", input: "1m30s", expected: 90 * time.Second},
		{name: "zero duration", input: "0s", expected: 0},
		{name: "fractional seconds duration", input: "500ms", wantErr: true},
		{name: "invalid duration", input: "abc", wantErr: true},
		{name: "invalid type", input: true, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := parsePollInterval(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if got != tc.expected {
				t.Fatalf("expected %s, got %s", tc.expected, got)
			}
		})
	}
}

func TestConfig_UnmarshalYAML_IntervalDuration(t *testing.T) {
	t.Parallel()

	raw := []byte(`
- source: git
  url: https://example.com/repo.git
  reference: main
  interval: 5m
`)

	var cfg []Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("failed to unmarshal yaml: %v", err)
	}

	if len(cfg) != 1 {
		t.Fatalf("expected 1 config, got %d", len(cfg))
	}

	if cfg[0].Interval != 5*time.Minute {
		t.Fatalf("expected interval to normalize to 5m0s, got %s", cfg[0].Interval)
	}
}

func TestConfig_UnmarshalYAML_IntervalDefaults(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		intervalLine string
		want         time.Duration
	}{
		{name: "omitted", want: 3 * time.Minute},
		{name: "explicit zero", intervalLine: "interval: 0\n", want: 0},
		{name: "explicit null", intervalLine: "interval: null\n", want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cfg Config

			raw := "source: oci\nurl: ghcr.io/example/app:test\n" + tt.intervalLine
			if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
				t.Fatalf("failed to unmarshal yaml: %v", err)
			}

			if cfg.Interval != tt.want {
				t.Fatalf("interval = %s, want %s", cfg.Interval, tt.want)
			}
		})
	}
}

func TestConfig_UnmarshalYAML_WatchDefaultsToTrueAndCanBeDisabled(t *testing.T) {
	t.Parallel()

	raw := []byte(`
- source: git
  url: /local-repos/my-app
  reference: main
- source: git
  url: /local-repos/other-app
  reference: main
  watch: false
`)

	var cfg []Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("failed to unmarshal yaml: %v", err)
	}

	if len(cfg) != 2 {
		t.Fatalf("expected 2 configs, got %d", len(cfg))
	}

	if !cfg[0].Watch {
		t.Fatal("expected watch to default to true when unset")
	}

	if cfg[1].Watch {
		t.Fatal("expected watch to be false when explicitly disabled")
	}
}

func TestConfig_UnmarshalJSON_IntervalVariants(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    string
		expected time.Duration
		watch    bool
	}{
		{
			name:     "duration string",
			input:    `{"source":"git","url":"https://example.com/repo.git","reference":"main","interval":"1m30s"}`,
			expected: 90 * time.Second,
			watch:    true,
		},
		{
			name:     "numeric string treated as seconds",
			input:    `{"source":"git","url":"https://example.com/repo.git","reference":"main","interval":"300"}`,
			expected: 300 * time.Second,
			watch:    true,
		},
		{
			name:     "integer seconds",
			input:    `{"source":"git","url":"https://example.com/repo.git","reference":"main","interval":45}`,
			expected: 45 * time.Second,
			watch:    true,
		},
		{
			name:     "explicit zero",
			input:    `{"source":"oci","url":"ghcr.io/example/app:test","interval":0}`,
			expected: 0,
			watch:    true,
		},
		{
			name:     "explicit null",
			input:    `{"source":"oci","url":"ghcr.io/example/app:test","interval":null}`,
			expected: 0,
			watch:    true,
		},
		{
			name:     "omitted interval",
			input:    `{"source":"oci","url":"ghcr.io/example/app:test"}`,
			expected: 3 * time.Minute,
			watch:    true,
		},
		{
			name:     "watch disabled",
			input:    `{"source":"git","url":"https://example.com/repo.git","reference":"main","interval":45,"watch":false}`,
			expected: 45 * time.Second,
			watch:    false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var cfg Config
			if err := json.Unmarshal([]byte(tc.input), &cfg); err != nil {
				t.Fatalf("failed to unmarshal json: %v", err)
			}

			if cfg.Interval != tc.expected {
				t.Fatalf("expected interval %s, got %s", tc.expected, cfg.Interval)
			}

			if cfg.Watch != tc.watch {
				t.Fatalf("expected watch=%t, got %t", tc.watch, cfg.Watch)
			}
		})
	}
}

func TestConfig_UnmarshalNativeGit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		decode func([]byte, any) error
		input  string
	}{
		{
			name:   "YAML",
			decode: yaml.Unmarshal,
			input:  "url: git://example.com:19418/repo.git\nreference: main\ninterval: 45\n",
		},
		{
			name:   "JSON",
			decode: json.Unmarshal,
			input:  `{"url":"git://example.com:19418/repo.git","reference":"main","interval":45}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var cfg Config
			if err := tt.decode([]byte(tt.input), &cfg); err != nil {
				t.Fatalf("decode poll config: %v", err)
			}

			if err := cfg.Validate(); err != nil {
				t.Fatalf("validate poll config: %v", err)
			}

			if cfg.SourceUrl != "git://example.com:19418/repo.git" || cfg.Reference != "main" {
				t.Fatalf("unexpected native Git source: %+v", cfg)
			}
		})
	}
}

func TestOCIConfig_ReferenceAutoderived(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		artifact string
		wantRef  string
	}{
		{"ghcr.io/myorg/config:main", "main"},
		{"ghcr.io/myorg/config:v1.2.3", "v1.2.3"},
		{"ghcr.io/myorg/config:production", "production"},
	}

	for _, tc := range testCases {
		t.Run(tc.artifact, func(t *testing.T) {
			t.Parallel()

			c := Config{
				Source:    config.SourceTypeOCI,
				SourceUrl: tc.artifact,
				Interval:  10 * time.Second,
			}

			if err := c.Validate(); err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}

			if c.Reference != tc.wantRef {
				t.Errorf("expected reference %q, got %q", tc.wantRef, c.Reference)
			}
		})
	}
}

func TestConfig_UnmarshalYAML_Schedule(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		extra        string
		wantInterval time.Duration
		wantSchedule string
		wantErr      error
	}{
		{name: "schedule replaces default interval", extra: "schedule: \"*/5 8-22 * * 1-5\"\n", wantSchedule: "*/5 8-22 * * 1-5"},
		{name: "schedule with explicit zero interval", extra: "schedule: \"@hourly\"\ninterval: 0\n", wantSchedule: "@hourly"},
		{name: "schedule with explicit null interval", extra: "schedule: \"@hourly\"\ninterval: null\n", wantSchedule: "@hourly"},
		{name: "schedule is trimmed", extra: "schedule: \"  @daily \"\n", wantSchedule: "@daily"},
		{name: "empty schedule keeps default interval", extra: "schedule: \"\"\n", wantInterval: 3 * time.Minute},
		{name: "schedule and interval", extra: "schedule: \"@hourly\"\ninterval: 5m\n", wantErr: ErrScheduleWithInterval},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var cfg Config

			raw := "source: oci\nurl: ghcr.io/example/app:test\n" + tt.extra

			err := yaml.Unmarshal([]byte(raw), &cfg)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("expected error %v, got %v", tt.wantErr, err)
				}

				return
			}

			if err != nil {
				t.Fatalf("failed to unmarshal yaml: %v", err)
			}

			if cfg.Interval != tt.wantInterval {
				t.Fatalf("interval = %s, want %s", cfg.Interval, tt.wantInterval)
			}

			if cfg.Schedule != tt.wantSchedule {
				t.Fatalf("schedule = %q, want %q", cfg.Schedule, tt.wantSchedule)
			}
		})
	}
}

func TestConfig_UnmarshalJSON_Schedule(t *testing.T) {
	t.Parallel()

	var cfg Config
	if err := json.Unmarshal([]byte(`{"source":"oci","url":"ghcr.io/example/app:test","schedule":"0 8 * * 1-5"}`), &cfg); err != nil {
		t.Fatalf("failed to unmarshal json: %v", err)
	}

	if cfg.Interval != 0 || cfg.Schedule != "0 8 * * 1-5" {
		t.Fatalf("got interval=%s schedule=%q, want interval=0 schedule=%q", cfg.Interval, cfg.Schedule, "0 8 * * 1-5")
	}

	err := json.Unmarshal([]byte(`{"source":"oci","url":"ghcr.io/example/app:test","schedule":"@hourly","interval":60}`), &cfg)
	if !errors.Is(err, ErrScheduleWithInterval) {
		t.Fatalf("expected ErrScheduleWithInterval, got %v", err)
	}
}

func TestConfig_Validate_Schedule(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		schedule string
		interval time.Duration
		wantErr  error
	}{
		{name: "valid cron", schedule: "*/5 * * * *"},
		{name: "valid descriptor", schedule: "@daily"},
		{name: "valid every", schedule: "@every 30s"},
		{name: "every below minimum", schedule: "@every 5s", wantErr: ErrIntervalTooLow},
		{name: "invalid expression", schedule: "every minute", wantErr: ErrInvalidSchedule},
		{name: "seconds field", schedule: "*/5 * * * * *", wantErr: ErrInvalidSchedule},
		{name: "combined with interval", schedule: "@hourly", interval: time.Minute, wantErr: ErrScheduleWithInterval},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := Config{
				Source:    config.SourceTypeGit,
				SourceUrl: "https://example.com/repo.git",
				Reference: "main",
				Interval:  tt.interval,
				Schedule:  tt.schedule,
			}

			err := cfg.Validate()
			if tt.wantErr == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				return
			}

			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("expected error %v, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestConfig_NextRun(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 1, 5, 10, 7, 0, 0, time.Local)

	tests := []struct {
		name   string
		config Config
		want   time.Time
	}{
		{name: "interval", config: Config{Interval: time.Minute}, want: now.Add(time.Minute)},
		{name: "schedule", config: Config{Schedule: "*/15 * * * *"}, want: time.Date(2026, 1, 5, 10, 15, 0, 0, time.Local)},
		{name: "run once", config: Config{Interval: time.Minute, RunOnce: true}},
		{name: "disabled", config: Config{}},
		{name: "invalid schedule", config: Config{Schedule: "nope"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.config.NextRun(now); !got.Equal(tt.want) {
				t.Fatalf("NextRun() = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestConfig_String_Schedule(t *testing.T) {
	t.Parallel()

	cfg := Config{Source: config.SourceTypeGit, SourceUrl: "https://example.com/repo.git", Reference: "main", Schedule: "@hourly"}

	want := "Config{Source: git, SourceUrl: https://example.com/repo.git, Reference: main, Schedule: @hourly}"
	if got := cfg.String(); got != want {
		t.Fatalf("String() = %s, want %s", got, want)
	}
}

func TestConfig_Validate_InlineDependencies(t *testing.T) {
	t.Parallel()

	newDeployment := func(name string, dependsOn ...string) *deploy.Config {
		d := deploy.New(name, "")
		d.DependsOn = dependsOn

		return d
	}

	tests := []struct {
		name        string
		deployments func() []*deploy.Config
		wantErr     error
	}{
		{
			name: "known dependency",
			deployments: func() []*deploy.Config {
				return []*deploy.Config{
					newDeployment("db"),
					newDeployment("web", "db"),
				}
			},
		},
		{
			name: "unknown dependency",
			deployments: func() []*deploy.Config {
				return []*deploy.Config{newDeployment("web", "db")}
			},
			wantErr: deploy.ErrInvalidDependency,
		},
		{
			// Auto-discovery adds the names later, so the check runs after expansion.
			name: "unknown dependency with auto-discovery",
			deployments: func() []*deploy.Config {
				d := newDeployment("apps", "db")
				d.AutoDiscovery.Enabled = true

				return []*deploy.Config{d}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := Config{
				Source:      config.SourceTypeGit,
				SourceUrl:   "https://example.com/repo.git",
				Reference:   "main",
				Deployments: tt.deployments(),
			}

			err := cfg.Validate()
			if tt.wantErr == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				return
			}

			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("expected error %v, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestConfig_Validate_InlineDeploymentsKeepExplicitValues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		input     string
		unmarshal func([]byte, any) error
	}{
		{
			name: "json",
			input: `{
  "source": "git",
  "url": "https://example.com/repo.git",
  "reference": "main",
  "deployments": [
    {
      "name": "explicit",
      "remove_orphans": false,
      "prune_images": false,
      "wait_running_jobs": false,
      "env_files": [],
      "reconciliation": false,
      "destroy": {"remove_volumes": false, "remove_images": false},
      "auto_discovery": {"remove_images": false}
    },
    {
      "name": "no-restart-limit",
      "reconciliation": {"restart_limit": 0}
    },
    {"name": "omitted"}
  ]
}`,
			unmarshal: json.Unmarshal,
		},
		{
			name: "yaml",
			input: `
source: git
url: https://example.com/repo.git
reference: main
deployments:
  - name: explicit
    remove_orphans: false
    prune_images: false
    wait_running_jobs: false
    env_files: []
    reconciliation: false
    destroy:
      remove_volumes: false
      remove_images: false
    auto_discovery:
      remove_images: false
  - name: no-restart-limit
    reconciliation:
      restart_limit: 0
  - name: omitted
`,
			unmarshal: yaml.Unmarshal,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var cfg Config
			if err := tc.unmarshal([]byte(tc.input), &cfg); err != nil {
				t.Fatalf("failed to unmarshal: %v", err)
			}

			if err := cfg.Validate(); err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}

			if len(cfg.Deployments) != 3 {
				t.Fatalf("expected 3 deployments, got %d", len(cfg.Deployments))
			}

			explicit := cfg.Deployments[0]

			for _, setting := range []struct {
				name    string
				enabled bool
			}{
				{"remove_orphans", explicit.RemoveOrphans},
				{"prune_images", explicit.PruneImages},
				{"wait_running_jobs", explicit.WaitRunningJobs},
				{"reconciliation", explicit.Reconciliation.Enabled},
				{"destroy.remove_volumes", explicit.Destroy.RemoveVolumes},
				{"destroy.remove_images", explicit.Destroy.RemoveImages},
				{"auto_discovery.remove_images", explicit.AutoDiscovery.RemoveImages},
			} {
				if setting.enabled {
					t.Errorf("%s = true, want false", setting.name)
				}
			}

			if len(explicit.EnvFiles) != 0 {
				t.Errorf("expected env_files=[] to be kept, got %v", explicit.EnvFiles)
			}

			reconciliation := cfg.Deployments[1].Reconciliation
			if !reconciliation.Enabled || reconciliation.RestartLimit != 0 {
				t.Errorf("reconciliation enabled = %t, restart_limit = %d; want true and 0", reconciliation.Enabled, reconciliation.RestartLimit)
			}

			omitted := cfg.Deployments[2]

			if !omitted.RemoveOrphans || !omitted.PruneImages || !omitted.WaitRunningJobs {
				t.Error("expected omitted bool fields to default to true")
			}

			if !omitted.Reconciliation.Enabled {
				t.Error("expected omitted reconciliation to default to enabled")
			}

			if omitted.Reconciliation.RestartLimit != 5 {
				t.Errorf("expected omitted reconciliation.restart_limit to default to 5, got %d", omitted.Reconciliation.RestartLimit)
			}

			if len(omitted.ComposeFiles) == 0 {
				t.Error("expected omitted compose_files to get the default file names")
			}

			if len(omitted.EnvFiles) != 1 || omitted.EnvFiles[0] != ".env" {
				t.Errorf("expected omitted env_files to default to [.env], got %v", omitted.EnvFiles)
			}

			if omitted.Reference != "main" {
				t.Errorf("expected omitted reference to inherit the poll reference, got %q", omitted.Reference)
			}
		})
	}
}

func TestConfig_Validate_InlineDeploymentNil(t *testing.T) {
	t.Parallel()

	cfg := Config{
		Source:      config.SourceTypeGit,
		SourceUrl:   "https://example.com/repo.git",
		Reference:   "main",
		Deployments: []*deploy.Config{nil},
	}

	if err := cfg.Validate(); !errors.Is(err, deploy.ErrInvalidConfig) {
		t.Fatalf("expected error %v, got %v", deploy.ErrInvalidConfig, err)
	}
}

func TestConfig_NotifyAfterFailures(t *testing.T) {
	t.Parallel()

	var fromYAML Config
	if err := yaml.Unmarshal([]byte("source: oci\nurl: ghcr.io/example/app:test\nnotify_after_failures: 5\n"), &fromYAML); err != nil {
		t.Fatalf("unmarshal YAML: %v", err)
	}

	if fromYAML.NotifyAfterFailures != 5 {
		t.Fatalf("YAML NotifyAfterFailures = %d, want 5", fromYAML.NotifyAfterFailures)
	}

	var fromJSON Config
	if err := json.Unmarshal([]byte(`{"source":"oci","url":"ghcr.io/example/app:test","notify_after_failures":4}`), &fromJSON); err != nil {
		t.Fatalf("unmarshal JSON: %v", err)
	}

	if fromJSON.NotifyAfterFailures != 4 {
		t.Fatalf("JSON NotifyAfterFailures = %d, want 4", fromJSON.NotifyAfterFailures)
	}

	var unset Config
	if err := yaml.Unmarshal([]byte("source: oci\nurl: ghcr.io/example/app:test\n"), &unset); err != nil {
		t.Fatalf("unmarshal YAML: %v", err)
	}

	if unset.NotifyAfterFailures != 0 {
		t.Fatalf("default NotifyAfterFailures = %d, want 0", unset.NotifyAfterFailures)
	}

	var negative Config
	if err := yaml.Unmarshal([]byte("source: oci\nurl: ghcr.io/example/app:test\nnotify_after_failures: -1\n"), &negative); err != nil {
		t.Fatalf("unmarshal YAML: %v", err)
	}

	if err := negative.Validate(); err == nil {
		t.Fatal("expected a validation error for a negative notify_after_failures")
	}
}

func TestConfig_EffectiveNotifyAfterFailures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		poll   int
		global int
		want   int
	}{
		{name: "global value", poll: 0, global: 3, want: 3},
		{name: "poll override", poll: 5, global: 3, want: 5},
		{name: "poll override below global", poll: 1, global: 3, want: 1},
		{name: "invalid global clamps to one", poll: 0, global: 0, want: 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := Config{NotifyAfterFailures: tc.poll}
			if got := cfg.EffectiveNotifyAfterFailures(tc.global); got != tc.want {
				t.Fatalf("EffectiveNotifyAfterFailures(%d) = %d, want %d", tc.global, got, tc.want)
			}
		})
	}
}
