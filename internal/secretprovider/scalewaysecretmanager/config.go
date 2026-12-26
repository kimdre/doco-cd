package scalewaysecretmanager

import (
	"fmt"

	"github.com/kimdre/doco-cd/internal/config"
)

type Config struct {
	Region        string `env:"SECRET_PROVIDER_REGION,notEmpty"`
	ProjectID     string `env:"SECRET_PROVIDER_PROJECT_ID,notEmpty"`
	AccessKey     string `env:"SECRET_PROVIDER_ACCESS_KEY,notEmpty"`
	SecretKey     string `env:"SECRET_PROVIDER_SECRET_KEY" validate:"required"` // #nosec G117 -- Scaleway API secret key
	SecretKeyFile string `env:"SECRET_PROVIDER_SECRET_KEY_FILE,file"`           // Path to a file containing the Scaleway API secret key
}

// GetConfig retrieves and parses the configuration for the Scaleway Secret Manager from environment variables.
func GetConfig() (*Config, error) {
	cfg := Config{}

	mappings := []config.EnvVarFileMapping{
		{EnvName: "SECRET_PROVIDER_SECRET_KEY", EnvValue: &cfg.SecretKey, FileValue: &cfg.SecretKeyFile, AllowUnset: false},
	}

	err := config.ParseConfigFromEnv(&cfg, &mappings)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", config.ErrParseConfigFailed, err)
	}

	return &cfg, nil
}
