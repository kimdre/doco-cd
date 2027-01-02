package scalewaysecretmanager

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/kimdre/doco-cd/internal/config"
)

const testSecretKey = "22222222-2222-2222-2222-222222222222" // #nosec G101 -- placeholder, not a real key

func TestGetConfig(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "secret-key")
	if err := os.WriteFile(keyFile, []byte(testSecretKey+"\n"), 0o600); err != nil {
		t.Fatalf("write secret key file: %v", err)
	}

	for _, test := range []struct {
		name    string
		env     map[string]string
		wantErr bool
	}{
		{name: "secret key", env: map[string]string{"SECRET_PROVIDER_SECRET_KEY": testSecretKey}},
		{name: "secret key file", env: map[string]string{"SECRET_PROVIDER_SECRET_KEY_FILE": keyFile}},
		{name: "secret key and file", env: map[string]string{"SECRET_PROVIDER_SECRET_KEY": testSecretKey, "SECRET_PROVIDER_SECRET_KEY_FILE": keyFile}, wantErr: true},
		{name: "no secret key", wantErr: true},
		{name: "no project", env: map[string]string{"SECRET_PROVIDER_SECRET_KEY": testSecretKey, "SECRET_PROVIDER_PROJECT_ID": ""}, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("SECRET_PROVIDER_REGION", "fr-par")
			t.Setenv("SECRET_PROVIDER_PROJECT_ID", testProjectID)
			t.Setenv("SECRET_PROVIDER_ACCESS_KEY", "SCW00000000000000000")
			t.Setenv("SECRET_PROVIDER_SECRET_KEY", "")
			t.Setenv("SECRET_PROVIDER_SECRET_KEY_FILE", "")

			for name, value := range test.env {
				t.Setenv(name, value)
			}

			cfg, err := GetConfig()
			if test.wantErr {
				if !errors.Is(err, config.ErrParseConfigFailed) {
					t.Fatalf("GetConfig() error = %v, want ErrParseConfigFailed", err)
				}

				return
			}

			if err != nil {
				t.Fatalf("GetConfig() error = %v", err)
			}

			if cfg.SecretKey != testSecretKey {
				t.Fatalf("SecretKey = %q, want %q", cfg.SecretKey, testSecretKey)
			}
		})
	}
}

func TestNewValueProviderRejectsInvalidProject(t *testing.T) {
	cfg := &Config{Region: "fr-par", ProjectID: "not-a-uuid", AccessKey: "SCW00000000000000000", SecretKey: testSecretKey}

	if _, err := NewValueProvider(cfg); err == nil {
		t.Fatal("NewValueProvider() error = nil, want error")
	}
}
