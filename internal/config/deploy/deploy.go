package deploy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/compose-spec/compose-go/v2/cli"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"go.yaml.in/yaml/v4"

	"github.com/kimdre/doco-cd/internal/common/types/duration"

	"github.com/kimdre/doco-cd/internal/common/defaults"
	"github.com/kimdre/doco-cd/internal/common/types/set"
	"github.com/kimdre/doco-cd/internal/common/validation"

	"github.com/kimdre/doco-cd/internal/config"
	secrettypes "github.com/kimdre/doco-cd/internal/secretprovider/types"

	gitInternal "github.com/kimdre/doco-cd/internal/git"

	"github.com/kimdre/doco-cd/internal/source/store"

	"github.com/kimdre/doco-cd/internal/logger"
)

var (
	DefaultDeploymentConfigFileNames = []string{".doco-cd.yaml", ".doco-cd.yml"}
	CustomDeploymentConfigFileNames  = []string{".doco-cd.%s.yaml", ".doco-cd.%s.yml"}
	ErrConfigFileNotFound            = errors.New("configuration file not found in repository")
	ErrDuplicateProjectName          = errors.New("duplicate project/stack name found in configuration file")
	ErrInvalidDependency             = errors.New("invalid depends_on")
	ErrInvalidConfig                 = errors.New("invalid deploy configuration")
	ErrKeyNotFound                   = errors.New("key not found")
	ErrInvalidFilePath               = errors.New("invalid file path")
	ErrMultipleYAMLDocuments         = errors.New("nested .doco-cd configuration file must contain only a single YAML document")
	ErrSwarmModeUnavailable          = errors.New("docker swarm mode is not available for this deployment")
)

var configFileCache = struct {
	mu      sync.RWMutex
	entries map[string]configFileCacheEntry
}{
	entries: map[string]configFileCacheEntry{},
}

const maxConfigFileCacheEntries = 64

type configFileCacheEntry struct {
	contentHash [sha256.Size]byte
	configs     []*Config
}

// Config is the structure of the deployment configuration file.
type Config struct {
	Name                 string                                   `yaml:"name" json:"name" doco:"allowOverride"`                                                                                                                  // Name of the docker-compose deployment / stack
	Source               config.SourceType                        `yaml:"source" json:"source" default:"git"`                                                                                                                     // Source selects the deployment source backend (git or oci)
	Version              string                                   `yaml:"version" json:"version" default:"doco.v1" doco:"allowOverride"`                                                                                          // Version declares the deployment config schema/artifact version for OCI-backed deployments
	RepositoryUrl        config.GitUrl                            `yaml:"repository_url" json:"repository_url" default:"" validate:"gitUrl"`                                                                                      // RepositoryUrl is the Git clone URL of the repository to deploy
	WebhookEventFilter   string                                   `yaml:"webhook_filter" json:"webhook_filter" default:"" doco:"allowOverride"`                                                                                   // WebhookEventFilter is a regular expression to whitelist deployment triggers based on the webhook event payload (e.g., branch like "^refs/heads/main$" or "main", tag like "^refs/tags/v[0-9]+\.[0-9]+\.[0-9]+$" or "v[0-9]+\.[0-9]+\.[0-9]+")
	Reference            string                                   `yaml:"reference" json:"reference" default:""`                                                                                                                  // Reference is the Git reference to the deployment, e.g., refs/heads/main, main, refs/tags/v1.0.0 or v1.0.0
	WorkingDirectory     string                                   `yaml:"working_dir" json:"working_dir" default:"." doco:"allowOverride"`                                                                                        // WorkingDirectory is the working directory for the deployment
	Context              string                                   `yaml:"context" json:"context" default:"" doco:"allowOverride"`                                                                                                 // Context is the Docker context to use for this deployment (empty uses the default Docker context)
	ComposeFiles         []string                                 `yaml:"compose_files" json:"compose_files" default:"[\"compose.yaml\", \"compose.yml\", \"docker-compose.yml\", \"docker-compose.yaml\"]" doco:"allowOverride"` // ComposeFiles is the list of docker-compose files to use
	Environment          map[string]string                        `yaml:"environment" json:"environment" doco:"allowOverride"`                                                                                                    // Environment is a map of environment variables to use for variable interpolation in the compose files
	EnvFiles             []string                                 `yaml:"env_files" json:"env_files" default:"[\".env\"]" doco:"allowOverride"`                                                                                   // EnvFiles is the list of dotenv files to use for variable interpolation
	RemoveOrphans        bool                                     `yaml:"remove_orphans" json:"remove_orphans" default:"true" doco:"allowOverride"`                                                                               // RemoveOrphans removes containers for services not defined in the Compose file
	PruneImages          bool                                     `yaml:"prune_images" json:"prune_images" default:"true" doco:"allowOverride"`                                                                                   // PruneImages removes images that are no longer used by any service
	Swarm                SwarmConfig                              `yaml:"swarm" json:"swarm" doco:"allowOverride"`                                                                                                                // Swarm contains Docker Swarm-specific deployment settings
	WaitRunningJobs      bool                                     `yaml:"wait_running_jobs" json:"wait_running_jobs" default:"true" doco:"allowOverride"`                                                                         // WaitRunningJobs waits for currently running scheduled job containers/services to finish before deployment
	ForceRecreate        bool                                     `yaml:"force_recreate" json:"force_recreate" default:"false" doco:"allowOverride"`                                                                              // ForceRecreate forces the recreation/redeployment of containers even if the configuration has not changed
	ForceImagePull       bool                                     `yaml:"force_image_pull" json:"force_image_pull" default:"false" doco:"allowOverride"`                                                                          // ForceImagePull always pulls the latest version of the image tags you've specified if a newer version is available
	Timeout              duration.Duration                        `yaml:"timeout" json:"timeout" default:"3m" doco:"allowOverride"`                                                                                               // Timeout is the maximum time to wait for deployment; numeric values are seconds and strings accept Go duration syntax.
	BuildOpts            BuildConfig                              `yaml:"build" json:"build" doco:"allowOverride"`                                                                                                                // BuildOpts is the build options for the deployment
	GitDepth             int                                      `yaml:"git_depth" json:"git_depth" default:"0"`                                                                                                                 // GitDepth limits the number of commits to fetch. 0 means use global GIT_CLONE_DEPTH. A positive value overrides the global setting.
	Destroy              DestroyConfig                            `yaml:"destroy" json:"destroy" doco:"allowOverride"`                                                                                                            // Destroy configures destruction of the deployment and related resources
	Profiles             []string                                 `yaml:"profiles" json:"profiles" default:"[]" doco:"allowOverride"`                                                                                             // Profiles is a list of profiles to use for the deployment, e.g., ["dev", "prod"]. See https://docs.docker.com/compose/how-tos/profiles/
	ExternalSecrets      map[string]secrettypes.ExternalSecretRef `yaml:"external_secrets" json:"external_secrets" doco:"allowOverride"`                                                                                          // ExternalSecrets maps env vars to legacy string references or structured references (e.g. webhook store_ref/remote_ref).
	ExternalSecretsFiles []string                                 `yaml:"external_secrets_files" json:"external_secrets_files" default:"[]" doco:"allowOverride"`                                                                 // ExternalSecretsFiles is a list of YAML files, each holding a map of env var name to external secret reference (same shape as ExternalSecrets). Files are merged first, then ExternalSecrets entries are applied on top (inline wins on key collision).
	ExternalSecretsPaths []secrettypes.ExternalSecretsPath        `yaml:"external_secrets_paths" json:"external_secrets_paths" default:"[]" doco:"allowOverride"`                                                                 // ExternalSecretsPaths lists secret provider paths. All secrets below each path are fetched and made available as variables named after the secrets (upper case, other characters replaced by underscore). Explicit ExternalSecrets entries win on name collision. Supported by Infisical, OpenBao, AWS Secrets Manager, Azure Key Vault, Bitwarden Secrets Manager, Scaleway Secret Manager and 1Password.
	AutoDiscovery        AutoDiscoveryConfig                      `yaml:"auto_discovery" json:"auto_discovery"`                                                                                                                   // AutoDiscovery configures autodiscovery of services to deploy in the working directory
	Retry                RetryConfig                              `yaml:"retry,omitempty" json:"retry,omitzero" doco:"allowOverride"`                                                                                             // Retry limits automatic retries of a failed desired state and adds an optional fixed delay. Omitted means unlimited retries without delay.
	Pause                bool                                     `yaml:"pause,omitempty" json:"pause,omitzero" default:"false" doco:"allowOverride"`                                                                             // Pause freezes deployment updates without stopping workloads or changing last-deployed recovery.
	DependsOn            []string                                 `yaml:"depends_on,omitempty" json:"depends_on,omitempty" doco:"allowOverride"`                                                                                  // DependsOn lists the names of deployments in the same Docker context that must deploy without error before this deployment starts. Destroy deployments run in reverse order.
	Reconciliation       ReconciliationConfig                     `yaml:"reconciliation" json:"reconciliation" doco:"allowOverride"`                                                                                              // Reconciliation is the configuration for the reconciliation feature
	Oci                  config.OciTrustPolicyOverride            `yaml:"oci" json:"oci" doco:"allowOverride"`                                                                                                                    // Oci allows per-target overrides for OCI signature verification policy
	Internal             struct {
		File                          string                                   `yaml:"-"` // File is the path to the deployment configuration file
		ConfigTarget                  string                                   `yaml:"-"` // ConfigTarget is the target suffix from the deployment config filename (e.g., "nas" for .doco-cd.nas.yml)
		Environment                   map[string]string                        // Environment stores environment variables for variable interpolation in the compose project
		ExternalSecretsFromFiles      map[string]secrettypes.ExternalSecretRef // ExternalSecretsFromFiles accumulates entries loaded from ExternalSecretsFiles across local and remote loads, merged into ExternalSecrets by MergeExternalSecretsFromFiles
		Hash                          string                                   `yaml:"-"`          // Hash is a hash of the Config struct
		OciTrustPolicyOverrideTrusted bool                                     `yaml:"-" json:"-"` // true only for trusted config sources (e.g. POLL_CONFIG inline deployments)
		ConfigSourceFilesLoaded       bool                                     `yaml:"-" json:"-"` // Config-source env and external-secret files have been loaded
		ConfigSourceRevision          string                                   `yaml:"-" json:"-"` // Immutable revision containing this deployment config
		ConfigSourceWorkingDir        string                                   `yaml:"-" json:"-"` // Host path to the config source artifact
		AutoDiscoveryOrigin           *AutoDiscoveryOrigin                     `yaml:"-" json:"-"` // Auto-discovery config that discovered this config, nil if it was not discovered
		ForceRecreateByReconciliation bool                                     `yaml:"-" json:"-"` // ForceRecreate only bypasses deployment skips, not container convergence.
		InlineFingerprint             string                                   `yaml:"-" json:"-"` // Fingerprint of the inline definition that produced this config, empty for configs from repository files
	} `json:"-"` // Internal holds internal configuration values that are not set by the user
}

// ExplicitForceRecreate reports whether force_recreate was requested by the deploy config.
// Reconciliation also sets ForceRecreate, but only so that its redeploys are not skipped:
// they converge missing or changed containers and must not recreate the whole project.
func (c *Config) ExplicitForceRecreate() bool {
	return c.ForceRecreate && !c.Internal.ForceRecreateByReconciliation
}

// SwarmConfig contains Docker Swarm-specific deployment settings.
type SwarmConfig struct {
	Enabled         *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`                   // Enabled explicitly selects Swarm deployment mode. When unset, the Docker context determines the mode.
	ConfigRetention *int  `yaml:"config_retention,omitempty" json:"config_retention,omitempty"` // ConfigRetention is the number of old Swarm config revisions to keep per resource (excluding the active one). -1 disables automatic pruning. If unset, global DOCKER_SWARM_CONFIG_RETENTION is used.
	SecretRetention *int  `yaml:"secret_retention,omitempty" json:"secret_retention,omitempty"` // SecretRetention is the number of old Swarm secret revisions to keep per resource (excluding the active one). -1 disables automatic pruning. If unset, global DOCKER_SWARM_SECRET_RETENTION is used.
}

// ResolveGitDepth returns the effective git clone depth.
// If the deploy-level GitDepth is > 0, it overrides the global value.
// Otherwise, the global depth is used. 0 means full clone (no limit).
func (c *Config) ResolveGitDepth(globalDepth int) int {
	if c.GitDepth > 0 {
		return c.GitDepth
	}

	return globalDepth
}

// ResolveSwarmConfigRetention returns the effective old-revision retention
// for Swarm configs.
// If deploy-level value is set, it overrides the global value.
// If deploy-level value is unset, the global value is used.
func (c *Config) ResolveSwarmConfigRetention(globalRetention int) int {
	if c.Swarm.ConfigRetention != nil {
		return *c.Swarm.ConfigRetention
	}

	return globalRetention
}

// ResolveSwarmSecretRetention returns the effective old-revision retention
// for Swarm secrets.
// If deploy-level value is set, it overrides the global value.
// If deploy-level value is unset, the global value is used.
func (c *Config) ResolveSwarmSecretRetention(globalRetention int) int {
	if c.Swarm.SecretRetention != nil {
		return *c.Swarm.SecretRetention
	}

	return globalRetention
}

// ResolveSwarmMode returns the deployment mode selected by this config. When
// swarm.enabled is omitted, the mode detected for the Docker context is used.
// An explicit Swarm request must not silently fall back to Compose.
func (c *Config) ResolveSwarmMode(swarmAvailable bool) (bool, error) {
	if c.Swarm.Enabled == nil {
		return swarmAvailable, nil
	}

	if *c.Swarm.Enabled && !swarmAvailable {
		return false, ErrSwarmModeUnavailable
	}

	return *c.Swarm.Enabled, nil
}

// New creates a Config with default values.
func New(name, reference string) *Config {
	return &Config{
		Name:             name,
		Reference:        reference,
		WorkingDirectory: ".",
		ComposeFiles:     cli.DefaultFileNames,
	}
}

// LogValue implements the slog.LogValuer interface for Config.
func (c *Config) LogValue() slog.Value {
	return logger.BuildLogValue(c, "Internal")
}

// Validate checks the Config for required fields and valid values.
func (c *Config) Validate() error {
	c.Source = config.NormalizeSourceType(c.Source)
	c.RepositoryUrl = config.GitUrl(config.NormalizeGitURL(string(c.RepositoryUrl)))

	if err := config.ValidateSourceType(c.Source); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}

	c.Version = strings.TrimSpace(c.Version)

	if c.Version == "" {
		c.Version = config.OciArtifactLayoutV1
	}

	if c.Source == config.SourceTypeOCI && c.Version != config.OciArtifactLayoutV1 {
		return fmt.Errorf("%w: unsupported oci version %q", ErrInvalidConfig, c.Version)
	}

	if c.Name == "" && !c.AutoDiscovery.Enabled {
		return fmt.Errorf("%w: name", ErrKeyNotFound)
	}

	if err := validation.Validate(c); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}

	for i, secretsPath := range c.ExternalSecretsPaths {
		if err := secretsPath.Validate(); err != nil {
			return fmt.Errorf("%w: external_secrets_paths[%d]: %v", ErrInvalidConfig, i, err)
		}
	}

	if c.GitDepth < 0 {
		return fmt.Errorf("%w: git_depth must be >= 0", ErrInvalidConfig)
	}

	if c.AutoDiscovery.ScanDepth < 0 {
		return fmt.Errorf("%w: auto_discovery.depth must be >= 0", ErrInvalidConfig)
	}

	if c.Swarm.ConfigRetention != nil && *c.Swarm.ConfigRetention < -1 {
		return fmt.Errorf("%w: swarm.config_retention must be >= -1", ErrInvalidConfig)
	}

	if c.Swarm.SecretRetention != nil && *c.Swarm.SecretRetention < -1 {
		return fmt.Errorf("%w: swarm.secret_retention must be >= -1", ErrInvalidConfig)
	}

	if c.Reconciliation.RestartTimeout < 0 {
		return fmt.Errorf("%w: reconciliation.restart_timeout must be >= 0", ErrInvalidConfig)
	}

	c.Reconciliation.RestartSignal = strings.ToUpper(strings.TrimSpace(c.Reconciliation.RestartSignal))

	if c.Reconciliation.RestartLimit < 0 {
		return fmt.Errorf("%w: reconciliation.restart_limit must be >= 0", ErrInvalidConfig)
	}

	if c.Reconciliation.RestartWindow < 0 {
		return fmt.Errorf("%w: reconciliation.restart_window must be >= 0", ErrInvalidConfig)
	}

	if c.Reconciliation.RestartLimit > 0 && c.Reconciliation.RestartWindow == 0 {
		return fmt.Errorf("%w: reconciliation.restart_window must be > 0 when reconciliation.restart_limit is set", ErrInvalidConfig)
	}

	c.WorkingDirectory = filepath.Clean(c.WorkingDirectory)
	if !filepath.IsLocal(c.WorkingDirectory) {
		c.WorkingDirectory = filepath.Join(".", c.WorkingDirectory)
	}

	c.Context = strings.TrimSpace(c.Context)

	for i, dep := range c.DependsOn {
		c.DependsOn[i] = strings.TrimSpace(dep)
		if c.DependsOn[i] == "" {
			return fmt.Errorf("%w: depends_on contains an empty name", ErrInvalidDependency)
		}
	}

	if len(c.ComposeFiles) == 0 {
		return fmt.Errorf("%w: compose_files", ErrKeyNotFound)
	}

	cleanComposeFiles := make([]string, 0, len(c.ComposeFiles))
	// Sanitize the compose file path
	for _, file := range c.ComposeFiles {
		cleaned := filepath.Clean(file)

		if filepath.IsAbs(cleaned) {
			return fmt.Errorf("%w: %s", ErrInvalidFilePath, file)
		}

		if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(os.PathSeparator)) {
			return fmt.Errorf("%w: %s", ErrInvalidFilePath, file)
		}

		full := filepath.Join(c.WorkingDirectory, cleaned)

		rel, err := filepath.Rel(c.WorkingDirectory, full)
		if err != nil {
			return fmt.Errorf("%w: %s", ErrInvalidFilePath, file)
		}

		if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return fmt.Errorf("%w: %s", ErrInvalidFilePath, file)
		}

		cleanComposeFiles = append(cleanComposeFiles, cleaned)
	}

	c.ComposeFiles = cleanComposeFiles

	if err := c.normalizeReconciliationEvents(); err != nil {
		return err
	}

	return nil
}

func (c *Config) UnmarshalYAML(node *yaml.Node) error {
	if err := defaults.Set(c); err != nil {
		return err
	}

	type plain Config

	decoded := plain(*c)

	if err := node.Decode(&decoded); err != nil {
		return err
	}

	*c = Config(decoded)

	return nil
}

func (c *Config) UnmarshalJSON(data []byte) error {
	if err := defaults.Set(c); err != nil {
		return err
	}

	type plain Config

	decoded := plain(*c)

	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}

	*c = Config(decoded)

	return nil
}

// Hash returns a hash of the deployment settings, excluding pause and
// depends_on. Both control when a deployment runs, not what it deploys.
func (c *Config) Hash() (string, error) {
	hashConfig := *c
	hashConfig.Pause = false
	hashConfig.DependsOn = nil

	data, err := yaml.Marshal(&hashConfig)
	if err != nil {
		return "", err
	}

	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// GetConfigFromYAML reads a YAML file and unmarshals it into a slice of Config structs.
// When applyDefaults is true, default values are applied to each config (normal usage).
// When applyDefaults is false, omitted fields remain zero/nil for nested auto-discovery.
// overrides so unset fields do not accidentally replace base/discovered values during merge.
func GetConfigFromYAML(f string, applyDefaults bool) ([]*Config, error) {
	b, err := os.ReadFile(f) // #nosec G304
	if err != nil {
		return nil, fmt.Errorf("failed to read file: %v", err)
	}

	return getConfigFromYAMLBytes(b, f, applyDefaults)
}

// getConfigFromYAMLBytes reads YAML content from a byte slice and unmarshals it into a slice of Config structs.
func getConfigFromYAMLBytes(contents []byte, fileName string, applyDefaults bool) ([]*Config, error) {
	dec := yaml.NewDecoder(bytes.NewReader(contents))

	var (
		configs []*Config
		err     error
	)

	// Bypass Config's defaults while retaining field-level duration codecs.
	type configNoDefaults Config

	for {
		var c Config

		if applyDefaults {
			err = dec.Decode(&c)
		} else {
			var raw configNoDefaults

			err = dec.Decode(&raw)
			c = Config(raw)
		}

		if err != nil {
			if err == io.EOF {
				break
			}

			return nil, fmt.Errorf("failed to decode yaml: %v", err)
		}

		c.Internal.File = fileName

		configs = append(configs, &c)
	}

	if len(configs) == 0 {
		return nil, errors.New("no yaml documents found in file")
	}

	return configs, nil
}

// remoteDiscoveryStoreDir returns the shared store directory for remote auto-discovery, or the legacy sibling fallback.
func remoteDiscoveryStoreDir(sourceBaseDir, repoRoot, repositoryURL string) string {
	repoName := gitInternal.GetRepoName(repositoryURL)

	if sourceBaseDir == "" {
		// No shared source directory supplied; fall back to the legacy sibling guess.
		return path.Join(path.Dir(repoRoot), repoName)
	}

	return filepath.Join(sourceBaseDir, repoName)
}

// GetConfigs returns deployment configurations discovered in repoRoot. gitMirrorRoot and primaryRevision identify the
// Git source when repoRoot is a published artifact. primaryRevision must be resolved from reference,
// or from gitOpts.PrimaryReference when the config source and deployment references differ.
func GetConfigs(ctx context.Context, repoRoot, configBaseDir, customTarget, reference, gitMirrorRoot, primaryRevision string, gitOpts *GitOptions) ([]*Config, error) {
	result, err := GetConfigsWithOrigins(ctx, repoRoot, configBaseDir, customTarget, reference, gitMirrorRoot, primaryRevision, gitOpts)
	if err != nil {
		return nil, err
	}

	return result.Configs, nil
}

// GetConfigsWithOrigins resolves repository configs and retains all configured auto-discovery scopes.
// Its source and reference parameters have the same meaning as GetConfigs.
func GetConfigsWithOrigins(ctx context.Context, repoRoot, configBaseDir, customTarget, reference, gitMirrorRoot, primaryRevision string, gitOpts *GitOptions) (*ResolvedConfigs, error) {
	configDir := filepath.Join(repoRoot, configBaseDir)

	files, err := os.ReadDir(configDir)
	if err != nil {
		return nil, err
	}

	var DeploymentConfigFileNames []string

	if reference == "" {
		reference = DefaultReference
	}

	if customTarget != "" {
		for _, configFile := range CustomDeploymentConfigFileNames {
			DeploymentConfigFileNames = append(DeploymentConfigFileNames, fmt.Sprintf(configFile, customTarget))
		}
	} else {
		DeploymentConfigFileNames = DefaultDeploymentConfigFileNames
	}

	source, err := newDiscoverySource(repoRoot, reference, gitMirrorRoot, primaryRevision, gitOpts)
	if err != nil {
		return nil, err
	}

	var configs []*Config
	for _, configFile := range DeploymentConfigFileNames {
		configs, err = getConfigsFromFile(configDir, files, configFile)
		if err != nil {
			if errors.Is(err, ErrConfigFileNotFound) {
				continue
			}

			return nil, err
		}

		// Build a new slice to avoid modifying the slice we're iterating over.
		// Keep it non-nil so auto-discovery with no compose files returns an
		// explicit empty config list instead of falling through as "not found".
		expandedConfigs := make([]*Config, 0, len(configs))

		// Handle autodiscover deployment configs
		for _, c := range configs {
			if c.Reference == "" {
				// If the reference is not already set in the deployment config file, set it to the current reference
				c.Reference = reference
			}

			// Check for configs with AutoDiscover enabled, if true then remove this config and add new configs based on discovered compose files
			if c.AutoDiscovery.Enabled {
				discoveredConfigs, err := source.discover(ctx, c)
				if err != nil {
					return nil, err
				}

				// Add the discovered configs to the expanded list
				expandedConfigs = append(expandedConfigs, discoveredConfigs...)
			} else {
				// Keep non-autodiscover configs as-is
				expandedConfigs = append(expandedConfigs, c)
			}
		}

		if len(expandedConfigs) == 0 {
			return &ResolvedConfigs{Configs: expandedConfigs, Origins: source.origins}, nil
		}

		if err = validation.Validate(expandedConfigs); err != nil {
			return nil, err
		}

		// Check if the stack/project names are not unique
		err = ValidateUniqueProjectNames(expandedConfigs)
		if err != nil {
			return nil, err
		}

		if err = source.validateDependencies(expandedConfigs); err != nil {
			return nil, err
		}

		return &ResolvedConfigs{Configs: expandedConfigs, Origins: source.origins}, nil
	}

	if customTarget != "" {
		return nil, fmt.Errorf("%w: .doco-cd.%s.y(a)ml", ErrConfigFileNotFound, customTarget)
	}

	return nil, fmt.Errorf("%w: .doco-cd.y(a)ml", ErrConfigFileNotFound)
}

// repositoryLabelRoot returns a revision-stable directory whose base name identifies the repository, for
// auto-discovery's metrics label and default stack name. repoRoot is usually a per-revision artifact directory
// ("<baseDir>/artifacts/<revision>"), whose name would otherwise change on every commit or digest.
func repositoryLabelRoot(repoRoot, gitMirrorRoot string) string {
	if gitMirrorRoot != "" {
		return filepath.Dir(gitMirrorRoot)
	}

	artifactsDir := filepath.Dir(filepath.Clean(repoRoot))
	if filepath.Base(artifactsDir) == store.ArtifactsSubdir {
		return filepath.Dir(artifactsDir)
	}

	return repoRoot
}

// matchesPrimaryContent reports whether hash matches the content already
// materialized at repoRoot. primaryRevision avoids relying on a mirror's HEAD;
// when empty, the repository's working-tree HEAD is used.
func matchesPrimaryContent(baseRepo *git.Repository, hash plumbing.Hash, primaryRevision string) (bool, error) {
	if primaryRevision != "" {
		return hash.String() == primaryRevision, nil
	}

	headRef, err := baseRepo.Head()
	if err != nil {
		return false, fmt.Errorf("%w: %w", gitInternal.ErrGetHeadFailed, err)
	}

	return hash == headRef.Hash(), nil
}

// isPublishedPrimaryGitArtifact limits object-tree discovery to the immutable
// path layout produced by GitStore.Publish. A checkout or arbitrary directory
// with a matching HEAD/revision is not evidence of identical disk contents.
func isPublishedPrimaryGitArtifact(repoRoot, mirrorRoot string, revision plumbing.Hash) bool {
	if !filepath.IsAbs(repoRoot) || !filepath.IsAbs(mirrorRoot) ||
		filepath.Base(filepath.Clean(mirrorRoot)) != store.MirrorSubdir {
		return false
	}

	baseDir := filepath.Dir(filepath.Clean(mirrorRoot))

	root, artifactRevision, ok := store.ArtifactRoot(baseDir, filepath.Clean(repoRoot))
	if !ok || root != filepath.Clean(repoRoot) || string(artifactRevision) != revision.String() {
		return false
	}

	info, err := os.Lstat(repoRoot)

	return err == nil && info.IsDir()
}

// getConfigsFromFile returns the deployment configurations from the repository or nil if not found.
func getConfigsFromFile(dir string, files []os.DirEntry, configFile string) ([]*Config, error) {
	for _, f := range files {
		if f.IsDir() {
			continue
		}

		if f.Name() == configFile {
			return getCachedConfigsFromFile(path.Join(dir, f.Name()))
		}
	}

	return nil, ErrConfigFileNotFound
}

// getCachedConfigsFromFile returns the deployment configurations from the cache or reads them from the file if not cached or changed.
func getCachedConfigsFromFile(fileName string) ([]*Config, error) {
	contents, err := os.ReadFile(fileName) // #nosec G304
	if err != nil {
		return nil, fmt.Errorf("failed to read file: %v", err)
	}

	contentHash := sha256.Sum256(contents)
	cacheKey := filepath.Clean(fileName)

	configFileCache.mu.RLock()
	entry, ok := configFileCache.entries[cacheKey]
	configFileCache.mu.RUnlock()

	if ok && entry.contentHash == contentHash {
		return cloneConfigSlice(entry.configs), nil
	}

	configs, err := getConfigFromYAMLBytes(contents, fileName, true)
	if err != nil {
		return nil, err
	}

	for _, c := range configs {
		if err = c.Validate(); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
		}
	}

	configFileCache.mu.Lock()
	if _, exists := configFileCache.entries[cacheKey]; !exists && len(configFileCache.entries) >= maxConfigFileCacheEntries {
		for key := range configFileCache.entries {
			delete(configFileCache.entries, key)
			break
		}
	}

	configFileCache.entries[cacheKey] = configFileCacheEntry{
		contentHash: contentHash,
		configs:     cloneConfigSlice(configs),
	}
	configFileCache.mu.Unlock()

	return configs, nil
}

// ValidateUniqueProjectNames checks if project names are unique within each Docker context.
func ValidateUniqueProjectNames(configs []*Config) error {
	namesByContext := make(map[string]set.Set[string])

	for _, dc := range configs {
		contextName := normalizeContextName(dc.Context)

		names, ok := namesByContext[contextName]
		if !ok {
			names = set.New[string]()
			namesByContext[contextName] = names
		}

		if names.Contains(dc.Name) {
			return fmt.Errorf("%w: %s", ErrDuplicateProjectName, dc.Name)
		}

		names.Add(dc.Name)
	}

	return nil
}

// ResolveConfigs returns inline deployment configs when supplied; otherwise it reads the repository config files.
// repoRoot is the absolute repository path, and configBaseDir is the relative config path.
// gitOpts is optional and only required for AutoDiscovery with a remote RepositoryUrl.
// gitMirrorRoot and primaryRevision are optional Git-only parameters; see GetConfigs.
func ResolveConfigs(ctx context.Context, inlineDeployments []*Config, customTarget, reference, repoRoot, configBaseDir, gitMirrorRoot, primaryRevision string, gitOpts *GitOptions) ([]*Config, error) {
	result, err := ResolveConfigsWithOrigins(ctx, inlineDeployments, customTarget, reference, repoRoot, configBaseDir, gitMirrorRoot, primaryRevision, gitOpts)
	if err != nil {
		return nil, err
	}

	return result.Configs, nil
}

// ResolveConfigsWithOrigins resolves inline configs in preference to repository configs and retains all
// configured auto-discovery scopes. Its parameters have the same meaning as ResolveConfigs.
func ResolveConfigsWithOrigins(ctx context.Context, inlineDeployments []*Config, customTarget, reference, repoRoot, configBaseDir, gitMirrorRoot, primaryRevision string, gitOpts *GitOptions) (*ResolvedConfigs, error) {
	// Prefer inline deployments when present
	if len(inlineDeployments) > 0 {
		inlineDeployments = cloneConfigSlice(inlineDeployments)

		// Apply reference to inline deployments if not already set.
		// The fingerprint covers the definition as the user wrote it. Discovered configs inherit it.
		for _, d := range inlineDeployments {
			fingerprint, err := d.Hash()
			if err != nil {
				return nil, fmt.Errorf("fingerprint inline deployment %q: %w", d.Name, err)
			}

			d.Internal.InlineFingerprint = fingerprint

			if d.Reference == "" {
				d.Reference = reference
			}
		}

		source, err := newDiscoverySource(repoRoot, reference, gitMirrorRoot, primaryRevision, gitOpts)
		if err != nil {
			return nil, err
		}

		configs, err := expandInlineAutoDiscoverConfigs(ctx, source, inlineDeployments)
		if err != nil {
			return nil, err
		}

		for _, cfg := range configs {
			cfg.Internal.OciTrustPolicyOverrideTrusted = true
		}

		if err := ValidateUniqueProjectNames(configs); err != nil {
			return nil, err
		}

		if err := source.validateDependencies(configs); err != nil {
			return nil, err
		}

		return &ResolvedConfigs{Configs: configs, Origins: source.origins}, nil
	}

	// No inline deployments, use repository config discovery
	return GetConfigsWithOrigins(ctx, repoRoot, configBaseDir, customTarget, reference, gitMirrorRoot, primaryRevision, gitOpts)
}
