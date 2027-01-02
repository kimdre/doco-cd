package scalewaysecretmanager

import (
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	secret "github.com/scaleway/scaleway-sdk-go/api/secret/v1beta1"
	"github.com/scaleway/scaleway-sdk-go/scw"

	secrettypes "github.com/kimdre/doco-cd/internal/secretprovider/types"
)

const testProjectID = "11111111-1111-1111-1111-111111111111"

type fakeSecretClient struct {
	// byPathReq holds the last AccessSecretVersionByPath request.
	byPathReq *secret.AccessSecretVersionByPathRequest
	// projectID holds the project filter of the last ListSecrets request.
	projectID string

	// secrets is returned by ListSecrets. The ID of each secret is also its value.
	secrets []*secret.Secret

	listErr   error
	accessErr error
}

func (f *fakeSecretClient) AccessSecretVersion(req *secret.AccessSecretVersionRequest, _ ...scw.RequestOption) (*secret.AccessSecretVersionResponse, error) {
	return &secret.AccessSecretVersionResponse{Data: []byte(req.SecretID)}, f.accessErr
}

func (f *fakeSecretClient) AccessSecretVersionByPath(req *secret.AccessSecretVersionByPathRequest, _ ...scw.RequestOption) (*secret.AccessSecretVersionResponse, error) {
	f.byPathReq = req

	return &secret.AccessSecretVersionResponse{Data: []byte("value")}, f.accessErr
}

func (f *fakeSecretClient) ListSecrets(req *secret.ListSecretsRequest, _ ...scw.RequestOption) (*secret.ListSecretsResponse, error) {
	f.projectID = *req.ProjectID

	// Like the API, return only the secrets of the exact path when the filter is set.
	secrets := slices.Clone(f.secrets)
	if req.Path != nil {
		secrets = slices.DeleteFunc(secrets, func(s *secret.Secret) bool { return s.Path != *req.Path })
	}

	return &secret.ListSecretsResponse{Secrets: secrets}, f.listErr
}

func TestParseSecretReference(t *testing.T) {
	for _, test := range []struct {
		ref, path, name, revision string
	}{
		{ref: "token", path: "/", name: "token", revision: latestEnabled},
		{ref: "/token:latest", path: "/", name: "token", revision: "latest"},
		{ref: "/app/db/password:3", path: "/app/db", name: "password", revision: "3"},
		{ref: "app/token", path: "/app", name: "token", revision: latestEnabled},
	} {
		path, name, revision, err := parseSecretReference(test.ref)
		if err != nil {
			t.Fatalf("parseSecretReference(%q) error = %v", test.ref, err)
		}

		if path != test.path || name != test.name || revision != test.revision {
			t.Fatalf("parseSecretReference(%q) = %q, %q, %q, want %q, %q, %q",
				test.ref, path, name, revision, test.path, test.name, test.revision)
		}
	}

	for _, ref := range []string{"", "/app/", "token:", "token:newest", "token:1/../2", "token:1:2"} {
		if _, _, _, err := parseSecretReference(ref); !errors.Is(err, ErrInvalidSecretReference) {
			t.Fatalf("parseSecretReference(%q) error = %v, want ErrInvalidSecretReference", ref, err)
		}
	}
}

func TestValueProviderGetSecret(t *testing.T) {
	client := &fakeSecretClient{}
	provider := &ValueProvider{client: client}

	got, err := provider.GetSecret(t.Context(), "/app/token:2")
	if err != nil {
		t.Fatalf("GetSecret() error = %v", err)
	}

	if got != "value" {
		t.Fatalf("GetSecret() = %q, want %q", got, "value")
	}

	want := secret.AccessSecretVersionByPathRequest{SecretPath: "/app", SecretName: "token", Revision: "2"}
	if *client.byPathReq != want {
		t.Fatalf("request = %+v, want %+v", *client.byPathReq, want)
	}

	client.accessErr = errors.New("access failed")

	if _, err := provider.GetSecret(t.Context(), "/app/token"); !errors.Is(err, client.accessErr) || !strings.Contains(err.Error(), `"/app/token"`) {
		t.Fatalf("GetSecret() error = %v, want access error that names the reference", err)
	}
}

func TestValueProviderGetSecretsByPath(t *testing.T) {
	secrets := []*secret.Secret{
		{ID: "one", Path: "/app", Name: "token"},
		{ID: "two", Path: "/app/db", Name: "password"},
		{ID: "three", Path: "/application", Name: "token"},
		{ID: "four", Path: "/", Name: "root"},
	}

	for _, test := range []struct {
		name      string
		path      string
		recursive bool
		want      map[string]string
	}{
		{name: "folder", path: "app", want: map[string]string{"token": "one"}},
		{name: "folder recursive", path: "/app/", recursive: true, want: map[string]string{"token": "one", "db/password": "two"}},
		{name: "root", path: "/", want: map[string]string{"root": "four"}},
		{name: "root recursive", path: "/", recursive: true, want: map[string]string{"app/token": "one", "app/db/password": "two", "application/token": "three", "root": "four"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeSecretClient{secrets: secrets}
			provider := &ValueProvider{client: client, projectID: testProjectID}

			got, err := provider.GetSecretsByPath(t.Context(), test.path, test.recursive)
			if err != nil {
				t.Fatalf("GetSecretsByPath() error = %v", err)
			}

			if !maps.Equal(got, test.want) {
				t.Fatalf("GetSecretsByPath() = %v, want %v", got, test.want)
			}

			if client.projectID != testProjectID {
				t.Fatalf("project filter = %q, want %q", client.projectID, testProjectID)
			}
		})
	}
}

func TestValueProviderGetSecretsByPathPropagatesErrors(t *testing.T) {
	listErr := errors.New("list failed")

	if _, err := (&ValueProvider{client: &fakeSecretClient{listErr: listErr}}).GetSecretsByPath(t.Context(), "/", false); !errors.Is(err, listErr) {
		t.Fatalf("GetSecretsByPath() error = %v, want list error", err)
	}

	accessErr := errors.New("access failed")
	client := &fakeSecretClient{secrets: []*secret.Secret{{ID: "one", Path: "/app", Name: "token"}}, accessErr: accessErr}

	if _, err := (&ValueProvider{client: client}).GetSecretsByPath(t.Context(), "/app", false); !errors.Is(err, accessErr) || !strings.Contains(err.Error(), `"/app/token"`) {
		t.Fatalf("GetSecretsByPath() error = %v, want access error that names the secret", err)
	}
}

func TestValueProviderGetSecretsByPathSkipsSecretsWithoutEnabledRevision(t *testing.T) {
	client := &fakeSecretClient{
		secrets:   []*secret.Secret{{ID: "one", Path: "/", Name: "token"}},
		accessErr: &scw.ResourceNotFoundError{Resource: "secret_version"},
	}

	got, err := (&ValueProvider{client: client}).GetSecretsByPath(t.Context(), "/", false)
	if err != nil || len(got) != 0 {
		t.Fatalf("GetSecretsByPath() = %v, %v, want no secrets and no error", got, err)
	}
}

// The retry wrapper matches keywords such as "timeout" in error text, so permanent errors that
// contain a secret name like "http-timeout" need the ErrNotRetryable marker.
func TestValueProviderMarksPermanentErrors(t *testing.T) {
	for _, test := range []struct {
		name      string
		err       error
		permanent bool
	}{
		{name: "invalid arguments", err: &scw.InvalidArgumentsError{}, permanent: true},
		{name: "denied authentication", err: &scw.DeniedAuthenticationError{}, permanent: true},
		{name: "permissions denied", err: &scw.PermissionsDeniedError{}, permanent: true},
		{name: "not found", err: &scw.ResourceNotFoundError{}, permanent: true},
		{name: "locked", err: &scw.ResourceLockedError{}, permanent: true},
		{name: "expired", err: &scw.ResourceExpiredError{}, permanent: true},
		{name: "disabled revision", err: &scw.PreconditionFailedError{}, permanent: true},
		{name: "rate limit", err: &scw.ResponseError{StatusCode: http.StatusTooManyRequests}},
		{name: "service unavailable", err: &scw.ResponseError{StatusCode: http.StatusServiceUnavailable}},
		{name: "network error", err: &url.Error{Op: "Get", URL: "https://api.scaleway.com", Err: errors.New("connection refused")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			check := func(call string, err error) {
				t.Helper()

				if !errors.Is(err, test.err) {
					t.Fatalf("%s error = %v, want %v", call, err, test.err)
				}

				if got := errors.Is(err, secrettypes.ErrNotRetryable); got != test.permanent {
					t.Fatalf("%s error = %v, marked as not retryable = %t, want %t", call, err, got, test.permanent)
				}
			}

			secrets := []*secret.Secret{{ID: "one", Path: "/app", Name: "http-timeout"}}
			provider := &ValueProvider{client: &fakeSecretClient{secrets: secrets, accessErr: test.err}}

			_, err := provider.GetSecret(t.Context(), "/app/http-timeout")
			check("GetSecret()", err)

			// A secret that is not found is skipped here, see TestValueProviderGetSecretsByPathSkipsSecretsWithoutEnabledRevision.
			if _, notFound := errors.AsType[*scw.ResourceNotFoundError](test.err); !notFound {
				_, err = provider.GetSecretsByPath(t.Context(), "/app", false)
				check("GetSecretsByPath() access", err)
			}

			provider = &ValueProvider{client: &fakeSecretClient{listErr: test.err}}

			_, err = provider.GetSecretsByPath(t.Context(), "/app/timeout", false)
			check("GetSecretsByPath() list", err)
		})
	}

	_, err := (&ValueProvider{}).GetSecret(t.Context(), "/app/http-timeout:newest")
	if !errors.Is(err, ErrInvalidSecretReference) || !errors.Is(err, secrettypes.ErrNotRetryable) {
		t.Fatalf("GetSecret() error = %v, want ErrInvalidSecretReference that is not retryable", err)
	}
}
