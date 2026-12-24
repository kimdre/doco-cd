package oci

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/sigstore/cosign/v3/pkg/cosign"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/sigstore/sigstore/pkg/signature"

	"github.com/kimdre/doco-cd/internal/config"
)

func TestVerifyWithCosign_DisabledPolicySkipsVerification(t *testing.T) {
	t.Parallel()

	err := VerifyWithCosign(context.Background(), "ghcr.io/example/app:main", "sha256:deadbeef", config.OciTrustPolicy{}, config.OciTrustPolicyOverride{}, 1)
	if err != nil {
		t.Fatalf("expected nil error for disabled policy, got %v", err)
	}
}

func TestVerifyWithCosign_EmptyDigestFails(t *testing.T) {
	t.Parallel()

	policy := config.OciTrustPolicy{Enabled: true}

	err := VerifyWithCosign(context.Background(), "ghcr.io/example/app:main", "", policy, config.OciTrustPolicyOverride{}, 1)
	if err == nil {
		t.Fatal("expected an error, got nil")
	}

	if !errors.Is(err, ErrVerificationFailed) {
		t.Fatalf("expected ErrVerificationFailed, got %v", err)
	}
}

func TestVerifyWithCosign_NoTrustRulesFails(t *testing.T) {
	t.Parallel()

	policy := config.OciTrustPolicy{Enabled: true}

	err := VerifyWithCosign(context.Background(), "ghcr.io/example/app:main", "sha256:deadbeef", policy, config.OciTrustPolicyOverride{}, 1)
	if !errors.Is(err, ErrNoTrustRules) {
		t.Fatalf("expected ErrNoTrustRules, got %v", err)
	}
}

func TestToCosignIdentity_MapsSubjectRegexp(t *testing.T) {
	t.Parallel()

	identity := config.OciKeylessIdentity{
		Issuer:        " https://token.actions.githubusercontent.com ",
		Subject:       " ",
		SubjectRegexp: " ^https://github.com/myorg/myrepo/.+@refs/heads/main$ ",
	}

	got := toCosignIdentity(identity)
	if got.Issuer != "https://token.actions.githubusercontent.com" {
		t.Fatalf("unexpected issuer: %q", got.Issuer)
	}

	if got.Subject != "" {
		t.Fatalf("expected empty subject, got %q", got.Subject)
	}

	if got.SubjectRegExp != "^https://github.com/myorg/myrepo/.+@refs/heads/main$" {
		t.Fatalf("unexpected subject regexp: %q", got.SubjectRegExp)
	}
}

func TestNormalizeVerifyMaxWorkers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   uint
		want int
	}{
		{name: "zero defaults to one", in: 0, want: 1},
		{name: "one stays one", in: 1, want: 1},
		{name: "middle unchanged", in: 4, want: 4},
		{name: "above max clamps", in: 99, want: 10},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeVerifyMaxWorkers(tt.in); got != tt.want {
				t.Fatalf("normalizeVerifyMaxWorkers(%d) = %d, want %d", tt.in, got, tt.want)
			}
		})
	}
}

func TestLoadPublicKeyVerifier(t *testing.T) {
	t.Parallel()

	ecdsaKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	edPublic, edPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	message := []byte("doco-cd")
	digest := sha256.Sum256(message)

	ecdsaSignature, err := ecdsa.SignASN1(rand.Reader, ecdsaKey, digest[:])
	if err != nil {
		t.Fatal(err)
	}

	testCases := []struct {
		name      string
		publicKey crypto.PublicKey
		signature []byte
	}{
		{name: "ecdsa", publicKey: ecdsaKey.Public(), signature: ecdsaSignature},
		{name: "ed25519", publicKey: edPublic, signature: ed25519.Sign(edPrivate, message)},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			pemKey, err := cryptoutils.MarshalPublicKeyToPEM(tc.publicKey)
			if err != nil {
				t.Fatal(err)
			}

			// Trust policies often carry surrounding whitespace from YAML block scalars.
			verifier, err := loadPublicKeyVerifier("\n  " + string(pemKey) + "\n")
			if err != nil {
				t.Fatalf("loadPublicKeyVerifier() error = %v", err)
			}

			if err = verifier.VerifySignature(bytes.NewReader(tc.signature), bytes.NewReader(message)); err != nil {
				t.Errorf("VerifySignature() error = %v", err)
			}

			if err = verifier.VerifySignature(bytes.NewReader(tc.signature), bytes.NewReader([]byte("tampered"))); err == nil {
				t.Error("VerifySignature() accepted a signature for a different message")
			}
		})
	}

	if _, err = loadPublicKeyVerifier("not a public key"); err == nil {
		t.Error("loadPublicKeyVerifier() accepted an invalid key")
	}
}

// TestVerifyCosignEntity_BindsSignatureToDigest checks that a valid signature is only
// accepted for the artifact it was made for, not for another artifact it was copied to.
func TestVerifyCosignEntity_BindsSignatureToDigest(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(registry.New(
		registry.Logger(log.New(io.Discard, "", 0)),
		registry.WithReferrersSupport(true),
	))
	t.Cleanup(srv.Close)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	verifier, err := signature.LoadVerifier(key.Public(), crypto.SHA256)
	if err != nil {
		t.Fatal(err)
	}

	testCases := []struct {
		name     string
		referrer bool
		copied   bool
	}{
		{name: "signature tag/own signature"},
		{name: "signature tag/copied signature", copied: true},
		{name: "referrer/own signature", referrer: true},
		{name: "referrer/copied signature", referrer: true, copied: true},
	}

	for i, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			repo, err := name.NewRepository(fmt.Sprintf("%s/app%d", strings.TrimPrefix(srv.URL, "http://"), i))
			if err != nil {
				t.Fatal(err)
			}

			signed := pushRandomImage(t, repo)

			target := signed
			if tc.copied {
				target = pushRandomImage(t, repo)
			}

			attachLegacySignature(t, repo, key, signed, target, tc.referrer)

			err = verifyCosignEntity(t.Context(), repo.Digest(target.Digest.String()), &cosign.CheckOpts{
				SigVerifier:       verifier,
				ExperimentalOCI11: true,
				IgnoreTlog:        true,
			}, 1)
			if tc.copied && err == nil {
				t.Fatal("verifyCosignEntity() accepted a signature made for another artifact")
			}

			if !tc.copied && err != nil {
				t.Fatalf("verifyCosignEntity() error = %v", err)
			}
		})
	}
}

// pushRandomImage pushes an image with random content and returns its descriptor.
func pushRandomImage(t *testing.T, repo name.Repository) v1.Descriptor {
	t.Helper()

	img, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}

	desc, err := partial.Descriptor(img)
	if err != nil {
		t.Fatal(err)
	}

	if err = remote.Write(repo.Digest(desc.Digest.String()), img); err != nil {
		t.Fatal(err)
	}

	return *desc
}

// attachLegacySignature signs the digest of signed and stores the signature for target,
// either as an OCI 1.1 referrer or under the "sha256-<digest>.sig" tag.
func attachLegacySignature(t *testing.T, repo name.Repository, key *ecdsa.PrivateKey, signed, target v1.Descriptor, referrer bool) {
	t.Helper()

	payload := fmt.Appendf(nil,
		`{"critical":{"identity":{"docker-reference":%q},"image":{"docker-manifest-digest":%q},"type":"cosign container image signature"},"optional":null}`,
		repo.Name(), signed.Digest.String())
	payloadDigest := sha256.Sum256(payload)

	sig, err := ecdsa.SignASN1(rand.Reader, key, payloadDigest[:])
	if err != nil {
		t.Fatal(err)
	}

	img, err := mutate.Append(mutate.MediaType(empty.Image, types.OCIManifestSchema1), mutate.Addendum{
		Layer:       static.NewLayer(payload, "application/vnd.dev.cosign.simplesigning.v1+json"),
		Annotations: map[string]string{"dev.cosignproject.cosign/signature": base64.StdEncoding.EncodeToString(sig)},
	})
	if err != nil {
		t.Fatal(err)
	}

	var ref name.Reference = repo.Tag(strings.Replace(target.Digest.String(), ":", "-", 1) + ".sig")

	if referrer {
		img = mutate.ConfigMediaType(img, "application/vnd.dev.cosign.artifact.sig.v1+json")

		subject, ok := mutate.Subject(img, target).(v1.Image)
		if !ok {
			t.Fatal("mutate.Subject() did not return an image")
		}

		img = subject

		digest, err := img.Digest()
		if err != nil {
			t.Fatal(err)
		}

		ref = repo.Digest(digest.String())
	}

	if err = remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}
}
