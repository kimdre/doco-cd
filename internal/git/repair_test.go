package git

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/storage/filesystem/dotgit"

	"github.com/kimdre/doco-cd/internal/filesystem"
	sourcecache "github.com/kimdre/doco-cd/internal/source/cache"
)

func TestIsCorruptionError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil error", err: nil, want: false},
		{name: "reference not found", err: ErrInvalidReference, want: true},
		{name: "object not found", err: plumbing.ErrObjectNotFound, want: true},
		{name: "empty ref file", err: fmt.Errorf("fetch failed: %w", dotgit.ErrEmptyRefFile), want: true},
		{name: "malformed packed refs", err: dotgit.ErrPackedRefsBadFormat, want: true},
		{name: "duplicated packed ref", err: dotgit.ErrPackedRefsDuplicatedRef, want: true},
		{name: "symbolic ref target not found", err: dotgit.ErrSymRefTargetNotFound, want: true},
		{name: "wrapped message fallback", err: errors.New("fetch failed: reference not found"), want: true},
		{name: "empty packfile", err: packfile.ErrEmptyPackfile, want: true},
		{name: "wrapped empty packfile", err: fmt.Errorf("compatibility fetch failed: %w", packfile.ErrEmptyPackfile), want: true},
		{
			name: "empty packfile joined with missing remote ref",
			err:  errors.Join(packfile.ErrEmptyPackfile, errMissingRemoteRef),
			want: true,
		},
		{name: "empty packfile text alone", err: errors.New("fetch failed: empty packfile"), want: false},
		{
			name: "authentication failure mentioning an empty packfile",
			err:  fmt.Errorf("%w: empty packfile", transport.ErrAuthenticationRequired),
			want: false,
		},
		{
			name: "missing remote repository mentioning a missing reference",
			err:  fmt.Errorf("%w: reference not found", transport.ErrRepositoryNotFound),
			want: false,
		},
		{
			name: "empty packfile followed by a network failure",
			err: errors.Join(
				packfile.ErrEmptyPackfile,
				&url.Error{Op: "Get", URL: "https://example.com/repo.git", Err: errors.New("connection reset")},
			),
			want: false,
		},
		{
			name: "remote error line mentioning a missing object",
			err:  fmt.Errorf("fetch failed: %w", &pktline.ErrorLine{Text: "upload-pack: object not found"}),
			want: false,
		},
		{
			name: "remote sideband error mentioning a missing object",
			err:  fmt.Errorf("fetch failed: %w", errors.New("unexpected error: upload-pack: object not found")),
			want: false,
		},
		{
			name: "formatted sideband error mentioning a missing reference",
			err:  fmt.Errorf("zlib reset error: %s", errors.New("unexpected error: reference not found")),
			want: false,
		},
		{
			name: "empty packfile joined with a sideband error",
			err:  errors.Join(packfile.ErrEmptyPackfile, errors.New("unexpected error: pack-objects died")),
			want: false,
		},
		{
			name: "unknown sideband channel",
			err:  errors.New("unknown channel \x04object not found"),
			want: false,
		},
		{
			name: "unexpected client error with a missing object",
			err:  plumbing.NewUnexpectedError(plumbing.ErrObjectNotFound),
			want: true,
		},
		{
			name: "empty remote repository joined with an empty packfile",
			err:  errors.Join(packfile.ErrEmptyPackfile, transport.ErrEmptyRemoteRepository),
			want: false,
		},
		{name: "missing remote ref only", err: errMissingRemoteRef, want: false},
		{name: "other error", err: ErrMissingAuthToken, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsCorruptionError(tt.err); got != tt.want {
				t.Fatalf("IsCorruptionError(%v)=%v want %v", tt.err, got, tt.want)
			}
		})
	}
}

// errMissingRemoteRef has the message of gogit.NoMatchingRefSpecError.
// The real type has an unexported refspec field, and its zero value panics in Error().
var errMissingRemoteRef = errors.New(`couldn't find remote ref "refs/tags/main"`)

func TestCorruptionReason(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "nil error", err: nil, want: CorruptionReasonUnknown},
		{name: "not a corruption error", err: ErrMissingAuthToken, want: CorruptionReasonUnknown},
		{name: "empty packfile", err: packfile.ErrEmptyPackfile, want: CorruptionReasonEmptyPackfile},
		{
			// The issue #2286 error: the broad fetch fails with an empty packfile and
			// the tag fallback cannot find the ref. The packfile is the cause.
			name: "empty packfile joined with missing remote ref",
			err: errors.Join(
				fmt.Errorf("compatibility fetch failed: %w", packfile.ErrEmptyPackfile),
				errMissingRemoteRef,
			),
			want: CorruptionReasonEmptyPackfile,
		},
		{
			// A sentinel match wins over an earlier class that only matches by text.
			name: "sentinel before message pattern",
			err:  fmt.Errorf("object not found hint: %w", plumbing.ErrReferenceNotFound),
			want: CorruptionReasonReferenceNotFound,
		},
		{name: "object not found", err: plumbing.ErrObjectNotFound, want: CorruptionReasonObjectNotFound},
		{name: "reference not found", err: plumbing.ErrReferenceNotFound, want: CorruptionReasonReferenceNotFound},
		{name: "invalid reference", err: ErrInvalidReference, want: CorruptionReasonInvalidReference},
		{name: "empty ref file", err: dotgit.ErrEmptyRefFile, want: CorruptionReasonRefFileCorrupt},
		{name: "malformed packed refs", err: dotgit.ErrPackedRefsBadFormat, want: CorruptionReasonRefFileCorrupt},
		{name: "message fallback", err: errors.New("lookup: object not found"), want: CorruptionReasonObjectNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := corruptionReason(tt.err); got != tt.want {
				t.Fatalf("corruptionReason(%v)=%q want %q", tt.err, got, tt.want)
			}
		})
	}
}

func TestSetMirrorRepairObserver_NilResetsToNoop(t *testing.T) {
	var calls int

	SetMirrorRepairObserver(func(string, string) { calls++ })
	t.Cleanup(func() { SetMirrorRepairObserver(nil) })

	notifyMirrorRepairObserver("example.com/owner/repo", CorruptionReasonEmptyPackfile)

	if calls != 1 {
		t.Fatalf("observer calls = %d, want 1", calls)
	}

	SetMirrorRepairObserver(nil)
	notifyMirrorRepairObserver("example.com/owner/repo", CorruptionReasonEmptyPackfile)

	if calls != 1 {
		t.Fatalf("observer calls after reset = %d, want 1", calls)
	}
}

func TestFetchRepository_UsesPathLock(t *testing.T) {
	t.Parallel()

	originPath, clonePath, _ := setupLocalMainRepoAndClone(t)

	repo, err := gogit.PlainOpen(clonePath)
	if err != nil {
		t.Fatalf("open clone: %v", err)
	}

	unlock := sourcecache.AcquirePathLock(clonePath)

	done := make(chan error, 1)
	go func() {
		done <- FetchRepository(t.Context(), repo, originPath, false, transport.ProxyOptions{}, nil, 0)
	}()

	select {
	case err := <-done:
		unlock()
		t.Fatalf("fetch completed while path lock was held: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	unlock()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("fetch failed after path lock release: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fetch did not complete after path lock release")
	}
}

// setupLocalMainRepoAndClone creates a local origin repository with two
// commits on "main" and a checked-out clone of it, returning both paths and
// the origin's main commit hash. Shared by tests that need ordinary fetch/
// reference plumbing against a working-tree clone (not a bare mirror).
func setupLocalMainRepoAndClone(t *testing.T) (originPath string, clonePath string, originMain plumbing.Hash) {
	t.Helper()

	base := t.TempDir()
	originPath = filepath.Join(base, "origin")
	clonePath = filepath.Join(base, "clone")

	originRepo, err := gogit.PlainInit(originPath, false)
	if err != nil {
		t.Fatalf("init origin: %v", err)
	}

	firstHash := commitFile(t, originRepo, originPath, "README.md", "hello\n", "initial commit")

	if err := originRepo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName("main"), firstHash)); err != nil {
		t.Fatalf("set main ref: %v", err)
	}

	if err := originRepo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.NewBranchReferenceName("main"))); err != nil {
		t.Fatalf("set HEAD->main: %v", err)
	}

	_ = originRepo.Storer.RemoveReference(plumbing.NewBranchReferenceName("master"))

	originMain = commitFile(t, originRepo, originPath, "README.md", "hello from main\n", "main update")

	clonedRepo, err := gogit.PlainClone(clonePath, false, &gogit.CloneOptions{
		URL:           originPath,
		RemoteName:    RemoteName,
		ReferenceName: plumbing.NewBranchReferenceName("main"),
	})
	if err != nil {
		t.Fatalf("clone repo: %v", err)
	}

	latest, err := GetLatestCommit(clonedRepo, MainBranch)
	if err != nil {
		t.Fatalf("GetLatestCommit(%s): %v", MainBranch, err)
	}

	if latest != originMain.String() {
		t.Fatalf("latest commit mismatch: got %s want %s", latest, originMain)
	}

	return originPath, clonePath, originMain
}

func commitFile(t *testing.T, repo *gogit.Repository, repoPath, relPath, content, msg string) plumbing.Hash {
	t.Helper()

	filePath := filepath.Join(repoPath, relPath)
	if err := os.MkdirAll(filepath.Dir(filePath), filesystem.PermDir); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(filePath), err)
	}

	if err := os.WriteFile(filePath, []byte(content), filesystem.PermOwner); err != nil {
		t.Fatalf("write %s: %v", relPath, err)
	}

	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}

	if _, err := wt.Add(relPath); err != nil {
		t.Fatalf("git add %s: %v", relPath, err)
	}

	hash, err := wt.Commit(msg, &gogit.CommitOptions{
		Author: &object.Signature{
			Name:  "repair-test",
			Email: "repair-test@example.com",
			When:  time.Now(),
		},
	})
	if err != nil {
		t.Fatalf("commit %q: %v", msg, err)
	}

	return hash
}

func BenchmarkIsCorruptionError(b *testing.B) {
	err := errors.New("reference not found")

	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_ = IsCorruptionError(err)
	}
}
