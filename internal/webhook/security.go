package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

var (
	ErrIncorrectSecretKey            = errors.New("incorrect secret key")
	ErrHMACVerificationFailed        = errors.New("HMAC verification failed")
	ErrGitlabTokenVerificationFailed = errors.New("gitlab token verification failed")
	ErrMissingSecurityHeader         = errors.New("missing signature or token header")
)

type ScmProvider int // ScmProvider represents the supported source code management provider.

const (
	Unknown ScmProvider = iota
	Github
	Gitlab
	Gitea
	Gogs
	Forgejo
	OCIRegistry
)

// ScmProviderNames maps ScmProvider to their human-readable names.
var ScmProviderNames = map[ScmProvider]string{
	Unknown:     "Unknown",
	Github:      "GitHub",
	Gitlab:      "GitLab",
	Gitea:       "Gitea",
	Gogs:        "Gogs",
	Forgejo:     "Forgejo",
	OCIRegistry: "OCI Registry",
}

// String returns the human-readable name of the ScmProvider.
func (p ScmProvider) String() string {
	if name, ok := ScmProviderNames[p]; ok {
		return name
	}

	return fmt.Sprintf("ScmProvider(%d)", int(p))
}

// ScmProviderSecurityHeaders maps ScmProvider to their respective security header names.
var ScmProviderSecurityHeaders = map[ScmProvider]string{
	Github:      "X-Hub-Signature-256",
	Gitlab:      "X-Gitlab-Token", // #nosec G101
	Gitea:       "X-Gitea-Signature",
	Gogs:        "X-Gogs-Signature",
	Forgejo:     "X-Forgejo-Signature",
	OCIRegistry: "X-Doco-OCI-Signature-256",
}

func GenerateHMAC(payload []byte, secretKey string) string {
	mac := hmac.New(sha256.New, []byte(secretKey))
	mac.Write(payload)

	return hex.EncodeToString(mac.Sum(nil))
}

func verifySignature(payload []byte, signature, secretKey string) error {
	expectedMAC := GenerateHMAC(payload, secretKey)
	if !hmac.Equal([]byte(signature), []byte(expectedMAC)) {
		return ErrHMACVerificationFailed
	}

	return nil
}

const GitLabSignatureHeader = "webhook-signature"

func verifyGitLabSignature(headers http.Header, payload, key []byte, now time.Time) error {
	const tolerance = int64(5 * time.Minute / time.Second)

	id := headers.Get("webhook-id")
	timestamp := headers.Get("webhook-timestamp")

	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if id == "" || err != nil || seconds < now.Unix()-tolerance || seconds > now.Unix()+tolerance {
		return ErrHMACVerificationFailed
	}

	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + timestamp + "."))
	mac.Write(payload)
	expected := []byte("v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)))

	for _, value := range headers.Values(GitLabSignatureHeader) {
		for signature := range strings.SplitSeq(value, " ") {
			if hmac.Equal([]byte(signature), expected) {
				return nil
			}
		}
	}

	return ErrHMACVerificationFailed
}

func verifyProviderSecret(r *http.Request, payload []byte, secretKey string, gitLabKey []byte) (ScmProvider, error) {
	if len(gitLabKey) > 0 && (r.Header.Values(GitLabSignatureHeader) != nil ||
		r.Header.Get(ScmProviderSecurityHeaders[Gitlab]) != "" || r.Header.Get(ScmProviderEventHeaders[Gitlab]) != "") {
		return Gitlab, verifyGitLabSignature(r.Header, payload, gitLabKey, time.Now())
	}

	if secretKey == "" {
		return Unknown, ErrHMACVerificationFailed
	}

	switch {
	case r.Header.Get(ScmProviderSecurityHeaders[Github]) != "":
		signature := strings.TrimPrefix(r.Header.Get(ScmProviderSecurityHeaders[Github]), "sha256=")

		return Github, verifySignature(payload, signature, secretKey)

	case r.Header.Get(ScmProviderSecurityHeaders[Gitea]) != "":
		signature := r.Header.Get(ScmProviderSecurityHeaders[Gitea])

		return Gitea, verifySignature(payload, signature, secretKey)

	case r.Header.Get(ScmProviderSecurityHeaders[Gitlab]) != "":
		token := r.Header.Get(ScmProviderSecurityHeaders[Gitlab])
		if subtle.ConstantTimeCompare([]byte(secretKey), []byte(token)) != 1 {
			return Gitlab, ErrGitlabTokenVerificationFailed
		}

		return Gitlab, nil

	case r.Header.Get(ScmProviderSecurityHeaders[Gogs]) != "":
		signature := r.Header.Get(ScmProviderSecurityHeaders[Gogs])

		return Gogs, verifySignature(payload, signature, secretKey)

	case r.Header.Get(ScmProviderSecurityHeaders[Forgejo]) != "":
		signature := r.Header.Get(ScmProviderSecurityHeaders[Forgejo])

		return Forgejo, verifySignature(payload, signature, secretKey)

	case r.Header.Get(ScmProviderSecurityHeaders[OCIRegistry]) != "":
		signature := strings.TrimPrefix(r.Header.Get(ScmProviderSecurityHeaders[OCIRegistry]), "sha256=")

		return OCIRegistry, verifySignature(payload, signature, secretKey)

	default:
		return Unknown, ErrMissingSecurityHeader
	}
}
