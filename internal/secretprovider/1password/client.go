package onepassword

import (
	"context"
	"errors"
	"sync"

	secrettypes "github.com/kimdre/doco-cd/internal/secretprovider/types"
)

const (
	Name = "1password"
)

var ErrInvalidClientID = errors.New("invalid client id")

type authMode string

const (
	authModeServiceAccount authMode = "service_account"
	authModeConnect        authMode = "connect"
)

type Provider struct {
	mode authMode

	serviceClientMu  sync.RWMutex
	serviceClient    *serviceAccountClient
	newServiceClient func(ctx context.Context) (*serviceAccountClient, error)
	connectClient    connectClient

	accessToken  string
	connectHost  string
	connectToken string
	version      string

	cache *Cache
}

func (p *Provider) Name() string {
	return Name
}

// NewProvider creates a new Provider instance for 1Password using Connect if configured, otherwise service-account auth.
func NewProvider(ctx context.Context, cfg *Config, version string) (*Provider, error) {
	provider := &Provider{
		accessToken:  cfg.AccessToken,
		connectHost:  cfg.ConnectHost,
		connectToken: cfg.ConnectToken,
		version:      version,
		cache:        NewCache(cfg.CacheEnabled, cfg.CacheTTL, cfg.CacheMaxSize),
	}

	if cfg.UseConnect() {
		provider.mode = authModeConnect
		provider.cache.enabled = false

		if err := provider.initializeConnectClient(); err != nil {
			return nil, err
		}

		return provider, nil
	}

	provider.mode = authModeServiceAccount

	if err := provider.initializeServiceAccountClient(ctx); err != nil {
		return nil, err
	}

	return provider, nil
}

func (p *Provider) getCachedSecret(uri string) (string, bool) {
	return p.cache.Get(uri)
}

func (p *Provider) setCachedSecret(uri, value string) {
	p.cache.Set(uri, value)
}

// GetSecret retrieves a secret value from 1Password using the provided URI.
func (p *Provider) GetSecret(ctx context.Context, uri string) (string, error) {
	if cachedSecret, ok := p.getCachedSecret(uri); ok {
		return cachedSecret, nil
	}

	secret, err := p.resolveSecret(ctx, uri)
	if err != nil {
		return "", err
	}

	p.setCachedSecret(uri, secret)

	return secret, nil
}

// GetSecrets retrieves multiple secrets from 1Password using the provided list of secret references.
func (p *Provider) GetSecrets(ctx context.Context, uris []string) (map[string]string, error) {
	result := make(map[string]string, len(uris))
	missing := make([]string, 0, len(uris))

	for _, uri := range uris {
		if cachedSecret, ok := p.getCachedSecret(uri); ok {
			result[uri] = cachedSecret
			continue
		}

		missing = append(missing, uri)
	}

	if len(missing) == 0 {
		return result, nil
	}

	resolved, err := p.resolveSecrets(ctx, missing)
	if err != nil {
		return nil, err
	}

	for uri, secret := range resolved {
		result[uri] = secret
		p.setCachedSecret(uri, secret)
	}

	return result, nil
}

// ResolveSecretReferences resolves the provided map of environment variable names to secret IDs
// by fetching the corresponding secret values from the secret provider.
func (p *Provider) ResolveSecretReferences(ctx context.Context, secrets map[string]string) (secrettypes.ResolvedSecrets, error) {
	ids := make([]string, 0, len(secrets))
	for _, id := range secrets {
		ids = append(ids, id)
	}

	resolved, err := p.GetSecrets(ctx, ids)
	if err != nil {
		return nil, err
	}

	out := make(map[string]string, len(secrets))
	for envVar, secretID := range secrets {
		if val, ok := resolved[secretID]; ok {
			out[envVar] = val
		} else {
			out[envVar] = ""
		}
	}

	return out, nil
}

// Close cleans up resources used by the Provider.
func (p *Provider) Close() {
	// No resources to clean up for 1Password client
}
