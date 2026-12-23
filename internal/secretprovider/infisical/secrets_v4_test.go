package infisical

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	infisical "github.com/infisical/go-sdk"
	"github.com/infisical/go-sdk/packages/models"
)

const testAccessToken = "test-token" //nolint:gosec // Test fixture, not a real credential.

type fakeAuth struct {
	infisical.AuthInterface

	token string
}

func (f *fakeAuth) GetAccessToken() string {
	return f.token
}

type fakeSecrets struct {
	infisical.SecretsInterface

	listResult     infisical.ListSecretsResult
	listErr        error
	listOptions    infisical.ListSecretsOptions
	listCalls      int
	retrieveSecret models.Secret
	retrieveErr    error
	retrieveOpts   infisical.RetrieveSecretOptions
	retrieveCalls  int
}

func (f *fakeSecrets) ListSecrets(options infisical.ListSecretsOptions) (infisical.ListSecretsResult, error) {
	f.listCalls++
	f.listOptions = options

	return f.listResult, f.listErr
}

func (f *fakeSecrets) Retrieve(options infisical.RetrieveSecretOptions) (models.Secret, error) {
	f.retrieveCalls++
	f.retrieveOpts = options

	return f.retrieveSecret, f.retrieveErr
}

type fakeClient struct {
	infisical.InfisicalClientInterface

	auth    *fakeAuth
	secrets *fakeSecrets
}

func (f *fakeClient) Auth() infisical.AuthInterface { return f.auth }

func (f *fakeClient) Secrets() infisical.SecretsInterface { return f.secrets }

func newTestProvider(serverURL string, client infisical.InfisicalClientInterface) *Provider {
	return &Provider{
		Client:     client,
		siteURL:    normalizeAPIURL(serverURL),
		httpClient: newHTTPClient(),
	}
}

func TestNormalizeAPIURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   string
		want string
	}{
		{in: "https://infisical.example.com", want: "https://infisical.example.com/api"},
		{in: "https://infisical.example.com/", want: "https://infisical.example.com/api"},
		{in: "https://infisical.example.com/api", want: "https://infisical.example.com/api"},
		{in: "  https://infisical.example.com  ", want: "https://infisical.example.com/api"},
		{in: "", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()

			if got := normalizeAPIURL(tt.in); got != tt.want {
				t.Errorf("normalizeAPIURL(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestIsV4RouteMissing(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		body        string
		requestPath string
		want        bool
	}{
		{
			name:        "missing list route",
			body:        `{"message":"Route GET:/api/v4/secrets not found","error":"Not Found","statusCode":404}`,
			requestPath: "/api/v4/secrets",
			want:        true,
		},
		{
			name:        "missing list route with query string",
			body:        `{"message":"Route GET:/api/v4/secrets?environment=prod&projectId=proj not found","error":"Not Found","statusCode":404}`,
			requestPath: "/api/v4/secrets",
			want:        true,
		},
		{
			name:        "missing secret named ROUTE",
			body:        `{"message":"Secret with name 'ROUTE' not found"}`,
			requestPath: "/api/v4/secrets",
			want:        false,
		},
		{
			name:        "different endpoint",
			body:        `{"message":"Route GET:/api/v4/secrets/ROUTE not found"}`,
			requestPath: "/api/v4/secrets",
			want:        false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := isV4RouteMissing([]byte(tt.body), tt.requestPath); got != tt.want {
				t.Errorf("isV4RouteMissing() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestProvider_GetSecretsByPath_V4ImportedReference(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertV4ListRequest(t, r, "/apps", false)

		writeJSON(t, w, v4ListResponse{
			Secrets: []v4Secret{
				{SecretKey: "SOURCE", SecretValue: "expanded", SecretPath: "/apps"},
			},
			Imports: []v4Import{{
				Secrets: []v4Secret{
					{SecretKey: "IMPORTED", SecretValue: "expanded", SecretPath: "/apps"},
				},
			}},
		})
	}))
	t.Cleanup(server.Close)

	provider := newTestProvider(server.URL, &fakeClient{auth: &fakeAuth{token: testAccessToken}})

	got, err := provider.GetSecretsByPath(t.Context(), "proj:prod:/apps", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := map[string]string{
		"SOURCE":   "expanded",
		"IMPORTED": "expanded",
	}
	if !maps.Equal(got, want) {
		t.Errorf("GetSecretsByPath() = %v, want %v", got, want)
	}
}

func TestProvider_GetSecretsByPath_NativeOverridesImport(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertV4ListRequest(t, r, "/apps", false)

		writeJSON(t, w, v4ListResponse{
			Secrets: []v4Secret{
				{SecretKey: "IMPORTED", SecretValue: "native-host", SecretPath: "/apps"},
			},
			Imports: []v4Import{{
				Secrets: []v4Secret{
					{SecretKey: "IMPORTED", SecretValue: "${SOURCE}", SecretPath: "/shared"},
				},
			}},
		})
	}))
	t.Cleanup(server.Close)

	provider := newTestProvider(server.URL, &fakeClient{auth: &fakeAuth{token: testAccessToken}})

	got, err := provider.GetSecretsByPath(t.Context(), "proj:prod:/apps", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !maps.Equal(got, map[string]string{"IMPORTED": "native-host"}) {
		t.Errorf("GetSecretsByPath() = %v", got)
	}
}

func TestProvider_GetSecretsByPath_UnresolvedReference(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, v4ListResponse{
			Imports: []v4Import{{
				Secrets: []v4Secret{
					{SecretKey: "IMPORTED", SecretValue: "${SOURCE}", SecretPath: "/shared"},
				},
			}},
		})
	}))
	t.Cleanup(server.Close)

	provider := newTestProvider(server.URL, &fakeClient{auth: &fakeAuth{token: testAccessToken}})

	_, err := provider.GetSecretsByPath(t.Context(), "proj:prod:/apps", false)
	if !errors.Is(err, ErrUnresolvedSecretReference) {
		t.Fatalf("expected ErrUnresolvedSecretReference, got %v", err)
	}

	if strings.Contains(err.Error(), "${SOURCE}") {
		t.Errorf("error must not contain the secret value: %v", err)
	}
}

func TestProvider_GetSecretsByPath_Recursive(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertV4ListRequest(t, r, "/apps", true)

		writeJSON(t, w, v4ListResponse{
			Secrets: []v4Secret{
				{SecretKey: "ROOT", SecretValue: "1", SecretPath: "/apps"},
				{SecretKey: "KEY", SecretValue: "2", SecretPath: "/apps/sub"},
			},
			Imports: []v4Import{{
				Secrets: []v4Secret{
					{SecretKey: "IMPORTED", SecretValue: "3", SecretPath: "/shared"},
				},
			}},
		})
	}))
	t.Cleanup(server.Close)

	provider := newTestProvider(server.URL, &fakeClient{auth: &fakeAuth{token: testAccessToken}})

	got, err := provider.GetSecretsByPath(t.Context(), "proj:prod:/apps/", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := map[string]string{
		"ROOT":     "1",
		"sub/KEY":  "2",
		"IMPORTED": "3",
	}
	if !maps.Equal(got, want) {
		t.Errorf("GetSecretsByPath() = %v, want %v", got, want)
	}
}

func TestProvider_GetSecretsByPath_RecursiveKeepsImportedKey(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertV4ListRequest(t, r, "/apps", true)

		writeJSON(t, w, v4ListResponse{
			Secrets: []v4Secret{
				{SecretKey: "DB_HOST", SecretValue: "sub-host", SecretPath: "/apps/sub"},
			},
			Imports: []v4Import{{
				Secrets: []v4Secret{
					{SecretKey: "DB_HOST", SecretValue: "imported-host", SecretPath: "/shared"},
				},
			}},
		})
	}))
	t.Cleanup(server.Close)

	provider := newTestProvider(server.URL, &fakeClient{auth: &fakeAuth{token: testAccessToken}})

	got, err := provider.GetSecretsByPath(t.Context(), "proj:prod:/apps/", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := map[string]string{
		"sub/DB_HOST": "sub-host",
		"DB_HOST":     "imported-host",
	}
	if !maps.Equal(got, want) {
		t.Errorf("GetSecretsByPath() = %v, want %v", got, want)
	}
}

func TestProvider_GetSecretsByPath_FallbackToSDK(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		writeJSON(t, w, map[string]any{
			"message":    "Route GET:" + r.RequestURI + " not found",
			"error":      "Not Found",
			"statusCode": http.StatusNotFound,
		})
	}))
	t.Cleanup(server.Close)

	fake := &fakeSecrets{listResult: infisical.ListSecretsResult{Secrets: []models.Secret{
		{SecretKey: "DB_PASSWORD", SecretValue: "one", SecretPath: "/apps"},
	}}}
	provider := newTestProvider(server.URL, &fakeClient{
		auth:    &fakeAuth{token: testAccessToken},
		secrets: fake,
	})

	got, err := provider.GetSecretsByPath(t.Context(), "proj:prod:/apps/", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !maps.Equal(got, map[string]string{"DB_PASSWORD": "one"}) {
		t.Errorf("GetSecretsByPath() = %v", got)
	}

	if fake.listCalls != 1 {
		t.Errorf("SDK ListSecrets calls = %d, want 1", fake.listCalls)
	}

	opts := fake.listOptions
	if opts.ProjectID != "proj" || opts.Environment != "prod" || opts.SecretPath != "/apps" || !opts.Recursive || !opts.ExpandSecretReferences || !opts.IncludeImports {
		t.Errorf("unexpected list options: %+v", opts)
	}
}

func TestProvider_GetSecretsByPath_MissingRouteNamedSecret(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Secret with name 'ROUTE' not found"}`))
	}))
	t.Cleanup(server.Close)

	fake := &fakeSecrets{listResult: infisical.ListSecretsResult{Secrets: []models.Secret{
		{SecretKey: "ROUTE", SecretValue: "sdk-value", SecretPath: "/apps"},
	}}}
	provider := newTestProvider(server.URL, &fakeClient{
		auth:    &fakeAuth{token: testAccessToken},
		secrets: fake,
	})

	_, err := provider.GetSecretsByPath(t.Context(), "proj:prod:/apps", false)
	if err == nil {
		t.Fatal("expected missing secret error")
	}

	if !strings.Contains(err.Error(), "Secret with name 'ROUTE' not found") {
		t.Errorf("error = %v, want missing ROUTE secret", err)
	}

	if fake.listCalls != 0 {
		t.Errorf("SDK ListSecrets calls = %d, want 0", fake.listCalls)
	}
}

func TestProvider_GetSecretsByPath_ListError(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"list failed"}`))
	}))
	t.Cleanup(server.Close)

	provider := newTestProvider(server.URL, &fakeClient{auth: &fakeAuth{token: testAccessToken}})

	_, err := provider.GetSecretsByPath(t.Context(), "proj:prod", false)
	if err == nil {
		t.Fatal("expected list error")
	}

	if !strings.Contains(err.Error(), "list failed") {
		t.Errorf("error = %v, want list failed", err)
	}
}

func TestProvider_GetSecret_V4(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertV4ListRequest(t, r, "/apps", false)

		writeJSON(t, w, v4ListResponse{
			Secrets: []v4Secret{
				{SecretKey: "SOURCE", SecretValue: "dest-host", SecretPath: "/apps"},
			},
			Imports: []v4Import{{
				Secrets: []v4Secret{
					{SecretKey: "IMPORTED", SecretValue: "dest-host", SecretPath: "/shared"},
				},
			}},
		})
	}))
	t.Cleanup(server.Close)

	provider := newTestProvider(server.URL, &fakeClient{auth: &fakeAuth{token: testAccessToken}})

	got, err := provider.GetSecret(t.Context(), "proj:prod:/apps/IMPORTED")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got != "dest-host" {
		t.Errorf("GetSecret() = %q, want dest-host", got)
	}

	listed, err := provider.GetSecretsByPath(t.Context(), "proj:prod:/apps", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if listed["IMPORTED"] != got {
		t.Errorf("GetSecretsByPath()[IMPORTED] = %q, GetSecret() = %q", listed["IMPORTED"], got)
	}
}

func TestProvider_GetSecret_MissingKey(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertV4ListRequest(t, r, "/apps", false)

		writeJSON(t, w, v4ListResponse{
			Secrets: []v4Secret{
				{SecretKey: "SOURCE", SecretValue: "dest-host", SecretPath: "/apps"},
			},
		})
	}))
	t.Cleanup(server.Close)

	fake := &fakeSecrets{retrieveSecret: models.Secret{SecretKey: "ROUTE", SecretValue: "sdk-value"}}
	provider := newTestProvider(server.URL, &fakeClient{
		auth:    &fakeAuth{token: testAccessToken},
		secrets: fake,
	})

	_, err := provider.GetSecret(t.Context(), "proj:prod:/apps/ROUTE")
	if err == nil {
		t.Fatal("expected missing secret error")
	}

	if !strings.Contains(err.Error(), `infisical secret "ROUTE" not found`) {
		t.Errorf("error = %v, want missing ROUTE secret", err)
	}

	if fake.retrieveCalls != 0 {
		t.Errorf("SDK Retrieve calls = %d, want 0", fake.retrieveCalls)
	}
}

func TestProvider_GetSecret_MissingRouteNamedSecret(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Secret with name 'ROUTE' not found"}`))
	}))
	t.Cleanup(server.Close)

	fake := &fakeSecrets{retrieveSecret: models.Secret{SecretKey: "ROUTE", SecretValue: "sdk-value"}}
	provider := newTestProvider(server.URL, &fakeClient{
		auth:    &fakeAuth{token: testAccessToken},
		secrets: fake,
	})

	_, err := provider.GetSecret(t.Context(), "proj:prod:/apps/ROUTE")
	if err == nil {
		t.Fatal("expected missing secret error")
	}

	if !strings.Contains(err.Error(), "Secret with name 'ROUTE' not found") {
		t.Errorf("error = %v, want missing ROUTE secret", err)
	}

	if fake.retrieveCalls != 0 {
		t.Errorf("SDK Retrieve calls = %d, want 0", fake.retrieveCalls)
	}
}

func TestProvider_GetSecret_FallbackToSDK(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		writeJSON(t, w, map[string]any{
			"message":    "Route GET:" + r.RequestURI + " not found",
			"error":      "Not Found",
			"statusCode": http.StatusNotFound,
		})
	}))
	t.Cleanup(server.Close)

	fake := &fakeSecrets{retrieveSecret: models.Secret{SecretKey: "DB_PASSWORD", SecretValue: "one"}}
	provider := newTestProvider(server.URL, &fakeClient{
		auth:    &fakeAuth{token: testAccessToken},
		secrets: fake,
	})

	got, err := provider.GetSecret(t.Context(), "proj:prod:/apps/DB_PASSWORD")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got != "one" {
		t.Errorf("GetSecret() = %q, want one", got)
	}

	if fake.retrieveCalls != 1 {
		t.Errorf("SDK Retrieve calls = %d, want 1", fake.retrieveCalls)
	}

	opts := fake.retrieveOpts
	if opts.ProjectID != "proj" || opts.Environment != "prod" || opts.SecretPath != "/apps" || opts.SecretKey != "DB_PASSWORD" || !opts.ExpandSecretReferences || !opts.IncludeImports {
		t.Errorf("unexpected retrieve options: %+v", opts)
	}
}

func TestProvider_GetSecret_UnresolvedReference(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertV4ListRequest(t, r, "/apps", false)

		writeJSON(t, w, v4ListResponse{
			Imports: []v4Import{{
				Secrets: []v4Secret{
					{SecretKey: "IMPORTED", SecretValue: "${SOURCE}", SecretPath: "/shared"},
				},
			}},
		})
	}))
	t.Cleanup(server.Close)

	provider := newTestProvider(server.URL, &fakeClient{auth: &fakeAuth{token: testAccessToken}})

	_, err := provider.GetSecret(t.Context(), "proj:prod:/apps/IMPORTED")
	if !errors.Is(err, ErrUnresolvedSecretReference) {
		t.Fatalf("expected ErrUnresolvedSecretReference, got %v", err)
	}

	if strings.Contains(err.Error(), "${SOURCE}") {
		t.Errorf("error must not contain the secret value: %v", err)
	}
}

func assertV4ListRequest(t *testing.T, r *http.Request, secretPath string, recursive bool) {
	t.Helper()

	if r.URL.Path != "/api/v4/secrets" {
		t.Errorf("path = %q", r.URL.Path)
	}

	if got := r.Header.Get("Authorization"); got != "Bearer "+testAccessToken {
		t.Errorf("Authorization = %q", got)
	}

	query := r.URL.Query()
	if query.Get("projectId") != "proj" || query.Get("environment") != "prod" || query.Get("secretPath") != secretPath {
		t.Errorf("unexpected query: %s", r.URL.RawQuery)
	}

	if query.Get("expandSecretReferences") != "true" || query.Get("includeImports") != "true" || query.Get("viewSecretValue") != "true" {
		t.Errorf("unexpected expansion flags: %s", r.URL.RawQuery)
	}

	wantRecursive := "false"
	if recursive {
		wantRecursive = "true"
	}

	if query.Get("recursive") != wantRecursive {
		t.Errorf("recursive = %q, want %q", query.Get("recursive"), wantRecursive)
	}
}

func writeJSON(t *testing.T, w http.ResponseWriter, payload any) {
	t.Helper()

	w.Header().Set("Content-Type", "application/json")

	if err := json.NewEncoder(w).Encode(payload); err != nil {
		t.Errorf("encode response: %v", err)
	}
}
