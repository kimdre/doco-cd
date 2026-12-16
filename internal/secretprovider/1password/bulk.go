package onepassword

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	secrettypes "github.com/kimdre/doco-cd/internal/secretprovider/types"
)

// bulkCacheKeyPrefix separates cached bulk results from cached single secret references.
const bulkCacheKeyPrefix = "bulk:"

// ErrDuplicateSecretName is returned when a bulk path contains more than one secret with the same name.
var ErrDuplicateSecretName = errors.New("duplicate secret name")

// GetSecretsByPath retrieves all secrets of a 1Password Environment or of one vault item.
// A path that starts with "op://" is an item path in the format "op://<vault>/<item>[/<section>]".
// The field labels of the item become the secret names. Every other path is the name or ID of an
// Environment. Only service account authentication can read Environments.
// 1Password has no nested paths, so the recursive argument has no effect.
func (p *Provider) GetSecretsByPath(ctx context.Context, path string, _ bool) (map[string]string, error) {
	if strings.TrimSpace(path) == "" {
		return nil, notRetryable(errors.New("secret path must not be empty"))
	}

	cacheKey := bulkCacheKeyPrefix + path
	if cached, ok := p.getCachedBulkSecrets(cacheKey); ok {
		return cached, nil
	}

	var (
		secrets map[string]string
		err     error
	)

	if isItemPath(path) {
		secrets, err = p.getItemSecrets(ctx, path)
	} else {
		secrets, err = p.getEnvironmentSecrets(ctx, path)
	}

	if err != nil {
		return nil, err
	}

	p.setCachedBulkSecrets(cacheKey, secrets)

	return secrets, nil
}

func (p *Provider) getItemSecrets(ctx context.Context, path string) (map[string]string, error) {
	ref, err := ParseOPItemPath(path)
	if err != nil {
		return nil, notRetryable(err)
	}

	switch p.mode {
	case authModeConnect:
		return p.getConnectItemSecrets(ref)
	case authModeServiceAccount:
		return p.getServiceAccountItemSecrets(ctx, ref)
	default:
		return nil, fmt.Errorf("unsupported 1password auth mode: %s", p.mode)
	}
}

func (p *Provider) getEnvironmentSecrets(ctx context.Context, environment string) (map[string]string, error) {
	switch p.mode {
	case authModeConnect:
		return nil, fmt.Errorf("%w: %w: 1Password Connect cannot read Environments, use service account authentication or an item path (op://<vault>/<item>)",
			secrettypes.ErrBulkNotSupported, secrettypes.ErrNotRetryable)
	case authModeServiceAccount:
		return p.getServiceAccountEnvironmentSecrets(ctx, environment)
	default:
		return nil, fmt.Errorf("unsupported 1password auth mode: %s", p.mode)
	}
}

// getCachedBulkSecrets returns a new copy of the cached bulk result, so callers cannot change the cache.
func (p *Provider) getCachedBulkSecrets(key string) (map[string]string, bool) {
	raw, ok := p.cache.Get(key)
	if !ok {
		return nil, false
	}

	var secrets map[string]string
	if err := json.Unmarshal([]byte(raw), &secrets); err != nil {
		return nil, false
	}

	return secrets, true
}

// setCachedBulkSecrets stores the bulk result as JSON, because the cache holds string values only.
func (p *Provider) setCachedBulkSecrets(key string, secrets map[string]string) {
	if p.cache == nil || !p.cache.enabled {
		return
	}

	raw, err := json.Marshal(secrets)
	if err != nil {
		return
	}

	p.cache.Set(key, string(raw))
}

// addBulkSecret adds one secret to dst. It returns an error when dst already has a secret with the same name.
func addBulkSecret(dst map[string]string, name, value string) error {
	if _, exists := dst[name]; exists {
		return notRetryable(fmt.Errorf("%w: more than one secret has the name %q", ErrDuplicateSecretName, name))
	}

	dst[name] = value

	return nil
}

// findIDByIDOrTitle returns the ID of the entry whose ID or title equals query. An ID match wins.
// More than one title match is an error, because the result would be random.
func findIDByIDOrTitle[T any](kind, query string, entries []T, fields func(T) (id, title string)) (string, error) {
	var titleMatches []string

	for _, entry := range entries {
		id, title := fields(entry)
		if id == query {
			return id, nil
		}

		if title == query {
			titleMatches = append(titleMatches, id)
		}
	}

	switch len(titleMatches) {
	case 0:
		return "", notRetryable(fmt.Errorf("%s %q not found", kind, query))
	case 1:
		return titleMatches[0], nil
	default:
		return "", notRetryable(fmt.Errorf("more than one %s has the title %q, use the %s ID instead", kind, query, kind))
	}
}

type itemSectionEntry struct {
	id    string
	title string
}

// findSectionByIDOrTitle resolves a section selector to one section. An ID match wins.
// More than one title match fails, so sections with the same name are not merged by accident.
func findSectionByIDOrTitle(ref *OPItemPath, sections []itemSectionEntry) (itemSectionEntry, error) {
	var titleMatches []itemSectionEntry

	for _, section := range sections {
		if section.id != "" && section.id == ref.Section {
			return section, nil
		}

		if section.title == ref.Section {
			titleMatches = append(titleMatches, section)
		}
	}

	switch len(titleMatches) {
	case 0:
		return itemSectionEntry{}, errSectionNotFound(ref)
	case 1:
		return titleMatches[0], nil
	default:
		return itemSectionEntry{}, notRetryable(fmt.Errorf("more than one section has the title %q, use the section ID instead", ref.Section))
	}
}

func errSectionNotFound(ref *OPItemPath) error {
	return notRetryable(fmt.Errorf("section %q not found in item %q. The third segment of an item path selects a section, not a field",
		ref.Section, ref.Item))
}

// notRetryable marks deterministic errors. The retry wrapper matches keywords such as "timeout" in
// error text, and secret names in these errors must not cause useless retries.
func notRetryable(err error) error {
	return fmt.Errorf("%w: %w", secrettypes.ErrNotRetryable, err)
}
