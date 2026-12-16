package onepassword

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	connectonepassword "github.com/1Password/connect-sdk-go/onepassword"
	opsdk "github.com/1password/onepassword-sdk-go"

	secrettypes "github.com/kimdre/doco-cd/internal/secretprovider/types"
)

type mockEnvironmentsAPI struct {
	opsdk.EnvironmentsAPI

	secrets    []opsdk.EnvironmentSecret
	err        error
	calls      int
	lastQuery  string
	lastReveal bool
}

func (m *mockEnvironmentsAPI) ListSecrets(_ context.Context, environmentNameID string, reveal bool) ([]opsdk.EnvironmentSecret, error) {
	m.calls++
	m.lastQuery = environmentNameID
	m.lastReveal = reveal

	if m.err != nil {
		return nil, m.err
	}

	return m.secrets, nil
}

type mockVaultsAPI struct {
	opsdk.VaultsAPI

	vaults []opsdk.VaultOverview
	err    error
}

func (m *mockVaultsAPI) List(_ context.Context, _ ...opsdk.VaultListParams) ([]opsdk.VaultOverview, error) {
	if m.err != nil {
		return nil, m.err
	}

	return m.vaults, nil
}

type mockItemsAPI struct {
	opsdk.ItemsAPI

	// overviews and items are keyed by vault ID.
	overviews map[string][]opsdk.ItemOverview
	items     map[string]opsdk.Item
	filters   []opsdk.ItemListFilter
	getCalls  int
	lastVault string
	lastItem  string
}

func (m *mockItemsAPI) List(_ context.Context, vaultID string, filters ...opsdk.ItemListFilter) ([]opsdk.ItemOverview, error) {
	m.filters = filters

	return m.overviews[vaultID], nil
}

func (m *mockItemsAPI) Get(_ context.Context, vaultID, itemID string) (opsdk.Item, error) {
	m.getCalls++
	m.lastVault = vaultID
	m.lastItem = itemID

	item, ok := m.items[itemID]
	if !ok {
		return opsdk.Item{}, errors.New("item not found")
	}

	return item, nil
}

func newServiceAccountTestProvider(client *opsdk.Client, cacheEnabled bool) *Provider {
	return &Provider{
		mode:          authModeServiceAccount,
		serviceClient: client,
		cache:         NewCache(cacheEnabled, time.Minute, 10),
	}
}

func TestProvider_GetSecretsByPath_Environment(t *testing.T) {
	t.Parallel()

	t.Run("returns all secrets and reveals concealed values", func(t *testing.T) {
		t.Parallel()

		envAPI := &mockEnvironmentsAPI{secrets: []opsdk.EnvironmentSecret{
			{Name: "DB_USER", Value: "app"},
			{Name: "DB_PASSWORD", Value: "s3cret", Concealed: true},
		}}
		provider := newServiceAccountTestProvider(&opsdk.Client{EnvironmentsAPI: envAPI}, false)

		got, err := provider.GetSecretsByPath(t.Context(), "production", true)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		expected := map[string]string{"DB_USER": "app", "DB_PASSWORD": "s3cret"}
		if !maps.Equal(got, expected) {
			t.Fatalf("expected %v, got %v", expected, got)
		}

		if envAPI.lastQuery != "production" {
			t.Fatalf("expected environment query %q, got %q", "production", envAPI.lastQuery)
		}

		if !envAPI.lastReveal {
			t.Fatal("expected reveal=true, so concealed values are returned")
		}
	})

	t.Run("empty environment returns empty map", func(t *testing.T) {
		t.Parallel()

		provider := newServiceAccountTestProvider(&opsdk.Client{EnvironmentsAPI: &mockEnvironmentsAPI{}}, false)

		got, err := provider.GetSecretsByPath(t.Context(), "empty", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if got == nil || len(got) != 0 {
			t.Fatalf("expected empty non-nil map, got %v", got)
		}
	})

	t.Run("duplicate names fail", func(t *testing.T) {
		t.Parallel()

		envAPI := &mockEnvironmentsAPI{secrets: []opsdk.EnvironmentSecret{
			{Name: "TOKEN", Value: "a"},
			{Name: "TOKEN", Value: "b"},
		}}
		provider := newServiceAccountTestProvider(&opsdk.Client{EnvironmentsAPI: envAPI}, false)

		_, err := provider.GetSecretsByPath(t.Context(), "production", false)
		if !errors.Is(err, ErrDuplicateSecretName) {
			t.Fatalf("expected ErrDuplicateSecretName, got %v", err)
		}

		if !errors.Is(err, secrettypes.ErrNotRetryable) {
			t.Fatalf("expected ErrNotRetryable, got %v", err)
		}
	})

	t.Run("sdk errors pass through", func(t *testing.T) {
		t.Parallel()

		sdkErr := errors.New("request timeout")
		provider := newServiceAccountTestProvider(&opsdk.Client{EnvironmentsAPI: &mockEnvironmentsAPI{err: sdkErr}}, false)

		_, err := provider.GetSecretsByPath(t.Context(), "production", false)
		if !errors.Is(err, sdkErr) {
			t.Fatalf("expected SDK error, got %v", err)
		}

		if errors.Is(err, secrettypes.ErrNotRetryable) {
			t.Fatal("SDK errors must stay retryable")
		}
	})

	t.Run("connect mode is not supported", func(t *testing.T) {
		t.Parallel()

		mock := &mockConnectClient{}
		provider := &Provider{mode: authModeConnect, connectClient: mock, cache: NewCache(false, 0, 0)}

		_, err := provider.GetSecretsByPath(t.Context(), "production", false)
		if !errors.Is(err, secrettypes.ErrBulkNotSupported) {
			t.Fatalf("expected ErrBulkNotSupported, got %v", err)
		}

		if !errors.Is(err, secrettypes.ErrNotRetryable) {
			t.Fatalf("expected ErrNotRetryable, got %v", err)
		}

		if mock.calls != 0 {
			t.Fatalf("expected no Connect calls, got %d", mock.calls)
		}
	})

	t.Run("empty or whitespace path fails without calling provider", func(t *testing.T) {
		t.Parallel()

		envAPI := &mockEnvironmentsAPI{}
		saProvider := newServiceAccountTestProvider(&opsdk.Client{EnvironmentsAPI: envAPI}, true)
		connectMock := &mockConnectClient{}
		connectProvider := &Provider{mode: authModeConnect, connectClient: connectMock}

		for _, path := range []string{"", "   "} {
			if _, err := saProvider.GetSecretsByPath(t.Context(), path, false); !errors.Is(err, secrettypes.ErrNotRetryable) {
				t.Fatalf("service account GetSecretsByPath(%q) error = %v, want ErrNotRetryable", path, err)
			}

			if _, err := connectProvider.GetSecretsByPath(t.Context(), path, false); !errors.Is(err, secrettypes.ErrNotRetryable) {
				t.Fatalf("connect GetSecretsByPath(%q) error = %v, want ErrNotRetryable", path, err)
			}
		}

		if envAPI.calls != 0 || connectMock.calls != 0 {
			t.Fatalf("expected 0 provider calls, got env=%d connect=%d", envAPI.calls, connectMock.calls)
		}
	})
}

func TestProvider_GetSecretsByPath_ServiceAccountItem(t *testing.T) {
	t.Parallel()

	newClient := func() (*opsdk.Client, *mockItemsAPI) {
		itemsAPI := &mockItemsAPI{
			overviews: map[string][]opsdk.ItemOverview{
				"vault-1": {
					{ID: "item-1", Title: "App"},
					{ID: "item-2", Title: "Twin"},
					{ID: "item-3", Title: "Twin"},
					{ID: "item-4", Title: "Duplicates"},
				},
			},
			items: map[string]opsdk.Item{
				"item-1": {
					ID: "item-1",
					Sections: []opsdk.ItemSection{
						{ID: "sec-prod", Title: "Production"},
						{ID: "sec-dev", Title: "Development"},
					},
					Fields: []opsdk.ItemField{
						{ID: "username", Title: "username", Value: "admin"},
						{ID: "f1", Title: "DB_PASSWORD", Value: "prod-secret", SectionID: new("sec-prod")},
						{ID: "f2", Title: "API_KEY", Value: "dev-key", SectionID: new("sec-dev")},
						{ID: "f3", Title: "", Value: "ignored"},
					},
					Notes: "notes are not a field",
				},
				"item-4": {
					ID: "item-4",
					Fields: []opsdk.ItemField{
						{ID: "a", Title: "TOKEN", Value: "a"},
						{ID: "b", Title: "TOKEN", Value: "b"},
					},
				},
			},
		}
		client := &opsdk.Client{
			VaultsAPI: &mockVaultsAPI{vaults: []opsdk.VaultOverview{
				{ID: "vault-1", Title: "Doco-CD"},
				{ID: "vault-2", Title: "Shared"},
				{ID: "vault-3", Title: "Shared"},
			}},
			ItemsAPI: itemsAPI,
		}

		itemsAPI.overviews["vault-1"] = append(itemsAPI.overviews["vault-1"],
			opsdk.ItemOverview{ID: "item-5", Title: "SectionCases"},
		)
		itemsAPI.items["item-5"] = opsdk.Item{
			ID: "item-5",
			Sections: []opsdk.ItemSection{
				{ID: "sec-1", Title: "DupSection"},
				{ID: "sec-2", Title: "DupSection"},
				{ID: "Collision", Title: "Other"},
				{ID: "sec-3", Title: "Collision"},
			},
			Fields: []opsdk.ItemField{
				{ID: "f1", Title: "A", Value: "from-sec-1", SectionID: new("sec-1")},
				{ID: "f2", Title: "B", Value: "from-sec-2", SectionID: new("sec-2")},
				{ID: "f3", Title: "BY_ID", Value: "id-wins", SectionID: new("Collision")},
				{ID: "f4", Title: "BY_TITLE", Value: "title-loses", SectionID: new("sec-3")},
				{ID: "f5", Title: "   ", Value: "blank-title", SectionID: new("Collision")},
			},
		}

		return client, itemsAPI
	}

	tests := []struct {
		name        string
		path        string
		expected    map[string]string
		errContains string
		errIs       error
	}{
		{
			name:     "all fields by titles",
			path:     "op://Doco-CD/App",
			expected: map[string]string{"username": "admin", "DB_PASSWORD": "prod-secret", "API_KEY": "dev-key"},
		},
		{
			name:     "uppercase op scheme",
			path:     "OP://Doco-CD/App",
			expected: map[string]string{"username": "admin", "DB_PASSWORD": "prod-secret", "API_KEY": "dev-key"},
		},
		{
			name:     "all fields by IDs",
			path:     "op://vault-1/item-1",
			expected: map[string]string{"username": "admin", "DB_PASSWORD": "prod-secret", "API_KEY": "dev-key"},
		},
		{
			name:     "section by title",
			path:     "op://Doco-CD/App/Production",
			expected: map[string]string{"DB_PASSWORD": "prod-secret"},
		},
		{
			name:     "section by ID",
			path:     "op://Doco-CD/App/sec-dev",
			expected: map[string]string{"API_KEY": "dev-key"},
		},
		{
			name:     "section ID wins over title and whitespace labels are skipped",
			path:     "op://Doco-CD/SectionCases/Collision",
			expected: map[string]string{"BY_ID": "id-wins"},
		},
		{
			name:        "ambiguous section title",
			path:        "op://Doco-CD/SectionCases/DupSection",
			errContains: "use the section ID",
			errIs:       secrettypes.ErrNotRetryable,
		},
		{
			name:        "section not found",
			path:        "op://Doco-CD/App/DB_PASSWORD",
			errContains: "selects a section, not a field",
			errIs:       secrettypes.ErrNotRetryable,
		},
		{
			name:        "vault not found",
			path:        "op://Missing/App",
			errContains: `vault "Missing" not found`,
			errIs:       secrettypes.ErrNotRetryable,
		},
		{
			name:        "ambiguous vault title",
			path:        "op://Shared/App",
			errContains: "use the vault ID",
			errIs:       secrettypes.ErrNotRetryable,
		},
		{
			name:        "item not found",
			path:        "op://Doco-CD/Missing",
			errContains: `item "Missing" not found`,
			errIs:       secrettypes.ErrNotRetryable,
		},
		{
			name:        "ambiguous item title",
			path:        "op://Doco-CD/Twin",
			errContains: "use the item ID",
			errIs:       secrettypes.ErrNotRetryable,
		},
		{
			name:  "duplicate field labels",
			path:  "op://Doco-CD/Duplicates",
			errIs: ErrDuplicateSecretName,
		},
		{
			name:  "invalid path",
			path:  "op://Doco-CD",
			errIs: secrettypes.ErrNotRetryable,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client, _ := newClient()
			provider := newServiceAccountTestProvider(client, false)

			got, err := provider.GetSecretsByPath(t.Context(), tc.path, false)
			if tc.errContains != "" || tc.errIs != nil {
				if err == nil {
					t.Fatalf("expected error, got %v", got)
				}

				if tc.errContains != "" && !strings.Contains(err.Error(), tc.errContains) {
					t.Fatalf("expected error containing %q, got %v", tc.errContains, err)
				}

				if tc.errIs != nil && !errors.Is(err, tc.errIs) {
					t.Fatalf("expected error %v, got %v", tc.errIs, err)
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if !maps.Equal(got, tc.expected) {
				t.Fatalf("expected %v, got %v", tc.expected, got)
			}
		})
	}

	t.Run("lists active items only", func(t *testing.T) {
		t.Parallel()

		client, itemsAPI := newClient()
		provider := newServiceAccountTestProvider(client, false)

		if _, err := provider.GetSecretsByPath(t.Context(), "op://Doco-CD/App", false); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if len(itemsAPI.filters) != 1 {
			t.Fatalf("expected one item list filter, got %d", len(itemsAPI.filters))
		}

		got, err := json.Marshal(itemsAPI.filters[0])
		if err != nil {
			t.Fatalf("failed to encode filter: %v", err)
		}

		want, err := json.Marshal(opsdk.NewItemListFilterTypeVariantByState(&opsdk.ItemListFilterByStateInner{Active: true}))
		if err != nil {
			t.Fatalf("failed to encode filter: %v", err)
		}

		if string(got) != string(want) {
			t.Fatalf("expected filter %s, got %s", want, got)
		}

		if itemsAPI.lastVault != "vault-1" || itemsAPI.lastItem != "item-1" {
			t.Fatalf("expected Get(vault-1, item-1), got Get(%s, %s)", itemsAPI.lastVault, itemsAPI.lastItem)
		}
	})
}

func TestProvider_GetSecretsByPath_ConnectItem(t *testing.T) {
	t.Parallel()

	item := &connectonepassword.Item{
		Sections: []*connectonepassword.ItemSection{
			{ID: "sec-prod", Label: "Production"},
			nil,
		},
		Fields: []*connectonepassword.ItemField{
			{Label: "notesPlain", Value: "some notes", Purpose: connectonepassword.FieldPurposeNotes},
			{Label: "username", Value: "admin", Purpose: connectonepassword.FieldPurposeUsername},
			{Label: "DB_PASSWORD", Value: "prod-secret", Section: &connectonepassword.ItemSection{ID: "sec-prod"}},
			{Label: "API_KEY", Value: "dev-key", Section: &connectonepassword.ItemSection{ID: "sec-dev", Label: "Development"}},
			{Label: "", Value: "ignored"},
			{Label: "   ", Value: "ignored-whitespace"},
			nil,
		},
	}

	tests := []struct {
		name        string
		path        string
		item        *connectonepassword.Item
		expected    map[string]string
		errContains string
		errIs       error
	}{
		{
			name:     "all fields without notes",
			path:     "op://Doco-CD/App",
			item:     item,
			expected: map[string]string{"username": "admin", "DB_PASSWORD": "prod-secret", "API_KEY": "dev-key"},
		},
		{
			name:     "section by label from item sections",
			path:     "op://Doco-CD/App/Production",
			item:     item,
			expected: map[string]string{"DB_PASSWORD": "prod-secret"},
		},
		{
			name:     "section by ID",
			path:     "op://Doco-CD/App/sec-prod",
			item:     item,
			expected: map[string]string{"DB_PASSWORD": "prod-secret"},
		},
		{
			name:     "section by field section label only",
			path:     "op://Doco-CD/App/Development",
			item:     item,
			expected: map[string]string{"API_KEY": "dev-key"},
		},
		{
			name: "section with label and no ID across multiple fields",
			path: "op://Doco-CD/App/Legacy",
			item: &connectonepassword.Item{Fields: []*connectonepassword.ItemField{
				{Label: "A", Value: "1", Section: &connectonepassword.ItemSection{Label: "Legacy"}},
				{Label: "B", Value: "2", Section: &connectonepassword.ItemSection{Label: "Legacy"}},
			}},
			expected: map[string]string{"A": "1", "B": "2"},
		},
		{
			name: "section ID wins over label",
			path: "op://Doco-CD/App/Collision",
			item: &connectonepassword.Item{
				Sections: []*connectonepassword.ItemSection{
					{ID: "Collision", Label: "Other"},
					{ID: "sec-2", Label: "Collision"},
				},
				Fields: []*connectonepassword.ItemField{
					{Label: "BY_ID", Value: "id-wins", Section: &connectonepassword.ItemSection{ID: "Collision"}},
					{Label: "BY_LABEL", Value: "label-loses", Section: &connectonepassword.ItemSection{ID: "sec-2", Label: "Collision"}},
				},
			},
			expected: map[string]string{"BY_ID": "id-wins"},
		},
		{
			name: "ambiguous section label fails",
			path: "op://Doco-CD/App/Production",
			item: &connectonepassword.Item{
				Sections: []*connectonepassword.ItemSection{
					{ID: "sec-1", Label: "Production"},
					{ID: "sec-2", Label: "Production"},
				},
				Fields: []*connectonepassword.ItemField{
					{Label: "A", Value: "1", Section: &connectonepassword.ItemSection{ID: "sec-1"}},
					{Label: "B", Value: "2", Section: &connectonepassword.ItemSection{ID: "sec-2"}},
				},
			},
			errContains: "use the section ID",
			errIs:       secrettypes.ErrNotRetryable,
		},
		{
			name:        "section not found",
			path:        "op://Doco-CD/App/Missing",
			item:        item,
			errContains: "selects a section, not a field",
			errIs:       secrettypes.ErrNotRetryable,
		},
		{
			name: "duplicate labels",
			path: "op://Doco-CD/App",
			item: &connectonepassword.Item{Fields: []*connectonepassword.ItemField{
				{Label: "TOKEN", Value: "a"},
				{Label: "TOKEN", Value: "b"},
			}},
			errIs: ErrDuplicateSecretName,
		},
		{
			name:  "nil item",
			path:  "op://Doco-CD/App",
			errIs: secrettypes.ErrNotRetryable,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mock := &mockConnectClient{item: tc.item}
			provider := &Provider{mode: authModeConnect, connectClient: mock, cache: NewCache(false, 0, 0)}

			got, err := provider.GetSecretsByPath(t.Context(), tc.path, false)
			if tc.errContains != "" || tc.errIs != nil {
				if err == nil {
					t.Fatalf("expected error, got %v", got)
				}

				if tc.errContains != "" && !strings.Contains(err.Error(), tc.errContains) {
					t.Fatalf("expected error containing %q, got %v", tc.errContains, err)
				}

				if tc.errIs != nil && !errors.Is(err, tc.errIs) {
					t.Fatalf("expected error %v, got %v", tc.errIs, err)
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if !maps.Equal(got, tc.expected) {
				t.Fatalf("expected %v, got %v", tc.expected, got)
			}

			if mock.lastVaultQuery != "Doco-CD" || mock.lastItemQuery != "App" {
				t.Fatalf("expected GetItem(App, Doco-CD), got GetItem(%s, %s)", mock.lastItemQuery, mock.lastVaultQuery)
			}
		})
	}

	t.Run("connect errors pass through", func(t *testing.T) {
		t.Parallel()

		connectErr := errors.New("503 service unavailable")
		provider := &Provider{mode: authModeConnect, connectClient: &mockConnectClient{err: connectErr}, cache: NewCache(false, 0, 0)}

		_, err := provider.GetSecretsByPath(t.Context(), "op://Doco-CD/App", false)
		if !errors.Is(err, connectErr) {
			t.Fatalf("expected Connect error, got %v", err)
		}

		if errors.Is(err, secrettypes.ErrNotRetryable) {
			t.Fatal("transient Connect errors must stay retryable")
		}
	})

	t.Run("connect title lookup errors are not retryable", func(t *testing.T) {
		t.Parallel()

		lookupErr := errors.New(`Found 0 item(s) in vault "v1" with title "gateway_timeout"`)
		provider := &Provider{mode: authModeConnect, connectClient: &mockConnectClient{err: lookupErr}}

		_, err := provider.GetSecretsByPath(t.Context(), "op://Doco-CD/gateway_timeout", false)
		if !errors.Is(err, lookupErr) {
			t.Fatalf("expected lookup error, got %v", err)
		}

		if !errors.Is(err, secrettypes.ErrNotRetryable) {
			t.Fatalf("expected ErrNotRetryable, got %v", err)
		}
	})
}

func TestProvider_GetSecretsByPath_Cache(t *testing.T) {
	t.Parallel()

	newEnvAPI := func() *mockEnvironmentsAPI {
		return &mockEnvironmentsAPI{secrets: []opsdk.EnvironmentSecret{{Name: "TOKEN", Value: "value"}}}
	}

	t.Run("enabled cache serves repeated reads", func(t *testing.T) {
		t.Parallel()

		envAPI := newEnvAPI()
		provider := newServiceAccountTestProvider(&opsdk.Client{EnvironmentsAPI: envAPI}, true)

		first, err := provider.GetSecretsByPath(t.Context(), "production", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		// Changes by the caller must not change the cached result.
		first["TOKEN"] = "changed"
		first["EXTRA"] = "added"

		second, err := provider.GetSecretsByPath(t.Context(), "production", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		expected := map[string]string{"TOKEN": "value"}
		if !maps.Equal(second, expected) {
			t.Fatalf("expected %v, got %v", expected, second)
		}

		if envAPI.calls != 1 {
			t.Fatalf("expected 1 SDK call, got %d", envAPI.calls)
		}
	})

	t.Run("bulk results do not collide with single secret references", func(t *testing.T) {
		t.Parallel()

		envAPI := newEnvAPI()
		provider := newServiceAccountTestProvider(&opsdk.Client{EnvironmentsAPI: envAPI}, true)
		provider.cache.Set("production", "single-secret")

		got, err := provider.GetSecretsByPath(t.Context(), "production", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if got["TOKEN"] != "value" || envAPI.calls != 1 {
			t.Fatalf("expected SDK result, got %v after %d calls", got, envAPI.calls)
		}
	})

	t.Run("disabled cache always reads from the SDK", func(t *testing.T) {
		t.Parallel()

		envAPI := newEnvAPI()
		provider := newServiceAccountTestProvider(&opsdk.Client{EnvironmentsAPI: envAPI}, false)

		for range 2 {
			if _, err := provider.GetSecretsByPath(t.Context(), "production", false); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		}

		if envAPI.calls != 2 {
			t.Fatalf("expected 2 SDK calls, got %d", envAPI.calls)
		}
	})

	t.Run("errors are not cached", func(t *testing.T) {
		t.Parallel()

		envAPI := &mockEnvironmentsAPI{err: errors.New("request timeout")}
		provider := newServiceAccountTestProvider(&opsdk.Client{EnvironmentsAPI: envAPI}, true)

		for range 2 {
			if _, err := provider.GetSecretsByPath(t.Context(), "production", false); err == nil {
				t.Fatal("expected error, got nil")
			}
		}

		if envAPI.calls != 2 {
			t.Fatalf("expected 2 SDK calls, got %d", envAPI.calls)
		}
	})

	t.Run("nil cache does not panic", func(t *testing.T) {
		t.Parallel()

		envAPI := newEnvAPI()
		provider := &Provider{
			mode:          authModeServiceAccount,
			serviceClient: &opsdk.Client{EnvironmentsAPI: envAPI},
		}

		got, err := provider.GetSecretsByPath(t.Context(), "production", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if got["TOKEN"] != "value" {
			t.Fatalf("expected TOKEN=value, got %v", got)
		}

		connectProvider := &Provider{
			mode: authModeConnect,
			connectClient: &mockConnectClient{item: &connectonepassword.Item{
				Fields: []*connectonepassword.ItemField{{Label: "PASSWORD", Value: "s3cret"}},
			}},
		}

		secret, err := connectProvider.GetSecret(t.Context(), "op://Vault/Item/PASSWORD")
		if err != nil {
			t.Fatalf("unexpected GetSecret error: %v", err)
		}

		if secret != "s3cret" {
			t.Fatalf("expected s3cret, got %q", secret)
		}
	})
}

type funcEnvironmentsAPI struct {
	opsdk.EnvironmentsAPI

	fn func(ctx context.Context, environmentNameID string, reveal bool) ([]opsdk.EnvironmentSecret, error)
}

func (f *funcEnvironmentsAPI) ListSecrets(ctx context.Context, environmentNameID string, reveal bool) ([]opsdk.EnvironmentSecret, error) {
	return f.fn(ctx, environmentNameID, reveal)
}

func TestProvider_ServiceAccountSessionRenewal(t *testing.T) {
	t.Parallel()

	expiredErrors := []struct {
		name string
		err  error
	}{
		{name: "invalid client id", err: fmt.Errorf("sdk call failed: %w", ErrInvalidClientID)},
		{name: "auth expired", err: &opsdk.AuthExpiredError{}},
	}

	for _, tc := range expiredErrors {
		t.Run("renews once on "+tc.name, func(t *testing.T) {
			t.Parallel()

			var renewals atomic.Int32

			staleClient := &opsdk.Client{EnvironmentsAPI: &funcEnvironmentsAPI{
				fn: func(context.Context, string, bool) ([]opsdk.EnvironmentSecret, error) {
					return nil, tc.err
				},
			}}
			freshClient := &opsdk.Client{EnvironmentsAPI: &funcEnvironmentsAPI{
				fn: func(context.Context, string, bool) ([]opsdk.EnvironmentSecret, error) {
					return []opsdk.EnvironmentSecret{{Name: "KEY", Value: "fresh"}}, nil
				},
			}}

			provider := &Provider{
				mode:          authModeServiceAccount,
				serviceClient: staleClient,
				newServiceClient: func(context.Context) (*serviceAccountClient, error) {
					renewals.Add(1)
					return freshClient, nil
				},
			}

			got, err := provider.GetSecretsByPath(t.Context(), "production", false)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if got["KEY"] != "fresh" {
				t.Fatalf("expected KEY=fresh, got %v", got)
			}

			if renewals.Load() != 1 {
				t.Fatalf("expected 1 renewal, got %d", renewals.Load())
			}
		})
	}

	t.Run("concurrent callers share one renewal", func(t *testing.T) {
		t.Parallel()

		const workers = 8

		var (
			arrived  atomic.Int32
			renewals atomic.Int32
			barrier  = make(chan struct{})
		)

		staleClient := &opsdk.Client{EnvironmentsAPI: &funcEnvironmentsAPI{
			fn: func(context.Context, string, bool) ([]opsdk.EnvironmentSecret, error) {
				if arrived.Add(1) == workers {
					close(barrier)
				}

				<-barrier

				return nil, ErrInvalidClientID
			},
		}}
		freshClient := &opsdk.Client{EnvironmentsAPI: &funcEnvironmentsAPI{
			fn: func(context.Context, string, bool) ([]opsdk.EnvironmentSecret, error) {
				return []opsdk.EnvironmentSecret{{Name: "KEY", Value: "shared"}}, nil
			},
		}}

		provider := &Provider{
			mode:          authModeServiceAccount,
			serviceClient: staleClient,
			newServiceClient: func(context.Context) (*serviceAccountClient, error) {
				renewals.Add(1)
				return freshClient, nil
			},
		}

		var wg sync.WaitGroup

		errs := make(chan error, workers)

		for range workers {
			wg.Go(func() {
				got, err := provider.GetSecretsByPath(t.Context(), "production", false)
				if err != nil {
					errs <- err
					return
				}

				if got["KEY"] != "shared" {
					errs <- fmt.Errorf("unexpected secrets: %v", got)
				}
			})
		}

		wg.Wait()
		close(errs)

		for err := range errs {
			t.Fatalf("worker failed: %v", err)
		}

		if got := renewals.Load(); got != 1 {
			t.Fatalf("expected 1 session renewal across %d concurrent callers, got %d", workers, got)
		}
	})

	t.Run("renewal failure is returned", func(t *testing.T) {
		t.Parallel()

		renewErr := errors.New("token revoked")
		provider := &Provider{
			mode: authModeServiceAccount,
			serviceClient: &opsdk.Client{EnvironmentsAPI: &funcEnvironmentsAPI{
				fn: func(context.Context, string, bool) ([]opsdk.EnvironmentSecret, error) {
					return nil, ErrInvalidClientID
				},
			}},
			newServiceClient: func(context.Context) (*serviceAccountClient, error) {
				return nil, renewErr
			},
		}

		_, err := provider.GetSecretsByPath(t.Context(), "production", false)
		if !errors.Is(err, renewErr) {
			t.Fatalf("expected %v, got %v", renewErr, err)
		}
	})
}

func TestProvider_GetSecretsByPath_OnePassword(t *testing.T) {
	skipWrongProvider(t)

	t.Parallel()

	cfg, err := GetConfig()
	if err != nil {
		t.Fatalf("unable to get config: %v", err)
	}

	provider, err := NewProvider(t.Context(), cfg, "test")
	if err != nil {
		t.Fatalf("Failed to create OnePassword provider: %v", err)
	}

	t.Cleanup(func() {
		provider.Close()
	})

	t.Run("item path", func(t *testing.T) {
		t.Parallel()

		secrets, err := provider.GetSecretsByPath(t.Context(), "op://Doco-CD/Secret Test", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if secrets["OTHER_SECRET"] == "" {
			t.Fatalf("expected OTHER_SECRET in %v", slices.Collect(maps.Keys(secrets)))
		}
	})

	t.Run("environment", func(t *testing.T) {
		environment := os.Getenv("OP_TEST_ENVIRONMENT")
		if environment == "" {
			t.Skip("OP_TEST_ENVIRONMENT is not set")
		}

		if cfg.UseConnect() {
			t.Skip("1Password Connect cannot read Environments")
		}

		t.Parallel()

		secrets, err := provider.GetSecretsByPath(t.Context(), environment, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if len(secrets) == 0 {
			t.Fatal("expected at least one secret")
		}
	})
}
