package openbao

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/avast/retry-go/v5"
	"github.com/moby/moby/api/pkg/stdcopy"

	secrettypes "github.com/kimdre/doco-cd/internal/secretprovider/types"
	"github.com/kimdre/doco-cd/internal/test"
)

var rootCredentials = struct {
	username string
	password string
}{
	username: "root",
	password: "root123",
}

var testCredentials = struct {
	username string
	password string
}{
	username: "test",
	password: "test123",
}

// setupOpenBaoContainers sets up the OpenBao test containers and returns the site URL, the root
// access token and the multi-issuer PKI fixture.
func setupOpenBaoContainers(t *testing.T) (siteUrl, accessToken string, multiIssuer multiIssuerPKIFixture) {
	t.Helper()
	t.Log("starting OpenBao test container")

	ctx := context.Background()

	stack := test.ComposeUp(ctx, t, test.WithFile(filepath.Join("testdata", "openbao.compose.yml")))

	// Get the randomized host port mapped to Vault's default port 8200
	mappedPort := stack.MappedPort(ctx, t, "vault", "8200")

	// Initialize Vault
	exitStatus, output := stack.Exec(ctx, t, "vault", []string{"vault", "operator", "init", "-key-shares=1", "-key-threshold=1", "-format=json"})
	if exitStatus != 0 {
		t.Fatalf("vault init command failed with exit code %d", exitStatus)
	}

	var stdout, stderr bytes.Buffer

	_, err := stdcopy.StdCopy(&stdout, &stderr, output)
	if err != nil {
		t.Fatalf("failed to demultiplex vault init output: %v", err)
	}

	type InitOutput struct {
		RootToken  string   `json:"root_token"`
		UnsealKeys []string `json:"unseal_keys_b64"`
	}

	var initData InitOutput

	err = json.Unmarshal(stdout.Bytes(), &initData)
	if err != nil {
		t.Fatalf("failed to unmarshal vault init output: %v", err)
	}

	// Unseal Vault
	exitStatus, _ = stack.Exec(ctx, t, "vault", []string{"vault", "operator", "unseal", initData.UnsealKeys[0]})
	if exitStatus != 0 {
		t.Fatalf("failed to unseal vault (exit code %d)", exitStatus)
	}

	// Login to Vault
	exitStatus, _ = stack.Exec(ctx, t, "vault", []string{"vault", "login", initData.RootToken})
	if exitStatus != 0 {
		t.Fatalf("failed to login to vault (exit code %d)", exitStatus)
	}

	// Enable KV secrets engine at "rootSecret/" in root namespace
	exitStatus, _ = stack.Exec(ctx, t, "vault", []string{"vault", "secrets", "enable", "-path=rootSecret", "kv-v2"})
	if exitStatus != 0 {
		t.Fatalf("failed to enable kv secrets engine (exit code %d)", exitStatus)
	}

	// Enable PKI secrets engine at "pki/"
	exitStatus, _ = stack.Exec(ctx, t, "vault", []string{"vault", "secrets", "enable", "-path=pki", "pki"})
	if exitStatus != 0 {
		t.Fatalf("failed to enable pki secrets engine (exit code %d)", exitStatus)
	}

	// Create root CA
	exitStatus, _ = stack.Exec(ctx, t, "vault", []string{"vault", "write", "pki/root/generate/internal", "common_name=example.com", "ttl=8760h"})
	if exitStatus != 0 {
		t.Fatalf("failed to create root CA (exit code %d)", exitStatus)
	}

	// Create a role to issue certificates
	exitStatus, _ = stack.Exec(ctx, t, "vault", []string{"vault", "write", "pki/roles/example-dot-com", "allowed_domains=example.com", "allow_subdomains=true", "max_ttl=72h"})
	if exitStatus != 0 {
		t.Fatalf("failed to create pki role (exit code %d)", exitStatus)
	}

	// A short-lived role lets rotation tests exercise a certificate that falls within the
	// default 72-hour CERT_ROTATION_THRESHOLD.
	exitStatus, _ = stack.Exec(ctx, t, "vault", []string{"vault", "write", "pki/roles/rotation-test", "allowed_domains=example.com", "allow_subdomains=true", "ttl=1h", "max_ttl=1h"})
	if exitStatus != 0 {
		t.Fatalf("failed to create short-lived pki role (exit code %d)", exitStatus)
	}

	// Issue a test certificate
	exitStatus, _ = stack.Exec(ctx, t, "vault", []string{"vault", "write", "pki/issue/example-dot-com", "common_name=test.example.com", "ttl=24h"})
	if exitStatus != 0 {
		t.Fatalf("failed to issue test certificate (exit code %d)", exitStatus)
	}

	// Add test secrets to root namespace
	exitStatus, _ = stack.Exec(ctx, t, "vault", []string{"vault", "kv", "put", "rootSecret/creds", "password=" + rootCredentials.password, "username=" + rootCredentials.username})
	if exitStatus != 0 {
		t.Fatalf("failed to add test secret (exit code %d)", exitStatus)
	}

	// Create additional namespace "test"
	exitStatus, _ = stack.Exec(ctx, t, "vault", []string{"vault", "namespace", "create", "test"})
	if exitStatus != 0 {
		t.Fatalf("failed to create namespace (exit code %d)", exitStatus)
	}

	// Enable KV secrets engine at "testSecret/" in "test" namespace
	exitStatus, _ = stack.Exec(ctx, t, "vault", []string{"vault", "secrets", "enable", "-namespace=test", "-path=testSecret", "kv-v2"})
	if exitStatus != 0 {
		t.Fatalf("failed to enable kv secrets engine in namespace (exit code %d)", exitStatus)
	}

	// The new namespace mount may not serve writes yet. Exit 2 indicates a remote error.
	err = retry.New(retry.Context(t.Context()), retry.Attempts(5), retry.Delay(250*time.Millisecond)).Do(func() error {
		code, result := stack.Exec(ctx, t, "vault", []string{"vault", "kv", "put", "-namespace=test", "testSecret/creds", "password=" + testCredentials.password, "username=" + testCredentials.username})
		if code == 0 {
			return nil
		}

		var diagnostic bytes.Buffer
		if _, copyErr := stdcopy.StdCopy(io.Discard, &diagnostic, result); copyErr != nil {
			return retry.Unrecoverable(copyErr)
		}

		writeErr := fmt.Errorf("vault kv put exited %d: %s", code, diagnostic.String())
		if code != 2 {
			return retry.Unrecoverable(writeErr)
		}

		return writeErr
	})
	if err != nil {
		t.Fatalf("failed to add test secret to namespace: %v", err)
	}

	multiIssuer = setupMultiIssuerPKIMount(ctx, t, stack)

	t.Logf("OpenBao container setup complete")

	return "http://localhost:" + mappedPort, initData.RootToken, multiIssuer
}

// multiIssuerPKIFixture describes the "pki-multi" mount: its certificate for multiIssuerCommonName
// was signed by SigningCA, after which DefaultCA was added and made the mount's default issuer.
// RestrictedToken may only list the mount's certificates, like a least-privilege doco-cd token.
type multiIssuerPKIFixture struct {
	SigningCA       string
	DefaultCA       string
	RestrictedToken string
}

const multiIssuerCommonName = "multi.example.com"

func setupMultiIssuerPKIMount(ctx context.Context, t *testing.T, stack *test.ComposeStack) multiIssuerPKIFixture {
	t.Helper()

	execVault(ctx, t, stack, "vault", "secrets", "enable", "-path=pki-multi", "pki")

	var signing, defaultIssuer struct {
		Data struct {
			Certificate string `json:"certificate"`
		} `json:"data"`
	}

	execVaultJSON(ctx, t, stack, &signing, "vault", "write", "-format=json", "pki-multi/root/generate/internal",
		"common_name=signing-ca.example.com", "issuer_name=signing", "ttl=8760h")

	execVault(ctx, t, stack, "vault", "write", "pki-multi/roles/multi",
		"allowed_domains=example.com", "allow_subdomains=true", "max_ttl=72h", "issuer_ref=signing")
	execVault(ctx, t, stack, "vault", "write", "pki-multi/issue/multi", "common_name="+multiIssuerCommonName, "ttl=24h")

	execVaultJSON(ctx, t, stack, &defaultIssuer, "vault", "write", "-format=json", "pki-multi/root/generate/internal",
		"common_name=default-ca.example.com", "issuer_name=fallback", "ttl=8760h")
	execVault(ctx, t, stack, "vault", "write", "pki-multi/config/issuers", "default=fallback")

	execVault(ctx, t, stack, "vault", "write", "sys/policies/acl/pki-multi-reader",
		`policy=path "pki-multi/certs/detailed" { capabilities = ["list"] }`)

	var token struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}

	execVaultJSON(ctx, t, stack, &token, "vault", "token", "create", "-policy=pki-multi-reader", "-format=json")

	return multiIssuerPKIFixture{
		SigningCA:       signing.Data.Certificate,
		DefaultCA:       defaultIssuer.Data.Certificate,
		RestrictedToken: token.Auth.ClientToken,
	}
}

// execVault runs cmd in the OpenBao container and returns its stdout, failing the test when the
// command exits with a non-zero status.
func execVault(ctx context.Context, t *testing.T, stack *test.ComposeStack, cmd ...string) []byte {
	t.Helper()

	exitStatus, output := stack.Exec(ctx, t, "vault", cmd)

	var stdout, stderr bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdout, &stderr, output); err != nil {
		t.Fatalf("failed to demultiplex output of %v: %v", cmd, err)
	}

	if exitStatus != 0 {
		t.Fatalf("%v failed with exit code %d: %s", cmd, exitStatus, stderr.String())
	}

	return stdout.Bytes()
}

// execVaultJSON runs cmd in the OpenBao container and decodes its JSON stdout into out.
func execVaultJSON(ctx context.Context, t *testing.T, stack *test.ComposeStack, out any, cmd ...string) {
	t.Helper()

	if err := json.Unmarshal(execVault(ctx, t, stack, cmd...), out); err != nil {
		t.Fatalf("failed to decode JSON output of %v: %v", cmd, err)
	}
}

func TestProvider_OpenBao(t *testing.T) {
	siteUrl, accessToken, multiIssuer := setupOpenBaoContainers(t)

	provider, err := NewProvider(t.Context(), siteUrl, accessToken)
	if err != nil {
		t.Fatalf("Failed to create provider: %v", err)
	}

	t.Run("GetSecret", func(t *testing.T) {
		testCases := []struct {
			name      string
			secretRef string
			expectErr bool
		}{
			{
				name:      "Valid KV secret reference in default namespace",
				secretRef: "kv:rootSecret:creds:password", // #nosec G101
				expectErr: false,
			},
			{
				name:      "Valid KV secret reference in root namespace with slash",
				secretRef: "kv:/:rootSecret:creds:password", // #nosec G101
				expectErr: false,
			},
			{
				name:      "Valid KV secret reference in root namespace",
				secretRef: "kv:root:rootSecret:creds:password", // #nosec G101
				expectErr: false,
			},
			{
				name:      "Valid KV secret reference in test namespace",
				secretRef: "kv:test:testSecret:creds:password", // #nosec G101
				expectErr: false,
			},
			{
				name:      "Invalid secret reference missing parts",
				secretRef: "kv:rootSecret:creds", // #nosec G101
				expectErr: true,
			},
			{
				name:      "Non-existent secret",
				secretRef: "kv:rootSecret:invalid:password",
				expectErr: true,
			},
			{
				name:      "Non-existent namespace",
				secretRef: "kv:invalid:rootSecret:creds:password", // #nosec G101
				expectErr: true,
			},
			{
				name:      "Valid PKI cert reference",
				secretRef: "pki:pki:test.example.com", // #nosec G101
				expectErr: false,
			},
			{
				name:      "Invalid reference format",
				secretRef: "pki:pki",
				expectErr: true,
			},
			{
				name:      "Non-existent PKI cert",
				secretRef: "pki:pki:nonexistent.example.com", // #nosec G101
				expectErr: true,
			},
			{
				name:      "Valid PKI role (issue) reference",
				secretRef: "pki-role:pki:example-dot-com:issued.example.com", // #nosec G101
				expectErr: false,
			},
			{
				name:      "Invalid PKI role reference format",
				secretRef: "pki-role:pki:example-dot-com", // #nosec G101
				expectErr: true,
			},
			{
				name:      "Non-existent PKI role",
				secretRef: "pki-role:pki:nonexistent-role:issued.example.com", // #nosec G101
				expectErr: true,
			},
			{
				name:      "Invalid engine type",
				secretRef: "invalid:creds:password", // #nosec G101
				expectErr: true,
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				secret, err := provider.GetSecret(t.Context(), tc.secretRef)
				if tc.expectErr && err == nil {
					t.Errorf("Expected error but got none")
				}

				if !tc.expectErr && err != nil {
					t.Errorf("Did not expect error but got: %v", err)
				}

				if !tc.expectErr && secret == "" {
					t.Errorf("Expected a secret value but got empty string")
				}
			})
		}
	})

	t.Run("ResolveSecretReferences", func(t *testing.T) {
		testCases := []struct {
			name             string
			secretsToResolve map[string]string
			expectedResolved secrettypes.ResolvedSecrets
		}{
			{
				name: "Single secret from default namespace",
				secretsToResolve: map[string]string{
					"ROOT_PASSWORD": "kv:rootSecret:creds:password", // #nosec G101
				},
				expectedResolved: secrettypes.ResolvedSecrets{
					"ROOT_PASSWORD": rootCredentials.password,
				},
			},
			{
				name: "Multiple secrets from root namespace",
				secretsToResolve: map[string]string{
					"ROOT_PASSWORD": "kv:root:rootSecret:creds:password", // #nosec G101
					"ROOT_USERNAME": "kv:root:rootSecret:creds:username", // #nosec G101
				},
				expectedResolved: secrettypes.ResolvedSecrets{
					"ROOT_PASSWORD": rootCredentials.password,
					"ROOT_USERNAME": rootCredentials.username,
				},
			},
			{
				name: "Multiple secrets from test namespace",
				secretsToResolve: map[string]string{
					"TEST_PASSWORD": "kv:test:testSecret:creds:password", // #nosec G101
					"TEST_USERNAME": "kv:test:testSecret:creds:username", // #nosec G101
				},
				expectedResolved: secrettypes.ResolvedSecrets{
					"TEST_PASSWORD": testCredentials.password,
					"TEST_USERNAME": testCredentials.username,
				},
			},
			{
				name: "Multiple secrets from root and test namespace",
				secretsToResolve: map[string]string{
					"ROOT_PASSWORD": "kv:root:rootSecret:creds:password", // #nosec G101
					"TEST_PASSWORD": "kv:test:testSecret:creds:password", // #nosec G101
				},
				expectedResolved: secrettypes.ResolvedSecrets{
					"ROOT_PASSWORD": rootCredentials.password,
					"TEST_PASSWORD": testCredentials.password,
				},
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				resolved, err := provider.ResolveSecretReferences(t.Context(), tc.secretsToResolve)
				if err != nil {
					t.Fatalf("Failed to resolve secrets: %v", err)
				}

				for key, expectedValue := range tc.expectedResolved {
					if resolved[key] != expectedValue {
						t.Errorf("For key %s, expected value %s but got %s", key, expectedValue, resolved[key])
					}
				}
			})
		}
	})

	t.Run("ResolveCertificate", func(t *testing.T) {
		certRef := "pki:pki:test.example.com"

		cert, err := provider.GetSecret(t.Context(), certRef)
		if err != nil {
			t.Fatalf("Failed to get certificate: %v", err)
		}

		if cert == "" {
			t.Errorf("Expected a certificate value but got empty string")
		}

		// Check if the value looks like a PEM encoded certificate
		if !bytes.Contains([]byte(cert), []byte("-----BEGIN CERTIFICATE-----")) {
			t.Errorf("Expected PEM encoded certificate but got: %s", cert)
		}
	})

	t.Run("ResolvePKIRoleCertAndKey", func(t *testing.T) {
		resolved, err := provider.ResolveSecretReferences(t.Context(), map[string]string{
			"CERT": "pki-role:pki:example-dot-com:rotated.example.com", // #nosec G101
		})
		if err != nil {
			t.Fatalf("Failed to resolve pki-role reference: %v", err)
		}

		cert, ok := resolved["CERT"]
		if !ok || cert == "" {
			t.Fatalf("Expected a certificate value for CERT but got: %q", cert)
		}

		if !bytes.Contains([]byte(cert), []byte("-----BEGIN CERTIFICATE-----")) {
			t.Errorf("Expected PEM encoded certificate but got: %s", cert)
		}

		key, ok := resolved["CERT_KEY"]
		if !ok || key == "" {
			t.Fatalf("Expected a private key value for CERT_KEY but got: %q", key)
		}

		if !bytes.Contains([]byte(key), []byte("PRIVATE KEY-----")) {
			t.Errorf("Expected PEM encoded private key but got: %s", key)
		}
	})

	t.Run("PKIRoleIssuesFreshCertOnEachResolve", func(t *testing.T) {
		ref := "pki-role:pki:example-dot-com:renew.example.com" // #nosec G101

		first, err := provider.ResolveSecretReferences(t.Context(), map[string]string{"CERT": ref})
		if err != nil {
			t.Fatalf("Failed to resolve first certificate: %v", err)
		}

		second, err := provider.ResolveSecretReferences(t.Context(), map[string]string{"CERT": ref})
		if err != nil {
			t.Fatalf("Failed to resolve second certificate: %v", err)
		}

		firstCert := validateIssuedCertificatePair(t, first, "first")
		secondCert := validateIssuedCertificatePair(t, second, "second")

		if firstCert.SerialNumber.Cmp(secondCert.SerialNumber) == 0 {
			t.Errorf("Expected each pki-role resolution to issue a certificate with a distinct serial number, got %s", firstCert.SerialNumber)
		}
	})

	t.Run("PKIRoleShortLivedCertificateRequiresRotation", func(t *testing.T) {
		resolved, err := provider.ResolveSecretReferences(t.Context(), map[string]string{
			"CERT": "pki-role:pki:rotation-test:rotation.example.com", // #nosec G101
		})
		if err != nil {
			t.Fatalf("Failed to resolve short-lived pki-role certificate: %v", err)
		}

		cert := validateIssuedCertificatePair(t, resolved, "short-lived")

		rotationDeadline := time.Now().Add(72 * time.Hour)
		if cert.NotAfter.After(rotationDeadline) {
			t.Fatalf("Expected certificate expiring at %s to require rotation before the default 72h threshold deadline %s", cert.NotAfter, rotationDeadline)
		}
	})

	t.Run("PKIFullChain", func(t *testing.T) {
		certRef := "pki:pki:test.example.com" // #nosec G101

		resolved, err := provider.ResolveSecretReferences(t.Context(), map[string]string{"CERT": certRef})
		if err != nil {
			t.Fatalf("Failed to resolve pki reference: %v", err)
		}

		leaf, fullChain := resolved["CERT"], resolved["CERT_FULL"]

		if got := countPEMCertificates(t, leaf); got != 1 {
			t.Errorf("Expected the certificate entry to hold the leaf only, got %d certificates", got)
		}

		if got := countPEMCertificates(t, fullChain); got < 2 {
			t.Errorf("Expected CERT_FULL to contain the leaf and at least one CA certificate, got %d", got)
		}

		if !strings.HasPrefix(fullChain, strings.TrimSpace(leaf)) {
			t.Error("Expected CERT_FULL to start with the leaf certificate")
		}

		// A pki reference has no private key companion.
		if _, exists := resolved["CERT_KEY"]; exists {
			t.Error("Expected no CERT_KEY entry for a read-only pki reference")
		}
	})

	t.Run("PKIRoleFullChain", func(t *testing.T) {
		resolved, err := provider.ResolveSecretReferences(t.Context(), map[string]string{
			"CERT": "pki-role:pki:example-dot-com:fullchain.example.com", // #nosec G101
		})
		if err != nil {
			t.Fatalf("Failed to resolve pki-role reference: %v", err)
		}

		// The certificate entry stays leaf-only so the private key still pairs with it and cert
		// rotation labels keep reading the leaf's expiry and serial.
		validateIssuedCertificatePair(t, resolved, "full chain")

		if got := countPEMCertificates(t, resolved["CERT"]); got != 1 {
			t.Errorf("Expected the certificate entry to hold the leaf only, got %d certificates", got)
		}

		fullChain := resolved["CERT_FULL"]
		if got := countPEMCertificates(t, fullChain); got < 2 {
			t.Errorf("Expected CERT_FULL to contain the leaf and at least one CA certificate, got %d", got)
		}

		if !strings.HasPrefix(fullChain, strings.TrimSpace(resolved["CERT"])) {
			t.Error("Expected CERT_FULL to start with the leaf certificate")
		}

		if got := countPEMCertificates(t, resolved["CERT_KEY"]); got != 0 {
			t.Errorf("Expected the private key entry to hold no certificates, got %d", got)
		}
	})

	t.Run("PKIFullChainOfNonDefaultIssuerWithRestrictedToken", func(t *testing.T) {
		restricted, err := NewProvider(t.Context(), siteUrl, multiIssuer.RestrictedToken)
		if err != nil {
			t.Fatalf("Failed to create provider with restricted token: %v", err)
		}

		// The token must not be able to read the authenticated issuer endpoint, otherwise this
		// test wouldn't cover least-privilege tokens.
		if _, err := restricted.Client.Logical().ReadWithContext(t.Context(), "pki-multi/issuer/signing"); err == nil {
			t.Fatal("Expected the restricted token to be denied reading pki-multi/issuer/signing")
		}

		resolved, err := restricted.ResolveSecretReferences(t.Context(), map[string]string{
			"CERT": "pki:pki-multi:" + multiIssuerCommonName, // #nosec G101
		})
		if err != nil {
			t.Fatalf("Failed to resolve pki reference with restricted token: %v", err)
		}

		if want := pemBundle(resolved["CERT"], multiIssuer.SigningCA); resolved["CERT_FULL"] != want {
			t.Errorf("Expected CERT_FULL to hold the leaf followed by the signing (non-default) issuer\nwant %q\ngot  %q", want, resolved["CERT_FULL"])
		}

		if strings.Contains(resolved["CERT_FULL"], strings.TrimSpace(multiIssuer.DefaultCA)) {
			t.Error("Expected CERT_FULL not to contain the mount's default issuer, which did not sign the certificate")
		}
	})

	t.Run("DeploymentHasRevokedCertificate", func(t *testing.T) {
		ref := "pki-role:pki:example-dot-com:revoked.example.com" // #nosec G101

		resolved, err := provider.ResolveSecretReferences(t.Context(), map[string]string{"CERT": ref})
		if err != nil {
			t.Fatalf("Failed to resolve certificate for revocation test: %v", err)
		}

		cert := validateIssuedCertificatePair(t, resolved, "revoked")

		certStateJSON, err := json.Marshal([]deployedCertState{{
			Ref:    ref,
			Serial: hex.EncodeToString(cert.SerialNumber.Bytes()),
		}})
		if err != nil {
			t.Fatalf("Failed to marshal cert state: %v", err)
		}

		revoked, err := provider.DeploymentHasRevokedCertificate(t.Context(), string(certStateJSON))
		if err != nil {
			t.Fatalf("Failed to check revocation before revoking certificate: %v", err)
		}

		if revoked {
			t.Fatal("Expected freshly issued certificate not to be treated as revoked")
		}

		_, err = provider.Client.Logical().WriteWithContext(t.Context(), "pki/revoke", map[string]any{
			"certificate": resolved["CERT"],
		})
		if err != nil {
			t.Fatalf("Failed to revoke certificate: %v", err)
		}

		revoked, err = provider.DeploymentHasRevokedCertificate(t.Context(), string(certStateJSON))
		if err != nil {
			t.Fatalf("Failed to check revocation after revoking certificate: %v", err)
		}

		if !revoked {
			t.Fatal("Expected revoked certificate to be detected")
		}
	})
}

// validateIssuedCertificatePair verifies that OpenBao issued a currently valid certificate and
// that the generated private key belongs to that certificate.
func validateIssuedCertificatePair(t *testing.T, resolved secrettypes.ResolvedSecrets, label string) *x509.Certificate {
	t.Helper()

	certPEM := resolved["CERT"]

	keyPEM := resolved["CERT_KEY"]
	if certPEM == "" || keyPEM == "" {
		t.Fatalf("%s resolution must contain both CERT and CERT_KEY", label)
	}

	if _, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM)); err != nil {
		t.Fatalf("%s certificate and private key must form a valid pair: %v", label, err)
	}

	block, _ := pem.Decode([]byte(certPEM))
	if block == nil {
		t.Fatalf("%s certificate is not PEM encoded", label)
	}

	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("%s certificate is invalid: %v", label, err)
	}

	if !cert.NotAfter.After(time.Now()) {
		t.Fatalf("%s certificate is already expired at %s", label, cert.NotAfter)
	}

	return cert
}

func TestResolveSecretReferences_RejectsGeneratedPrivateKeyCollision(t *testing.T) {
	provider := &Provider{}

	_, err := provider.ResolveSecretReferences(t.Context(), map[string]string{
		"CERT":     "pki-role:pki:example-dot-com:issued.example.com", // #nosec G101
		"CERT_KEY": "kv:secret:private-key:value",                     // #nosec G101
	})
	if err == nil {
		t.Fatal("expected pki-role private key collision to fail")
	}

	if !strings.Contains(err.Error(), "CERT_KEY") {
		t.Fatalf("expected collision error to identify CERT_KEY, got: %v", err)
	}
}

func TestResolveSecretReferences_RejectsGeneratedFullChainCollision(t *testing.T) {
	testCases := []struct {
		name string
		ref  string
	}{
		{
			name: "pki-role reference",
			ref:  "pki-role:pki:example-dot-com:issued.example.com", // #nosec G101
		},
		{
			name: "read-only pki reference",
			ref:  "pki:pki:issued.example.com", // #nosec G101
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			provider := &Provider{}

			_, err := provider.ResolveSecretReferences(t.Context(), map[string]string{
				"CERT":      tc.ref,
				"CERT_FULL": "kv:secret:chain:value", // #nosec G101
			})
			if err == nil {
				t.Fatal("expected full chain collision to fail")
			}

			if !strings.Contains(err.Error(), "CERT_FULL") {
				t.Fatalf("expected collision error to identify CERT_FULL, got: %v", err)
			}
		})
	}
}

// countPEMCertificates returns how many PEM CERTIFICATE blocks value contains.
func countPEMCertificates(t *testing.T, value string) int {
	t.Helper()

	count := 0
	rest := []byte(value)

	for {
		var block *pem.Block

		block, rest = pem.Decode(rest)
		if block == nil {
			return count
		}

		if block.Type == "CERTIFICATE" {
			count++
		}
	}
}

func TestResolveSecretReferences_IssueFailureIsNotRetryable(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
	}))
	t.Cleanup(server.Close)

	provider, err := NewProvider(t.Context(), server.URL, "token")
	if err != nil {
		t.Fatalf("NewProvider() error = %v", err)
	}

	_, err = provider.ResolveSecretReferences(t.Context(), map[string]string{
		"CERT": "pki-role:pki:example-dot-com:issued.example.com", // #nosec G101
	})
	if !errors.Is(err, secrettypes.ErrNotRetryable) {
		t.Fatalf("ResolveSecretReferences() error = %v, want ErrNotRetryable", err)
	}
}
