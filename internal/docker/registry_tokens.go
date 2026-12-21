package docker

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	configtypes "github.com/docker/cli/cli/config/types"
)

type registryToken struct {
	value   string
	expires time.Time
}

type registryTokenCache struct {
	mu       sync.Mutex
	tokens   map[[32]byte]registryToken
	fetching map[[32]byte]chan struct{}
}

var registryTokens = registryTokenCache{
	tokens:   make(map[[32]byte]registryToken),
	fetching: make(map[[32]byte]chan struct{}),
}

// Include the current Docker credentials without retaining them in the cache.
func registryTokenKey(endpoint *url.URL, scope string, auth configtypes.AuthConfig) [32]byte {
	fields := []string{endpoint.Scheme, endpoint.Host, scope, auth.Username, auth.Password, auth.RegistryToken, auth.IdentityToken}

	return sha256.Sum256([]byte(fmt.Sprintf("%q", fields)))
}

func (c *registryTokenCache) lookup(key [32]byte) registryToken {
	c.mu.Lock()
	defer c.mu.Unlock()

	if token := c.tokens[key]; time.Now().Before(token.expires) {
		return token
	}

	delete(c.tokens, key)

	return registryToken{}
}

func (c *registryTokenCache) invalidate(key [32]byte, rejected registryToken) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// A concurrent request may already have refreshed the token.
	if c.tokens[key] == rejected {
		delete(c.tokens, key)
	}
}

func (c *registryTokenCache) resolve(ctx context.Context, key [32]byte, client *http.Client, challenge bearerAuthChallenge, scope string, auth configtypes.AuthConfig) (registryToken, error) {
	// Only the repository pull scope is known before the first HEAD.
	if challenge.Scope != "" && challenge.Scope != scope {
		return fetchRegistryBearerToken(ctx, client, challenge, scope, auth)
	}

	for {
		c.mu.Lock()

		if token := c.tokens[key]; time.Now().Before(token.expires) {
			c.mu.Unlock()

			return token, nil
		}

		if done := c.fetching[key]; done != nil {
			c.mu.Unlock()

			select {
			case <-ctx.Done():
				return registryToken{}, ctx.Err()
			case <-done:
				continue
			}
		}

		c.fetching[key] = make(chan struct{})
		c.mu.Unlock()

		break
	}

	token, err := fetchRegistryBearerToken(ctx, client, challenge, scope, auth)

	c.mu.Lock()
	defer c.mu.Unlock()

	close(c.fetching[key])
	delete(c.fetching, key)

	if err == nil && time.Now().Before(token.expires) {
		const maxTokens = 1024

		if len(c.tokens) >= maxTokens {
			for k := range c.tokens {
				delete(c.tokens, k)
				break
			}
		}

		c.tokens[key] = token
	}

	return token, err
}
