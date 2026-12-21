package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/cli/cli/command"
	"github.com/docker/cli/cli/config/configfile"
	configtypes "github.com/docker/cli/cli/config/types"
)

const registryIntegrationEnvVar = "DOCO_CD_RUN_REGISTRY_INTEGRATION_TESTS"

func TestDigestFromReference(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		ref  string
		want string
	}{
		{name: "reference with digest", ref: "nginx@sha256:abc", want: "sha256:abc"},
		{name: "reference without digest", ref: "nginx:latest", want: ""},
		{name: "empty", ref: "", want: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := digestFromReference(tc.ref); got != tc.want {
				t.Fatalf("digestFromReference() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDigestFromRepoDigests(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		repoDigests []string
		want        string
	}{
		{name: "first valid digest", repoDigests: []string{"nginx@sha256:abc", "nginx@sha256:def"}, want: "sha256:abc"},
		{name: "skips invalid entry", repoDigests: []string{"not-a-digest", "nginx@sha256:def"}, want: "sha256:def"},
		{name: "none", repoDigests: []string{"not-a-digest"}, want: ""},
		{name: "empty", repoDigests: nil, want: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := digestFromRepoDigests(tc.repoDigests); got != tc.want {
				t.Fatalf("digestFromRepoDigests() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRegistryManifestURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		imageRef    string
		wantURL     string
		wantAuthKey string
		wantScope   string
	}{
		{
			name:        "gcr.io",
			imageRef:    "gcr.io/google-containers/pause:3.9",
			wantURL:     "https://gcr.io/v2/google-containers/pause/manifests/3.9",
			wantAuthKey: "gcr.io",
			wantScope:   "repository:google-containers/pause:pull",
		},
		{
			name:        "ghcr.io",
			imageRef:    "ghcr.io/octo-org/octo-image:1.2.3",
			wantURL:     "https://ghcr.io/v2/octo-org/octo-image/manifests/1.2.3",
			wantAuthKey: "ghcr.io",
			wantScope:   "repository:octo-org/octo-image:pull",
		},
		{
			name:        "registry.gitlab.com",
			imageRef:    "registry.gitlab.com/group/project/image:latest",
			wantURL:     "https://registry.gitlab.com/v2/group/project/image/manifests/latest",
			wantAuthKey: "registry.gitlab.com",
			wantScope:   "repository:group/project/image:pull",
		},
		{
			name:        "docker.io maps to Docker Hub registry host and auth key",
			imageRef:    "docker.io/library/nginx:latest",
			wantURL:     "https://registry-1.docker.io/v2/library/nginx/manifests/latest",
			wantAuthKey: "https://index.docker.io/v1/",
			wantScope:   "repository:library/nginx:pull",
		},
		{
			name:        "index.docker.io maps to Docker Hub registry host and auth key",
			imageRef:    "index.docker.io/library/nginx:latest",
			wantURL:     "https://registry-1.docker.io/v2/library/nginx/manifests/latest",
			wantAuthKey: "https://index.docker.io/v1/",
			wantScope:   "repository:library/nginx:pull",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			gotURL, gotAuthKey, gotScope, err := registryManifestURL(tc.imageRef)
			if err != nil {
				t.Fatalf("registryManifestURL(%q) error = %v", tc.imageRef, err)
			}

			if gotURL != tc.wantURL {
				t.Fatalf("registryManifestURL(%q) url = %q, want %q", tc.imageRef, gotURL, tc.wantURL)
			}

			if gotAuthKey != tc.wantAuthKey {
				t.Fatalf("registryManifestURL(%q) auth key = %q, want %q", tc.imageRef, gotAuthKey, tc.wantAuthKey)
			}

			if gotScope != tc.wantScope {
				t.Fatalf("registryManifestURL(%q) scope = %q, want %q", tc.imageRef, gotScope, tc.wantScope)
			}
		})
	}
}

func TestDeployedServicesWithChangedImageDigests(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	expectedLookupErr := errors.New("deployed lookup failed")

	oldRegistryLookup := registryDigestLookup
	oldDeployedLookup := deployedServiceDigestLookup

	t.Cleanup(func() {
		registryDigestLookup = oldRegistryLookup
		deployedServiceDigestLookup = oldDeployedLookup
	})

	tests := []struct {
		name                 string
		project              *types.Project
		registryDigest       string
		deployedDigests      map[string]string
		deployedLookupErr    error
		wantChanged          []string
		wantErr              error
		wantRegistryCalls    int
		wantRegistryCallRefs []string
	}{
		{
			name: "no configured images",
			project: &types.Project{
				Name: "test",
				Services: types.Services{
					"web": {Name: "web"},
				},
			},
			wantChanged:       nil,
			wantRegistryCalls: 0,
		},
		{
			name: "skips scaled to zero services",
			project: &types.Project{
				Name: "test",
				Services: types.Services{
					"web":        {Name: "web", Image: "nginx:latest"},
					"extra-tool": {Name: "extra-tool", Image: "busybox:latest", Scale: new(0)},
				},
			},
			registryDigest:       "sha256:same",
			deployedDigests:      map[string]string{"web": "sha256:same"},
			wantChanged:          nil,
			wantRegistryCalls:    1,
			wantRegistryCallRefs: []string{"nginx:latest"},
		},
		{
			name: "returns service when deployed digest missing",
			project: &types.Project{
				Name: "test",
				Services: types.Services{
					"web": {Name: "web", Image: "nginx:latest"},
				},
			},
			registryDigest:       "sha256:new",
			deployedDigests:      map[string]string{},
			wantChanged:          []string{"web"},
			wantRegistryCalls:    1,
			wantRegistryCallRefs: []string{"nginx:latest"},
		},
		{
			name: "returns service on digest mismatch",
			project: &types.Project{
				Name: "test",
				Services: types.Services{
					"web": {Name: "web", Image: "nginx:latest"},
				},
			},
			registryDigest:       "sha256:new",
			deployedDigests:      map[string]string{"web": "sha256:old"},
			wantChanged:          []string{"web"},
			wantRegistryCalls:    1,
			wantRegistryCallRefs: []string{"nginx:latest"},
		},
		{
			name: "returns nothing when digests match",
			project: &types.Project{
				Name: "test",
				Services: types.Services{
					"web": {Name: "web", Image: "nginx:latest"},
				},
			},
			registryDigest:       "sha256:same",
			deployedDigests:      map[string]string{"web": "sha256:same"},
			wantChanged:          nil,
			wantRegistryCalls:    1,
			wantRegistryCallRefs: []string{"nginx:latest"},
		},
		{
			name: "returns deployed lookup error",
			project: &types.Project{
				Name: "test",
				Services: types.Services{
					"web": {Name: "web", Image: "nginx:latest"},
				},
			},
			registryDigest:       "sha256:same",
			deployedLookupErr:    expectedLookupErr,
			wantErr:              expectedLookupErr,
			wantRegistryCalls:    1,
			wantRegistryCallRefs: []string{"nginx:latest"},
		},
		{
			name: "deduplicates registry lookups by image ref",
			project: &types.Project{
				Name: "test",
				Services: types.Services{
					"web":    {Name: "web", Image: "nginx:latest"},
					"worker": {Name: "worker", Image: "nginx:latest"},
				},
			},
			registryDigest:       "sha256:same",
			deployedDigests:      map[string]string{"web": "sha256:same", "worker": "sha256:same"},
			wantChanged:          nil,
			wantRegistryCalls:    1,
			wantRegistryCallRefs: []string{"nginx:latest"},
		},
		{
			name: "collects all changed services sorted",
			project: &types.Project{
				Name: "test",
				Services: types.Services{
					"web":    {Name: "web", Image: "nginx:latest"},
					"worker": {Name: "worker", Image: "nginx:latest"},
					"db":     {Name: "db", Image: "postgres:latest"},
				},
			},
			registryDigest:       "sha256:new",
			deployedDigests:      map[string]string{"web": "sha256:old", "worker": "sha256:old", "db": "sha256:new"},
			wantChanged:          []string{"web", "worker"},
			wantRegistryCalls:    2,
			wantRegistryCallRefs: nil, // map iteration order is random, only the count is stable
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex

			registryCalls := make([]string, 0)
			registryDigestLookup = func(_ context.Context, _ command.Cli, ref string) (string, error) {
				mu.Lock()
				defer mu.Unlock()

				registryCalls = append(registryCalls, ref)

				return tc.registryDigest, nil
			}
			deployedServiceDigestLookup = func(context.Context, command.Cli, bool, string, *slog.Logger) (map[string]string, error) {
				if tc.deployedLookupErr != nil {
					return nil, tc.deployedLookupErr
				}

				return tc.deployedDigests, nil
			}

			changed, err := DeployedServicesWithChangedImageDigests(ctx, nil, false, tc.project, logger)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected error %v, got %v", tc.wantErr, err)
			}

			if !slices.Equal(changed, tc.wantChanged) {
				t.Fatalf("changed = %v, want %v", changed, tc.wantChanged)
			}

			if len(registryCalls) != tc.wantRegistryCalls {
				t.Fatalf("expected %d registry lookup(s), got %d", tc.wantRegistryCalls, len(registryCalls))
			}

			for i, wantRef := range tc.wantRegistryCallRefs {
				if i >= len(registryCalls) {
					t.Fatalf("missing registry lookup ref at index %d, want %q", i, wantRef)
				}

				if registryCalls[i] != wantRef {
					t.Fatalf("registry lookup ref at index %d = %q, want %q", i, registryCalls[i], wantRef)
				}
			}
		})
	}
}

func TestRegistryDigestForRefPrefersHEAD(t *testing.T) {
	// Not parallel: overrides the package-level registryDigestHeadLookup/
	// registryDigestDistributionLookup vars, which race with the other
	// registryDigestForRef tests doing the same thing.
	oldHeadLookup := registryDigestHeadLookup
	oldDistributionLookup := registryDigestDistributionLookup

	t.Cleanup(func() {
		registryDigestHeadLookup = oldHeadLookup
		registryDigestDistributionLookup = oldDistributionLookup
	})

	registryDigestHeadLookup = func(context.Context, command.Cli, string) (string, error) {
		return "sha256:head", nil
	}
	registryDigestDistributionLookup = func(context.Context, command.Cli, string) (string, error) {
		t.Fatal("distribution inspect fallback should not be called")
		return "", nil
	}

	got, err := registryDigestForRef(context.Background(), nil, "nginx:latest")
	if err != nil {
		t.Fatalf("registryDigestForRef() unexpected error: %v", err)
	}

	if got != "sha256:head" {
		t.Fatalf("registryDigestForRef() = %q, want %q", got, "sha256:head")
	}
}

func TestRegistryDigestForRef_FallsBackToDistributionInspect(t *testing.T) {
	// Not parallel: see TestRegistryDigestForRefPrefersHEAD.
	oldHeadLookup := registryDigestHeadLookup
	oldDistributionLookup := registryDigestDistributionLookup

	t.Cleanup(func() {
		registryDigestHeadLookup = oldHeadLookup
		registryDigestDistributionLookup = oldDistributionLookup
	})

	registryDigestHeadLookup = func(context.Context, command.Cli, string) (string, error) {
		return "", errors.New("head failed")
	}
	registryDigestDistributionLookup = func(context.Context, command.Cli, string) (string, error) {
		return "sha256:fallback", nil
	}

	got, err := registryDigestForRef(context.Background(), nil, "nginx:latest")
	if err != nil {
		t.Fatalf("registryDigestForRef() unexpected error: %v", err)
	}

	if got != "sha256:fallback" {
		t.Fatalf("registryDigestForRef() = %q, want %q", got, "sha256:fallback")
	}
}

func TestRegistryDigestForRef_FallsBackWhenHEADMissingDigestHeader(t *testing.T) {
	// Not parallel: see TestRegistryDigestForRefPrefersHEAD.

	// HEAD server returns 200 but omits Docker-Content-Digest, so the HEAD path errors.
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// deliberately omit the Docker-Content-Digest header
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("failed to parse test server URL: %v", err)
	}

	imageRef := parsed.Host + "/team/app:latest"

	// Confirm the HEAD path alone returns an error.
	_, hErr := registryDigestForRefViaHEADWithClient(context.Background(), &configfile.ConfigFile{}, imageRef, server.Client())
	if hErr == nil {
		t.Fatal("expected HEAD lookup to fail without Docker-Content-Digest header, but it succeeded")
	}

	// Now wire up the full registryDigestForRef call:
	// - override the HEAD lookup to use the test server's HTTP client
	// - override the distribution lookup to return a known digest (simulating Docker Engine fallback)
	oldHeadLookup := registryDigestHeadLookup
	oldDistributionLookup := registryDigestDistributionLookup

	t.Cleanup(func() {
		registryDigestHeadLookup = oldHeadLookup
		registryDigestDistributionLookup = oldDistributionLookup
	})

	registryDigestHeadLookup = func(ctx context.Context, _ command.Cli, ref string) (string, error) {
		return registryDigestForRefViaHEADWithClient(ctx, &configfile.ConfigFile{}, ref, server.Client())
	}
	registryDigestDistributionLookup = func(_ context.Context, _ command.Cli, _ string) (string, error) {
		return "sha256:from-distribution-fallback", nil
	}

	got, err := registryDigestForRef(context.Background(), nil, imageRef)
	if err != nil {
		t.Fatalf("registryDigestForRef() unexpected error: %v", err)
	}

	if got != "sha256:from-distribution-fallback" {
		t.Fatalf("registryDigestForRef() = %q, want %q", got, "sha256:from-distribution-fallback")
	}
}

func TestRegistryDigestForRefViaHEADWithClient_UsesHEAD(t *testing.T) {
	t.Parallel()

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Fatalf("unexpected method: got %s, want %s", r.Method, http.MethodHead)
		}

		if r.URL.Path != "/v2/team/app/manifests/latest" {
			t.Fatalf("unexpected path: got %s", r.URL.Path)
		}

		w.Header().Set(dockerContentDigest, "sha256:from-head")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("failed to parse test server URL: %v", err)
	}

	imageRef := parsed.Host + "/team/app:latest"

	got, err := registryDigestForRefViaHEADWithClient(context.Background(), &configfile.ConfigFile{}, imageRef, server.Client())
	if err != nil {
		t.Fatalf("registryDigestForRefViaHEADWithClient() unexpected error: %v", err)
	}

	if got != "sha256:from-head" {
		t.Fatalf("registryDigestForRefViaHEADWithClient() = %q, want %q", got, "sha256:from-head")
	}
}

func TestRegistryDigestForRefViaHEADWithClient_BearerChallenge(t *testing.T) {
	t.Parallel()

	var tokenURL string

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"registry-token"}`))
		case "/v2/team/app/manifests/latest":
			if !strings.HasPrefix(r.Header.Get("Authorization"), registryAuthBearer+" ") || r.Header.Get("Authorization") != registryAuthBearer+" registry-token" {
				w.Header().Set(wwwAuthenticateHeader, fmt.Sprintf(`Bearer realm=%q,service=%q,scope=%q`, tokenURL, "test-registry", "repository:team/app:pull"))
				w.WriteHeader(http.StatusUnauthorized)

				return
			}

			w.Header().Set(dockerContentDigest, "sha256:from-bearer")
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	tokenURL = server.URL + "/token"

	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("failed to parse test server URL: %v", err)
	}

	imageRef := parsed.Host + "/team/app:latest"

	got, err := registryDigestForRefViaHEADWithClient(context.Background(), &configfile.ConfigFile{}, imageRef, server.Client())
	if err != nil {
		t.Fatalf("registryDigestForRefViaHEADWithClient() unexpected error: %v", err)
	}

	if got != "sha256:from-bearer" {
		t.Fatalf("registryDigestForRefViaHEADWithClient() = %q, want %q", got, "sha256:from-bearer")
	}
}

func TestRegistryDigestTokenReuse(t *testing.T) {
	t.Parallel()

	var heads, tokens atomic.Int32

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			n := tokens.Add(1)
			_, _ = fmt.Fprintf(w, `{"access_token":"token%d","expires_in":300}`, n)

			return
		}

		heads.Add(1)

		if r.Header.Get("Authorization") != fmt.Sprintf("Bearer token%d", tokens.Load()) {
			w.Header().Set(wwwAuthenticateHeader, fmt.Sprintf(`Bearer realm="https://%s/token"`, r.Host))
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		w.Header().Set(dockerContentDigest, fmt.Sprintf("sha256:%d", heads.Load()))
	}))
	t.Cleanup(server.Close)

	check := func(ref, password string, wantHeads, wantTokens int32) {
		t.Helper()

		host := server.Listener.Addr().String()
		cfg := &configfile.ConfigFile{AuthConfigs: map[string]configtypes.AuthConfig{host: {Password: password}}}

		got, err := registryDigestForRefViaHEADWithClient(t.Context(), cfg, host+"/"+ref, server.Client())
		if err != nil || got != fmt.Sprintf("sha256:%d", wantHeads) || tokens.Load() != wantTokens {
			t.Fatalf("%s: digest=%q tokens=%d err=%v, want head %d and %d tokens", ref, got, tokens.Load(), err, wantHeads, wantTokens)
		}
	}

	check("app:first", "", 2, 1)
	check("app:second", "", 3, 1)
	check("other:first", "", 5, 2)
	check("app:first", "", 7, 3) // The registry rejected the cached token.
	check("app:first", "rotated", 9, 4)
	check("app:first", "rotated", 10, 4)
}

func TestRegistryDigestConcurrentTokenRefresh(t *testing.T) {
	t.Parallel()

	var tokens atomic.Int32

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			if tokens.Add(1) == 1 {
				_, _ = io.WriteString(w, `{"token":"old","issued_at":"2000-01-01T00:00:00Z","expires_in":60}`)
			} else {
				_, _ = io.WriteString(w, `{"token":"new","expires_in":300}`)
			}

			return
		}

		if r.Header.Get("Authorization") == "" {
			w.Header().Set(wwwAuthenticateHeader, fmt.Sprintf(`Bearer realm="https://%s/token"`, r.Host))
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		w.Header().Set(dockerContentDigest, r.Header.Get("Authorization"))
	}))
	t.Cleanup(server.Close)

	check := func(want string) {
		ref := server.Listener.Addr().String() + "/test/app:latest"

		got, err := registryDigestForRefViaHEADWithClient(t.Context(), nil, ref, server.Client())
		if err != nil || got != want {
			t.Errorf("digest = %q, err = %v, want %q", got, err, want)
		}
	}

	check("Bearer old")

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { check("Bearer new") })
	}

	wg.Wait()

	if n := tokens.Load(); n != 2 {
		t.Errorf("got %d token requests, want one initial request and one refresh", n)
	}
}

func TestRegistryDigestForRefViaHEADWithClient_GHCR_DocoCD_Integration(t *testing.T) {
	t.Parallel()

	requireRegistryIntegrationTestGate(t)

	const imageRef = "ghcr.io/kimdre/doco-cd:latest"

	var digestWithoutCreds string

	t.Run("without registry credentials", func(t *testing.T) {
		t.Parallel()

		digest, err := registryDigestForRefViaHEADWithClient(t.Context(), &configfile.ConfigFile{}, imageRef, http.DefaultClient)
		if err != nil {
			t.Fatalf("registryDigestForRefViaHEADWithClient() unexpected error: %v", err)
		}

		if !strings.HasPrefix(digest, "sha256:") {
			t.Fatalf("digest = %q, want sha256:*", digest)
		}

		digestWithoutCreds = digest
	})

	t.Run("with registry credentials if set", func(t *testing.T) {
		t.Parallel()

		username := strings.TrimSpace(os.Getenv("GHCR_USERNAME"))

		token := strings.TrimSpace(os.Getenv("GHCR_TOKEN"))
		if username == "" || token == "" {
			t.Skip("set GHCR_USERNAME and GHCR_TOKEN to run credentialed ghcr.io integration lookup")
		}

		cfg := &configfile.ConfigFile{
			AuthConfigs: map[string]configtypes.AuthConfig{
				"ghcr.io": {
					Username:      username,
					Password:      token,
					ServerAddress: "ghcr.io",
				},
			},
		}

		digest, err := registryDigestForRefViaHEADWithClient(t.Context(), cfg, imageRef, http.DefaultClient)
		if err != nil {
			t.Fatalf("registryDigestForRefViaHEADWithClient() unexpected error: %v", err)
		}

		if !strings.HasPrefix(digest, "sha256:") {
			t.Fatalf("digest = %q, want sha256:*", digest)
		}

		if digestWithoutCreds == "" {
			t.Fatalf("digest from unauthenticated subtest must be set")
		}
	})
}

func requireRegistryIntegrationTestGate(t *testing.T) {
	t.Helper()

	if testing.Short() {
		t.Skip("skipping registry integration tests in short mode")
	}

	if os.Getenv(registryIntegrationEnvVar) != "1" {
		t.Skipf("set %s=1 to run registry integration tests", registryIntegrationEnvVar)
	}
}

func TestNormalizeImageRef(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		ref  string
		want string
	}{
		{name: "empty stays empty", ref: "", want: ""},
		{name: "bare name gets registry and tag", ref: "nginx", want: "docker.io/library/nginx:latest"},
		{name: "tagged name gets registry", ref: "nginx:1.27", want: "docker.io/library/nginx:1.27"},
		{name: "fully qualified is stable", ref: "docker.io/library/nginx:latest", want: "docker.io/library/nginx:latest"},
		{name: "private registry is preserved", ref: "637423286173.dkr.ecr.eu-central-1.amazonaws.com/login-be:20260824-e5136680", want: "637423286173.dkr.ecr.eu-central-1.amazonaws.com/login-be:20260824-e5136680"},
		{name: "digest pin is left exact", ref: "nginx@sha256:0000000000000000000000000000000000000000000000000000000000000000", want: "docker.io/library/nginx@sha256:0000000000000000000000000000000000000000000000000000000000000000"},
		{name: "unparsable ref is returned untouched", ref: "NOT A REF", want: "NOT A REF"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := normalizeImageRef(tc.ref); got != tc.want {
				t.Fatalf("normalizeImageRef(%q) = %q, want %q", tc.ref, got, tc.want)
			}
		})
	}
}

func TestImageRefsEqual(t *testing.T) {
	t.Parallel()

	const (
		digestA = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		digestB = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	)

	tests := []struct {
		name       string
		configured string
		deployed   string
		want       bool
	}{
		{name: "identical tags", configured: "nginx:1.27", deployed: "nginx:1.27", want: true},
		{name: "familiar and fully qualified are the same image", configured: "nginx", deployed: "docker.io/library/nginx:latest", want: true},
		{name: "different tag is a change", configured: "nginx:1.28", deployed: "nginx:1.27", want: false},
		{name: "different repository is a change", configured: "nginx:1.27", deployed: "httpd:1.27", want: false},
		// Swarm pins the digest it resolved onto the deployed reference. A tag-based
		// configuration must ignore it, otherwise every tagged swarm service reads as
		// changed on every deployment.
		{name: "swarm deployed digest is ignored for a tag-based config", configured: "nginx:1.27", deployed: "nginx:1.27@" + digestA, want: true},
		{name: "swarm deployed digest is ignored, tag still compared", configured: "nginx:1.28", deployed: "nginx:1.27@" + digestA, want: false},
		// A digest-pinned configuration means the digest IS the identity.
		{name: "digest pinned config matches same digest", configured: "nginx@" + digestA, deployed: "nginx@" + digestA, want: true},
		{name: "digest pinned config matches same digest under any tag", configured: "nginx@" + digestA, deployed: "nginx:1.27@" + digestA, want: true},
		{name: "digest pinned config sees a different digest", configured: "nginx@" + digestA, deployed: "nginx@" + digestB, want: false},
		{name: "digest pinned config against an undigested deployment", configured: "nginx@" + digestA, deployed: "nginx:1.27", want: false},
		{name: "unparsable refs fall back to raw comparison", configured: "NOT A REF", deployed: "NOT A REF", want: true},
		{name: "unparsable ref against a real one", configured: "NOT A REF", deployed: "nginx:1.27", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := imageRefsEqual(tc.configured, tc.deployed); got != tc.want {
				t.Fatalf("imageRefsEqual(%q, %q) = %v, want %v", tc.configured, tc.deployed, got, tc.want)
			}
		})
	}
}

func TestDeployedServicesWithChangedImageRefs(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	expectedLookupErr := errors.New("deployed lookup failed")

	oldRefLookup := deployedServiceRefLookup

	t.Cleanup(func() {
		deployedServiceRefLookup = oldRefLookup
	})

	tests := []struct {
		name              string
		project           *types.Project
		deployedRefs      map[string]string
		deployedLookupErr error
		wantChanged       []string
		wantErr           error
	}{
		{
			name:        "nil project returns nothing",
			project:     nil,
			wantChanged: nil,
		},
		{
			name: "first deployment of a stack reports nothing",
			project: &types.Project{
				Name:     "test",
				Services: types.Services{"web": {Name: "web", Image: "nginx:1.27"}},
			},
			deployedRefs: map[string]string{},
			wantChanged:  nil,
		},
		{
			name: "tag bump names only the moved service",
			project: &types.Project{
				Name: "test",
				Services: types.Services{
					"web": {Name: "web", Image: "nginx:1.28"},
					"db":  {Name: "db", Image: "postgres:17"},
				},
			},
			deployedRefs: map[string]string{"web": "nginx:1.27", "db": "postgres:17"},
			wantChanged:  []string{"web"},
		},
		{
			name: "equivalent references do not count as a change",
			project: &types.Project{
				Name:     "test",
				Services: types.Services{"web": {Name: "web", Image: "nginx"}},
			},
			deployedRefs: map[string]string{"web": "docker.io/library/nginx:latest"},
			wantChanged:  nil,
		},
		{
			// Swarm reports `<tag>@<digest>`; a tag-based config must not read that as
			// a change, or every tagged swarm service is flagged on every deployment.
			name: "swarm digest on the deployed ref is not a change",
			project: &types.Project{
				Name: "test",
				Services: types.Services{
					"web": {Name: "web", Image: "nginx:1.27"},
					"db":  {Name: "db", Image: "postgres:17"},
				},
			},
			deployedRefs: map[string]string{
				"web": "nginx:1.27@sha256:1111111111111111111111111111111111111111111111111111111111111111",
				"db":  "postgres:17@sha256:2222222222222222222222222222222222222222222222222222222222222222",
			},
			wantChanged: nil,
		},
		{
			name: "service new to an existing stack is reported",
			project: &types.Project{
				Name: "test",
				Services: types.Services{
					"web":    {Name: "web", Image: "nginx:1.27"},
					"worker": {Name: "worker", Image: "nginx:1.27"},
				},
			},
			deployedRefs: map[string]string{"web": "nginx:1.27"},
			wantChanged:  []string{"worker"},
		},
		{
			name: "service without an image is skipped",
			project: &types.Project{
				Name: "test",
				Services: types.Services{
					"built": {Name: "built"},
					"web":   {Name: "web", Image: "nginx:1.28"},
				},
			},
			deployedRefs: map[string]string{"web": "nginx:1.27", "built": "test-built:latest"},
			wantChanged:  []string{"web"},
		},
		{
			name: "unknown deployed reference is skipped rather than guessed",
			project: &types.Project{
				Name:     "test",
				Services: types.Services{"web": {Name: "web", Image: "nginx:1.28"}},
			},
			deployedRefs: map[string]string{"web": ""},
			wantChanged:  nil,
		},
		{
			name: "lookup error is returned",
			project: &types.Project{
				Name:     "test",
				Services: types.Services{"web": {Name: "web", Image: "nginx:1.28"}},
			},
			deployedLookupErr: expectedLookupErr,
			wantErr:           expectedLookupErr,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			deployedServiceRefLookup = func(context.Context, command.Cli, bool, string, *slog.Logger) (map[string]string, error) {
				if tc.deployedLookupErr != nil {
					return nil, tc.deployedLookupErr
				}

				return tc.deployedRefs, nil
			}

			changed, err := DeployedServicesWithChangedImageRefs(ctx, nil, false, tc.project, logger)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected error %v, got %v", tc.wantErr, err)
			}

			if !slices.Equal(changed, tc.wantChanged) {
				t.Fatalf("changed = %v, want %v", changed, tc.wantChanged)
			}
		})
	}
}
