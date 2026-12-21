package docker

import (
	"sync"

	"github.com/go-git/go-git/v5/plumbing/transport"

	"github.com/kimdre/doco-cd/internal/config/app"
)

// ComposeLoadOptions bundles the Docker-owned settings LoadCompose needs beyond the individual
// compose project parameters (compose/env files, profiles, environment). These settings originate
// in the application configuration, but callers resolve and pass them in explicitly at a
// composition/stage boundary (see NewComposeLoadOptions) instead of letting LoadCompose read the
// application configuration itself. This keeps LoadCompose free of hidden environment reads.
type ComposeLoadOptions struct {
	// SchedulerInstanceID assigns enabled jobs without an explicit instance label.
	SchedulerInstanceID string
	// PassEnv controls whether the doco-cd process's own OS environment variables are passed
	// through to the compose project for variable interpolation.
	PassEnv bool
	// SkipTLSVerify skips TLS verification when following Git remote includes.
	SkipTLSVerify bool
	// HttpProxy configures the proxy used when following Git remote includes.
	HttpProxy transport.ProxyOptions
	// GitCloneSubmodules controls whether submodules are cloned for Git remote includes.
	GitCloneSubmodules bool
	// GitCloneDepth limits the number of commits fetched for Git remote includes. 0 means a full clone.
	GitCloneDepth int
	// SSHPrivateKey and SSHPrivateKeyPassphrase configure SSH authentication for Git remote includes.
	SSHPrivateKey           string
	SSHPrivateKeyPassphrase string
	// OciInsecureRegistries lists registries for OCI Compose includes with TLS verification disabled.
	OciInsecureRegistries []string
	// DataHostPath and DataMountPath are used as a fallback base directory for the Git include
	// cache when the repository path passed to LoadCompose is empty. DataHostPath (the Docker
	// daemon host path) is preferred since the cache must be reachable outside the container by
	// the daemon performing the checkout.
	DataHostPath  string
	DataMountPath string
	// MutationLock, when non-nil, serializes in-place SOPS decryption. Project parsing,
	// referenced-file decryption, and the conditional reload form one atomic phase so
	// every caller observes the files it parsed in a consistent state.
	//
	// Callers that need cross-goroutine mutual exclusion (e.g. multiple deployments touching
	// the same repository checkout concurrently) should supply a shared lock such as a
	// *sync.Mutex or the repository-scoped lock.GetRepoLock(repoName). LoadCompose does not
	// require any particular lock granularity and does not create or own the lock itself.
	// If nil, no locking is performed.
	MutationLock sync.Locker
}

// NewComposeLoadOptions builds the ComposeLoadOptions LoadCompose needs from the application
// configuration. Call this once at a composition/stage boundary and pass the result down
// explicitly, rather than letting deep Docker helpers read the application configuration
// themselves.
func NewComposeLoadOptions(c *app.Config) ComposeLoadOptions {
	if c == nil {
		return ComposeLoadOptions{}
	}

	return ComposeLoadOptions{
		SchedulerInstanceID:     c.SchedulerInstanceID,
		PassEnv:                 c.PassEnv,
		SkipTLSVerify:           c.SkipTLSVerification,
		HttpProxy:               c.HttpProxy,
		GitCloneSubmodules:      c.GitCloneSubmodules,
		GitCloneDepth:           c.GitCloneDepth,
		SSHPrivateKey:           c.SSHPrivateKey,
		SSHPrivateKeyPassphrase: c.SSHPrivateKeyPassphrase,
		OciInsecureRegistries:   c.OciInsecureRegistries,
		DataHostPath:            c.DataHostPath,
		DataMountPath:           c.DataMountPath,
	}
}

// ScheduledComposeOptions bundles the Docker-owned settings needed to reload the Compose project
// for a scheduled job (see RunComposeScheduledContainer/RunComposeOneOffFromServiceDefinition) or
// for certificate rotation (see CertificateRotationOptions), beyond what LoadCompose itself needs.
type ScheduledComposeOptions struct {
	// ComposeLoad is passed through to the LoadCompose call used to reload the project.
	ComposeLoad ComposeLoadOptions
	// DeployConfigBaseDir is the base directory (relative to the repository root) where
	// deployment configuration files are searched for.
	DeployConfigBaseDir string
	// InterpolateExternalSecrets enables Compose-style interpolation in legacy external secret
	// references using the doco-cd process environment.
	InterpolateExternalSecrets bool
	// InterpolateResolvedSecrets enables Compose-style interpolation of one resolved external
	// secret's value referencing another. Only other external secrets are consulted.
	InterpolateResolvedSecrets bool
}

// NewScheduledComposeOptions builds ScheduledComposeOptions from the application configuration.
// Call this once at a composition/stage boundary and pass the result down explicitly.
func NewScheduledComposeOptions(c *app.Config) ScheduledComposeOptions {
	if c == nil {
		return ScheduledComposeOptions{}
	}

	return ScheduledComposeOptions{
		ComposeLoad:                NewComposeLoadOptions(c),
		DeployConfigBaseDir:        c.DeployConfigBaseDir,
		InterpolateExternalSecrets: c.InterpolateExternalSecrets,
		InterpolateResolvedSecrets: c.InterpolateResolvedSecrets,
	}
}

// SwarmRetentionOptions holds the global defaults for pruning superseded Swarm config and secret
// revisions after a deployment.
type SwarmRetentionOptions struct {
	// Config is the global default number of old Swarm config revisions to
	// keep per resource (excluding the active one). -1 disables automatic pruning.
	Config int
	// Secret is the global default number of old Swarm secret revisions to
	// keep per resource (excluding the active one). -1 disables automatic pruning.
	Secret int
}

// NewSwarmRetentionOptions builds SwarmRetentionOptions from the application configuration.
func NewSwarmRetentionOptions(c *app.Config) SwarmRetentionOptions {
	if c == nil {
		return SwarmRetentionOptions{}
	}

	return SwarmRetentionOptions{
		Config: c.DockerSwarmConfigRetention,
		Secret: c.DockerSwarmSecretRetention,
	}
}

// NewSwarmHelperImage returns the image for Swarm helper jobs from the application configuration.
func NewSwarmHelperImage(c *app.Config) string {
	if c == nil {
		return DefaultSwarmHelperImage
	}

	return resolveSwarmHelperImage(c.DockerSwarmHelperImage)
}

// CertificateRotationOptions bundles the settings needed by RotateProjectCertificates to reload
// the project and apply the shared Swarm retention policy after a rotation redeploy.
type CertificateRotationOptions struct {
	Scheduled      ScheduledComposeOptions
	SwarmRetention SwarmRetentionOptions
	// Admission is checked under the stack lock before source loading or certificate reissuance.
	// Nil permits rotation; false intentionally skips it.
	Admission func(contextName string, labels map[string]string) bool
}

// NewCertificateRotationOptions builds CertificateRotationOptions from the application
// configuration. Call this once at a composition/stage boundary and pass the result down
// explicitly.
func NewCertificateRotationOptions(c *app.Config) CertificateRotationOptions {
	if c == nil {
		return CertificateRotationOptions{}
	}

	return CertificateRotationOptions{
		Scheduled:      NewScheduledComposeOptions(c),
		SwarmRetention: NewSwarmRetentionOptions(c),
	}
}
