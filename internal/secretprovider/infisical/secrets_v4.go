package infisical

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/infisical/go-sdk/packages/models"

	"github.com/kimdre/doco-cd/internal/common/httpclient"
)

const (
	v4RequestTimeout = 30 * time.Second
	v4MaxBodyBytes   = 10 << 20
)

// errV4Unavailable indicates that the Infisical server does not expose the v4 secrets API.
var errV4Unavailable = errors.New("infisical v4 secrets API is unavailable")

type v4Secret struct {
	SecretKey   string `json:"secretKey"`
	SecretValue string `json:"secretValue"`
	SecretPath  string `json:"secretPath"`
}

type v4Import struct {
	Secrets []v4Secret `json:"secrets"`
}

type v4ListResponse struct {
	Secrets []v4Secret `json:"secrets"`
	Imports []v4Import `json:"imports"`
}

type v4ErrorResponse struct {
	Message string `json:"message"`
}

func newHTTPClient() *http.Client {
	return &http.Client{
		Timeout:       v4RequestTimeout,
		CheckRedirect: httpclient.SameOriginRedirects,
	}
}

// normalizeAPIURL appends the Infisical /api prefix when the site URL does not already include it.
func normalizeAPIURL(siteURL string) string {
	siteURL = strings.TrimSpace(siteURL)
	if siteURL == "" {
		return ""
	}

	if strings.HasSuffix(siteURL, "/api") {
		return siteURL
	}

	if strings.HasSuffix(siteURL, "/") {
		return siteURL + "api"
	}

	return siteURL + "/api"
}

func (s v4Secret) toModel() models.Secret {
	return models.Secret{
		SecretKey:   s.SecretKey,
		SecretValue: s.SecretValue,
		SecretPath:  s.SecretPath,
	}
}

// effectiveListedName returns the destination-relative name used to merge native and imported secrets.
func effectiveListedName(folder string, recursive bool, secret v4Secret) string {
	if sub, ok := relativeFolder(folder, secret.SecretPath); recursive && ok && sub != "" {
		return sub + "/" + secret.SecretKey
	}

	return secret.SecretKey
}

func mergeImportedSecrets(folder string, recursive bool, secrets []v4Secret, imports []v4Import) []models.Secret {
	out := make([]models.Secret, 0, len(secrets))
	seen := make(map[string]struct{}, len(secrets))

	for _, secret := range secrets {
		out = append(out, secret.toModel())
		seen[effectiveListedName(folder, recursive, secret)] = struct{}{}
	}

	for _, importBlock := range imports {
		for _, secret := range importBlock.Secrets {
			name := effectiveListedName(folder, recursive, secret)
			if _, exists := seen[name]; exists {
				continue
			}

			out = append(out, secret.toModel())
			seen[name] = struct{}{}
		}
	}

	return out
}

func (p *Provider) accessToken() (string, error) {
	if p.Client == nil {
		return "", errors.New("infisical client is not configured")
	}

	token := strings.TrimSpace(p.Client.Auth().GetAccessToken())
	if token == "" {
		return "", errors.New("infisical access token is empty")
	}

	return token, nil
}

func (p *Provider) http() *http.Client {
	if p.httpClient != nil {
		return p.httpClient
	}

	return newHTTPClient()
}

func (p *Provider) listSecretsV4(ctx context.Context, projectID, environment, secretPath string, recursive bool) ([]models.Secret, error) {
	query := url.Values{}
	query.Set("projectId", projectID)
	query.Set("environment", environment)
	query.Set("secretPath", secretPath)
	query.Set("recursive", strconv.FormatBool(recursive))
	query.Set("expandSecretReferences", "true")
	query.Set("includeImports", "true")
	query.Set("viewSecretValue", "true")

	var payload v4ListResponse
	if err := p.doV4(ctx, "/v4/secrets", query, &payload); err != nil {
		return nil, err
	}

	return mergeImportedSecrets(secretPath, recursive, payload.Secrets, payload.Imports), nil
}

// getSecretV4 reads one secret through the v4 list API so imported references use relative expansion.
func (p *Provider) getSecretV4(ctx context.Context, projectID, environment, secretPath, secretName string) (models.Secret, error) {
	secrets, err := p.listSecretsV4(ctx, projectID, environment, secretPath, false)
	if err != nil {
		return models.Secret{}, err
	}

	for _, secret := range secrets {
		if secret.SecretKey == secretName {
			return secret, nil
		}
	}

	return models.Secret{}, fmt.Errorf("infisical secret %q not found", secretName)
}

func (p *Provider) doV4(ctx context.Context, path string, query url.Values, dest any) error {
	if p.siteURL == "" {
		return errors.New("infisical site URL is empty")
	}

	token, err := p.accessToken()
	if err != nil {
		return err
	}

	endpoint := p.siteURL + path
	if encoded := query.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("failed to create Infisical request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	resp, err := p.http().Do(req)
	if err != nil {
		return fmt.Errorf("infisical v4 request failed: %w", err)
	}

	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, v4MaxBodyBytes+1))
	if err != nil {
		return fmt.Errorf("failed to read Infisical response: %w", err)
	}

	if len(body) > v4MaxBodyBytes {
		return errors.New("infisical v4 response exceeds size limit")
	}

	if resp.StatusCode == http.StatusNotFound && isV4RouteMissing(body, req.URL.Path) {
		return errV4Unavailable
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("infisical v4 request failed: status %d: %s", resp.StatusCode, v4ErrorMessage(body))
	}

	if err = json.Unmarshal(body, dest); err != nil {
		return fmt.Errorf("failed to decode Infisical response: %w", err)
	}

	return nil
}

func isV4RouteMissing(body []byte, requestPath string) bool {
	message := v4ErrorMessage(body)

	const (
		prefix = "Route GET:"
		suffix = " not found"
	)

	if !strings.HasPrefix(message, prefix) || !strings.HasSuffix(message, suffix) {
		return false
	}

	rawURL := strings.TrimSuffix(strings.TrimPrefix(message, prefix), suffix)
	path, _, _ := strings.Cut(rawURL, "?")

	return path == requestPath
}

func v4ErrorMessage(body []byte) string {
	var payload v4ErrorResponse
	if err := json.Unmarshal(body, &payload); err == nil && payload.Message != "" {
		return payload.Message
	}

	return strings.TrimSpace(string(body))
}
