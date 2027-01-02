package docker

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/cli/cli/command"

	"github.com/kimdre/doco-cd/internal/common/validation"
	"github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/filesystem"
	gitInternal "github.com/kimdre/doco-cd/internal/git"
	"github.com/kimdre/doco-cd/internal/lock"
	"github.com/kimdre/doco-cd/internal/prometheus"
	"github.com/kimdre/doco-cd/internal/selfupdate"
	sourcecache "github.com/kimdre/doco-cd/internal/source/cache"
	"github.com/kimdre/doco-cd/internal/webhook"
)

// PhaseReporter receives the phases of a running deployment, for example to
// publish them in a commit status.
type PhaseReporter interface {
	// Report is called whenever the phase changes. It must not block.
	Report(phase string)
	// Stop ends reporting and waits for any report in flight. Reports after
	// Stop are ignored, and calling Stop more than once is safe.
	Stop()
}

// deploymentPhaseState is a thread-safe structure to hold the current phase of a deployment.
type deploymentPhaseState struct {
	mu       sync.RWMutex
	phase    string
	reporter PhaseReporter
}

// newDeploymentPhaseState creates a new deploymentPhaseState with the given
// initial phase. reporter is optional and receives every phase change,
// starting with the initial phase.
func newDeploymentPhaseState(initialPhase string, reporter PhaseReporter) *deploymentPhaseState {
	s := &deploymentPhaseState{phase: normalizeDeploymentPhase(initialPhase), reporter: reporter}

	if reporter != nil {
		reporter.Report(s.phase)
	}

	return s
}

// Set updates the current phase of the deployment.
func (s *deploymentPhaseState) Set(phase string) {
	phase = normalizeDeploymentPhase(phase)

	s.mu.Lock()
	changed := s.phase != phase
	s.phase = phase
	s.mu.Unlock()

	if changed && s.reporter != nil {
		s.reporter.Report(phase)
	}
}

// stopReporting stops the phase reporter, if any, so no further phase is
// published for this deployment.
func (s *deploymentPhaseState) stopReporting() {
	if s.reporter != nil {
		s.reporter.Stop()
	}
}

// Get retrieves the current phase of the deployment.
func (s *deploymentPhaseState) Get() string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.phase
}

// normalizeDeploymentPhase ensures that the deployment phase is a non-empty string,
// defaulting to "unknown" if empty.
func normalizeDeploymentPhase(phase string) string {
	phase = strings.TrimSpace(phase)
	if phase == "" {
		return "unknown"
	}

	return phase
}

// setDeploymentPhase safely sets the deployment phase using the provided setter function.
func setDeploymentPhase(setPhase func(string), phase string) {
	if setPhase != nil {
		setPhase(phase)
	}
}

// logDeploymentHeartbeat logs the current deployment phase as a heartbeat.
func logDeploymentHeartbeat(log *slog.Logger, phase string) {
	log.Info("deployment in progress", slog.String("phase", normalizeDeploymentPhase(phase)))
}

// deploymentRepositoryKey extracts a key representing the repository from the webhook payload.
func deploymentRepositoryKey(payload *webhook.ParsedPayload) string {
	if payload == nil {
		return ""
	}

	for _, candidate := range []string{payload.CloneURL, payload.FullName, payload.Artifact} {
		if value := strings.TrimSpace(candidate); value != "" {
			return value
		}
	}

	return ""
}

func deploymentStateRepositoryKey(req DeployRequest) string {
	if repository := strings.TrimSpace(req.RepositoryName); repository != "" {
		return normalizeRepositoryForLabelMatch(repository)
	}

	return gitInternal.GetRepoName(deploymentRepositoryKey(req.Payload))
}

// resolveDeploymentMetricsRepositoryLabel resolves the repository label for deployment metrics.
func resolveDeploymentMetricsRepositoryLabel(payload *webhook.ParsedPayload) string {
	repository := normalizeRepositoryForLabelMatch(deploymentRepositoryKey(payload))
	if repository == "" {
		return "unknown"
	}

	return repository
}

// resolveDeploymentMetricsDeploymentLabel resolves the deployment label for deployment metrics.
func resolveDeploymentMetricsDeploymentLabel(deployName string) string {
	deployment := strings.TrimSpace(deployName)
	if deployment == "" {
		return "unknown"
	}

	return deployment
}

// DeployRequest bundles DeployStack's per-deployment input.
type DeployRequest struct {
	JobLog           *slog.Logger `validate:"required,nostructlevel"`
	ExternalRepoPath string       `validate:"required"`
	// InternalRepoPath is the repository's container-internal path.
	// For a prepared deployment this is the published artifact directory for the deployed revision (Result.PathInternal),
	// not the repository's top-level directory whose GC gate Prepare holds
	// (see sourcecache.AcquireSharedGCPathLock). DeployStack takes an exclusive lock on this path while loading
	// the Compose project (which decrypts files in place), so two deployments landing on the exact same
	// revision never race on the same in-place decryption. Optional: falls back to ExternalRepoPath when empty.
	InternalRepoPath string
	DockerCLI        command.Cli `validate:"required,nostructlevel"`
	Payload          *webhook.ParsedPayload
	// RepositoryName is the active source identity used by pre-deploy state
	// lookups, after URL rewrites or repository_url overrides. Optional for
	// direct callers that rely on the legacy payload-derived identity.
	RepositoryName string
	// SourceURL is the resolved URL used to fetch/name the source containing
	// the deploy config. It may differ from Payload.WebURL when a Git host
	// serves HTTP(S) and SSH on different hosts/ports, and from the active
	// deployment source when repository_url selects another repository.
	// It is recorded as cd.doco.source.url so consumers can reconstruct
	// the config source path without relying on the transient webhook/poll
	// payload URL.
	SourceURL       string
	DeployConfig    *deploy.Config `validate:"required,nostructlevel"`
	DetectedChanges []Change
	NeedSignal      []SignalService
	LatestCommit    string
	AppVersion      string `validate:"required"`
	ComposeLoad     ComposeLoadOptions
	SwarmRetention  SwarmRetentionOptions
	SwarmMode       bool
	// SwarmHelperImage overrides the image for Swarm helper jobs such as image-prune.
	// Empty selects DefaultSwarmHelperImage.
	SwarmHelperImage string
	HashNormMap      map[string]string
	Project          *types.Project
	ProjectHash      string
	// CommitStatus is the commit status left pending for this deployment. A
	// self-update records it so the process that resolves the handover can
	// post the final state.
	CommitStatus *selfupdate.CommitStatusInfo
	// SelfUpdateRecovery preserves the failure target and desired fingerprints across a Swarm handover.
	SelfUpdateRecovery *SwarmRecoveryInfo
	// ConcludeOwnStatus closes the commit status this deployment already
	// opened when it skips because another handover is still in progress.
	ConcludeOwnStatus func() `validate:"-"`
	// PhaseReporter optionally receives the deployment's phase changes. It is
	// stopped before a self-update hands over, so it never reports past the
	// point where a successor takes over the commit status.
	PhaseReporter PhaseReporter
}

type runtimeDeployRequest struct {
	request            DeployRequest
	project            *types.Project
	externalWorkingDir string
	timestamp          string
	projectHash        string
	phase              *deploymentPhaseState
	stackLog           *slog.Logger
	repositoryLabel    string
	deploymentLabel    string
	contextLabel       string
	startedAt          time.Time
}

func (r runtimeDeployRequest) recordError() {
	prometheus.DeploymentErrorsTotal.WithLabelValues(r.repositoryLabel, r.deploymentLabel, r.contextLabel).Inc()
}

// DeployStack deploys a stack, waiting for the stack lock if needed.
func DeployStack(ctx context.Context, req DeployRequest) error {
	if err := validation.Validate(req); err != nil {
		return fmt.Errorf("validate deploy stack request: %w", err)
	}

	stack, err := AcquireStackLock(ctx, req.JobLog.With(slog.String("stack", req.DeployConfig.Name)),
		req.DeployConfig.Context, req.DeployConfig.Name, StackLockOptions{})
	if err != nil {
		return fmt.Errorf("acquire stack lock: %w", err)
	}

	defer stack.Release()

	return stack.deploy(ctx, req)
}

// Deploy runs the deployment while the caller holds the stack lock.
func (s *LockedStack) Deploy(ctx context.Context, req DeployRequest) error {
	if err := validation.Validate(req); err != nil {
		return fmt.Errorf("validate deploy stack request: %w", err)
	}

	if key := lock.StackKey(req.DeployConfig.Context, req.DeployConfig.Name); key != s.key {
		return fmt.Errorf("deploy stack %q with lock for stack %q", key, s.key)
	}

	return s.deploy(ctx, req)
}

func (s *LockedStack) deploy(ctx context.Context, req DeployRequest) error {
	startTime := time.Now()
	repositoryLabel := resolveDeploymentMetricsRepositoryLabel(req.Payload)
	deploymentLabel := resolveDeploymentMetricsDeploymentLabel(req.DeployConfig.Name)
	contextLabel := DisplayContextName(req.DeployConfig.Context)
	stackLog := req.JobLog.With(slog.String("stack", req.DeployConfig.Name))

	deploymentPhase := newDeploymentPhaseState("resolving working directory", req.PhaseReporter)

	externalWorkingDir, err := resolveExternalWorkingDir(req.ExternalRepoPath, req.DeployConfig.WorkingDirectory)
	if err != nil {
		errMsg := "invalid working directory: resolved path is outside the allowed base directory"
		req.JobLog.Error(errMsg, slog.String("resolved_path", externalWorkingDir))

		return fmt.Errorf("%s", errMsg)
	}

	projectPreloaded := req.Project != nil

	project := req.Project
	if project == nil {
		deploymentPhase.Set("loading compose configuration")

		// LoadCompose decrypts SOPS-encrypted files in place, so lock the same
		// path source.Prepare uses to avoid racing a concurrent clone/fetch.
		lockKey := req.InternalRepoPath
		if lockKey == "" {
			lockKey = req.ExternalRepoPath
		}

		unlockSource := sourcecache.AcquirePathLock(lockKey)

		project, err = LoadCompose(
			ctx,
			req.DockerCLI,
			req.ExternalRepoPath,
			externalWorkingDir,
			req.DeployConfig.Name,
			req.DeployConfig.ComposeFiles,
			req.DeployConfig.EnvFiles,
			req.DeployConfig.Profiles,
			req.DeployConfig.Internal.Environment,
			req.ComposeLoad,
		)

		unlockSource()

		if err != nil {
			return fmt.Errorf("failed to load compose config: %w", err)
		}

		// Preloaded projects already have these labels from the pre-deploy stage.
		if !req.SwarmMode {
			if err = ApplyContentDigestLabels(project, req.DeployConfig.ExternalSecrets); err != nil {
				return fmt.Errorf("failed to set content digest labels: %w", err)
			}
		}
	}

	if err = validateScheduledJobPolicies(project, req.SwarmMode); err != nil {
		return fmt.Errorf("invalid scheduled job configuration: %w", err)
	}

	if req.SwarmMode {
		warnSwarmNativeJobs(stackLog, project)
	}

	if req.DeployConfig.WaitRunningJobs {
		deploymentPhase.Set("waiting for running scheduled jobs")

		if err = waitForRunningJobs(ctx, req.DockerCLI, req.DeployConfig, project, stackLog, req.SwarmMode); err != nil {
			return err
		}
	}

	done := make(chan struct{})
	defer close(done)

	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				logDeploymentHeartbeat(stackLog, deploymentPhase.Get())
			case <-done:
				return
			}
		}
	}()

	timestamp := time.Now().UTC().Format(time.RFC3339Nano)

	projectHash := ""
	if projectPreloaded {
		projectHash = strings.TrimSpace(req.ProjectHash)
	}

	if projectHash == "" {
		projectHash, err = DeploymentProjectHash(WithNormalizedEnvValues(project, req.HashNormMap), req.ExternalRepoPath, req.SwarmMode)
		if err != nil {
			return fmt.Errorf("failed to generate project hash: %w", err)
		}
	}

	runtimeReq := runtimeDeployRequest{
		request:            req,
		project:            project,
		externalWorkingDir: externalWorkingDir,
		timestamp:          timestamp,
		projectHash:        projectHash,
		phase:              deploymentPhase,
		stackLog:           stackLog,
		repositoryLabel:    repositoryLabel,
		deploymentLabel:    deploymentLabel,
		contextLabel:       contextLabel,
		startedAt:          startTime,
	}

	if req.SwarmMode {
		err = deploySwarmRuntime(ctx, runtimeReq)
	} else {
		err = deployComposeRuntime(ctx, runtimeReq)
	}

	if err != nil {
		return err
	}

	// A handover reaches the cache only once the successor reports, so an
	// interrupted self-update is retried instead of being marked deployed.
	deploymentPhase.Set("finalizing deployment status")

	setDeployStatusToCache(deploymentStateRepositoryKey(req), req.DeployConfig.Context, req.DeployConfig.Name,
		deployStatus{
			CommitSHA:   req.LatestCommit,
			ComposeHash: projectHash,
			SwarmMode:   req.SwarmMode,
		},
	)

	// Swarm updates the labels of all services, so they always describe the last deployment.
	if !req.SwarmMode {
		recordDeployment(ctx, runtimeReq)
	}

	prometheus.DeploymentsTotal.WithLabelValues(repositoryLabel, deploymentLabel, contextLabel).Inc()
	prometheus.DeploymentDuration.WithLabelValues(repositoryLabel, deploymentLabel, contextLabel).Observe(time.Since(startTime).Seconds())

	return nil
}

func resolveExternalWorkingDir(repoPath, workingDir string) (string, error) {
	absRepoPath, err := filepath.Abs(repoPath)
	if err != nil {
		return "", err
	}

	absWorkingDir, err := filepath.Abs(filepath.Join(absRepoPath, workingDir))
	if err != nil {
		return absWorkingDir, err
	}

	if !filesystem.InBasePath(absRepoPath, absWorkingDir) {
		return absWorkingDir, filesystem.ErrPathTraversal
	}

	return absWorkingDir, nil
}
