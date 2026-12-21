package git_test

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/cgi" //nolint:gosec // The test serves git http-backend through CGI. Modern Go is not affected by Httpoxy.
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/transport"

	"github.com/kimdre/doco-cd/internal/git"
)

func TestCloneOrUpdateBareMirror_ClonesBareAndFetchesRef(t *testing.T) {
	t.Parallel()

	srcPath := filepath.Join(t.TempDir(), "src")
	initLocalTestRepo(t, srcPath)

	mirrorPath := filepath.Join(t.TempDir(), "mirror")

	repo, err := git.CloneOrUpdateBareMirror(t.Context(), nil, "file://"+srcPath, git.MainBranch, mirrorPath,
		false, "", "", false, transport.ProxyOptions{}, 0)
	if err != nil {
		t.Fatalf("CloneOrUpdateBareMirror() error = %v", err)
	}

	if _, err := repo.Worktree(); !errors.Is(err, gogit.ErrIsBareRepository) {
		t.Fatalf("mirror Worktree() error = %v, want %v", err, gogit.ErrIsBareRepository)
	}

	if _, err := os.Stat(filepath.Join(mirrorPath, ".git")); !os.IsNotExist(err) {
		t.Fatalf("expected no .git subdirectory in bare mirror, stat err = %v", err)
	}

	sha, err := git.GetLatestCommit(repo, git.MainBranch)
	if err != nil {
		t.Fatalf("GetLatestCommit() error = %v", err)
	}

	if sha == "" {
		t.Fatal("GetLatestCommit() returned an empty SHA")
	}
}

func TestCloneOrUpdateBareMirror_RefusesFreshCloneOverUnmigratedLegacyCheckout(t *testing.T) {
	t.Parallel()

	srcPath := filepath.Join(t.TempDir(), "src")
	initLocalTestRepo(t, srcPath)

	// repoDir simulates a repository directory that still holds a legacy,
	// non-bare ".git" checkout that startup migration deferred (e.g. because a
	// running container still referenced it). The mirror subdirectory doesn't
	// exist yet.
	repoDir := t.TempDir()
	initLocalTestRepo(t, repoDir)

	mirrorPath := filepath.Join(repoDir, "mirror")

	_, err := git.CloneOrUpdateBareMirror(t.Context(), nil, "file://"+srcPath, git.MainBranch, mirrorPath,
		false, "", "", false, transport.ProxyOptions{}, 0)
	if !errors.Is(err, git.ErrLegacyCheckoutNotMigrated) {
		t.Fatalf("CloneOrUpdateBareMirror() error = %v, want %v", err, git.ErrLegacyCheckoutNotMigrated)
	}

	if _, statErr := os.Stat(mirrorPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected no mirror directory to be created, stat err = %v", statErr)
	}
}

func TestCloneOrUpdateBareMirror_FetchesNewCommitsOnUpdate(t *testing.T) {
	t.Parallel()

	srcPath := filepath.Join(t.TempDir(), "src")
	srcRepo := initLocalTestRepo(t, srcPath)

	mirrorPath := filepath.Join(t.TempDir(), "mirror")

	repo, err := git.CloneOrUpdateBareMirror(t.Context(), nil, "file://"+srcPath, git.MainBranch, mirrorPath,
		false, "", "", false, transport.ProxyOptions{}, 0)
	if err != nil {
		t.Fatalf("initial CloneOrUpdateBareMirror() error = %v", err)
	}

	first, err := git.GetLatestCommit(repo, git.MainBranch)
	if err != nil {
		t.Fatalf("GetLatestCommit() error = %v", err)
	}

	commitLocalTestFile(t, srcRepo, srcPath, "CHANGED.md", "changed\n", "second commit")

	repo, err = git.CloneOrUpdateBareMirror(t.Context(), nil, "file://"+srcPath, git.MainBranch, mirrorPath,
		false, "", "", false, transport.ProxyOptions{}, 0)
	if err != nil {
		t.Fatalf("update CloneOrUpdateBareMirror() error = %v", err)
	}

	second, err := git.GetLatestCommit(repo, git.MainBranch)
	if err != nil {
		t.Fatalf("GetLatestCommit() after update error = %v", err)
	}

	if first == second {
		t.Fatal("GetLatestCommit() returned the same revision after a new commit was pushed")
	}

	// The mirror must still be bare after an update, not just after the initial clone.
	if _, err := repo.Worktree(); !errors.Is(err, gogit.ErrIsBareRepository) {
		t.Fatalf("mirror Worktree() error after update = %v, want %v", err, gogit.ErrIsBareRepository)
	}
}

func TestCloneOrUpdateBareMirror_RequiresAuthForPrivate(t *testing.T) {
	t.Parallel()

	srcPath := filepath.Join(t.TempDir(), "src")
	initLocalTestRepo(t, srcPath)

	mirrorPath := filepath.Join(t.TempDir(), "mirror")

	_, err := git.CloneOrUpdateBareMirror(t.Context(), nil, "file://"+srcPath, git.MainBranch, mirrorPath,
		true, "", "", false, transport.ProxyOptions{}, 0)
	if !errors.Is(err, git.ErrMissingAuthToken) {
		t.Fatalf("error = %v, want %v", err, git.ErrMissingAuthToken)
	}
}

func TestCloneOrUpdateBareMirror_InvalidReference(t *testing.T) {
	t.Parallel()

	srcPath := filepath.Join(t.TempDir(), "src")
	initLocalTestRepo(t, srcPath)

	mirrorPath := filepath.Join(t.TempDir(), "mirror")

	_, err := git.CloneOrUpdateBareMirror(t.Context(), nil, "file://"+srcPath, "refs/heads/does-not-exist", mirrorPath,
		false, "", "", false, transport.ProxyOptions{}, 0)
	if !errors.Is(err, git.ErrInvalidReference) {
		t.Fatalf("error = %v, want %v", err, git.ErrInvalidReference)
	}
}

// TestCloneOrUpdateBareMirror_ReadOnlyHelpersWorkAgainstBareMirror confirms the
// read-only helpers GitStore.Resolve/Publish depend on (GetLatestCommit,
// GetChangedFilesBetweenCommits, ResolveReferenceCommit) work correctly
// against a bare mirror, with no working tree present at all.
func TestCloneOrUpdateBareMirror_ReadOnlyHelpersWorkAgainstBareMirror(t *testing.T) {
	t.Parallel()

	srcPath := filepath.Join(t.TempDir(), "src")
	srcRepo := initLocalTestRepo(t, srcPath)

	mirrorPath := filepath.Join(t.TempDir(), "mirror")

	repo, err := git.CloneOrUpdateBareMirror(t.Context(), nil, "file://"+srcPath, git.MainBranch, mirrorPath,
		false, "", "", false, transport.ProxyOptions{}, 0)
	if err != nil {
		t.Fatalf("CloneOrUpdateBareMirror() error = %v", err)
	}

	first, err := git.GetLatestCommit(repo, git.MainBranch)
	if err != nil {
		t.Fatalf("GetLatestCommit() error = %v", err)
	}

	commitLocalTestFile(t, srcRepo, srcPath, "CHANGED.md", "changed\n", "second commit")

	repo, err = git.CloneOrUpdateBareMirror(t.Context(), nil, "file://"+srcPath, git.MainBranch, mirrorPath,
		false, "", "", false, transport.ProxyOptions{}, 0)
	if err != nil {
		t.Fatalf("update CloneOrUpdateBareMirror() error = %v", err)
	}

	second, err := git.GetLatestCommit(repo, git.MainBranch)
	if err != nil {
		t.Fatalf("GetLatestCommit() after update error = %v", err)
	}

	firstHash, err := git.ResolveReferenceCommit(repo, first)
	if err != nil {
		t.Fatalf("ResolveReferenceCommit(first) error = %v", err)
	}

	secondHash, err := git.ResolveReferenceCommit(repo, second)
	if err != nil {
		t.Fatalf("ResolveReferenceCommit(second) error = %v", err)
	}

	changed, err := git.GetChangedFilesBetweenCommits(repo, firstHash, secondHash)
	if err != nil {
		t.Fatalf("GetChangedFilesBetweenCommits() error = %v", err)
	}

	found := false

	for _, cf := range changed {
		if cf.To != nil && cf.To.Path() == "CHANGED.md" {
			found = true
			break
		}
	}

	if !found {
		t.Fatalf("GetChangedFilesBetweenCommits() = %+v, want an entry for CHANGED.md", changed)
	}
}

// TestCloneOrUpdateBareMirror_ReclonesOnDepthChange exercises the shallow
// depth transition against the real network fixture repository: local
// file:// repositories never go shallow (effectiveDepth forces depth to 0
// for them, matching CloneRepository's own behavior), so this needs a
// transport that actually supports git's shallow capability.
func TestCloneOrUpdateBareMirror_ReclonesOnDepthChange(t *testing.T) {
	t.Parallel()

	mirrorPath := filepath.Join(t.TempDir(), "mirror")

	if _, err := git.CloneOrUpdateBareMirror(t.Context(), nil, cloneUrlTest, git.MainBranch, mirrorPath,
		false, "", "", false, transport.ProxyOptions{}, 0); err != nil {
		t.Fatalf("full clone CloneOrUpdateBareMirror() error = %v", err)
	}

	if _, err := os.Stat(filepath.Join(mirrorPath, "shallow")); !os.IsNotExist(err) {
		t.Fatalf("expected no shallow file after a full clone, stat err = %v", err)
	}

	// A subsequent call requesting a shallow depth must re-clone rather than
	// leave the existing full mirror in place.
	repo, err := git.CloneOrUpdateBareMirror(t.Context(), nil, cloneUrlTest, git.MainBranch, mirrorPath,
		false, "", "", false, transport.ProxyOptions{}, 1)
	if err != nil {
		t.Fatalf("shallow re-clone CloneOrUpdateBareMirror() error = %v", err)
	}

	if _, err := repo.Worktree(); !errors.Is(err, gogit.ErrIsBareRepository) {
		t.Fatalf("mirror Worktree() error after re-clone = %v, want %v", err, gogit.ErrIsBareRepository)
	}

	if _, err := os.Stat(filepath.Join(mirrorPath, "shallow")); err != nil {
		t.Fatalf("expected a shallow file after re-cloning with depth=1, stat err = %v", err)
	}
}

// TestCloneOrUpdateBareMirror_LocalFileURL_BareSourceRepository confirms
// GitStore's bare mirror can fetch from a source that is itself a bare
// repository over the in-process file:// transport (localRepoLoader's
// "config file at root" case in local_transport.go).
func TestCloneOrUpdateBareMirror_LocalFileURL_BareSourceRepository(t *testing.T) {
	t.Parallel()

	// Populate a bare repository by cloning a normal one into it, mirroring
	// TestCloneRepository_LocalFileURL_BareRepository's setup.
	srcPath := filepath.Join(t.TempDir(), "src")
	initLocalTestRepo(t, srcPath)

	barePath := filepath.Join(t.TempDir(), "bare.git")
	if _, err := gogit.PlainClone(barePath, true, &gogit.CloneOptions{URL: "file://" + srcPath}); err != nil {
		t.Fatalf("failed to create bare test repo: %v", err)
	}

	mirrorPath := filepath.Join(t.TempDir(), "mirror")

	repo, err := git.CloneOrUpdateBareMirror(t.Context(), nil, "file://"+barePath, git.MainBranch, mirrorPath,
		false, "", "", false, transport.ProxyOptions{}, 0)
	if err != nil {
		t.Fatalf("CloneOrUpdateBareMirror() from bare source error = %v", err)
	}

	if _, err := git.GetLatestCommit(repo, git.MainBranch); err != nil {
		t.Fatalf("GetLatestCommit() error = %v", err)
	}
}

// TestCloneOrUpdateBareMirror_LocalFileURL_IgnoresShallowDepth confirms a
// requested depth against a file:// source is ignored rather than failing,
// on both the initial clone and a subsequent update - mirroring
// TestCloneRepository_LocalFileURL_IgnoresShallowDepth for the bare mirror.
func TestCloneOrUpdateBareMirror_LocalFileURL_IgnoresShallowDepth(t *testing.T) {
	t.Parallel()

	srcPath := filepath.Join(t.TempDir(), "src")
	srcRepo := initLocalTestRepo(t, srcPath)
	commitLocalTestFile(t, srcRepo, srcPath, "SECOND.md", "second\n", "second commit")
	commitLocalTestFile(t, srcRepo, srcPath, "THIRD.md", "third\n", "third commit")

	mirrorPath := filepath.Join(t.TempDir(), "mirror")

	if _, err := git.CloneOrUpdateBareMirror(t.Context(), nil, "file://"+srcPath, git.MainBranch, mirrorPath,
		false, "", "", false, transport.ProxyOptions{}, 1); err != nil {
		t.Fatalf("CloneOrUpdateBareMirror() with depth error = %v", err)
	}

	if _, err := os.Stat(filepath.Join(mirrorPath, "shallow")); !os.IsNotExist(err) {
		t.Fatalf("mirror of local repository must not be shallow, stat shallow file err = %v", err)
	}

	// A subsequent depth-limited update must not re-clone in a loop or fail.
	if _, err := git.CloneOrUpdateBareMirror(t.Context(), nil, "file://"+srcPath, git.MainBranch, mirrorPath,
		false, "", "", false, transport.ProxyOptions{}, 1); err != nil {
		t.Fatalf("update CloneOrUpdateBareMirror() with depth error = %v", err)
	}
}

// TestCloneOrUpdateBareMirror_RepairsCorruptionModes verifies that
// CloneOrUpdateBareMirror recovers by re-cloning when the on-disk bare
// mirror's refs are corrupted in ways that surface as errors during fetch,
// mirroring modes previously covered against the checkout-based repair path.
// Success is asserted both by the resulting commit hash and by observing the
// repair log message, since some corruption modes are otherwise silently
// self-healed by a plain fetch without ever exercising the repair path.
func TestCloneOrUpdateBareMirror_RepairsCorruptionModes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		corrupt func(t *testing.T, mirrorPath string)
	}{
		{
			name: "empty local branch ref file",
			corrupt: func(t *testing.T, mirrorPath string) {
				t.Helper()

				refPath := filepath.Join(mirrorPath, "refs", "heads", "main")
				if err := os.WriteFile(refPath, []byte(""), 0o600); err != nil {
					t.Fatalf("write empty ref file: %v", err)
				}
			},
		},
		{
			name: "empty remote-tracking ref file",
			corrupt: func(t *testing.T, mirrorPath string) {
				t.Helper()

				refPath := filepath.Join(mirrorPath, "refs", "remotes", "origin", "main")
				if err := os.WriteFile(refPath, []byte(""), 0o600); err != nil {
					t.Fatalf("write empty ref file: %v", err)
				}
			},
		},
		{
			name: "malformed packed-refs with no loose refs",
			corrupt: func(t *testing.T, mirrorPath string) {
				t.Helper()

				repo, err := gogit.PlainOpen(mirrorPath)
				if err != nil {
					t.Fatalf("open mirror: %v", err)
				}

				if err := repo.Storer.RemoveReference(git.MainBranch); err != nil {
					t.Fatalf("remove main ref: %v", err)
				}

				_ = os.RemoveAll(filepath.Join(mirrorPath, "refs", "heads"))

				packed := []byte("# pack-refs with: peeled fully-peeled\nthis-line-is-intentionally-malformed\n")
				if err := os.WriteFile(filepath.Join(mirrorPath, "packed-refs"), packed, 0o600); err != nil {
					t.Fatalf("write malformed packed-refs: %v", err)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srcPath := filepath.Join(t.TempDir(), "src")
			initLocalTestRepo(t, srcPath)

			mirrorPath := filepath.Join(t.TempDir(), "mirror")

			repo, err := git.CloneOrUpdateBareMirror(t.Context(), nil, "file://"+srcPath, git.MainBranch, mirrorPath,
				false, "", "", false, transport.ProxyOptions{}, 0)
			if err != nil {
				t.Fatalf("initial CloneOrUpdateBareMirror() error = %v", err)
			}

			originHash, err := git.GetLatestCommit(repo, git.MainBranch)
			if err != nil {
				t.Fatalf("GetLatestCommit() error = %v", err)
			}

			tt.corrupt(t, mirrorPath)

			var logBuf bytes.Buffer

			log := slog.New(slog.NewTextHandler(&logBuf, nil))

			repairedRepo, err := git.CloneOrUpdateBareMirror(t.Context(), log, "file://"+srcPath, git.MainBranch, mirrorPath,
				false, "", "", false, transport.ProxyOptions{}, 0)
			if err != nil {
				t.Fatalf("repair via CloneOrUpdateBareMirror() error = %v", err)
			}

			if !strings.Contains(logBuf.String(), "bare mirror corruption detected") {
				t.Fatalf("expected corruption repair to be triggered, log output = %q", logBuf.String())
			}

			if !strings.Contains(logBuf.String(), "reason=") || strings.Contains(logBuf.String(), "reason="+git.CorruptionReasonUnknown) {
				t.Fatalf("expected a known corruption reason in the repair log, log output = %q", logBuf.String())
			}

			repairedHash, err := git.GetLatestCommit(repairedRepo, git.MainBranch)
			if err != nil {
				t.Fatalf("GetLatestCommit() after repair error = %v", err)
			}

			if repairedHash != originHash {
				t.Fatalf("repaired mirror commit = %s, want %s", repairedHash, originHash)
			}
		})
	}
}

// TestCloneOrUpdateBareMirror_RepairsEmptyPackfile reproduces issue #2286.
// The server sends no packfile for incremental fetches, so every update of
// the existing mirror fails with "empty packfile". The mirror must be
// deleted and re-cloned on the first failure, and the repair must be
// reported with the empty_packfile reason.
// The test is not parallel because it sets the global repair observer.
func TestCloneOrUpdateBareMirror_RepairsEmptyPackfile(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("empty packfile test requires the git executable: %v", err)
	}

	root := t.TempDir()
	srcPath := filepath.Join(root, "repo.git")
	srcRepo := initLocalTestRepo(t, srcPath)

	backend := &cgi.Handler{
		Path: gitPath,
		Args: []string{"http-backend"},
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"},
	}

	var emptyPacks atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/git-upload-pack") {
			body, readErr := io.ReadAll(req.Body)
			if readErr != nil {
				http.Error(w, readErr.Error(), http.StatusBadRequest)

				return
			}

			// Only an update of an existing mirror sends "have" lines. A clone
			// sends none, so the initial clone and the re-clone get a real pack.
			if bytes.Contains(body, []byte("have ")) {
				emptyPacks.Add(1)
				w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
				_, _ = io.WriteString(w, "0008NAK\n")

				return
			}

			req.Body = io.NopCloser(bytes.NewReader(body))
			req.ContentLength = int64(len(body))
		}

		backend.ServeHTTP(w, req)
	}))
	t.Cleanup(server.Close)

	url := "http://mirror-user:mirror-password@" + server.Listener.Addr().String() + "/repo.git"
	mirrorPath := filepath.Join(t.TempDir(), "mirror")

	if _, err := git.CloneOrUpdateBareMirror(t.Context(), nil, url, git.MainBranch, mirrorPath,
		false, "", "", false, transport.ProxyOptions{}, 0); err != nil {
		t.Fatalf("initial CloneOrUpdateBareMirror() error = %v", err)
	}

	newHash := commitLocalTestFile(t, srcRepo, srcPath, "README.md", "updated\n", "update")

	type repair struct{ repository, reason string }

	var (
		repairsMu sync.Mutex
		repairs   []repair
	)

	git.SetMirrorRepairObserver(func(repository, reason string) {
		repairsMu.Lock()
		defer repairsMu.Unlock()

		repairs = append(repairs, repair{repository: repository, reason: reason})
	})
	t.Cleanup(func() { git.SetMirrorRepairObserver(nil) })

	var logBuf bytes.Buffer

	log := slog.New(slog.NewTextHandler(&logBuf, nil))

	repairedRepo, err := git.CloneOrUpdateBareMirror(t.Context(), log, url, git.MainBranch, mirrorPath,
		false, "", "", false, transport.ProxyOptions{}, 0)
	if err != nil {
		t.Fatalf("update CloneOrUpdateBareMirror() error = %v, log output = %q", err, logBuf.String())
	}

	if emptyPacks.Load() == 0 {
		t.Fatal("expected the update to request an incremental pack")
	}

	if !strings.Contains(logBuf.String(), "reason="+git.CorruptionReasonEmptyPackfile) {
		t.Fatalf("expected an empty_packfile repair, log output = %q", logBuf.String())
	}

	if strings.Contains(logBuf.String(), "mirror-password") {
		t.Fatal("repair log contains the clone URL password")
	}

	repairedHash, err := git.GetLatestCommit(repairedRepo, git.MainBranch)
	if err != nil {
		t.Fatalf("GetLatestCommit() after repair error = %v", err)
	}

	if repairedHash != newHash.String() {
		t.Fatalf("repaired mirror commit = %s, want %s", repairedHash, newHash)
	}

	repairsMu.Lock()
	defer repairsMu.Unlock()

	want := repair{repository: git.GetRepoName(url), reason: git.CorruptionReasonEmptyPackfile}
	if len(repairs) != 1 || repairs[0] != want {
		t.Fatalf("observed repairs = %+v, want [%+v]", repairs, want)
	}
}
