package git_test

import (
	"errors"
	"net/http"
	"net/http/cgi" //nolint:gosec // The test serves git http-backend through CGI. Modern Go is not affected by Httpoxy.
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/transport"

	"github.com/kimdre/doco-cd/internal/git"
)

// initSHA256TestRepo creates a SHA-256 repository with the git executable,
// because go-git v5 cannot create one.
func initSHA256TestRepo(t *testing.T, gitPath, path string, withCommit bool) {
	t.Helper()

	commands := [][]string{{"init", "--quiet", "--object-format=sha256", "--initial-branch=main", path}}
	if withCommit {
		commands = append(commands, []string{
			"-C", path, "-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false",
			"commit", "--quiet", "--allow-empty", "--message", "initial commit",
		})
	}

	for _, args := range commands {
		// #nosec G204 -- The arguments are fixed by the test.
		if out, err := exec.CommandContext(t.Context(), gitPath, args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v: %s", args, err, out)
		}
	}
}

// TestCloneOrUpdateBareMirror_SHA256Repository verifies that a SHA-256 repository fails with
// a clear error, without retries, and without a repair that deletes an existing mirror.
// The test is not parallel because it sets the global repair observer.
func TestCloneOrUpdateBareMirror_SHA256Repository(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("SHA-256 repository test requires the git executable: %v", err)
	}

	root := t.TempDir()
	backend := &cgi.Handler{
		Path: gitPath,
		Args: []string{"http-backend"},
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"},
	}

	var requests atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		backend.ServeHTTP(w, req)
	}))
	t.Cleanup(server.Close)

	var repairs atomic.Int32

	git.SetMirrorRepairObserver(func(_, _ string) { repairs.Add(1) })
	t.Cleanup(func() { git.SetMirrorRepairObserver(nil) })

	update := func(t *testing.T, url, mirrorPath string) error {
		t.Helper()

		_, err := git.CloneOrUpdateBareMirror(t.Context(), nil, url, git.MainBranch, mirrorPath,
			false, "", "", false, transport.ProxyOptions{}, 0)

		return err
	}

	for name, baseURL := range map[string]string{
		"http": "http://" + server.Listener.Addr().String() + "/",
		"file": "file://" + root + "/",
	} {
		t.Run(name+" clone", func(t *testing.T) {
			repoName := name + "-clone.git"
			initSHA256TestRepo(t, gitPath, filepath.Join(root, repoName), true)
			requests.Store(0)

			if err := update(t, baseURL+repoName, filepath.Join(t.TempDir(), "mirror")); !errors.Is(err, git.ErrUnsupportedObjectFormat) {
				t.Fatalf("CloneOrUpdateBareMirror() error = %v, want %v", err, git.ErrUnsupportedObjectFormat)
			}

			if got := requests.Load(); got > 1 {
				t.Errorf("server received %d requests, want no retry", got)
			}
		})

		t.Run(name+" clone of empty repository", func(t *testing.T) {
			repoName := name + "-empty.git"
			initSHA256TestRepo(t, gitPath, filepath.Join(root, repoName), false)

			if err := update(t, baseURL+repoName, filepath.Join(t.TempDir(), "mirror")); !errors.Is(err, git.ErrUnsupportedObjectFormat) {
				t.Fatalf("CloneOrUpdateBareMirror() error = %v, want %v", err, git.ErrUnsupportedObjectFormat)
			}
		})

		t.Run(name+" update of existing mirror", func(t *testing.T) {
			repoName := name + "-update.git"
			srcPath := filepath.Join(root, repoName)
			mirrorPath := filepath.Join(t.TempDir(), "mirror")

			initLocalTestRepo(t, srcPath)

			if err := update(t, baseURL+repoName, mirrorPath); err != nil {
				t.Fatalf("initial CloneOrUpdateBareMirror() error = %v", err)
			}

			if err := os.RemoveAll(srcPath); err != nil {
				t.Fatalf("failed to remove SHA-1 repository: %v", err)
			}

			initSHA256TestRepo(t, gitPath, srcPath, true)
			requests.Store(0)
			repairs.Store(0)

			if err := update(t, baseURL+repoName, mirrorPath); !errors.Is(err, git.ErrUnsupportedObjectFormat) {
				t.Fatalf("CloneOrUpdateBareMirror() error = %v, want %v", err, git.ErrUnsupportedObjectFormat)
			}

			if got := requests.Load(); got > 1 {
				t.Errorf("server received %d requests, want no retry or fallback fetch", got)
			}

			if got := repairs.Load(); got != 0 {
				t.Errorf("mirror was repaired %d times, want 0", got)
			}

			mirror, err := gogit.PlainOpen(mirrorPath)
			if err != nil {
				t.Fatalf("existing mirror is not usable: %v", err)
			}

			if _, err := mirror.Head(); err != nil {
				t.Fatalf("existing mirror lost its HEAD: %v", err)
			}
		})
	}
}
