package deploy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"

	gitInternal "github.com/kimdre/doco-cd/internal/git"
	sourcecache "github.com/kimdre/doco-cd/internal/source/cache"
	"github.com/kimdre/doco-cd/internal/source/store"
)

// AutoDiscoveryOrigin describes the auto-discovery config that discovered a deployment config.
type AutoDiscoveryOrigin struct {
	// WorkingDirectory is the directory the auto-discovery config scans, relative to the source root.
	WorkingDirectory string
	// Reference is the reference the auto-discovery config scans.
	Reference string
	// RepositoryURL is the repository the auto-discovery config scans. Empty means the job's own source.
	RepositoryURL string
	// ConfigTarget is the deployment config target that owns this discovery scope.
	ConfigTarget string
	// Context is the base config's Docker context, including when the scope discovers no deployments.
	Context string
	// Swarm is the base config's deployment mode and Swarm settings.
	Swarm SwarmConfig
	// WebhookEventFilter is the webhook event filter of the auto-discovery config. Nested configs can
	// override the filter of a discovered deployment, so it is kept separately.
	WebhookEventFilter string
	// Revision is the Git revision the deployment was discovered in. Empty if unknown.
	Revision string
	// MirrorDir is the Git mirror Revision was resolved in. Empty if Revision is.
	MirrorDir string
	// Settings are the auto-discovery settings of the config.
	Settings AutoDiscoveryConfig
	// Pause is the base config's pause intent, before any discovered child overrides.
	Pause bool
	// ReconciliationEnabled controls recovery of children no longer found by this root.
	ReconciliationEnabled bool
}

// ResolvedConfigs keeps configured discovery scopes even when they discover no deployments.
type ResolvedConfigs struct {
	Configs []*Config
	Origins []AutoDiscoveryOrigin
}

// autoDiscoveryOrigin returns the origin of a deployment config discovered by base.
func autoDiscoveryOrigin(base *Config, revision string) *AutoDiscoveryOrigin {
	return &AutoDiscoveryOrigin{
		WorkingDirectory:      path.Clean(base.WorkingDirectory),
		Reference:             base.Reference,
		RepositoryURL:         string(base.RepositoryUrl),
		ConfigTarget:          base.Internal.ConfigTarget,
		Context:               base.Context,
		Swarm:                 base.Swarm,
		WebhookEventFilter:    base.WebhookEventFilter,
		Revision:              revision,
		Settings:              base.AutoDiscovery,
		Pause:                 base.Pause,
		ReconciliationEnabled: base.Reconciliation.Enabled,
	}
}

// PauseForAutoDiscoveryOrigin returns the current base-root pause intent for a previously discovered config.
// Callers must prefer exact current child configs. Root identity ignores revision, mode, and nested child overrides.
func PauseForAutoDiscoveryOrigin(dc *Config, origins []AutoDiscoveryOrigin) (bool, bool) {
	pause, _, found := ControlsForAutoDiscoveryOrigin(dc, origins)

	return pause, found
}

// ControlsForAutoDiscoveryOrigin returns current root controls for a previously discovered config.
func ControlsForAutoDiscoveryOrigin(dc *Config, origins []AutoDiscoveryOrigin) (pause, reconciliation, found bool) {
	if dc == nil || dc.Internal.AutoDiscoveryOrigin == nil {
		return false, false, false
	}

	previous := *dc.Internal.AutoDiscoveryOrigin
	if previous.ConfigTarget == "" {
		previous.ConfigTarget = dc.Internal.ConfigTarget
	}

	reconciliation = true

	for _, current := range origins {
		if !sameAutoDiscoveryOwner(previous, current) {
			continue
		}

		found = true
		pause = pause || current.Pause
		reconciliation = reconciliation && current.ReconciliationEnabled
	}

	return pause, reconciliation, found
}

// SameOwner compares discovery roots without their revision or current controls.
func (o AutoDiscoveryOrigin) SameOwner(other AutoDiscoveryOrigin) bool {
	return sameAutoDiscoveryOwner(o, other)
}

// sameAutoDiscoveryOwner reports whether previous and current describe the same auto-discovery config, ignoring revision and mirror.
func sameAutoDiscoveryOwner(previous, current AutoDiscoveryOrigin) bool {
	if path.Clean(previous.WorkingDirectory) != path.Clean(current.WorkingDirectory) ||
		strings.TrimSpace(previous.ConfigTarget) != strings.TrimSpace(current.ConfigTarget) {
		return false
	}

	previousSource, currentSource := strings.TrimSpace(previous.RepositoryURL), strings.TrimSpace(current.RepositoryURL)
	if (previousSource == "") != (currentSource == "") ||
		gitInternal.GetRepoName(previousSource) != gitInternal.GetRepoName(currentSource) {
		return false
	}

	previousRef, currentRef := strings.TrimSpace(previous.Reference), strings.TrimSpace(current.Reference)
	if !gitInternal.ReferenceMatches(previousRef, currentRef) && !gitInternal.ReferenceMatches(currentRef, previousRef) {
		return false
	}

	return normalizeContextName(previous.Context) == normalizeContextName(current.Context)
}

// normalizeContextName mirrors docker.NormalizeContextName, which this
// package cannot import. The default context becomes "".
func normalizeContextName(name string) string {
	name = strings.TrimSpace(name)
	if strings.EqualFold(name, "default") {
		return ""
	}

	return name
}

// Owns reports whether relDir, a stack's working directory relative to the source root, lies within
// the directories o scans.
func (o *AutoDiscoveryOrigin) Owns(relDir string) bool {
	if o == nil {
		return false
	}

	root := path.Clean(o.WorkingDirectory)
	below := path.Clean(relDir)

	if root != "." {
		if below == root {
			return true
		}

		var ok bool
		if below, ok = strings.CutPrefix(below, root+"/"); !ok {
			return false
		}
	}

	if below == "." {
		return true
	}

	if below == ".." || strings.HasPrefix(below, "../") || path.IsAbs(below) {
		return false
	}

	return o.Settings.ScanDepth == 0 || strings.Count(below, "/")+1 <= o.Settings.ScanDepth
}

// acquireMirrorReadLock guards read-only access to a shared bare mirror's object database and refs.
// GitStore.Resolve/Publish only exclude each other via the matching exclusive lock, so an unguarded read
// can observe the mirror mid-fetch while another deployment of the same repository runs concurrently.
// The lock is not reentrant, so it must never be held across a call that resolves or publishes into the same mirror.
func acquireMirrorReadLock(mirrorDir string) func() {
	if mirrorDir == "" {
		return func() {}
	}

	return gitInternal.AcquireSharedMirrorLock(mirrorDir)
}

// discoverySource is the source a job's auto-discovery configs scan.
type discoverySource struct {
	// repoRoot is the published artifact of the job's revision, or a plain directory for other sources.
	repoRoot string
	// labelRoot is a revision-stable directory naming the repository, see repositoryLabelRoot.
	labelRoot string
	// mirrorRoot is the job's Git mirror. Empty for non-Git sources and Git checkouts.
	mirrorRoot string
	// gitRoot is the repository references are resolved in: mirrorRoot, or repoRoot.
	gitRoot string
	isGit   bool
	// reference and revision identify what the job resolved. revision is empty if unknown.
	reference string
	revision  string
	opts      *GitOptions
	origins   []AutoDiscoveryOrigin
}

// newDiscoverySource returns the discovery source for a job that resolved reference to primaryRevision,
// published in repoRoot. mirrorRoot and primaryRevision are empty for non-Git sources.
func newDiscoverySource(repoRoot, reference, mirrorRoot, primaryRevision string, opts *GitOptions) (*discoverySource, error) {
	if opts == nil {
		opts = &GitOptions{}
	}

	if opts.PrimaryReference != "" {
		reference = opts.PrimaryReference
	}

	s := &discoverySource{
		repoRoot:   repoRoot,
		labelRoot:  repositoryLabelRoot(repoRoot, mirrorRoot),
		mirrorRoot: mirrorRoot,
		gitRoot:    repoRoot,
		reference:  reference,
		revision:   primaryRevision,
		opts:       opts,
	}

	if mirrorRoot != "" {
		s.gitRoot = mirrorRoot
	}

	unlock := acquireMirrorReadLock(mirrorRoot)
	_, err := git.PlainOpen(s.gitRoot)

	unlock()

	switch {
	case err == nil:
		s.isGit = true
	case errors.Is(err, git.ErrRepositoryNotExists):
	default:
		return nil, fmt.Errorf("failed to open git repository at %s: %w", s.gitRoot, err)
	}

	return s, nil
}

// validateDependencies allows missing names in a recovery snapshot. The
// snapshot loads only one source, so dependencies from other sources can be absent.
func (s *discoverySource) validateDependencies(configs []*Config) error {
	return validateDependencies(configs, s.opts.DiscoverySnapshot != nil)
}

// discover returns the deployment configs c discovers.
func (s *discoverySource) discover(ctx context.Context, c *Config) ([]*Config, error) {
	if c.AutoDiscovery.ScanDepth < 0 {
		return nil, fmt.Errorf("%w: auto_discovery.depth must be >= 0", ErrInvalidConfig)
	}

	if snapshot := s.opts.DiscoverySnapshot; snapshot != nil {
		return s.discoverSnapshot(c, snapshot)
	}

	switch {
	case c.RepositoryUrl != "":
		return s.discoverRemote(ctx, c)
	case s.isGit:
		return s.discoverGit(ctx, c)
	default:
		configs, err := autoDiscoverDeployments(os.DirFS(s.repoRoot), s.labelRoot, "", c)

		return s.scanDiscovery(c, "", "", configs, err)
	}
}

// discoverSnapshot restores a single deployed source. Other discovery entries in the config file
// do not describe that deployment, so they are excluded rather than resolving their moving refs.
func (s *discoverySource) discoverSnapshot(c *Config, snapshot *DiscoverySnapshot) ([]*Config, error) {
	if !gitInternal.ReferenceMatches(snapshot.Reference, c.Reference) &&
		!gitInternal.ReferenceMatches(c.Reference, snapshot.Reference) {
		return nil, nil
	}

	labelRoot := s.labelRoot
	if c.RepositoryUrl != "" {
		labelRoot = remoteDiscoveryStoreDir(s.opts.SourceBaseDir, s.repoRoot, string(c.RepositoryUrl))
	}

	snapshotLabelRoot := repositoryLabelRoot(snapshot.RepositoryRoot, snapshot.MirrorDir)
	if filepath.Clean(labelRoot) != filepath.Clean(snapshotLabelRoot) {
		expected, err := os.Stat(labelRoot)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}

		if err != nil {
			return nil, fmt.Errorf("stat discovery repository %s: %w", labelRoot, err)
		}

		recorded, err := os.Stat(snapshotLabelRoot)
		if err != nil {
			return nil, fmt.Errorf("stat recorded discovery repository %s: %w", snapshotLabelRoot, err)
		}

		if !os.SameFile(expected, recorded) {
			return nil, nil
		}
	}

	if !plumbing.IsHash(snapshot.Revision) {
		configs, err := autoDiscoverDeployments(os.DirFS(snapshot.RepositoryRoot), snapshotLabelRoot, "", c)

		return s.scanDiscovery(c, "", "", configs, err)
	}

	return s.scanPublished(snapshot.RepositoryRoot, snapshotLabelRoot, snapshot.MirrorDir, plumbing.NewHash(snapshot.Revision), c)
}

// discoverGit discovers c in the job's own Git repository.
func (s *discoverySource) discoverGit(ctx context.Context, c *Config) ([]*Config, error) {
	// The job already resolved its reference. Resolving it again could see a newer
	// mirror tip than the revision the job deploys, and remove stacks it still has.
	if s.revision != "" && gitInternal.ReferenceMatches(s.reference, c.Reference) {
		return s.scanPrimary(c, plumbing.NewHash(s.revision))
	}

	if s.mirrorRoot != "" && s.opts.SourceURL != "" {
		baseDir := filepath.Dir(s.mirrorRoot)

		gitStore, err := s.newStore(s.opts.SourceURL, baseDir, c)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize git store: %w", err)
		}

		return s.publishAndScan(ctx, gitStore, baseDir, s.labelRoot, c)
	}

	// Without a store, the reference can only be read from the objects that are already there.
	return s.discoverMirrorTree(c)
}

// discoverRemote discovers c in the repository named by its repository_url.
func (s *discoverySource) discoverRemote(ctx context.Context, c *Config) ([]*Config, error) {
	storeDir := remoteDiscoveryStoreDir(s.opts.SourceBaseDir, s.repoRoot, string(c.RepositoryUrl))

	gitStore, err := s.newStore(string(c.RepositoryUrl), storeDir, c)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize git store for %s: %w", c.RepositoryUrl, err)
	}

	return s.publishAndScan(ctx, gitStore, storeDir, storeDir, c)
}

// newStore returns a store for cloneURL in baseDir with the settings deployments of c use, so its
// artifacts are shared with them.
func (s *discoverySource) newStore(cloneURL, baseDir string, c *Config) (*store.GitStore, error) {
	return store.NewGitStore(store.GitStoreOptions{
		Log:                     slog.Default(),
		CloneURL:                cloneURL,
		BaseDir:                 baseDir,
		SSHPrivateKey:           s.opts.SSHPrivateKey,
		SSHPrivateKeyPassphrase: s.opts.SSHPrivateKeyPassphrase,
		SkipTLSVerify:           s.opts.SkipTLSVerification,
		ProxyOptions:            s.opts.HttpProxy,
		CloneSubmodules:         s.opts.GitCloneSubmodules,
		Depth:                   c.ResolveGitDepth(s.opts.GitCloneDepth),
	})
}

// publishAndScan fetches c's reference into gitStore, publishes its revision and scans the artifact.
// Nested configs are read from the artifact, so they are decrypted and their symlinks resolved like
// the files a deployment uses.
func (s *discoverySource) publishAndScan(ctx context.Context, gitStore *store.GitStore, storeDir, labelRoot string, c *Config) ([]*Config, error) {
	// Keeps the garbage collector from removing immutable artifacts during the scan.
	unlockGC, err := sourcecache.AcquireSharedGCPathLock(storeDir)
	if err != nil {
		return nil, fmt.Errorf("failed to acquire artifact GC lock: %w", err)
	}
	defer unlockGC()

	revision, err := gitStore.Resolve(ctx, c.Reference)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve reference %s: %w", c.Reference, err)
	}

	hash := plumbing.NewHash(string(revision))

	if gitStore.MirrorDir() == s.mirrorRoot && string(revision) == s.revision {
		return s.scanPrimary(c, hash)
	}

	artifact, err := gitStore.Publish(ctx, revision)
	if err != nil {
		return nil, fmt.Errorf("failed to publish reference %s: %w", c.Reference, err)
	}

	return s.scanPublished(artifact.Path, labelRoot, gitStore.MirrorDir(), hash, c)
}

// discoverMirrorTree discovers c from the Git objects of its reference without fetching or publishing it.
// Nested configs are read as stored in Git, so encrypted or symlinked configs are not supported here.
func (s *discoverySource) discoverMirrorTree(c *Config) ([]*Config, error) {
	unlock := acquireMirrorReadLock(s.mirrorRoot)

	// A fresh handle per read region: go-git caches a handle's packfile index map on
	// first use, so a handle reused across another deployment's fetch can crash.
	repo, err := git.PlainOpen(s.gitRoot)
	if err != nil {
		unlock()
		return nil, fmt.Errorf("failed to open git repository at %s: %w", s.gitRoot, err)
	}

	hash, err := gitInternal.ResolveReferenceCommit(repo, c.Reference)
	if err != nil {
		unlock()
		return nil, fmt.Errorf("failed to resolve reference %s: %w", c.Reference, err)
	}

	matchesPrimary, err := matchesPrimaryContent(repo, hash, s.revision)
	if err != nil {
		unlock()
		return nil, err
	}

	if matchesPrimary {
		// publishedGitDiscoveryFS takes the same non-reentrant lock.
		unlock()

		return s.scanPrimary(c, hash)
	}

	defer unlock()

	// TreeFS reads objects lazily, so the mirror lock is held until the scan finishes.
	treeFS, err := gitInternal.NewTreeFSAtCommit(repo, hash)
	if err != nil {
		return nil, fmt.Errorf("failed to open tree for reference %s: %w", c.Reference, err)
	}

	configs, err := autoDiscoverDeployments(treeFS, s.labelRoot, hash.String(), c)

	return s.scanDiscovery(c, s.mirrorRoot, hash.String(), configs, err)
}

// scanPrimary scans the job's own artifact, which holds revision.
func (s *discoverySource) scanPrimary(c *Config, revision plumbing.Hash) ([]*Config, error) {
	return s.scanPublished(s.repoRoot, s.labelRoot, s.mirrorRoot, revision, c)
}

// scanPublished scans the published artifact root of revision.
func (s *discoverySource) scanPublished(root, labelRoot, mirrorRoot string, revision plumbing.Hash, c *Config) ([]*Config, error) {
	fsys, release := publishedGitDiscoveryFS(root, labelRoot, mirrorRoot, revision, c)
	if release != nil {
		defer release()
	}

	configs, err := autoDiscoverDeployments(fsys, labelRoot, revision.String(), c)

	return s.scanDiscovery(c, mirrorRoot, revision.String(), configs, err)
}

// scanDiscovery records the resolved root independently of its discovered children and wraps a scan error.
func (s *discoverySource) scanDiscovery(base *Config, mirrorDir, revision string, configs []*Config, err error) ([]*Config, error) {
	if err != nil {
		return nil, fmt.Errorf("failed to auto-discover deployment configurations: %w", err)
	}

	origin := autoDiscoveryOrigin(base, revision)
	if revision != "" {
		origin.MirrorDir = mirrorDir
	}

	s.origins = append(s.origins, *origin)

	for _, c := range configs {
		c.Internal.AutoDiscoveryOrigin = origin
	}

	return configs, nil
}
