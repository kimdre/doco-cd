package git

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"

	"github.com/kimdre/doco-cd/internal/filesystem"
	"github.com/kimdre/doco-cd/internal/git/ssh"
)

// CloneOrUpdateBareMirror ensures a bare, checkout-free mirror of cloneURL
// exists at path and that ref is fetched into it, then returns the opened repository.
//
// It backs store.GitStore's mirror clone. This mirror never checks anything
// out: GitStore reads tree objects directly (ExportTree) and materializes
// submodules itself from tree objects, so the mirror only ever needs fetched objects and refs.
//
// After a clone or fetch, the mirror's packfiles are reported to the
// MirrorPackObserver and consolidated once they exceed
// mirrorCompactPackThreshold. Compaction deletes packs, so the returned handle
// must not be read once the lock is released: a concurrent update may compact
// the mirror underneath it. Readers that outlive this call take the mirror's
// shared lock and open a fresh handle instead (see WithMirrorRead).
func CloneOrUpdateBareMirror(
	ctx context.Context,
	log *slog.Logger,
	cloneURL, ref, path string,
	private bool,
	sshPrivateKey, sshPrivateKeyPassphrase string,
	skipTLSVerify bool, proxyOpts transport.ProxyOptions,
	depth int,
) (*git.Repository, error) {
	if log == nil {
		log = slog.Default()
	}

	auth, err := GetAuthMethod(cloneURL, sshPrivateKey, sshPrivateKeyPassphrase)
	if err != nil {
		return nil, fmt.Errorf("failed to get auth method: %w", err)
	}

	if auth == nil && private {
		return nil, fmt.Errorf("%w: no HTTP(S) credentials are scoped to host %q, add it to GIT_AUTH_DOMAINS",
			ErrMissingAuthToken, parseGitHost(cloneURL))
	}

	depth = effectiveDepth(cloneURL, depth)

	unlock := AcquireExclusiveMirrorLock(path)
	defer unlock()

	ctx, cancel := context.WithTimeout(ctx, syncSettings.Load().timeout)
	defer cancel()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	repo, err := cloneOrFetchBareMirrorLocked(ctx, log, cloneURL, ref, path, skipTLSVerify, proxyOpts, auth, depth)
	if err != nil {
		return nil, err
	}

	// Fresh clones are reported as well: a mirror that is rarely fetched
	// afterwards, such as a submodule's, would otherwise never be.
	if !compactBareMirrorLocked(log, repo, path, GetRepoName(cloneURL)) {
		return repo, nil
	}

	// repo still indexes the packs compaction just replaced; hand out a handle
	// that only sees the consolidated pack.
	repo, err = git.PlainOpen(path)
	if err != nil {
		return nil, fmt.Errorf("failed to reopen bare mirror at %s after compaction: %w", path, err)
	}

	return repo, nil
}

// cloneOrFetchBareMirrorLocked clones the bare mirror at path, or fetches ref
// into it if it already exists, while the caller holds path's exclusive lock.
func cloneOrFetchBareMirrorLocked(
	ctx context.Context,
	log *slog.Logger,
	cloneURL, ref, path string,
	skipTLSVerify bool, proxyOpts transport.ProxyOptions,
	auth transport.AuthMethod, depth int,
) (*git.Repository, error) {
	repo, err := git.PlainOpen(path)

	switch {
	case errors.Is(err, git.ErrRepositoryNotExists):
		if legacyCheckoutExists(path) {
			// A legacy .git checkout still sits next to the mirror path: startup
			// migration deferred its bootstrap (e.g. a running container still
			// references the old layout). Cloning a fresh, independent mirror here
			// would silently coexist with the un-migrated legacy content instead
			// of replacing it, duplicating history and artifacts. Fail clearly and
			// retryably instead; migration retries this repository on the next
			// doco-cd restart or once the legacy container stops.
			return nil, fmt.Errorf("%w: %s", ErrLegacyCheckoutNotMigrated, filepath.Dir(path))
		}

		log.Debug("cloning bare mirror",
			slog.String("url", cloneURL),
			slog.String("reference", ref),
			slog.String("path", path))

		return cloneBareMirrorLocked(ctx, path, cloneURL, ref, skipTLSVerify, proxyOpts, auth, depth)
	case err != nil:
		return nil, fmt.Errorf("failed to open bare mirror at %s: %w", path, err)
	}

	if bareMirrorNeedsReclone(path, depth) {
		log.Info("git depth configuration changed, re-cloning bare mirror",
			slog.String("path", path),
			slog.Int("requested_depth", depth))

		if err := os.RemoveAll(filepath.Clean(path)); err != nil {
			return nil, fmt.Errorf("failed to remove bare mirror for re-clone: %w", err)
		}

		return cloneBareMirrorLocked(ctx, path, cloneURL, ref, skipTLSVerify, proxyOpts, auth, depth)
	}

	if err := updateRemoteURL(repo, cloneURL); err != nil {
		return nil, err
	}

	if err := fetchRepositoryLocked(ctx, repo, cloneURL, ref, skipTLSVerify, proxyOpts, auth, depth); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%w: %w", ErrFetchFailed, ctx.Err())
		}

		if !isRefNamespaceError(err) {
			if reason := corruptionReason(err); reason != CorruptionReasonUnknown {
				return repairBareMirrorLocked(ctx, log, err, reason, path, cloneURL, ref, skipTLSVerify, proxyOpts, auth, depth)
			}
		}

		return nil, fmt.Errorf("%w: %w", ErrFetchFailed, err)
	}

	exists, existsErr := fetchedReferenceExistsAfterFetch(repo, ref)
	if existsErr == nil && !exists {
		if depth <= 0 {
			return nil, fmt.Errorf("%w: %w: %s", ErrFetchFailed, ErrInvalidReference, ref)
		}

		if deepenErr := deepenBareMirror(ctx, repo, cloneURL, ref, skipTLSVerify, proxyOpts, auth, depth); deepenErr != nil {
			return nil, deepenErr
		}
	}

	return repo, nil
}

// legacyCheckoutExists reports whether mirrorPath's parent directory still
// holds a legacy, non-bare ".git" checkout. mirrorPath is expected to be
// "<repoDir>/mirror"; its parent is the repository directory the pre-store-layout
// checkout used directly.
func legacyCheckoutExists(mirrorPath string) bool {
	_, err := git.PlainOpen(filepath.Join(filepath.Dir(mirrorPath), ".git"))
	return err == nil
}

// cloneBareMirrorLocked clones a bare mirror while the caller holds path's lock.
func cloneBareMirrorLocked(ctx context.Context, path, url, ref string, skipTLSVerify bool, proxyOpts transport.ProxyOptions, auth transport.AuthMethod, depth int) (*git.Repository, error) {
	path = filepath.Clean(path)

	if err := os.MkdirAll(path, filesystem.PermDir); err != nil {
		return nil, fmt.Errorf("failed to create directory %s: %w", path, err)
	}

	opts := &git.CloneOptions{
		RemoteName: RemoteName,
		URL:        url,
		Tags:       git.AllTags,
		Auth:       auth,
		Depth:      depth,
	}

	if IsSSH(url) {
		err := retrier(ctx).Do(func() error {
			return ssh.AddToKnownHosts(ctx, url)
		})
		if err != nil {
			return nil, fmt.Errorf("failed to add host to known_hosts: %w", err)
		}

		opts.URL = ConvertSSHUrl(url)
	} else if !IsLocalFile(url) {
		opts.InsecureSkipTLS = skipTLSVerify

		if proxyOpts != (transport.ProxyOptions{}) {
			opts.ProxyOptions = proxyOpts
		}
	}

	repo, err := cloneBareWithRetry(ctx, path, opts)
	if err != nil && IsSSH(url) && ssh.IsHostKeyMismatchError(err) {
		if refreshErr := ssh.RefreshKnownHost(ctx, url); refreshErr != nil {
			if !errors.Is(refreshErr, ssh.ErrKnownHostsUserManaged) {
				return nil, fmt.Errorf("failed to refresh host key after mismatch: %w", refreshErr)
			}
		} else {
			repo, err = cloneBareWithRetry(ctx, path, opts)
		}
	}

	// A leftover partial clone from an earlier crashed run can leave files or
	// a remote already configured. The path lock rules out another clone in
	// this process, so remove the partial directory and try once more.
	if err != nil && (errors.Is(err, git.ErrRemoteExists) || errors.Is(err, git.ErrRepositoryAlreadyExists)) {
		if removeErr := os.RemoveAll(path); removeErr != nil {
			return nil, fmt.Errorf("failed to clean up partial bare mirror: %w", removeErr)
		}

		if mkdirErr := os.MkdirAll(path, filesystem.PermDir); mkdirErr != nil {
			return nil, fmt.Errorf("failed to recreate directory %s: %w", path, mkdirErr)
		}

		repo, err = cloneBareWithRetry(ctx, path, opts)
	}

	if err != nil {
		return nil, fmt.Errorf("clone failed: %w", err)
	}

	// A clone brings only branches and tags; a pinned commit may be reachable from neither.
	if plumbing.IsHash(ref) {
		if err := fetchRepositoryLocked(ctx, repo, url, ref, skipTLSVerify, proxyOpts, auth, depth); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrFetchFailed, err)
		}
	}

	exists, existsErr := fetchedReferenceExistsAfterFetch(repo, ref)
	if existsErr == nil && !exists {
		if depth > 0 {
			if deepenErr := deepenBareMirror(ctx, repo, url, ref, skipTLSVerify, proxyOpts, auth, depth); deepenErr != nil {
				return nil, deepenErr
			}

			return repo, nil
		}

		return nil, fmt.Errorf("%w: %w: %s", ErrFetchFailed, ErrInvalidReference, ref)
	}

	return repo, nil
}

// cloneBareWithRetry attempts a bare clone, retrying on transient errors.
func cloneBareWithRetry(ctx context.Context, path string, opts *git.CloneOptions) (*git.Repository, error) {
	var repo *git.Repository

	err := retrier(ctx).Do(func() error {
		var err error

		repo, err = git.PlainCloneContext(ctx, path, true, opts)

		return wrapObjectFormatError(err)
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		return nil, err
	}

	return repo, nil
}

// repairBareMirrorLocked re-clones a bare mirror after its fetch reported corruption.
func repairBareMirrorLocked(
	ctx context.Context,
	log *slog.Logger, cause error,
	reason, path, url, ref string,
	skipTLSVerify bool, proxyOpts transport.ProxyOptions,
	auth transport.AuthMethod, depth int,
) (*git.Repository, error) {
	repository := GetRepoName(url)

	log.Warn("bare mirror corruption detected, re-cloning",
		slog.String("repository", repository),
		slog.String("reason", reason),
		slog.String("path", path),
		slog.String("error", FormatGitErrorMessage(cause)))

	if err := os.RemoveAll(filepath.Clean(path)); err != nil {
		return nil, fmt.Errorf("failed to remove corrupted bare mirror at %s: %w", path, err)
	}

	// Count deletions, not successful clones. A failed re-clone still counts.
	notifyMirrorRepairObserver(repository, reason)

	repo, err := cloneBareMirrorLocked(ctx, path, url, ref, skipTLSVerify, proxyOpts, auth, depth)
	if err != nil {
		return nil, fmt.Errorf("failed to re-clone bare mirror during repair: %w", err)
	}

	return repo, nil
}

// deepenBareMirror incrementally deepens a shallow bare mirror to resolve an
// unreachable ref, trying depth×2, depth×4, then a full fetch (depth 0).
// It mirrors deepenAndCheckout's step sequence without the checkout step.
func deepenBareMirror(ctx context.Context, repo *git.Repository, url, ref string, skipTLSVerify bool, proxyOpts transport.ProxyOptions, auth transport.AuthMethod, currentDepth int) error {
	steps := []int{currentDepth * 2, currentDepth * 4, 0}

	for _, newDepth := range steps {
		if err := fetchRepositoryLocked(ctx, repo, url, ref, skipTLSVerify, proxyOpts, auth, newDepth); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			if isRefNamespaceError(err) || isNonRecoverableError(err) {
				return fmt.Errorf("non-recoverable error during deepen: %w", err)
			}

			continue
		}

		exists, existsErr := fetchedReferenceExistsAfterFetch(repo, ref)
		if existsErr == nil && exists {
			return nil
		}
	}

	return fmt.Errorf("%w: reference %s not reachable even after full fetch", ErrInvalidReference, ref)
}

// bareMirrorNeedsReclone reports whether the on-disk bare mirror's shallow
// state does not match the requested depth. It mirrors needsReclone, but a
// bare repository's git-dir *is* its root - there is no ".git" subdirectory
// to look inside.
func bareMirrorNeedsReclone(repoPath string, depth int) bool {
	repoPath = filepath.Clean(repoPath)
	shallowFile := filepath.Join(repoPath, "shallow")

	_, err := os.Stat(shallowFile)
	isShallow := err == nil

	wantShallow := depth > 0

	return isShallow != wantShallow
}
