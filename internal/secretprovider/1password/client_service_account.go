package onepassword

import (
	"context"
	"errors"
	"fmt"
	"strings"

	opsdk "github.com/1password/onepassword-sdk-go"
)

type serviceAccountClient = opsdk.Client

func (p *Provider) createServiceAccountClient(ctx context.Context) (*serviceAccountClient, error) {
	if p.newServiceClient != nil {
		return p.newServiceClient(ctx)
	}

	return opsdk.NewClient(
		ctx,
		opsdk.WithServiceAccountToken(p.accessToken),
		opsdk.WithIntegrationInfo("doco-cd", p.version),
	)
}

func (p *Provider) initializeServiceAccountClient(ctx context.Context) error {
	client, err := p.createServiceAccountClient(ctx)
	if err != nil {
		return err
	}

	p.serviceClientMu.Lock()
	p.serviceClient = client
	p.serviceClientMu.Unlock()

	return nil
}

func (p *Provider) getServiceAccountClient() *serviceAccountClient {
	p.serviceClientMu.RLock()
	defer p.serviceClientMu.RUnlock()

	return p.serviceClient
}

// renewServiceAccountSession replaces stale with a new SDK client. If another goroutine already
// replaced stale, it returns the active client without creating a second session.
func (p *Provider) renewServiceAccountSession(ctx context.Context, stale *serviceAccountClient) (*serviceAccountClient, error) {
	p.serviceClientMu.Lock()
	defer p.serviceClientMu.Unlock()

	if p.serviceClient != nil && p.serviceClient != stale {
		return p.serviceClient, nil
	}

	client, err := p.createServiceAccountClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to renew secret provider client session: %w", err)
	}

	p.serviceClient = client

	return client, nil
}

func isExpiredServiceAccountSession(err error) bool {
	if err == nil {
		return false
	}

	if _, ok := errors.AsType[*opsdk.AuthExpiredError](err); ok {
		return true
	}

	return strings.Contains(err.Error(), ErrInvalidClientID.Error())
}

// withServiceAccountSession runs fn with the active service account client. When the session has
// expired, it renews the session once and runs fn again.
func withServiceAccountSession[T any](ctx context.Context, p *Provider, fn func(*serviceAccountClient) (T, error)) (T, error) {
	client := p.getServiceAccountClient()

	result, err := fn(client)
	if !isExpiredServiceAccountSession(err) {
		return result, err
	}

	var zero T

	client, err = p.renewServiceAccountSession(ctx, client)
	if err != nil {
		return zero, err
	}

	result, err = fn(client)
	if err != nil {
		return zero, fmt.Errorf("failed after renewing session: %w", err)
	}

	return result, nil
}

func (p *Provider) resolveServiceAccountSecret(ctx context.Context, uri string) (string, error) {
	if err := opsdk.Secrets.ValidateSecretReference(ctx, uri); err != nil {
		return "", err
	}

	return withServiceAccountSession(ctx, p, func(client *serviceAccountClient) (string, error) {
		return client.Secrets().Resolve(ctx, uri)
	})
}

func (p *Provider) resolveServiceAccountSecrets(ctx context.Context, uris []string) (map[string]string, error) {
	for _, uri := range uris {
		if err := opsdk.Secrets.ValidateSecretReference(ctx, uri); err != nil {
			return nil, err
		}
	}

	secrets, err := withServiceAccountSession(ctx, p, func(client *serviceAccountClient) (opsdk.ResolveAllResponse, error) {
		return client.Secrets().ResolveAll(ctx, uris)
	})
	if err != nil {
		return nil, err
	}

	result := make(map[string]string, len(uris))

	for uri, secret := range secrets.IndividualResponses {
		if secret.Error != nil {
			return nil, fmt.Errorf("error resolving secret '%s': %s", uri, secret.Error.Type)
		}

		result[uri] = secret.Content.Secret
	}

	return result, nil
}
