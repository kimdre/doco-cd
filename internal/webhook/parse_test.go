package webhook

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

const (
	webhookPath       = "/v1/webhook"
	testSecret        = "secret"
	githubPayloadFile = "testdata/github_payload.json"
	giteaPayloadFile  = "testdata/gitea_payload.json"
	gitlabPayloadFile = "testdata/gitlab_payload.json"
	ociPayloadFile    = "testdata/oci_payload.json"
)

func TestParse(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		filePath      string
		expectedError error
	}{
		{"Github Push Payload", githubPayloadFile, nil},
		{"Gitea Push Payload", giteaPayloadFile, nil},
		{"Gitlab Push Payload", gitlabPayloadFile, nil},
		{"OCI Artifact Payload", ociPayloadFile, nil},
		{"Invalid Signature", githubPayloadFile, ErrHMACVerificationFailed},
		{"Missing Signature", githubPayloadFile, ErrMissingSecurityHeader},
		{"Invalid Gitlab Token", gitlabPayloadFile, ErrGitlabTokenVerificationFailed},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			payload, err := os.ReadFile(tc.filePath)
			if err != nil {
				t.Fatal(err)
			}

			minifiedPayload := new(bytes.Buffer)

			err = json.Compact(minifiedPayload, payload)
			if err != nil {
				t.Fatal(err)
			}

			r := httptest.NewRequest(http.MethodPost, webhookPath, bytes.NewReader(payload))

			if tc.expectedError == nil {
				switch tc.name {
				case "Github Push Payload":
					r.Header.Set(ScmProviderSecurityHeaders[Github], "sha256="+GenerateHMAC(payload, testSecret))
				case "Gitea Push Payload":
					r.Header.Set(ScmProviderSecurityHeaders[Gitea], GenerateHMAC(payload, testSecret))
				case "Gitlab Push Payload":
					r.Header.Set(ScmProviderSecurityHeaders[Gitlab], testSecret)
				case "OCI Artifact Payload":
					r.Header.Set(ScmProviderSecurityHeaders[OCIRegistry], "sha256="+GenerateHMAC(payload, testSecret))
				}
			} else {
				switch {
				case errors.Is(tc.expectedError, ErrHMACVerificationFailed):
					r.Header.Set(ScmProviderSecurityHeaders[Github], "sha256=invalid")
				case errors.Is(tc.expectedError, ErrMissingSecurityHeader):
					// do nothing
				case errors.Is(tc.expectedError, ErrGitlabTokenVerificationFailed):
					r.Header.Set(ScmProviderSecurityHeaders[Gitlab], "invalid")
				}
			}

			_, p, err := Parse(r, testSecret, nil)
			if tc.expectedError == nil {
				if err != nil {
					t.Fatalf("expected no error, got %v", err)
				}

				if p.FullName != "kimdre/doco-cd" {
					if tc.name == "OCI Artifact Payload" {
						if p.Source != PayloadSourceOCI {
							t.Errorf("expected source to be oci, got %s", p.Source)
						}

						if p.Artifact == "" || p.Digest == "" {
							t.Errorf("expected OCI payload to include artifact and digest")
						}
					} else {
						t.Errorf("expected repository name to be kimdre/doco-cd, got %s", p.FullName)
					}
				}
			} else if !errors.Is(err, tc.expectedError) {
				t.Errorf("expected error to be %v, got %v", tc.expectedError, err)
			}
		})
	}
}

func TestParseOCIRequiresSourceField(t *testing.T) {
	t.Parallel()

	payload := []byte(`{"digest":"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","artifact":"ghcr.io/example/platform-config:main"}`)
	r := httptest.NewRequest(http.MethodPost, webhookPath, bytes.NewReader(payload))
	r.Header.Set(ScmProviderSecurityHeaders[OCIRegistry], "sha256="+GenerateHMAC(payload, testSecret))

	_, _, err := Parse(r, testSecret, nil)
	if !errors.Is(err, ErrParsingPayload) {
		t.Fatalf("expected %v, got %v", ErrParsingPayload, err)
	}
}

func TestParseOCIDerivesRepositoryAndRefFromArtifact(t *testing.T) {
	t.Parallel()

	payload := []byte(`{"source":"oci","digest":"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","artifact":"ghcr.io/example/platform-config:main"}`)
	r := httptest.NewRequest(http.MethodPost, webhookPath, bytes.NewReader(payload))
	r.Header.Set(ScmProviderSecurityHeaders[OCIRegistry], "sha256="+GenerateHMAC(payload, testSecret))

	_, p, err := Parse(r, testSecret, nil)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if p.Ref != "main" {
		t.Fatalf("expected ref main, got %q", p.Ref)
	}

	if p.FullName != "example/platform-config" {
		t.Fatalf("expected full name example/platform-config, got %q", p.FullName)
	}
}
