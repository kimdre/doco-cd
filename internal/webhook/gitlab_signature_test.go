package webhook

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"
)

func TestGitLabSignature(t *testing.T) {
	t.Parallel()

	const (
		body      = `{"foo": 1}`
		signature = "v1,o+KLRhA5eF96n3u65rAyM/mD1B0NPLiH/ElaN0L7LNo="
		timestamp = "1700000000"
	)

	for _, tc := range []struct {
		name, id, stamp, payload, signatures string
		offset                               int64
		valid                                bool
	}{
		{"valid", "abc", timestamp, body, signature, 0, true},
		{"multiple", "abc", timestamp, body, "v2,other v1,bad " + signature, 0, true},
		{"old boundary", "abc", timestamp, body, signature, 300, true},
		{"future boundary", "abc", timestamp, body, signature, -300, true},
		{"expired", "abc", timestamp, body, signature, 301, false},
		{"future", "abc", timestamp, body, signature, -301, false},
		{"changed body", "abc", timestamp, `{"foo":1}`, signature, 0, false},
		{"changed ID", "xyz", timestamp, body, signature, 0, false},
		{"missing ID", "", timestamp, body, signature, 0, false},
		{"missing timestamp", "abc", "", body, signature, 0, false},
		{"invalid timestamp", "abc", "invalid", body, signature, 0, false},
		{"unknown version", "abc", timestamp, body, "v2" + signature[2:], 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			headers := http.Header{}
			headers.Set("webhook-id", tc.id)
			headers.Set("webhook-timestamp", tc.stamp)
			headers.Set(GitLabSignatureHeader, tc.signatures)
			now := time.Unix(1700000000+tc.offset, 0)

			err := verifyGitLabSignature(headers, []byte(tc.payload), []byte("test"), now)
			if (err == nil) != tc.valid {
				t.Fatalf("valid = %v, error = %v", tc.valid, err)
			}
		})
	}
}

func TestGitLabSigningPolicy(t *testing.T) {
	t.Parallel()

	body, err := os.ReadFile(gitlabPayloadFile)
	if err != nil {
		t.Fatal(err)
	}

	key := []byte("test")
	stamp := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("abc." + stamp + "."))
	mac.Write(body)
	signature := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))

	for _, tc := range []struct {
		name, secret, token, signature string
		key                            []byte
		wantErr                        error
	}{
		{"signed only", "", "", signature, key, nil},
		{"signed ignores token", testSecret, "old", signature, key, nil},
		{"legacy during migration", testSecret, testSecret, signature, nil, nil},
		{"legacy with metadata", testSecret, testSecret, "", nil, nil},
		{"missing signature", testSecret, testSecret, "", key, ErrHMACVerificationFailed},
		{"invalid signature", testSecret, testSecret, "v1,bad", key, ErrHMACVerificationFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, webhookPath, bytes.NewReader(body))
			req.Header.Set("webhook-id", "abc")
			req.Header.Set("webhook-timestamp", stamp)

			if tc.token != "" {
				req.Header.Set(ScmProviderSecurityHeaders[Gitlab], tc.token)
			}

			if tc.signature != "" {
				req.Header.Set(GitLabSignatureHeader, tc.signature)
			}

			provider, _, err := Parse(req, tc.secret, tc.key)
			if !errors.Is(err, tc.wantErr) || (err == nil && provider != Gitlab) {
				t.Fatalf("provider %v, error %v", provider, err)
			}
		})
	}

	req := httptest.NewRequest(http.MethodPost, webhookPath, nil)
	req.Header.Set(ScmProviderSecurityHeaders[Github], GenerateHMAC(body, ""))

	if _, err := verifyProviderSecret(req, body, "", key); !errors.Is(err, ErrHMACVerificationFailed) {
		t.Fatalf("expected rejection without a shared secret, got %v", err)
	}
}
