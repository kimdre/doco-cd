package git

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"golang.org/x/crypto/ssh/knownhosts"
)

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

func httpStatusErr(code int) error {
	return plumbing.NewUnexpectedError(&githttp.Err{Response: &http.Response{StatusCode: code}})
}

func TestIsTransientError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"context canceled", context.Canceled, false},
		{"url error wrapping context canceled", &url.Error{Op: "Get", URL: "https://example.com", Err: context.Canceled}, false},
		{"unexpected wrapping context canceled", plumbing.NewUnexpectedError(&url.Error{Op: "Get", URL: "https://example.com", Err: context.Canceled}), false},
		{"url error deadline exceeded", &url.Error{Op: "Get", URL: "https://example.com", Err: context.DeadlineExceeded}, true},
		{"url error", &url.Error{Op: "Get", URL: "https://example.com", Err: errors.New("TLS handshake timeout")}, true},
		{"url parse error", &url.Error{Op: "parse", URL: "https://[::1", Err: errors.New("missing ']' in host")}, false},
		{"tls cert verification error", &url.Error{Op: "Get", URL: "https://example.com", Err: &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}}, false},
		{"x509 hostname error", &url.Error{Op: "Get", URL: "https://example.com", Err: x509.HostnameError{Host: "example.com"}}, false},
		{"x509 cert invalid error", &url.Error{Op: "Get", URL: "https://example.com", Err: x509.CertificateInvalidError{}}, false},
		{"x509 system roots error", &url.Error{Op: "Get", URL: "https://example.com", Err: x509.SystemRootsError{}}, false},
		{"tls record header error", &url.Error{Op: "Get", URL: "https://example.com", Err: tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}}, false},
		{"ssh host key mismatch", &knownhosts.KeyError{Want: []knownhosts.KnownKey{{Filename: "known_hosts", Line: 1}}}, false},
		{"dns nxdomain", &url.Error{Op: "Get", URL: "https://typo.invalid", Err: &net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", IsNotFound: true}}}, false},
		{"dns timeout", &net.DNSError{Err: "i/o timeout", IsTimeout: true}, true},
		{"dns temporary", &net.DNSError{Err: "temporary failure in name resolution", IsTemporary: true}, true},
		{"dns servfail", &url.Error{Op: "Get", URL: "https://example.com", Err: &net.OpError{Op: "dial", Err: &net.DNSError{Err: "server misbehaving"}}}, true},
		{"net addr error", &net.OpError{Op: "dial", Err: &net.AddrError{Err: "missing port in address"}}, false},
		{"net invalid addr error", net.InvalidAddrError("non-IPv4 address"), false},
		{"net op error econnreset", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, true},
		{"ssh unexpected econnrefused", plumbing.NewUnexpectedError(&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}), true},
		{"unexpected eof mid stream", fmt.Errorf("packfile read: %w", io.ErrUnexpectedEOF), true},
		{"net timeout", timeoutError{}, true},
		{"net timeout wrapped", fmt.Errorf("fetch: %w", &net.OpError{Op: "dial", Err: timeoutError{}}), true},
		{"post timeout inside unexpected", plumbing.NewUnexpectedError(&url.Error{Op: "Post", URL: "https://example.com", Err: timeoutError{}}), true},
		{"nested unexpected error", plumbing.NewUnexpectedError(plumbing.NewUnexpectedError(&net.OpError{Op: "read", Err: timeoutError{}})), true},
		{"empty unexpected error", &plumbing.UnexpectedError{}, false},
		{"net timeout inside unexpected", plumbing.NewUnexpectedError(&net.OpError{Op: "read", Err: timeoutError{}}), true},
		{"http 503", httpStatusErr(http.StatusServiceUnavailable), true},
		{"http 500", httpStatusErr(http.StatusInternalServerError), true},
		{"http 502 wrapped", fmt.Errorf("%w: %w", ErrFetchFailed, httpStatusErr(http.StatusBadGateway)), true},
		{"http 429", httpStatusErr(http.StatusTooManyRequests), true},
		{"http 400", httpStatusErr(http.StatusBadRequest), false},
		{"http empty err", &githttp.Err{}, false},
		{"auth required", transport.ErrAuthenticationRequired, false},
		{"repo not found", transport.ErrRepositoryNotFound, false},
		{"unexpected non-http", plumbing.NewUnexpectedError(errors.New("boom")), false},
		{"plain error", errors.New("boom"), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := isTransientError(tt.err); got != tt.want {
				t.Errorf("isTransientError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// TestSetRetryConfig is not parallel, because it changes the shared retrier.
func TestSetRetryConfig(t *testing.T) {
	t.Cleanup(func() { SetRetryConfig(DefaultRetryAttempts, DefaultRetryDelay) })

	countCalls := func(err error) int {
		calls := 0

		_ = retrier().Do(func() error {
			calls++

			return err
		})

		return calls
	}

	SetRetryConfig(2, 0)

	if got := countCalls(timeoutError{}); got != 2 {
		t.Fatalf("transient error: got %d calls, want 2", got)
	}

	if got := countCalls(errors.New("permanent")); got != 1 {
		t.Fatalf("permanent error: got %d calls, want 1", got)
	}

	SetRetryConfig(0, -time.Second)

	if got := countCalls(timeoutError{}); got != 1 {
		t.Fatalf("clamped attempts: got %d calls, want 1", got)
	}
}

func TestCloneBareMirrorLockedRecoversFromPartialClone(t *testing.T) {
	t.Parallel()

	srcDir := filepath.Join(t.TempDir(), "src")

	srcRepo, err := gogit.PlainInitWithOptions(srcDir, &gogit.PlainInitOptions{
		DefaultBranch: plumbing.NewBranchReferenceName("main"),
	})
	if err != nil {
		t.Fatalf("PlainInitWithOptions: %v", err)
	}

	readme := filepath.Join(srcDir, "README.md")
	if err := os.WriteFile(readme, []byte("ok\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	wt, err := srcRepo.Worktree()
	if err != nil {
		t.Fatalf("Worktree: %v", err)
	}

	if _, err := wt.Add("README.md"); err != nil {
		t.Fatalf("Add: %v", err)
	}

	if _, err := wt.Commit("initial", &gogit.CommitOptions{
		Author: &object.Signature{Name: "test", Email: "test@example.com", When: time.Now()},
	}); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	t.Run("leftover remote config", func(t *testing.T) {
		t.Parallel()

		mirrorDir := filepath.Join(t.TempDir(), "mirror")

		partial, err := gogit.PlainInit(mirrorDir, true)
		if err != nil {
			t.Fatalf("PlainInit: %v", err)
		}

		if _, err := partial.CreateRemote(&config.RemoteConfig{Name: RemoteName, URLs: []string{"file://" + srcDir}}); err != nil {
			t.Fatalf("CreateRemote: %v", err)
		}

		// Remove HEAD to simulate an interrupted clone whose PlainOpen returns ErrRepositoryNotExists.
		if err := os.Remove(filepath.Join(mirrorDir, "HEAD")); err != nil {
			t.Fatalf("Remove HEAD: %v", err)
		}

		if _, err := cloneBareMirrorLocked(mirrorDir, "file://"+srcDir, MainBranch, false, transport.ProxyOptions{}, nil, 0); err != nil {
			t.Fatalf("cloneBareMirrorLocked() error = %v", err)
		}
	})

	t.Run("existing bare skeleton", func(t *testing.T) {
		t.Parallel()

		mirrorDir := filepath.Join(t.TempDir(), "mirror")
		if _, err := gogit.PlainInit(mirrorDir, true); err != nil {
			t.Fatalf("PlainInit: %v", err)
		}

		if _, err := cloneBareMirrorLocked(mirrorDir, "file://"+srcDir, MainBranch, false, transport.ProxyOptions{}, nil, 0); err != nil {
			t.Fatalf("cloneBareMirrorLocked() error = %v", err)
		}
	})
}
