package git

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/avast/retry-go/v5"
	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"

	"github.com/kimdre/doco-cd/internal/git/ssh"
	sourcecache "github.com/kimdre/doco-cd/internal/source/cache"
)

func init() {
	// Required for cloning from Azure DevOps repositories with go-git v5.
	// Configure the package-level transport setting once to keep clones race-free.
	transport.UnsupportedCapabilities = []capability.Capability{
		capability.ThinPack,
	}

	SetRetryConfig(DefaultRetryAttempts, DefaultRetryDelay)
}

// Default Git retry settings. They apply until SetRetryConfig is called.
const (
	DefaultRetryAttempts uint = 3
	DefaultRetryDelay         = 250 * time.Millisecond

	// maxRetryDelay caps the exponential backoff, so a high attempt count does not wait for hours.
	maxRetryDelay = time.Minute
)

// sharedRetrier holds the retry configuration for git operations that may fail
// due to transient issues like network errors or temporary repository states.
var sharedRetrier atomic.Pointer[retry.Retrier]

// SetRetryConfig sets the number of tries and the base backoff delay for git
// clone and fetch operations. Zero attempts would retry forever in retry-go,
// so values below 1 are raised to 1. Negative delays are set to zero.
func SetRetryConfig(attempts uint, delay time.Duration) {
	sharedRetrier.Store(newRetrier(max(attempts, 1), max(delay, 0)))
}

func newRetrier(attempts uint, delay time.Duration) *retry.Retrier {
	return retry.New(
		retry.Attempts(attempts),
		retry.Delay(delay),
		retry.MaxDelay(maxRetryDelay),
		retry.DelayType(retry.BackOffDelay),
		retry.RetryIf(isTransientError),
	)
}

// retrier returns the current shared retrier.
func retrier() *retry.Retrier {
	return sharedRetrier.Load()
}

// isTransientError reports whether a remote git failure is worth retrying.
// It matches transient network errors, timeouts, and HTTP 429 or 5xx responses.
func isTransientError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}

	// go-git wraps transport failures without Unwrap, so peel UnexpectedError layers first.
	for {
		unexpected, ok := errors.AsType[*plumbing.UnexpectedError](err)
		if !ok {
			break
		}

		if unexpected == nil || unexpected.Err == nil {
			return false
		}

		err = unexpected.Err
	}

	if errors.Is(err, context.Canceled) {
		return false
	}

	if httpErr, ok := errors.AsType[*githttp.Err](err); ok {
		if httpErr.Response == nil {
			return false
		}

		code := httpErr.Response.StatusCode

		return code >= http.StatusInternalServerError || code == http.StatusTooManyRequests
	}

	if isPermanentTransportError(err) {
		return false
	}

	if dnsErr, ok := errors.AsType[*net.DNSError](err); ok {
		return dnsErr.IsTimeout || dnsErr.IsTemporary || !dnsErr.IsNotFound
	}

	if _, ok := errors.AsType[*net.OpError](err); ok {
		return true
	}

	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}

	if _, ok := errors.AsType[*url.Error](err); ok {
		return true
	}

	netErr, ok := errors.AsType[net.Error](err)

	return ok && netErr.Timeout()
}

// isPermanentTransportError reports transport errors caused by invalid input,
// certificate verification failures, or SSH host-key mismatches. Retrying them
// with backoff cannot succeed without a config or server change.
func isPermanentTransportError(err error) bool {
	if ssh.IsHostKeyMismatchError(err) || isCertificateError(err) {
		return true
	}

	if urlErr, ok := errors.AsType[*url.Error](err); ok && urlErr.Op == "parse" {
		return true
	}

	if _, ok := errors.AsType[*net.AddrError](err); ok {
		return true
	}

	_, ok := errors.AsType[net.InvalidAddrError](err)

	return ok
}

func isCertificateError(err error) bool {
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return true
	}

	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return true
	}

	if _, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		return true
	}

	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return true
	}

	if _, ok := errors.AsType[x509.SystemRootsError](err); ok {
		return true
	}

	_, ok := errors.AsType[tls.RecordHeaderError](err)

	return ok
}

// updateRemoteURL updates the remote URL of the repository.
func updateRemoteURL(repo *git.Repository, url string) error {
	// Update remote URL in case it has changed
	remote, err := repo.Remote(RemoteName)
	if err != nil {
		// If remote does not exist, create it with the provided URL
		c := &config.RemoteConfig{Name: RemoteName}
		if IsSSH(url) {
			c.URLs = []string{ConvertSSHUrl(url)}
		} else {
			c.URLs = []string{url}
		}

		_, createErr := repo.CreateRemote(c)
		if createErr != nil {
			return fmt.Errorf("failed to create remote %s: %w", RemoteName, createErr)
		}

		return nil
	}

	c := remote.Config()

	var newUrl []string
	if IsSSH(url) {
		newUrl = []string{ConvertSSHUrl(url)}
	} else {
		newUrl = []string{url}
	}

	if slices.Compare(c.URLs, newUrl) == 0 {
		// No change in URL
		return nil
	}

	c.URLs = newUrl

	err = repo.DeleteRemote(RemoteName)
	if err != nil {
		return fmt.Errorf("failed to delete remote %s: %w", RemoteName, err)
	}

	_, err = repo.CreateRemote(c)
	if err != nil {
		return fmt.Errorf("failed to create remote %s: %w", RemoteName, err)
	}

	return nil
}

// OpenRepository opens an existing git repository at the specified path.
// This is a lightweight operation that doesn't fetch or update the repository.
func OpenRepository(path string) (*git.Repository, error) {
	return git.PlainOpen(path)
}

// effectiveDepth returns the usable clone/fetch depth for a URL.
// Local file:// repositories are always fetched in full: the in-process transport
// used for them (see local_transport.go) does not implement git's shallow capability,
// so any depth > 0 would fail the transfer outright.
func effectiveDepth(url string, depth int) int {
	if depth > 0 && IsLocalFile(url) {
		slog.Debug("ignoring shallow depth for local filesystem repository",
			slog.String("url", url),
			slog.Int("requested_depth", depth))

		return 0
	}

	return depth
}

// FetchRepository fetches updates from the remote repository, including all branches and tags, and prunes deleted references.
// If depth > 0, a shallow fetch is performed with the specified number of commits.
// It acquires the repository lock; already-locked callers use fetchRepositoryLocked.
func FetchRepository(repo *git.Repository, url string, skipTLSVerify bool, proxyOpts transport.ProxyOptions, auth transport.AuthMethod, depth int) error {
	unlock, err := acquireFetchLock(repo)
	if err != nil {
		return err
	}
	defer unlock()

	return fetchRepositoryLocked(repo, url, "", skipTLSVerify, proxyOpts, auth, depth)
}

// FetchRepositoryReference fetches the requested reference using focused refspecs
// where possible and falls back to the compatibility all-refs transfer as needed.
// It acquires the repository lock; already-locked callers use fetchRepositoryLocked.
func FetchRepositoryReference(repo *git.Repository, url, ref string, skipTLSVerify bool, proxyOpts transport.ProxyOptions, auth transport.AuthMethod, depth int) error {
	unlock, err := acquireFetchLock(repo)
	if err != nil {
		return err
	}
	defer unlock()

	return fetchRepositoryLocked(repo, url, ref, skipTLSVerify, proxyOpts, auth, depth)
}

// acquireFetchLock acquires a lock for the repository to prevent concurrent fetches.
// It returns a function to release the lock and any error encountered while acquiring it.
func acquireFetchLock(repo *git.Repository) (func(), error) {
	worktree, err := repo.Worktree()
	if err == nil {
		return sourcecache.AcquirePathLock(worktree.Filesystem.Root()), nil
	}

	if !errors.Is(err, git.ErrIsBareRepository) {
		return nil, fmt.Errorf("locate repository for fetch lock: %w", err)
	}

	filesystemStorage, ok := repo.Storer.(interface{ Filesystem() billy.Filesystem })
	if !ok {
		// In-memory repositories have no shared on-disk mirror to lock.
		return func() {}, nil
	}

	return AcquireExclusiveMirrorLock(filesystemStorage.Filesystem().Root()), nil
}

// fetchRepositoryLocked fetches a repository while the caller holds its path lock.
func fetchRepositoryLocked(repo *git.Repository, url, ref string, skipTLSVerify bool, proxyOpts transport.ProxyOptions, auth transport.AuthMethod, depth int) error {
	depth = effectiveDepth(url, depth)

	newFetchOptions := func(refSpecs []config.RefSpec, tags git.TagMode) *git.FetchOptions {
		opts := &git.FetchOptions{
			RemoteName: RemoteName,
			RemoteURL:  url,
			RefSpecs:   refSpecs,
			Prune:      true,
			Auth:       auth,
			Depth:      depth,
			Tags:       tags,
		}

		if IsSSH(url) {
			opts.RemoteURL = ConvertSSHUrl(url)
		} else if !IsLocalFile(url) {
			opts.InsecureSkipTLS = skipTLSVerify

			if proxyOpts != (transport.ProxyOptions{}) {
				opts.ProxyOptions = proxyOpts
			}
		}

		return opts
	}

	// SSH auth when key is provided.
	if IsSSH(url) {
		err := retrier().Do(func() error {
			return ssh.AddToKnownHosts(url)
		})
		if err != nil {
			return fmt.Errorf("failed to add host to known_hosts: %w", err)
		}
	}

	withRetry := func(operation func() error) error {
		err := retrier().Do(operation)
		if err != nil && IsSSH(url) && ssh.IsHostKeyMismatchError(err) {
			if refreshErr := ssh.RefreshKnownHost(url); refreshErr != nil {
				if !errors.Is(refreshErr, ssh.ErrKnownHostsUserManaged) {
					return fmt.Errorf("failed to refresh host key after mismatch: %w", refreshErr)
				}
			} else {
				err = retrier().Do(operation)
			}
		}

		return err
	}

	// fetchWithRefNamespaceRecovery attempts a fetch and recovers from a ref namespace error by removing the namespace and retrying.
	fetch := func(opts *git.FetchOptions) error {
		return fetchWithRefNamespaceRecovery(repo, opts, func() error {
			return withRetry(func() error {
				err := repo.Fetch(opts)
				if errors.Is(err, git.NoErrAlreadyUpToDate) {
					return nil
				}

				return err
			})
		}, func() ([]*plumbing.Reference, error) {
			remote := git.NewRemote(repo.Storer, &config.RemoteConfig{Name: opts.RemoteName, URLs: []string{opts.RemoteURL}})

			var refs []*plumbing.Reference

			err := withRetry(func() error {
				var err error

				refs, err = remote.List(&git.ListOptions{
					Auth: opts.Auth, InsecureSkipTLS: opts.InsecureSkipTLS,
					ClientCert: opts.ClientCert, ClientKey: opts.ClientKey,
					CABundle: opts.CABundle, ProxyOptions: opts.ProxyOptions,
				})

				return err
			})

			return refs, err
		})
	}

	if ref == "" {
		return fetch(newFetchOptions([]config.RefSpec{refSpecAllBranches, refSpecAllTags}, git.AllTags))
	}

	var focusedErr error

	for _, refSpecs := range focusedFetchRefSpecs(ref) {
		destination, destinationErr := focusedFetchDestination(refSpecs)
		if destinationErr != nil {
			return destinationErr
		}

		err := fetch(newFetchOptions(refSpecs, git.NoTags))
		if err != nil {
			if !isFocusedFetchFallbackError(err) {
				return err
			}

			// go-git rejects a refspec whose source is missing on the remote before
			// it prunes anything, so the stale destination is removed here. Leaving
			// it in place would shadow the reference that still exists remotely.
			if errors.Is(err, git.NoMatchingRefSpecError{}) {
				if pruneErr := removeReferenceIfExists(repo, destination); pruneErr != nil {
					return fmt.Errorf("failed to prune stale reference %s: %w", destination, pruneErr)
				}
			}

			focusedErr = errors.Join(focusedErr, err)

			continue
		}

		exists, existsErr := referenceExists(repo, destination)
		if existsErr != nil {
			return fmt.Errorf("failed to validate focused fetch for %s: %w", ref, existsErr)
		}

		if exists {
			return nil
		}

		focusedErr = errors.Join(focusedErr, fmt.Errorf("focused fetch did not make reference %s reachable", ref))
	}

	broadErr := fetch(newFetchOptions([]config.RefSpec{refSpecAllBranches, refSpecAllTags}, git.AllTags))
	if broadErr != nil {
		if focusedErr != nil {
			return errors.Join(focusedErr, fmt.Errorf("compatibility fetch failed: %w", broadErr))
		}

		return broadErr
	}

	if plumbing.IsHash(ref) {
		if err := fetchPinnedCommit(repo, ref, func(refSpec config.RefSpec) error {
			return fetch(newFetchOptions([]config.RefSpec{refSpec}, git.NoTags))
		}); err != nil {
			return err
		}
	}

	return nil
}

// fetchPinnedCommit fetches a commit by its SHA when the all-refs fetch did not bring it.
// A pinned commit may be reachable from no branch or tag any more, e.g. after a rebase,
// while the remote still serves it by SHA.
// If the remote does not serve the SHA, the caller's reference check reports
// it as missing rather than treating go-git's "object not found" as corruption.
func fetchPinnedCommit(repo *git.Repository, sha string, fetch func(config.RefSpec) error) error {
	if err := repo.Storer.HasEncodedObject(plumbing.NewHash(sha)); err == nil {
		return nil
	} else if !errors.Is(err, plumbing.ErrObjectNotFound) {
		return fmt.Errorf("check pinned commit %s: %w", sha, err)
	}

	if err := fetch(config.RefSpec(fmt.Sprintf(refSpecPinnedCommit, sha, sha))); err != nil {
		if errors.Is(err, git.ErrExactSHA1NotSupported) ||
			errors.Is(err, git.NoMatchingRefSpecError{}) ||
			errors.Is(err, plumbing.ErrObjectNotFound) {
			slog.Warn("failed to fetch pinned commit by SHA",
				slog.String("commit", sha),
				slog.String("error", FormatGitErrorMessage(err)))

			return nil
		}

		return fmt.Errorf("fetch pinned commit %s: %w", sha, err)
	}

	return nil
}

// focusedFetchDestination returns the destination reference a focused refspec writes to.
func focusedFetchDestination(refSpecs []config.RefSpec) (plumbing.ReferenceName, error) {
	if len(refSpecs) != 1 {
		return "", fmt.Errorf("expected exactly one focused refspec, got %d", len(refSpecs))
	}

	_, destination, ok := strings.Cut(string(refSpecs[0]), ":")
	if !ok {
		return "", fmt.Errorf("focused refspec has no destination: %s", refSpecs[0])
	}

	name := plumbing.ReferenceName(strings.TrimPrefix(destination, "+"))
	if !name.IsSafe() {
		return "", fmt.Errorf("focused refspec has unsafe destination: %s", refSpecs[0])
	}

	return name, nil
}

// referenceExists reports whether name is present in the repository.
func referenceExists(repo *git.Repository, name plumbing.ReferenceName) (bool, error) {
	_, err := repo.Reference(name, false)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	return true, nil
}

// removeReferenceIfExists deletes name when it is still present in the repository.
func removeReferenceIfExists(repo *git.Repository, name plumbing.ReferenceName) error {
	exists, err := referenceExists(repo, name)
	if err != nil || !exists {
		return err
	}

	return repo.Storer.RemoveReference(name)
}

// isFocusedFetchFallbackError determines if a fetch error should trigger a fallback to the compatibility all-refs fetch.
func isFocusedFetchFallbackError(err error) bool {
	return err != nil && !isRefNamespaceError(err) && !isNonRecoverableError(err) &&
		!errors.Is(err, transport.ErrRepositoryNotFound) &&
		!errors.Is(err, transport.ErrEmptyRemoteRepository)
}

// focusedFetchRefSpecs returns the branch-first attempts needed to fetch ref.
// Unknown, pseudo, and commit references intentionally return no focused plans so
// the caller uses the compatibility all-refs fetch.
func focusedFetchRefSpecs(ref string) [][]config.RefSpec {
	switch {
	case strings.HasPrefix(ref, BranchPrefix):
		name := strings.TrimPrefix(ref, BranchPrefix)
		if plumbing.NewBranchReferenceName(name).IsSafe() {
			return [][]config.RefSpec{{config.RefSpec(fmt.Sprintf(refSpecSingleBranch, name, name))}}
		}
	case strings.HasPrefix(ref, TagPrefix):
		name := strings.TrimPrefix(ref, TagPrefix)
		if plumbing.NewTagReferenceName(name).IsSafe() {
			return [][]config.RefSpec{{config.RefSpec(fmt.Sprintf(refSpecSingleTag, name, name))}}
		}
	// A one-level name that is safe on its own is a pseudo-ref such as HEAD or
	// FETCH_HEAD, which cannot be resolved to a single branch or tag refspec.
	case !strings.HasPrefix(ref, "refs/") && !plumbing.IsHash(ref) && !plumbing.ReferenceName(ref).IsSafe():
		branch := plumbing.NewBranchReferenceName(ref)

		tag := plumbing.NewTagReferenceName(ref)
		if branch.IsSafe() && tag.IsSafe() {
			return [][]config.RefSpec{
				{config.RefSpec(fmt.Sprintf(refSpecSingleBranch, ref, ref))},
				{config.RefSpec(fmt.Sprintf(refSpecSingleTag, ref, ref))},
			}
		}
	}

	return nil
}
