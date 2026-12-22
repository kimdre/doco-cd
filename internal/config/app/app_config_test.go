package app

import (
	"errors"
	"net/netip"
	"os"
	"path"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kimdre/doco-cd/internal/config"
	"github.com/kimdre/doco-cd/internal/filesystem"
	"github.com/kimdre/doco-cd/internal/git"
	"github.com/kimdre/doco-cd/internal/syncwindow"
)

func TestGitLabWebhookSigningToken(t *testing.T) {
	const (
		name  = "GITLAB_WEBHOOK_SIGNING_TOKEN"
		token = "whsec_dGVzdA==" // #nosec G101 -- test fixture.
	)

	file := path.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, value, file string
		valid             bool
	}{
		{"environment", token, "", true},
		{"file", "", file, true},
		{"both", token, file, false},
		{"missing prefix", "dGVzdA==", "", false},
		{"empty key", "whsec_", "", false},
		{"invalid base64", "whsec_!", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(name, tc.value)
			t.Setenv(name+"_FILE", tc.file)
			t.Setenv("WEBHOOK_SECRET", "")

			cfg, err := GetConfig()
			if !tc.valid {
				if err == nil || (tc.value != "whsec_" && strings.Contains(err.Error(), tc.value)) {
					t.Fatal("expected a configuration error without the token")
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}

			if string(cfg.GitLabWebhookSigningKey) != "test" {
				t.Fatal("unexpected signing key")
			}
		})
	}
}

func TestGetConfig(t *testing.T) {
	// Set up test cases
	tests := []struct {
		name          string
		envVars       map[string]string
		dockerSecrets map[string]string
		expectedErr   error
	}{
		{
			name: "valid config",
			envVars: map[string]string{
				"LOG_LEVEL":             "info",
				"HTTP_PORT":             "8080",
				"WEBHOOK_SECRET":        "secret",
				"GIT_ACCESS_TOKEN_USER": "oauth2",
				"GIT_ACCESS_TOKEN":      "token",
				"SKIP_TLS_VERIFICATION": "false",
			},
			dockerSecrets: nil,
			expectedErr:   nil,
		},
		{
			name: "invalid log level",
			envVars: map[string]string{
				"LOG_LEVEL":        "invalid",
				"WEBHOOK_SECRET":   "secret",
				"GIT_ACCESS_TOKEN": "token",
			},
			dockerSecrets: nil,
			expectedErr:   ErrInvalidLogLevel,
		},
		{
			name: "valid config with docker secrets",
			envVars: map[string]string{
				"LOG_LEVEL":             "info",
				"HTTP_PORT":             "8080",
				"GIT_ACCESS_TOKEN_USER": "oauth2",
				"SKIP_TLS_VERIFICATION": "false",
			},
			dockerSecrets: map[string]string{
				"WEBHOOK_SECRET":   "webh00k_secret",
				"GIT_ACCESS_TOKEN": "t0ken",
			},
			expectedErr: nil,
		},
		{
			name: "config with duplicate secrets",
			envVars: map[string]string{
				"LOG_LEVEL":             "info",
				"HTTP_PORT":             "8080",
				"GIT_ACCESS_TOKEN_USER": "oauth2",
				"SKIP_TLS_VERIFICATION": "false",
				"WEBHOOK_SECRET":        "webh00k_secret",
			},
			dockerSecrets: map[string]string{
				"WEBHOOK_SECRET":   "webh00k_secret",
				"GIT_ACCESS_TOKEN": "t0ken",
			},
			expectedErr: config.ErrBothSecretsSet,
		},
		{
			name: "valid config with scoped git auth domains",
			envVars: map[string]string{
				"LOG_LEVEL":        "info",
				"HTTP_PORT":        "8080",
				"WEBHOOK_SECRET":   "secret",
				"GIT_AUTH_DOMAINS": "- domains:\n  - github.com\n  git_access_token: gh-token\n- domains:\n  - '*.example.com'\n  ssh_private_key: test-key\n  ssh_private_key_passphrase: pass",
			},
			dockerSecrets: nil,
			expectedErr:   nil,
		},
		{
			name: "valid config with scoped git auth domains from file",
			envVars: map[string]string{
				"LOG_LEVEL":      "info",
				"HTTP_PORT":      "8080",
				"WEBHOOK_SECRET": "secret",
			},
			dockerSecrets: map[string]string{
				"GIT_AUTH_DOMAINS": "- domains:\n  - gitlab.com\n  git_access_token: gl-token",
			},
			expectedErr: nil,
		},
		{
			name: "config with duplicate scoped git auth domains",
			envVars: map[string]string{
				"LOG_LEVEL":        "info",
				"HTTP_PORT":        "8080",
				"WEBHOOK_SECRET":   "secret",
				"GIT_AUTH_DOMAINS": "- domains:\n  - github.com\n  git_access_token: gh-token",
			},
			dockerSecrets: map[string]string{
				"GIT_AUTH_DOMAINS": "- domains:\n  - gitlab.com\n  git_access_token: gl-token",
			},
			expectedErr: config.ErrBothSecretsSet,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Isolate the Git credentials from the environment. The global token needs a scope.
			setGitAuthEnv(t, "", "- domains: [github.com]")

			if tt.dockerSecrets != nil {
				secretsPath := path.Join(t.TempDir(), "/run/secrets/")

				// Create the Docker secrets directory
				if err := os.MkdirAll(secretsPath, filesystem.PermDir); err != nil {
					t.Fatalf("failed to create Docker secrets directory: %v", err)
				}

				// Set up Docker secrets as environment variables
				for k, v := range tt.dockerSecrets {
					// Temporarily unset the original environment variable if it exists to avoid conflicts with the *_FILE variable
					if _, exists := os.LookupEnv(k); exists {
						t.Setenv(k, "")
					}

					secretFileEnvVar := k + "_FILE"
					secretFilePath := path.Join(secretsPath, k)

					// Set the app config *_FILE environment variable
					t.Logf("Set environment file variable %s to %s with content '%s'", secretFileEnvVar, secretFilePath, v)

					t.Setenv(secretFileEnvVar, secretFilePath)

					if err := os.WriteFile(secretFilePath, []byte(v), filesystem.PermOwner); err != nil {
						t.Fatalf("failed to write Docker secret: %v", err)
					}
				}
			}

			// Set up the environment
			for k, v := range tt.envVars {
				t.Logf("Set environment variable %s to %s", k, v)
				t.Setenv(k, v)
			}

			// Run the test
			cfg, err := GetConfig()
			if err != nil {
				if errors.Is(err, tt.expectedErr) {
					return
				}

				t.Fatalf("expected error to be '%v', got '%v'", tt.expectedErr, err)
			}

			if tt.dockerSecrets != nil {
				// Compare the config values with the expected values
				if expectedWebhookSecret, ok := tt.dockerSecrets["WEBHOOK_SECRET"]; ok && cfg.WebhookSecret != expectedWebhookSecret {
					t.Errorf("expected WebhookSecret to be '%s', got '%s'", expectedWebhookSecret, cfg.WebhookSecret)
				}

				if expectedGitAccessToken, ok := tt.dockerSecrets["GIT_ACCESS_TOKEN"]; ok && cfg.GitAccessToken != expectedGitAccessToken {
					t.Errorf("expected GitAccessToken to be '%s', got '%s'", expectedGitAccessToken, cfg.GitAccessToken)
				}

				httpPort, err := strconv.ParseUint(tt.envVars["HTTP_PORT"], 10, 16)
				if err != nil {
					t.Fatalf("failed to parse HTTP_PORT: %v", err)
				}

				if cfg.HttpPort != uint16(httpPort) {
					t.Errorf("expected HttpPort to be '%d', got '%d'", httpPort, cfg.HttpPort)
				}
			}

			if _, ok := tt.envVars["GIT_AUTH_DOMAINS"]; ok {
				if len(cfg.GitAuthDomains) != 2 {
					t.Fatalf("expected 2 scoped git auth entries, got %d", len(cfg.GitAuthDomains))
				}

				if cfg.GitAuthDomains[0].GitAccessToken != "gh-token" {
					t.Fatalf("expected first scoped token to be 'gh-token', got '%s'", cfg.GitAuthDomains[0].GitAccessToken)
				}

				if len(cfg.GitAuthDomains[1].Domains) != 1 || cfg.GitAuthDomains[1].Domains[0] != "*.example.com" {
					t.Fatalf("expected wildcard domain '*.example.com', got '%v'", cfg.GitAuthDomains[1].Domains)
				}
			}

			if tt.dockerSecrets != nil {
				if _, ok := tt.dockerSecrets["GIT_AUTH_DOMAINS"]; ok {
					if len(cfg.GitAuthDomains) != 1 {
						t.Fatalf("expected 1 scoped git auth entry from file, got %d", len(cfg.GitAuthDomains))
					}

					if cfg.GitAuthDomains[0].GitAccessToken != "gl-token" {
						t.Fatalf("expected scoped token from file to be 'gl-token', got '%s'", cfg.GitAuthDomains[0].GitAccessToken)
					}
				}
			}
		})
	}
}

// setGitAuthEnv sets the global token and GIT_AUTH_DOMAINS and clears other Git credential variables.
func setGitAuthEnv(t *testing.T, token, authDomains string) {
	t.Helper()

	t.Setenv("GIT_ACCESS_TOKEN", token)
	t.Setenv("GIT_ACCESS_TOKEN_FILE", "")
	t.Setenv("GIT_AUTH_DOMAINS", authDomains)
	t.Setenv("GIT_AUTH_DOMAINS_FILE", "")
	t.Setenv("GIT_AUTH_ALLOW_ANY_HOST", "false")
	t.Setenv("GITHUB_APP_ID", "")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", "")
	t.Setenv("GITHUB_APP_PRIVATE_KEY_FILE", "")
}

func TestGetConfig_GlobalGitHubAppValidation(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	setGitAuthEnv(t, "", "- domains: [github.com]")
	t.Setenv("GITHUB_APP_ID", "12345")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", "test-private-key")

	if _, err := GetConfig(); err != nil {
		t.Fatalf("expected global GitHub App config to be accepted, got %v", err)
	}
}

func TestGetConfig_GlobalGitCredentialScope(t *testing.T) {
	tests := []struct {
		name         string
		token        string
		app          bool
		incomplete   bool
		authDomains  string
		allowAnyHost bool
		wantErr      error
		wantInErr    string
	}{
		{name: "token without scope", token: "token", wantErr: ErrUnscopedGitCredential, wantInErr: "GIT_ACCESS_TOKEN"},
		{
			name: "token with only credentialed entries", token: "token",
			authDomains: "- domains: [gitlab.com]\n  git_access_token: gl-token",
			wantErr:     ErrUnscopedGitCredential,
		},
		{name: "app without scope", app: true, wantErr: ErrUnscopedGitCredential, wantInErr: "GITHUB_APP_ID"},
		{name: "token without scope and allow any host", token: "token", allowAnyHost: true},
		{name: "app without scope and allow any host", app: true, allowAnyHost: true},
		{name: "token with domains-only entry", token: "token", authDomains: "- domains: [github.com]"},
		{
			name: "token with SSH-only entry", token: "token",
			authDomains: "- domains: [github.com]\n  ssh_private_key: key",
		},
		{name: "incomplete app without scope is ignored", app: true, incomplete: true},
		{name: "no global credential without scope"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("LOG_LEVEL", "info")
			t.Setenv("WEBHOOK_SECRET", "secret")
			setGitAuthEnv(t, tt.token, tt.authDomains)

			t.Setenv("GIT_AUTH_ALLOW_ANY_HOST", strconv.FormatBool(tt.allowAnyHost))

			if tt.app {
				t.Setenv("GITHUB_APP_ID", "12345")

				if !tt.incomplete {
					t.Setenv("GITHUB_APP_PRIVATE_KEY", "test-private-key")
				}
			}

			_, err := GetConfig()
			if tt.wantErr == nil {
				if err != nil {
					t.Fatalf("GetConfig() error = %v, want nil", err)
				}

				return
			}

			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("GetConfig() error = %v, want %v", err, tt.wantErr)
			}

			if !strings.Contains(err.Error(), tt.wantInErr) || !strings.Contains(err.Error(), "GIT_AUTH_DOMAINS") {
				t.Fatalf("GetConfig() error = %q, want a migration hint for %s", err, tt.wantInErr)
			}
		})
	}
}

func TestGetConfig_GitAuthAllowAnyHost(t *testing.T) {
	t.Cleanup(func() {
		git.ConfigureAuthResolver(nil, "", "", "", "", git.GitHubAppConfig{})
	})

	tests := []struct {
		name        string
		value       string
		authDomains string
		unset       bool
		want        bool
		wantErr     error
	}{
		{name: "enabled without scope", value: "true", want: true},
		{name: "enabled with scope", value: "true", authDomains: "- domains: [github.com]", want: true},
		{name: "disabled by default", authDomains: "- domains: [github.com]", unset: true},
		{name: "explicitly disabled", value: "false", authDomains: "- domains: [github.com]"},
		{name: "invalid value", value: "not-a-bool", wantErr: config.ErrParseConfigFailed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("LOG_LEVEL", "info")
			t.Setenv("WEBHOOK_SECRET", "secret")
			setGitAuthEnv(t, "global-token", tt.authDomains)
			t.Setenv("GIT_AUTH_ALLOW_ANY_HOST", tt.value)

			if tt.unset {
				if err := os.Unsetenv("GIT_AUTH_ALLOW_ANY_HOST"); err != nil {
					t.Fatal(err)
				}
			}

			cfg, err := GetConfig()
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) || !strings.Contains(err.Error(), "GitAuthAllowAnyHost") {
					t.Fatalf("GetConfig() error = %v, want %v for GitAuthAllowAnyHost", err, tt.wantErr)
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}

			if cfg.GitAuthAllowAnyHost != tt.want {
				t.Fatalf("GitAuthAllowAnyHost = %v, want %v", cfg.GitAuthAllowAnyHost, tt.want)
			}

			cfg.ConfigureGitAuth()

			for _, host := range []string{"github.com", "unlisted.example"} {
				repoURL := "https://" + host + "/org/repo.git"
				resolved := git.ResolveAuthConfig(repoURL, "", "")

				token, err := git.ResolveHTTPToken(repoURL, resolved)
				if err != nil {
					t.Fatal(err)
				}

				wantToken := ""
				if host == "github.com" || tt.want {
					wantToken = "global-token"
				}

				if token != wantToken {
					t.Fatalf("token for %s = %q, want %q", host, token, wantToken)
				}
			}
		})
	}
}

func TestGetConfig_GitAuthDomainsRejectsInvalidPatterns(t *testing.T) {
	for _, authDomains := range []string{
		"- git_access_token: token",
		"- domains: []\n  git_access_token: token",
		"- domains: ['*']\n  git_access_token: token",
		"- domains: ['https://github.com']\n  git_access_token: token",
		"- domains: ['github.com:443']\n  git_access_token: token",
		"- domains: ['github.com/org']\n  git_access_token: token",
		"- domains: ['']\n  git_access_token: token",
	} {
		t.Run(authDomains, func(t *testing.T) {
			t.Setenv("LOG_LEVEL", "info")
			t.Setenv("WEBHOOK_SECRET", "secret")
			setGitAuthEnv(t, "", authDomains)

			for _, allowAnyHost := range []bool{false, true} {
				t.Setenv("GIT_AUTH_ALLOW_ANY_HOST", strconv.FormatBool(allowAnyHost))

				if _, err := GetConfig(); err == nil {
					t.Fatalf("GetConfig() accepted GIT_AUTH_DOMAINS %q with allow-any-host=%v", authDomains, allowAnyHost)
				}
			}
		})
	}
}

func TestGetConfig_SchedulerEnabled(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("SCHEDULER_ENABLED", "false")
	t.Setenv("SCHEDULER_INSTANCE_ID", " production ")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected scheduler config to be accepted, got %v", err)
	}

	if cfg.SchedulerEnabled {
		t.Fatal("expected SchedulerEnabled to be false")
	}

	if cfg.SchedulerInstanceID != "production" {
		t.Fatalf("unexpected scheduler instance ID: %q", cfg.SchedulerInstanceID)
	}
}

func TestGetConfig_McpEnabled(t *testing.T) {
	tests := []struct {
		name        string
		mcpEnabled  string
		apiKeys     string
		wantEnabled bool
		wantErr     string
	}{
		{
			name: "disabled by default",
		},
		{ // #nosec G101 -- this is a fixed test credential.
			name:        "enabled with read-only API key",
			mcpEnabled:  "true",
			apiKeys:     "- key: x\n  role: read",
			wantEnabled: true,
		},
		{
			name:       "enabled without API key",
			mcpEnabled: "true",
			wantErr:    "MCP_ENABLED requires at least one API key",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Setenv("LOG_LEVEL", "info")
			t.Setenv("HTTP_PORT", "8080")
			t.Setenv("WEBHOOK_SECRET", "secret")
			t.Setenv("MCP_ENABLED", testCase.mcpEnabled)
			t.Setenv("API_KEYS", testCase.apiKeys)
			t.Setenv("API_KEYS_FILE", "")

			cfg, err := GetConfig()
			if testCase.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
					t.Fatalf("expected error containing %q, got %v", testCase.wantErr, err)
				}

				return
			}

			if err != nil {
				t.Fatalf("expected config to load, got %v", err)
			}

			if cfg.McpEnabled != testCase.wantEnabled {
				t.Fatalf("expected McpEnabled=%v, got %v", testCase.wantEnabled, cfg.McpEnabled)
			}
		})
	}

	t.Run("enabled with API key file", func(t *testing.T) {
		const apiKey = "file-secret"

		apiKeysFile := path.Join(t.TempDir(), "api-keys")
		if err := os.WriteFile(apiKeysFile, []byte("- key: "+apiKey+"\n  role: read\n"), filesystem.PermOwner); err != nil {
			t.Fatalf("failed to write API keys file: %v", err)
		}

		t.Setenv("LOG_LEVEL", "info")
		t.Setenv("HTTP_PORT", "8080")
		t.Setenv("WEBHOOK_SECRET", "secret")
		t.Setenv("MCP_ENABLED", "true")
		t.Setenv("API_KEYS", "")
		t.Setenv("API_KEYS_FILE", apiKeysFile)

		cfg, err := GetConfig()
		if err != nil {
			t.Fatalf("expected config to load, got %v", err)
		}

		if !cfg.McpEnabled {
			t.Fatal("expected McpEnabled to be true")
		}

		if len(cfg.APIKeys) != 1 || cfg.APIKeys[0].Key != apiKey {
			t.Fatal("expected API key from file")
		}
	})
}

func TestGetConfig_OpenAPIEnabled(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		value       string
		wantEnabled bool
	}{
		{
			name: "disabled by default",
		},
		{
			name:        "enabled",
			value:       "true",
			wantEnabled: true,
		},
		{
			name:  "explicitly disabled",
			value: "false",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Setenv("OPENAPI_ENABLED", testCase.value)
			t.Setenv("WEBHOOK_SECRET", "secret")
			t.Setenv("API_KEYS", "")
			t.Setenv("API_KEYS_FILE", "")
			t.Setenv("MCP_ENABLED", "")

			cfg, err := GetConfig()
			if err != nil {
				t.Fatalf("load config: %v", err)
			}

			if cfg.OpenAPIEnabled != testCase.wantEnabled {
				t.Fatalf("OpenAPIEnabled = %v, want %v", cfg.OpenAPIEnabled, testCase.wantEnabled)
			}
		})
	}
}

func TestGetConfig_VersionCheckEnabled(t *testing.T) {
	for _, tc := range []struct {
		name        string
		value       string
		unset       bool
		wantEnabled bool
		wantErr     bool
	}{
		{name: "enabled by default", unset: true, wantEnabled: true},
		{name: "empty uses default", wantEnabled: true},
		{name: "explicitly enabled", value: "true", wantEnabled: true},
		{name: "explicitly disabled", value: "false"},
		{name: "invalid boolean", value: "invalid", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("VERSION_CHECK_ENABLED", tc.value)
			t.Setenv("WEBHOOK_SECRET", "secret")
			t.Setenv("APPRISE_NOTIFY_LEVEL", "info")

			if tc.unset {
				if err := os.Unsetenv("VERSION_CHECK_ENABLED"); err != nil {
					t.Fatalf("unset VERSION_CHECK_ENABLED: %v", err)
				}
			}

			cfg, err := GetConfig()
			if tc.wantErr {
				if !errors.Is(err, config.ErrParseConfigFailed) || !strings.Contains(err.Error(), "VersionCheckEnabled") {
					t.Fatalf("expected a VERSION_CHECK_ENABLED parse error, got %v", err)
				}

				return
			}

			if err != nil {
				t.Fatalf("load config: %v", err)
			}

			if cfg.VersionCheckEnabled != tc.wantEnabled {
				t.Fatalf("VersionCheckEnabled = %v, want %v", cfg.VersionCheckEnabled, tc.wantEnabled)
			}

			if cfg.AppriseNotifyLevel != "info" {
				t.Fatalf("AppriseNotifyLevel = %q, want info", cfg.AppriseNotifyLevel)
			}
		})
	}
}

func TestGetConfig_Pprof(t *testing.T) {
	tests := []struct {
		name        string
		enabled     string
		port        string
		metricsPort string
		wantEnabled bool
		wantPort    uint16
		wantErr     string
	}{
		{
			name:     "disabled by default",
			wantPort: 6060,
		},
		{
			name:        "enabled with custom port",
			enabled:     "true",
			port:        "6061",
			wantEnabled: true,
			wantPort:    6061,
		},
		{
			name:    "rejects HTTP port conflict",
			enabled: "true",
			port:    "8080",
			wantErr: "PPROF_PORT and HTTP_PORT cannot be the same",
		},
		{
			name:        "rejects metrics port conflict",
			enabled:     "true",
			port:        "6061",
			metricsPort: "6061",
			wantErr:     "PPROF_PORT and METRICS_PORT cannot be the same",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Setenv("LOG_LEVEL", "info")
			t.Setenv("HTTP_PORT", "8080")
			t.Setenv("WEBHOOK_SECRET", "secret")
			t.Setenv("PPROF_ENABLED", testCase.enabled)
			t.Setenv("PPROF_PORT", testCase.port)
			t.Setenv("METRICS_PORT", testCase.metricsPort)

			cfg, err := GetConfig()
			if testCase.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
					t.Fatalf("expected error containing %q, got %v", testCase.wantErr, err)
				}

				return
			}

			if err != nil {
				t.Fatalf("expected config to load, got %v", err)
			}

			if cfg.PprofEnabled != testCase.wantEnabled {
				t.Fatalf("PprofEnabled = %t, want %t", cfg.PprofEnabled, testCase.wantEnabled)
			}

			if cfg.PprofPort != testCase.wantPort {
				t.Fatalf("PprofPort = %d, want %d", cfg.PprofPort, testCase.wantPort)
			}
		})
	}
}

func TestGetConfigRejectsNonPositiveMaxPayloadSize(t *testing.T) {
	for _, value := range []string{"0", "-1"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("MAX_PAYLOAD_SIZE", value)
			t.Setenv("WEBHOOK_SECRET", "secret")
			t.Setenv("API_KEYS", "")
			t.Setenv("API_KEYS_FILE", "")

			if _, err := GetConfig(); err == nil {
				t.Fatalf("expected MAX_PAYLOAD_SIZE=%s to be rejected", value)
			}
		})
	}
}

func TestGetConfig_GlobalGitHubAppRejectsTokenMix(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("GIT_ACCESS_TOKEN_FILE", "")
	t.Setenv("GITHUB_APP_ID", "12345")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", "test-private-key")
	t.Setenv("GIT_ACCESS_TOKEN", "token")

	if _, err := GetConfig(); err == nil {
		t.Fatal("expected an error when combining GIT_ACCESS_TOKEN with global GitHub App credentials")
	}
}

func TestGetConfig_ScopedGitHubAppValidation(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("GIT_ACCESS_TOKEN", "")
	t.Setenv("GIT_ACCESS_TOKEN_FILE", "")
	t.Setenv("GIT_AUTH_DOMAINS", "- domains:\n  - github.com\n  github_app_id: '12345'\n  github_app_private_key: test-private-key")

	if _, err := GetConfig(); err != nil {
		t.Fatalf("expected scoped GitHub App config to be accepted, got %v", err)
	}
}

func TestGetConfig_ScopedGitHubAppRejectsTokenMix(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("GIT_ACCESS_TOKEN_FILE", "")
	t.Setenv("GIT_AUTH_DOMAINS", "- domains:\n  - github.com\n  git_access_token: gh-token\n  github_app_id: '12345'\n  github_app_private_key: test-private-key")

	if _, err := GetConfig(); err == nil {
		t.Fatal("expected an error when combining scoped git_access_token with scoped github app credentials")
	}
}

func TestGetConfig_OciTrustPolicyDefaultDisabled(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("OCI_TRUST_POLICY", "")
	t.Setenv("OCI_TRUST_POLICY_FILE", "")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	if cfg.OciTrustPolicy.Enabled {
		t.Fatal("expected OCI trust policy to be disabled by default")
	}
}

func TestGetConfig_OciTrustPolicyCanBeEnabled(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("OCI_TRUST_POLICY", "enabled: true")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	if !cfg.OciTrustPolicy.Enabled {
		t.Fatal("expected OCI trust policy to be enabled when configured")
	}
}

func TestGetConfig_OciInsecureRegistries(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("OCI_INSECURE_REGISTRIES", " registry.example:5000,REGISTRY.example:5000,localhost ")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	if got, want := strings.Join(cfg.OciInsecureRegistries, ","), "registry.example:5000,localhost"; got != want {
		t.Fatalf("expected OCI insecure registries %q, got %q", want, got)
	}
}

func TestGetConfigRejectsInvalidWebhookRateLimit(t *testing.T) {
	t.Setenv("WEBHOOK_SECRET", "secret")

	for name, value := range map[string]string{
		"WEBHOOK_RATE_LIMIT":           "0",
		"WEBHOOK_RATE_LIMIT_WINDOW":    "500ms",
		"WEBHOOK_RATE_LIMIT_ALLOWLIST": "192.0.2.1,not-an-ip",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)

			if _, err := GetConfig(); err == nil {
				t.Fatalf("expected %s=%s to be rejected", name, value)
			}
		})
	}
}

func TestGetConfig_TrustedProxyNetworks(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("TRUSTED_PROXY_NETWORKS", " 127.0.0.1/8, 10.0.0.0/8,10.0.0.0/8, ::1/128 ")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	got := make([]string, 0, len(cfg.TrustedProxyNetworks))
	for _, network := range cfg.TrustedProxyNetworks {
		got = append(got, network.String())
	}

	want := []string{netip.MustParsePrefix("127.0.0.0/8").String(), "10.0.0.0/8", "::1/128"}
	if len(got) != len(want) {
		t.Fatalf("expected %d trusted proxy networks, got %d (%v)", len(want), len(got), got)
	}

	for i, expected := range want {
		if got[i] != expected {
			t.Fatalf("expected trusted proxy network %d to be %q, got %q", i, expected, got[i])
		}
	}
}

func TestGetConfig_TrustedProxyHeader(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	if cfg.TrustedProxyHeader != "X-Forwarded-For" {
		t.Fatalf("expected trusted proxy header to default to X-Forwarded-For, got %q", cfg.TrustedProxyHeader)
	}
}

func TestGetConfig_TrustedProxyHeaderOverride(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("TRUSTED_PROXY_HEADER", "X-Client-IP")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	if cfg.TrustedProxyHeader != "X-Client-IP" {
		t.Fatalf("expected trusted proxy header to be set, got %q", cfg.TrustedProxyHeader)
	}
}

func TestGetConfig_HTTPTLS(t *testing.T) {
	testCases := []struct {
		name         string
		certFile     string
		keyFile      string
		wantErr      bool
		wantEnabled  bool
		wantCertFile string
		wantKeyFile  string
	}{
		{
			name:        "defaults disabled",
			wantEnabled: false,
		},
		{
			name:         "enabled with cert and key",
			certFile:     " /tls/server.crt ",
			keyFile:      " /tls/server.key ",
			wantEnabled:  true,
			wantCertFile: "/tls/server.crt",
			wantKeyFile:  "/tls/server.key",
		},
		{
			name:     "cert without key",
			certFile: "/tls/server.crt",
			wantErr:  true,
		},
		{
			name:    "key without cert",
			keyFile: "/tls/server.key",
			wantErr: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Setenv("LOG_LEVEL", "info")
			t.Setenv("HTTP_PORT", "8080")
			t.Setenv("WEBHOOK_SECRET", "secret")

			if testCase.certFile != "" {
				t.Setenv("HTTP_TLS_CERT_FILE", testCase.certFile)
			}

			if testCase.keyFile != "" {
				t.Setenv("HTTP_TLS_KEY_FILE", testCase.keyFile)
			}

			cfg, err := GetConfig()
			if testCase.wantErr {
				if err == nil {
					t.Fatal("expected TLS config validation error")
				}

				return
			}

			if err != nil {
				t.Fatalf("expected config to load, got %v", err)
			}

			if cfg.HttpTLSEnabled != testCase.wantEnabled {
				t.Fatalf("expected HttpTLSEnabled=%v, got %v", testCase.wantEnabled, cfg.HttpTLSEnabled)
			}

			if cfg.HttpTLSCertFile != testCase.wantCertFile {
				t.Fatalf("expected HttpTLSCertFile=%q, got %q", testCase.wantCertFile, cfg.HttpTLSCertFile)
			}

			if cfg.HttpTLSKeyFile != testCase.wantKeyFile {
				t.Fatalf("expected HttpTLSKeyFile=%q, got %q", testCase.wantKeyFile, cfg.HttpTLSKeyFile)
			}
		})
	}
}

func TestGetConfig_OciVerifyMaxWorkersDefaultsToOne(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("OCI_VERIFY_MAX_WORKERS", "")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	if cfg.OciVerifyMaxWorkers != 1 {
		t.Fatalf("expected OCI_VERIFY_MAX_WORKERS default to be 1, got %d", cfg.OciVerifyMaxWorkers)
	}
}

func TestGetConfig_OciVerifyMaxWorkersRejectsZero(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("OCI_VERIFY_MAX_WORKERS", "0")

	if _, err := GetConfig(); err == nil {
		t.Fatal("expected OCI_VERIFY_MAX_WORKERS=0 to be rejected")
	}
}

func TestGetConfig_MaxConcurrentPreDeploymentsDefaultsToEight(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("MAX_CONCURRENT_PREDEPLOYMENTS", "")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	if cfg.MaxConcurrentPreDeployments != 8 {
		t.Fatalf("expected MAX_CONCURRENT_PREDEPLOYMENTS default to be 8, got %d", cfg.MaxConcurrentPreDeployments)
	}
}

func TestGetConfig_MaxConcurrentPreDeploymentsRejectsZero(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("MAX_CONCURRENT_PREDEPLOYMENTS", "0")

	if _, err := GetConfig(); err == nil {
		t.Fatal("expected MAX_CONCURRENT_PREDEPLOYMENTS=0 to be rejected")
	}
}

func TestGetConfig_DataMountPathDefaultsToData(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("DATA_MOUNT_PATH", "")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	if cfg.DataMountPath != "/data" {
		t.Fatalf("expected DATA_MOUNT_PATH default to be %q, got %q", "/data", cfg.DataMountPath)
	}
}

func TestGetConfig_DataMountPathOverrideIsNormalized(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("DATA_MOUNT_PATH", " /opt/stacks/ ")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	if cfg.DataMountPath != "/opt/stacks" {
		t.Fatalf("expected DATA_MOUNT_PATH to normalize to %q, got %q", "/opt/stacks", cfg.DataMountPath)
	}
}

func TestGetConfig_DataMountPathRejectsRelativePath(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("DATA_MOUNT_PATH", "opt/stacks")

	if _, err := GetConfig(); err == nil {
		t.Fatal("expected relative DATA_MOUNT_PATH to be rejected")
	}
}

func TestGetConfig_DataHostPath(t *testing.T) {
	testCases := []struct {
		name         string
		value        string
		expected     string
		unsetEnv     bool
		expectsError bool
	}{
		{name: "defaults to empty", unsetEnv: true},
		{name: "treats explicit empty as empty"},
		{name: "treats whitespace as empty", value: "   "},
		{name: "normalizes override", value: " /srv/doco-cd/../data/ ", expected: "/srv/data"},
		{name: "rejects relative path", value: "srv/doco-cd", expectsError: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Setenv("LOG_LEVEL", "info")
			t.Setenv("HTTP_PORT", "8080")
			t.Setenv("WEBHOOK_SECRET", "secret")

			if testCase.unsetEnv {
				originalValue, wasSet := os.LookupEnv("DATA_HOST_PATH")

				if err := os.Unsetenv("DATA_HOST_PATH"); err != nil {
					t.Fatalf("failed to unset DATA_HOST_PATH: %v", err)
				}

				t.Cleanup(func() {
					if wasSet {
						if err := os.Setenv("DATA_HOST_PATH", originalValue); err != nil {
							t.Errorf("failed to restore DATA_HOST_PATH: %v", err)
						}

						return
					}

					if err := os.Unsetenv("DATA_HOST_PATH"); err != nil {
						t.Errorf("failed to keep DATA_HOST_PATH unset: %v", err)
					}
				})
			} else {
				t.Setenv("DATA_HOST_PATH", testCase.value)
			}

			cfg, err := GetConfig()
			if testCase.expectsError {
				if err == nil || !strings.Contains(err.Error(), "DATA_HOST_PATH") || !strings.Contains(err.Error(), testCase.value) {
					t.Fatalf("expected DATA_HOST_PATH %q validation error, got %v", testCase.value, err)
				}

				return
			}

			if err != nil {
				t.Fatalf("expected config to load, got %v", err)
			}

			if cfg.DataHostPath != testCase.expected {
				t.Fatalf("expected DATA_HOST_PATH %q, got %q", testCase.expected, cfg.DataHostPath)
			}
		})
	}
}

func TestGetConfig_GitScmApiUrlValidation(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("GIT_SCM_API_URL", "https://git.example.com")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	if string(cfg.GitScmApiUrl) != "https://git.example.com" {
		t.Fatalf("expected GIT_SCM_API_URL to be set, got %q", cfg.GitScmApiUrl)
	}
}

func TestGetConfig_GitScmApiUrlRejectsNonHTTP(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("GIT_SCM_API_URL", "ssh://git.example.com:2222")

	if _, err := GetConfig(); err == nil {
		t.Fatal("expected non-http GIT_SCM_API_URL to be rejected")
	}
}

func TestGetConfig_SourceURLRewrites(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("SOURCE_URL_REWRITES", "HTTPS://Forgejo.Example.Com/: http://forgejo:3000/")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	overrideURL, ok := cfg.SourceURLRewrites["https://forgejo.example.com/"]
	if !ok {
		t.Fatalf("expected normalized override key %q to exist", "https://forgejo.example.com/")
	}

	if overrideURL != "http://forgejo:3000/" {
		t.Fatalf("expected override URL to be %q, got %q", "http://forgejo:3000/", overrideURL)
	}
}

func TestGetConfig_SourceURLRewritesFromFile(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("SOURCE_URL_REWRITES", "")

	overridesFile := path.Join(t.TempDir(), "webhook-repository-overrides.yaml")
	overridesYAML := "forgejo.example.com: forgejo:3000\n"

	if err := os.WriteFile(overridesFile, []byte(overridesYAML), filesystem.PermOwner); err != nil {
		t.Fatalf("failed to write overrides file: %v", err)
	}

	t.Setenv("SOURCE_URL_REWRITES_FILE", overridesFile)

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	overrideURL, ok := cfg.SourceURLRewrites["forgejo.example.com"]
	if !ok || overrideURL != "forgejo:3000" {
		t.Fatalf("expected file-based rewrite to be loaded, got %+v", cfg.SourceURLRewrites)
	}
}

func TestGetConfig_SourceURLRewritesRejectsEmptyTarget(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("SOURCE_URL_REWRITES", "forgejo.example.com: ''")

	if _, err := GetConfig(); err == nil {
		t.Fatal("expected empty source URL rewrite target to be rejected")
	}
}

func TestGetConfig_SourceURLRewritesRejectsEnvAndFileTogether(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("SOURCE_URL_REWRITES", "forgejo.example.com: forgejo:3000")

	overridesFile := path.Join(t.TempDir(), "webhook-repository-overrides.yaml")
	if err := os.WriteFile(overridesFile, []byte("https://forgejo.example.com/: http://forgejo:3000/\n"), filesystem.PermOwner); err != nil {
		t.Fatalf("failed to write overrides file: %v", err)
	}

	t.Setenv("SOURCE_URL_REWRITES_FILE", overridesFile)

	if _, err := GetConfig(); err == nil {
		t.Fatal("expected config error when both SOURCE_URL_REWRITES and _FILE are set")
	}
}

func TestGetConfig_SyncWindowsDefaultEmpty(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("SYNC_WINDOWS", "")
	t.Setenv("SYNC_WINDOWS_FILE", "")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	if cfg.SyncWindows == nil || !cfg.SyncWindows.Empty() {
		t.Fatalf("expected an empty, non-nil sync window policy, got %+v", cfg.SyncWindows)
	}
}

func TestGetConfig_SyncWindows(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("SYNC_WINDOWS_FILE", "")
	t.Setenv("SYNC_WINDOWS", `
- name: business-hours
  kind: allow
  schedule: "0 8 * * 1-5"
  duration: 10h
  timezone: Europe/Berlin
`)

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	windows := cfg.SyncWindows.Windows()
	if len(windows) != 1 || windows[0].Name != "business-hours" || windows[0].Duration != 10*time.Hour {
		t.Fatalf("unexpected sync windows: %+v", windows)
	}
}

func TestGetConfig_SyncWindowsFromFile(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("SYNC_WINDOWS", "")

	windowsFile := path.Join(t.TempDir(), "sync-windows.yaml")
	if err := os.WriteFile(windowsFile, []byte("- kind: deny\n  schedule: \"@daily\"\n  duration: 1h\n"), filesystem.PermOwner); err != nil {
		t.Fatalf("failed to write sync windows file: %v", err)
	}

	t.Setenv("SYNC_WINDOWS_FILE", windowsFile)

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	windows := cfg.SyncWindows.Windows()
	if len(windows) != 1 || windows[0].Name != "deny-1" {
		t.Fatalf("unexpected sync windows: %+v", windows)
	}
}

func TestGetConfig_SyncWindowsRejectsInvalid(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("SYNC_WINDOWS_FILE", "")
	t.Setenv("SYNC_WINDOWS", `[{kind: allow, schedule: "@every 1h", duration: 1h}]`)

	if _, err := GetConfig(); !errors.Is(err, syncwindow.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig, got %v", err)
	}
}

func TestGetConfig_SyncWindowsRejectsEnvAndFileTogether(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("SYNC_WINDOWS", `[{kind: deny, schedule: "@daily", duration: 1h}]`)

	windowsFile := path.Join(t.TempDir(), "sync-windows.yaml")
	if err := os.WriteFile(windowsFile, []byte("[]\n"), filesystem.PermOwner); err != nil {
		t.Fatalf("failed to write sync windows file: %v", err)
	}

	t.Setenv("SYNC_WINDOWS_FILE", windowsFile)

	if _, err := GetConfig(); !errors.Is(err, syncwindow.ErrBothConfigSet) {
		t.Fatalf("expected ErrBothConfigSet, got %v", err)
	}
}

func TestGetConfig_DockerSwarmConfigRetentionDefaultsToZero(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("DOCKER_SWARM_CONFIG_RETENTION", "")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	if cfg.DockerSwarmConfigRetention != 0 {
		t.Fatalf("expected DOCKER_SWARM_CONFIG_RETENTION default to be 0, got %d", cfg.DockerSwarmConfigRetention)
	}
}

func TestGetConfig_DockerSwarmConfigRetentionAllowsMinusOne(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("DOCKER_SWARM_CONFIG_RETENTION", "-1")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected DOCKER_SWARM_CONFIG_RETENTION=-1 to be accepted, got %v", err)
	}

	if cfg.DockerSwarmConfigRetention != -1 {
		t.Fatalf("expected DOCKER_SWARM_CONFIG_RETENTION=-1, got %d", cfg.DockerSwarmConfigRetention)
	}
}

func TestGetConfig_DockerSwarmConfigRetentionRejectsBelowMinusOne(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("DOCKER_SWARM_CONFIG_RETENTION", "-2")

	if _, err := GetConfig(); err == nil {
		t.Fatal("expected DOCKER_SWARM_CONFIG_RETENTION=-2 to be rejected")
	}
}

func TestGetConfig_DockerSwarmSecretRetentionDefaultsToZero(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("DOCKER_SWARM_SECRET_RETENTION", "")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	if cfg.DockerSwarmSecretRetention != 0 {
		t.Fatalf("expected DOCKER_SWARM_SECRET_RETENTION default to be 0, got %d", cfg.DockerSwarmSecretRetention)
	}
}

func TestGetConfig_DockerSwarmSecretRetentionAllowsMinusOne(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("DOCKER_SWARM_SECRET_RETENTION", "-1")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected DOCKER_SWARM_SECRET_RETENTION=-1 to be accepted, got %v", err)
	}

	if cfg.DockerSwarmSecretRetention != -1 {
		t.Fatalf("expected DOCKER_SWARM_SECRET_RETENTION=-1, got %d", cfg.DockerSwarmSecretRetention)
	}
}

func TestGetConfig_DockerSwarmSecretRetentionRejectsBelowMinusOne(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("DOCKER_SWARM_SECRET_RETENTION", "-2")

	if _, err := GetConfig(); err == nil {
		t.Fatal("expected DOCKER_SWARM_SECRET_RETENTION=-2 to be rejected")
	}
}

func TestGetConfig_DockerSwarmHelperImage(t *testing.T) {
	const digest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"

	for _, tc := range []struct {
		name          string
		value         string
		want          string
		wantNoDigest  bool
		wantErrSubstr string
	}{
		{name: "empty selects built-in default", value: "", want: ""},
		{name: "whitespace selects built-in default", value: "   ", want: ""},
		{name: "digest-pinned override is trimmed", value: " registry.example.com/docker:29-cli@" + digest + " ", want: "registry.example.com/docker:29-cli@" + digest},
		{name: "digest-only override is pinned", value: "docker@" + digest, want: "docker@" + digest},
		{name: "tag-only override is accepted without digest", value: "docker:29-cli", want: "docker:29-cli", wantNoDigest: true},
		{name: "invalid reference is rejected", value: "Docker:CLI", wantErrSubstr: "invalid DOCKER_SWARM_HELPER_IMAGE"},
		{name: "reference with spaces is rejected", value: "docker cli", wantErrSubstr: "invalid DOCKER_SWARM_HELPER_IMAGE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LOG_LEVEL", "info")
			t.Setenv("HTTP_PORT", "8080")
			t.Setenv("WEBHOOK_SECRET", "secret")
			t.Setenv("DOCKER_SWARM_HELPER_IMAGE", tc.value)

			cfg, err := GetConfig()
			if tc.wantErrSubstr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("GetConfig() error = %v, want error containing %q", err, tc.wantErrSubstr)
				}

				return
			}

			if err != nil {
				t.Fatalf("GetConfig() error = %v", err)
			}

			if cfg.DockerSwarmHelperImage != tc.want {
				t.Errorf("DockerSwarmHelperImage = %q, want %q", cfg.DockerSwarmHelperImage, tc.want)
			}

			if got := cfg.DockerSwarmHelperImageWithoutDigest(); got != tc.wantNoDigest {
				t.Errorf("DockerSwarmHelperImageWithoutDigest() = %v, want %v", got, tc.wantNoDigest)
			}
		})
	}
}

func TestDockerSwarmHelperImageWithoutDigestNilConfig(t *testing.T) {
	t.Parallel()

	var cfg *Config
	if cfg.DockerSwarmHelperImageWithoutDigest() {
		t.Fatal("nil config must not report a missing digest")
	}
}

func TestGetConfig_PollConfigAbsolutePathNormalizedInPlace(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("POLL_CONFIG", `
- source: git
  url: /local-repos/my-app
  reference: refs/heads/main
`)

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected poll config to be accepted, got %v", err)
	}

	if len(cfg.PollConfig) != 1 {
		t.Fatalf("expected 1 poll config, got %d", len(cfg.PollConfig))
	}

	want := "file:///local-repos/my-app"
	if got := cfg.PollConfig[0].SourceUrl; got != want {
		t.Fatalf("expected normalized SourceUrl %q to be persisted, got %q", want, got)
	}
}

func TestGetConfig_PollConfigExplicitZeroDisablesPolling(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("POLL_CONFIG", `
- source: oci
  url: ghcr.io/kimdre/doco-cd_tests:test
  interval: 0
- source: git
  url: https://github.com/kimdre/doco-cd_tests.git
  reference: main
  interval: 10
`)

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected poll config to be accepted, got %v", err)
	}

	if len(cfg.PollConfig) != 2 {
		t.Fatalf("expected 2 poll configs, got %d", len(cfg.PollConfig))
	}

	if got := cfg.PollConfig[0].Interval; got != 0 {
		t.Fatalf("expected explicit zero interval to be preserved, got %s", got)
	}

	if got := cfg.PollConfig[1].Interval; got != 10*time.Second {
		t.Fatalf("expected Git interval to be 10s, got %s", got)
	}
}

func TestGetConfig_ArtifactGCDefaults(t *testing.T) {
	t.Setenv("ARTIFACT_GC_RETENTION_TTL", "")
	t.Setenv("ARTIFACT_GC_RETENTION_RECORDS", "")
	t.Setenv("ARTIFACT_GC_INTERVAL", "")
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	if !cfg.ArtifactGCEnabled {
		t.Fatal("expected ArtifactGCEnabled to default to true")
	}

	if cfg.ArtifactGCRetentionRecords != 2 {
		t.Fatalf("expected ArtifactGCRetentionRecords default to be 2, got %d", cfg.ArtifactGCRetentionRecords)
	}

	if cfg.ArtifactGCRetentionTTL != time.Minute {
		t.Fatalf("expected ArtifactGCRetentionTTL default to be 1m, got %s", cfg.ArtifactGCRetentionTTL)
	}

	if cfg.ArtifactGCInterval != 10*time.Minute {
		t.Fatalf("expected ArtifactGCInterval default to be 10m, got %s", cfg.ArtifactGCInterval)
	}
}

func TestGetConfig_ArtifactGCDisabled(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("ARTIFACT_GC_ENABLED", "false")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	if cfg.ArtifactGCEnabled {
		t.Fatal("expected ArtifactGCEnabled to be false")
	}
}

func TestGetConfig_ArtifactGCRetentionRecordsAllowsZero(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("ARTIFACT_GC_RETENTION_RECORDS", "0")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected ARTIFACT_GC_RETENTION_RECORDS=0 to be accepted, got %v", err)
	}

	if cfg.ArtifactGCRetentionRecords != 0 {
		t.Fatalf("expected ArtifactGCRetentionRecords=0, got %d", cfg.ArtifactGCRetentionRecords)
	}
}

func TestGetConfig_ArtifactGCRetentionRecordsRejectsNegative(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("ARTIFACT_GC_RETENTION_RECORDS", "-1")

	if _, err := GetConfig(); err == nil {
		t.Fatal("expected ARTIFACT_GC_RETENTION_RECORDS=-1 to be rejected")
	}
}

func TestGetConfig_SourceGCDefaults(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	if cfg.SourceGCEnabled {
		t.Fatal("expected SourceGCEnabled to default to false")
	}

	if cfg.SourceGCRetentionTTL != 168*time.Hour {
		t.Fatalf("expected SourceGCRetentionTTL default to be 168h, got %s", cfg.SourceGCRetentionTTL)
	}

	if cfg.SourceGCInterval != time.Hour {
		t.Fatalf("expected SourceGCInterval default to be 1h, got %s", cfg.SourceGCInterval)
	}
}

func TestGetConfig_SourceGCEnabled(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("SOURCE_GC_ENABLED", "true")
	t.Setenv("SOURCE_GC_RETENTION_TTL", "720h")
	t.Setenv("SOURCE_GC_INTERVAL", "6h")

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("expected config to load, got %v", err)
	}

	if !cfg.SourceGCEnabled || cfg.SourceGCRetentionTTL != 720*time.Hour || cfg.SourceGCInterval != 6*time.Hour {
		t.Fatalf("expected source GC enabled with TTL 720h and interval 6h, got %t, %s, %s",
			cfg.SourceGCEnabled, cfg.SourceGCRetentionTTL, cfg.SourceGCInterval)
	}
}

func TestGetConfig_SourceGCRejectsShortDurations(t *testing.T) {
	for _, tt := range []struct{ name, value string }{
		{name: "SOURCE_GC_RETENTION_TTL", value: "59m"},
		{name: "SOURCE_GC_INTERVAL", value: "59s"},
		{name: "SOURCE_GC_INTERVAL", value: "0"},
	} {
		t.Run(tt.name+"="+tt.value, func(t *testing.T) {
			t.Setenv("LOG_LEVEL", "info")
			t.Setenv("HTTP_PORT", "8080")
			t.Setenv("WEBHOOK_SECRET", "secret")
			t.Setenv(tt.name, tt.value)

			if _, err := GetConfig(); err == nil {
				t.Fatalf("expected %s=%s to be rejected", tt.name, tt.value)
			}
		})
	}
}

func TestGetConfig_ArtifactGCIntervalRejectsZero(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("HTTP_PORT", "8080")
	t.Setenv("WEBHOOK_SECRET", "secret")
	t.Setenv("ARTIFACT_GC_INTERVAL", "0")

	if _, err := GetConfig(); err == nil {
		t.Fatal("expected ARTIFACT_GC_INTERVAL=0 to be rejected")
	}
}

func TestGetConfig_PollFailureThresholdAndGitRetry(t *testing.T) {
	tests := []struct {
		name         string
		env          map[string]string
		wantErr      bool
		wantAttempts uint
		wantTimeout  time.Duration
		wantDelay    time.Duration
		wantNotify   int
	}{
		{name: "defaults", wantAttempts: 3, wantTimeout: 5 * time.Minute, wantDelay: 250 * time.Millisecond, wantNotify: 1},
		{
			name: "custom values",
			env: map[string]string{
				"GIT_RETRY_ATTEMPTS":                    "5",
				"GIT_SYNC_TIMEOUT":                      "90s",
				"GIT_RETRY_DELAY":                       "2s",
				"APPRISE_NOTIFY_POLL_FAILURE_THRESHOLD": "4",
			},
			wantAttempts: 5,
			wantTimeout:  90 * time.Second,
			wantDelay:    2 * time.Second,
			wantNotify:   4,
		},
		{name: "zero sync timeout", env: map[string]string{"GIT_SYNC_TIMEOUT": "0"}, wantErr: true},
		{name: "negative sync timeout", env: map[string]string{"GIT_SYNC_TIMEOUT": "-1s"}, wantErr: true},
		{name: "zero retry attempts", env: map[string]string{"GIT_RETRY_ATTEMPTS": "0"}, wantErr: true},
		{name: "negative retry delay", env: map[string]string{"GIT_RETRY_DELAY": "-1s"}, wantErr: true},
		{name: "zero failure threshold", env: map[string]string{"APPRISE_NOTIFY_POLL_FAILURE_THRESHOLD": "0"}, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WEBHOOK_SECRET", "secret")

			for _, name := range []string{"GIT_SYNC_TIMEOUT", "GIT_RETRY_ATTEMPTS", "GIT_RETRY_DELAY", "APPRISE_NOTIFY_POLL_FAILURE_THRESHOLD"} {
				t.Setenv(name, tc.env[name])
			}

			cfg, err := GetConfig()
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected a config error")
				}

				return
			}

			if err != nil {
				t.Fatalf("load config: %v", err)
			}

			if cfg.GitSyncTimeout != tc.wantTimeout {
				t.Fatalf("got sync timeout %s, want %s", cfg.GitSyncTimeout, tc.wantTimeout)
			}

			if cfg.GitRetryAttempts != tc.wantAttempts || cfg.GitRetryDelay != tc.wantDelay ||
				cfg.AppriseNotifyPollFailureThreshold != tc.wantNotify {
				t.Fatalf("got attempts=%d delay=%s threshold=%d, want attempts=%d delay=%s threshold=%d",
					cfg.GitRetryAttempts, cfg.GitRetryDelay, cfg.AppriseNotifyPollFailureThreshold,
					tc.wantAttempts, tc.wantDelay, tc.wantNotify)
			}
		})
	}
}
