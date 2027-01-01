package reconciliation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/config"
	"github.com/kimdre/doco-cd/internal/config/app"
	deployConfig "github.com/kimdre/doco-cd/internal/config/deploy"

	"github.com/kimdre/doco-cd/internal/common/validation"
	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/git"
	"github.com/kimdre/doco-cd/internal/lock"
	"github.com/kimdre/doco-cd/internal/migration"
	"github.com/kimdre/doco-cd/internal/notification"
	"github.com/kimdre/doco-cd/internal/secretprovider"
	"github.com/kimdre/doco-cd/internal/stages"
	"github.com/kimdre/doco-cd/internal/syncwindow"
	"github.com/kimdre/doco-cd/internal/webhook"
)

// ErrManagerClosed indicates that a deployment was submitted after shutdown began.
var ErrManagerClosed = errors.New("reconciliation manager is closed")

// Dependencies configures reconciliation lifecycle, deployment admission, and the stable
// application-level services shared by every deployment the Manager runs: application
// configuration, the data mount point, the base Docker CLI, the Docker context registry, and
// an optional secret provider. Per-run values (trigger, repository, deploy configs, payload,
// notification metadata) are supplied per call via DeployRequest instead.
type Dependencies struct {
	// MaxConcurrentDeployments controls how many deployments can run concurrently within a manager instance.
	// It sets the capacity of a semaphore-based limiter (DeployerLimiter).
	MaxConcurrentDeployments uint `validate:"min=1"`
	// MaxConcurrentPreDeployments controls concurrent initialization and change detection.
	MaxConcurrentPreDeployments uint `validate:"min=1"`

	AppConfig      *app.Config             `validate:"required,nostructlevel"`
	DataMountPoint container.MountPoint    `validate:"required"`
	DockerCLI      command.Cli             `validate:"required,nostructlevel"`
	Contexts       *docker.ContextRegistry `validate:"required,nostructlevel"`
	// A nil SecretProvider means no external secret provider is configured.
	SecretProvider secretprovider.SecretProvider `validate:"omitempty,nostructlevel"`
	Notifier       notification.Sender           `validate:"required,nostructlevel"`
	RuntimeQueries RuntimeQueries                `validate:"omitempty,nostructlevel"`
}

// RuntimeQueries is the read-only Docker query surface used by reconciliation.
type RuntimeQueries interface {
	ListManagedRepositoryContainers(ctx context.Context, apiClient client.APIClient, repository string, all bool) ([]container.Summary, error)
	InspectContainerState(ctx context.Context, apiClient client.APIClient, containerID string) (*container.State, error)
	ListManagedRepositoryServices(ctx context.Context, apiClient client.APIClient, repository string) ([]swarm.Service, error)
}

type dockerRuntimeQueries struct{}

func (dockerRuntimeQueries) ListManagedRepositoryContainers(ctx context.Context, apiClient client.APIClient, repository string, all bool) ([]container.Summary, error) {
	return docker.ListManagedRepositoryContainers(ctx, apiClient, repository, all)
}

func (dockerRuntimeQueries) InspectContainerState(ctx context.Context, apiClient client.APIClient, containerID string) (*container.State, error) {
	return docker.InspectContainerState(ctx, apiClient, containerID)
}

func (dockerRuntimeQueries) ListManagedRepositoryServices(ctx context.Context, apiClient client.APIClient, repository string) ([]swarm.Service, error) {
	return docker.ListManagedRepositoryServices(ctx, apiClient, repository)
}

// Manager owns reconciliation jobs, active-deployment tracking, scheduler
// holds, and deployment admission state.
type Manager struct {
	cleanupRetries   cleanupRetryState
	jobs             jobRegistry
	eventStreams     eventStreamRegistry
	deployments      deploymentTracker
	schedulerHolds   schedulerHoldRegistry
	limiter          *DeployerLimiter
	preDeployLimiter *DeployerLimiter
	closeOnce        sync.Once
	lifecycleMu      sync.Mutex
	closed           bool
	deployWG         sync.WaitGroup
	jobWG            sync.WaitGroup

	// Stable application dependencies shared by every deployment; see Dependencies.
	appConfig      *app.Config
	dataMountPoint container.MountPoint
	dockerCli      command.Cli
	contexts       *docker.ContextRegistry
	secretProvider secretprovider.SecretProvider
	notifier       notification.Sender
	runtimeQueries RuntimeQueries
	// leftoverTracker remembers repository directories already confirmed free of legacy
	// on-disk leftovers, so the cleanup stage can skip redundant checks for them; see
	// migration.LeftoverTracker.
	leftoverTracker *migration.LeftoverTracker
	projectSkips    *stages.ProjectSkipCache
	// syncWindowNotices deduplicates reports of deployments deferred by sync windows.
	syncWindowNotices syncWindowNotices
	pauses            pauseRegistry
	// loadHookService replaces the Compose lifecycle hook loader in tests.
	loadHookService func(ctx context.Context, log *slog.Logger, cli command.Cli, labels map[string]string) (types.ServiceConfig, bool)
}

// NewManager validates dependencies and creates an isolated reconciliation manager.
func NewManager(dependencies Dependencies) (*Manager, error) {
	if dependencies.MaxConcurrentDeployments == 0 {
		dependencies.MaxConcurrentDeployments = 1
	}

	if dependencies.MaxConcurrentPreDeployments == 0 {
		dependencies.MaxConcurrentPreDeployments = dependencies.MaxConcurrentDeployments
	}

	if dependencies.RuntimeQueries == nil {
		dependencies.RuntimeQueries = dockerRuntimeQueries{}
	}

	if err := validation.Validate(dependencies); err != nil {
		return nil, fmt.Errorf("validate reconciliation dependencies: %w", err)
	}

	return &Manager{
		jobs:             jobRegistry{jobs: make(map[string]*job)},
		deployments:      deploymentTracker{stacks: make(map[string]int)},
		schedulerHolds:   schedulerHoldRegistry{services: make(map[string]schedulerHoldEntry)},
		limiter:          NewDeployerLimiter(dependencies.MaxConcurrentDeployments),
		preDeployLimiter: newPreDeployLimiter(dependencies.MaxConcurrentPreDeployments),
		appConfig:        dependencies.AppConfig,
		dataMountPoint:   dependencies.DataMountPoint,
		dockerCli:        dependencies.DockerCLI,
		contexts:         dependencies.Contexts,
		secretProvider:   dependencies.SecretProvider,
		notifier:         dependencies.Notifier,
		runtimeQueries:   dependencies.RuntimeQueries,
		leftoverTracker:  migration.NewLeftoverTracker(),
		projectSkips:     stages.NewProjectSkipCache(),
	}, nil
}

// contextCLIEntry holds a Docker CLI and its resolved metadata for one Docker context.
type contextCLIEntry struct {
	cli       command.Cli
	swarmMode bool
}

// DeployRequest carries the per-run input for a single reconciliation deployment: the trigger
// metadata, source repository/payload data, resolved deploy configs, and (for test runs only) a
// unique test name. Stable application dependencies (app config, Docker CLI, context registry,
// secret provider) live on the Manager itself instead; see Dependencies.
type DeployRequest struct {
	Logger               *slog.Logger `validate:"required,nostructlevel"`
	Metadata             notification.Metadata
	JobTrigger           stages.JobTrigger `validate:"required,oneof=webhook poll"`
	Repository           stages.RepositoryData
	ConfigTarget         string
	DeployConfigs        []*deployConfig.Config `validate:"dive,required"`
	AutoDiscoveryOrigins []deployConfig.AutoDiscoveryOrigin
	RefreshCleanup       func(context.Context) (DeployRequest, func(), error)
	Payload              *webhook.ParsedPayload
	TestName             string
	// Origin decides how sync windows apply to the request. Empty means
	// syncwindow.OriginAutomatic.
	Origin          syncwindow.Origin `validate:"omitempty,oneof=automatic manual reconciliation"`
	pauseGeneration uint64
	// recoveryRevisions pins stacks to their deployed revisions. An empty
	// entry records a stack confirmed absent by a destroy operation.
	recoveryRevisions map[string]string
	// unchangedRevisions holds the deployed revisions of the stacks that need no change. Unlike in
	// recoveryRevisions, such a revision can differ from the revision of the request.
	unchangedRevisions map[string]string
	// driftCheck deploys only the stacks whose services differ from the deployed revision.
	driftCheck bool
	// unconfirmedRevision marks a drift check of a stack whose recovered revision can be outdated,
	// see deployedStack.recovered.
	unconfirmedRevision bool
}

// key returns the job registry key for the request's repository and config target.
func (r DeployRequest) key() string {
	if target := strings.TrimSpace(r.ConfigTarget); target != "" {
		return r.Repository.Name + "\x00" + target
	}

	return r.Repository.Name
}

type job struct {
	manager                  *Manager
	driftChecks              *driftCheckRegistry
	info                     DeployRequest
	deployConfigGroupByEvent map[string][]*deployConfig.Config // key is the docker event action name (for example "die" or "unhealthy").
	restartStateMu           sync.Mutex                        // guards unhealthyRestartHistory and restartSuppressUntil against concurrent access from parallel per-context startup recovery goroutines.
	unhealthyRestartHistory  map[string][]time.Time            // key is the docker container ID, value is the list of timestamps of recent unhealthy restart events for that container.
	restartSuppressUntil     map[string]time.Time              // key is the docker container ID that was restarted, value is the timestamp until which follow-up events from that restart should be suppressed.
	closeChan                chan struct{}
	cancel                   context.CancelFunc
	readyChan                chan struct{}
	readyOnce                sync.Once
	closeOnce                sync.Once
	// contextCLIs maps context name (empty string = default) to its Docker CLI and metadata.
	// Populated at the start of run(). The context registry owns and closes the CLIs.
	contextCLIs map[string]contextCLIEntry
	// carried maps deploy configs taken over from a previous job to the
	// request they were deployed with. The newer revision was skipped, so
	// reconciliation must restore the deployed revision. Other configs belong to info.
	carried map[*deployConfig.Config]*DeployRequest
	// deployed is independent of the latest desired configuration. Failed
	// runs must not replace the state used to recover a deferred stack.
	deployed map[string]deployedStack
	// pinned are deferred deploy configs the previous job did not know. They
	// are not reconciled, but the obsolete-stack cleanup treats their stacks
	// as present, so it doesn't remove a stack only because a sync window
	// deferred its deployment.
	pinned []*deployConfig.Config
	// cleanupConfigs retain the current request's ownership and removal policy,
	// independently of the old configs and sources carried for recovery.
	cleanupConfigs []*deployConfig.Config
	// recovered marks a job rebuilt from Docker labels after a restart. It knows only the deployed
	// stacks, not the current source, so it must not decide which stacks are obsolete.
	recovered bool
}

// requestFor returns the request dc was deployed with.
func (j *job) requestFor(dc *deployConfig.Config) DeployRequest {
	if source, ok := j.carried[dc]; ok {
		return *source
	}

	return j.info
}

func newJob(manager *Manager, info DeployRequest, deployConfigGroupByEvent map[string][]*deployConfig.Config) *job {
	return &job{
		manager:                  manager,
		driftChecks:              &driftCheckRegistry{},
		info:                     info,
		cleanupConfigs:           info.DeployConfigs,
		deployConfigGroupByEvent: deployConfigGroupByEvent,
		unhealthyRestartHistory:  make(map[string][]time.Time),
		restartSuppressUntil:     make(map[string]time.Time),
		closeChan:                make(chan struct{}),
		readyChan:                make(chan struct{}),
	}
}

func newReconciliationJob(manager *Manager, req DeployRequest, deferred map[*deployConfig.Config]struct{}, previous *job) *job {
	info, carried, pinned := reconciliationJobInfo(req, deferred, previous)

	j := newJob(manager, req, manager.recoveryGroupByEvent(info, info.DeployConfigs))
	if previous != nil && previous.driftChecks != nil && len(j.deployConfigGroupByEvent) > 0 {
		j.driftChecks = previous.driftChecks
	}

	j.info = info
	j.carried = carried
	j.pinned = pinned
	j.deployed = deployedStacks(req, deferred, previous)

	return j
}

func (j *job) close() {
	if j == nil {
		return
	}

	j.closeOnce.Do(func() {
		if j.cancel != nil {
			j.cancel()
		}

		close(j.closeChan)
	})
}

// isClosed returns whether the job was replaced or stopped.
func (j *job) isClosed() bool {
	select {
	case <-j.closeChan:
		return true
	default:
		return false
	}
}

func (j *job) signalReady() {
	if j == nil {
		return
	}

	j.readyOnce.Do(func() {
		j.info.Logger.Debug("reconciliation event listeners ready")
		close(j.readyChan)
	})
}

// schedulerHoldEntry tracks how many concurrent scheduled jobs are holding a
// service stopped. When the last holder releases, the entry stays active for a
// grace period so that any Docker stop event that was already buffered before the
// hold was cleared does not slip through and trigger a spurious reconciliation
// restart.
type schedulerHoldEntry struct {
	count     int
	expiresAt time.Time // non-zero only when count == 0; suppression stays active until then
}

// schedulerStopHoldGracePeriod is how long the hold remains active after the
// last job releases it. The Docker event stream is asynchronous: the stop event
// can be buffered in the reconciliation channel for up to several hundred
// milliseconds after the scheduler has already restarted the service, so this
// grace period ensures those stale events are still suppressed.
const schedulerStopHoldGracePeriod = 10 * time.Second

type jobRegistry struct {
	mu   sync.Mutex
	jobs map[string]*job
	// running includes replaced jobs until they have finished their last reconciliation.
	running    map[*job]struct{}
	closed     bool
	recovering bool
}

// deploymentTracker records active stack deployments so matching Docker
// events do not start duplicate reconciliation work.
type deploymentTracker struct {
	mu     sync.Mutex
	stacks map[string]int
}

// schedulerHoldRegistry records Compose services intentionally stopped by
// scheduled jobs, including the post-release event grace period.
type schedulerHoldRegistry struct {
	mu       sync.Mutex
	services map[string]schedulerHoldEntry
}

// Close stops reconciliation jobs, waits for them to release Docker resources,
// and stops limiter cleanup. It is safe to call more than once.
func (m *Manager) Close() {
	if m == nil {
		return
	}

	m.closeOnce.Do(func() {
		m.lifecycleMu.Lock()
		m.closed = true
		m.lifecycleMu.Unlock()
		m.stopCleanupRetries()
		m.deployWG.Wait()

		jobs := m.jobs.removeAll()
		for _, job := range jobs {
			job.close()
		}

		m.eventStreams.close()
		m.jobWG.Wait()

		m.deployments.clear()
		m.schedulerHolds.clear()
		m.limiter.Close()
		m.preDeployLimiter.Close()
	})
}

func (r *jobRegistry) removeAll() []*job {
	r.mu.Lock()
	defer r.mu.Unlock()

	jobs := make([]*job, 0, len(r.jobs))
	for _, job := range r.jobs {
		jobs = append(jobs, job)
	}

	r.jobs = make(map[string]*job)
	r.closed = true

	return jobs
}

func (m *Manager) beginDeploy() error {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()

	if m.closed {
		return ErrManagerClosed
	}

	m.deployWG.Add(1)

	return nil
}

// clear resets deployment state after all admitted work has drained.
func (r *deploymentTracker) clear() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.stacks = make(map[string]int)
}

// clear releases scheduler hold state after scheduler workers have stopped.
func (r *schedulerHoldRegistry) clear() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.services = make(map[string]schedulerHoldEntry)
}

// MarkSchedulerStopHeld records that the scheduler has intentionally stopped the
// given compose service (identified by its Docker context, compose project, and
// service name) so that the reconciliation event listener does not try to
// restart it while the scheduled job is running. The hold is refcounted to
// handle concurrent jobs that stop the same service. contextName is the
// normalized Docker context name (empty string = default context) the
// service lives on; the same project/service name on two different contexts
// are tracked independently.
func (m *Manager) MarkSchedulerStopHeld(contextName, project, service string) {
	m.schedulerHolds.mark(contextName, project, service)
}

// UnmarkSchedulerStopHeld releases a hold previously registered via
// MarkSchedulerStopHeld. When the refcount reaches zero the hold enters a
// grace period (see schedulerStopHoldGracePeriod) so that any Docker stop
// event still buffered in the reconciliation channel does not trigger a
// spurious restart.
func (m *Manager) UnmarkSchedulerStopHeld(contextName, project, service string) {
	m.schedulerHolds.unmark(contextName, project, service)
}

// IsSchedulerStopHeld reports whether the given Compose service is currently
// held stopped by the job scheduler, including the post-release grace period.
// The pre-deploy stage uses it to tell doco-cd's own stop window apart from
// real drift, so a poll tick landing inside that window does not deploy a stack
// that is about to be started again anyway.
func (m *Manager) IsSchedulerStopHeld(contextName, project, service string) bool {
	if m == nil {
		return false
	}

	return m.schedulerHolds.isServiceHeld(contextName, project, service)
}

// ValidatorValue implements the go-playground/validator Valuer interface so
// that validating a struct holding *Manager (e.g. as stages.SchedulerHolds)
// never lets the validator dereference into *Manager's own fields.
// Without this, the validator's internal type unwrapping copies the whole Manager
// struct by value to check its Kind, racing with Manager's own
// mutex-protected state (deployments, jobs, etc.) on every concurrent
// deployment, regardless of any "nostructlevel" struct tag.
func (m *Manager) ValidatorValue() any {
	return m != nil
}

func schedulerHeldServiceKey(contextName, project, service string) string {
	contextName = docker.NormalizeContextName(contextName)
	return contextName + "/" + project + "/" + service
}

func (r *schedulerHoldRegistry) mark(contextName, project, service string) {
	if project == "" || service == "" {
		return
	}

	key := schedulerHeldServiceKey(contextName, project, service)

	r.mu.Lock()
	entry := r.services[key]
	entry.count++
	entry.expiresAt = time.Time{} // clear any lingering grace period
	r.services[key] = entry
	r.mu.Unlock()
}

func (r *schedulerHoldRegistry) unmark(contextName, project, service string) {
	if project == "" || service == "" {
		return
	}

	key := schedulerHeldServiceKey(contextName, project, service)

	r.mu.Lock()
	defer r.mu.Unlock()

	entry := r.services[key]

	if entry.count <= 1 {
		// Last holder released. Keep the entry alive for the grace period so
		// that stop events already buffered in the reconciliation channel are
		// still suppressed after the service has been restarted.
		r.services[key] = schedulerHoldEntry{
			count:     0,
			expiresAt: time.Now().Add(schedulerStopHoldGracePeriod),
		}
	} else {
		entry.count--
		r.services[key] = entry
	}
}

// isServiceSchedulerStopHeld reports whether the container described by attrs is
// currently held stopped by the job scheduler (or within the post-release grace
// period) on the given Docker context. It uses the standard Docker Compose
// labels to identify the service.
func (r *schedulerHoldRegistry) isHeld(contextName string, attrs map[string]string) bool {
	if attrs == nil {
		return false
	}

	return r.isServiceHeld(contextName, attrs[api.ProjectLabel], attrs[api.ServiceLabel])
}

// isServiceHeld reports whether the given Compose project/service on the given
// Docker context is currently held stopped by the job scheduler, including the
// post-release grace period.
func (r *schedulerHoldRegistry) isServiceHeld(contextName, project, service string) bool {
	project = strings.TrimSpace(project)
	service = strings.TrimSpace(service)

	if project == "" || service == "" {
		return false
	}

	key := schedulerHeldServiceKey(contextName, project, service)

	r.mu.Lock()
	defer r.mu.Unlock()

	entry, ok := r.services[key]
	if !ok {
		return false
	}

	if entry.count > 0 {
		return true
	}

	// Grace period: still suppress events shortly after the service was restarted.
	if !entry.expiresAt.IsZero() && time.Now().Before(entry.expiresAt) {
		return true
	}

	// Grace period expired, so clean up lazily.
	delete(r.services, key)

	return false
}

// hasActiveForContext reports whether any service on contextName currently has
// an active scheduler hold or is still inside the post-release grace period.
func (r *schedulerHoldRegistry) hasActiveForContext(contextName string) bool {
	prefix := docker.NormalizeContextName(contextName) + "/"

	r.mu.Lock()
	defer r.mu.Unlock()

	if len(r.services) == 0 {
		return false
	}

	now := time.Now()

	for key, entry := range r.services {
		if !strings.HasPrefix(key, prefix) {
			continue
		}

		if entry.count > 0 {
			return true
		}

		if !entry.expiresAt.IsZero() && now.Before(entry.expiresAt) {
			return true
		}

		delete(r.services, key)
	}

	return false
}

// stackDeploymentKey builds the tracking key for a deployment. Stack names are
// only guaranteed unique within a Docker context, so context is included to
// avoid conflating same-named stacks deployed to different contexts.
func stackDeploymentKey(repository, context, stack string) string {
	context = docker.NormalizeContextName(context)
	return repository + "/" + context + "/" + stack
}

// start, finish and isInProgress identify a deployment by its Docker context and stack.
// The repository is not part of the key: a webhook run reports it as owner/repo,
// while the source of the same deployment is named host/owner/repo.
func (r *deploymentTracker) start(context, stack string) {
	if stack == "" {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.stacks[lock.StackKey(context, stack)]++
}

func (r *deploymentTracker) finish(context, stack string) {
	if stack == "" {
		return
	}

	key := lock.StackKey(context, stack)

	r.mu.Lock()
	defer r.mu.Unlock()

	count := r.stacks[key]
	if count <= 1 {
		delete(r.stacks, key)
		return
	}

	r.stacks[key] = count - 1
}

func (r *deploymentTracker) isInProgress(context, stack string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.stacks[lock.StackKey(context, stack)] > 0
}

// addJob replaces the reconciliation job of the request's repository with one
// watching the stacks of req. Stacks in deferred keep their previous recovery
// config because the current deployment did not start.
//
// A request whose revision predates the one of the current job does not replace
// it unless a forced deployment succeeded. A successful rollback replaces only
// the recovery state of the stacks it deployed.
func (m *Manager) addJob(ctx context.Context, req DeployRequest, deferred map[*deployConfig.Config]struct{},
	forcedDeployments map[*deployConfig.Config]struct{},
) {
	deferred = withWebhookFilteredConfigs(req, deferred)

	if m.newerPauseObservation(req) && len(forcedDeployments) == 0 {
		return
	}

	var (
		checked *job
		stale   bool
	)

	for {
		m.jobs.mu.Lock()
		if m.jobs.closed {
			m.jobs.mu.Unlock()

			return
		}

		old := m.jobs.jobs[req.key()]
		if old == nil {
			stale = false
			break
		}

		if old == checked {
			break
		}

		// Recovery can still append deferred configs while the mirror is read.
		previous := old.info
		m.jobs.mu.Unlock()

		// Reading the mirror can take a while, so it happens without the lock and
		// the job is checked again afterwards.
		// A recovered job only restores the deployed state, so any real deployment replaces it.
		stale = !old.recovered && predatesJob(req, previous)
		if stale && len(forcedDeployments) == 0 {
			req.Logger.Info("keeping the reconciliation job of a newer revision",
				slog.String("revision", req.Repository.Revision),
				slog.String("job_revision", previous.Repository.Revision))

			return
		}

		checked = old
	}

	old := m.jobs.jobs[req.key()]
	if m.newerPauseObservation(req) && len(forcedDeployments) == 0 {
		m.jobs.mu.Unlock()
		return
	}

	if stale || m.newerPauseObservation(req) {
		if old != nil {
			req, deferred = forcedRollbackRequest(req, old, forcedDeployments)
		} else {
			configs := make([]*deployConfig.Config, 0, len(forcedDeployments))
			for _, dc := range req.DeployConfigs {
				if _, deployed := forcedDeployments[dc]; deployed {
					configs = append(configs, dc)
				}
			}

			req.DeployConfigs = configs
		}
	}

	req = m.withPausedRootConfigs(req, old)
	for _, dc := range req.DeployConfigs {
		if _, deployed := forcedDeployments[dc]; deployed {
			delete(deferred, dc)
			continue
		}

		if m.pauseFor(req, dc) {
			if deferred == nil {
				deferred = make(map[*deployConfig.Config]struct{})
			}

			deferred[dc] = struct{}{}
		}
	}

	newJob := newReconciliationJob(m, req, deferred, old)

	newJob.cleanupConfigs = m.currentCleanupRequest(req).DeployConfigs
	if m.jobs.recovering {
		// An unchanged OCI poll compares the digest and project hash, not the running services.
		if req.Repository.Source == config.SourceTypeOCI {
			newJob.info.unchangedRevisions = req.unchangedRevisions
		}

		// Even an empty poll result supersedes old labels. Keep it until registration finishes.
		m.jobs.jobs[req.key()] = newJob

		old.close()
		m.jobs.mu.Unlock()

		return
	}

	if len(newJob.deployConfigGroupByEvent) == 0 {
		if m.hasPause(req) {
			if m.jobs.jobs == nil {
				m.jobs.jobs = make(map[string]*job)
			}

			m.jobs.jobs[req.key()] = newJob
		} else {
			delete(m.jobs.jobs, req.key())
		}

		// Close the streams before the next job can register, so its streams stay open.
		old.close()
		m.eventStreams.closeJob(req.key())
		m.jobs.mu.Unlock()
		newJob.signalReady()

		return
	}

	m.jobs.jobs[req.key()] = newJob
	m.startJobLocked(ctx, newJob)
	// Close the old job before the next job can register. A closed job can no
	// longer attach to event streams, so it cannot take them from its successors.
	old.close()
	m.jobs.mu.Unlock()
}

// forcedRollbackRequest retains the current job's other stacks, including their
// source requests, rather than applying an older request to stacks that did not
// successfully roll back.
func forcedRollbackRequest(req DeployRequest, previous *job, deployed map[*deployConfig.Config]struct{}) (DeployRequest, map[*deployConfig.Config]struct{}) {
	configs := make([]*deployConfig.Config, 0, len(req.DeployConfigs)+len(previous.cleanupConfigs))

	for _, dc := range req.DeployConfigs {
		if _, ok := deployed[dc]; ok {
			configs = append(configs, dc)
		}
	}

	deferred := make(map[*deployConfig.Config]struct{})

	for _, dc := range previous.cleanupConfigs {
		replaced := false

		for _, rollback := range configs {
			if sameStack(dc, rollback) {
				replaced = true
				break
			}
		}

		if !replaced {
			configs = append(configs, dc)
			deferred[dc] = struct{}{}
		}
	}

	req.DeployConfigs = configs

	return req, deferred
}

// withWebhookFilteredConfigs returns deferred extended by the deploy configs of
// req the webhook event filter skipped.
func withWebhookFilteredConfigs(req DeployRequest, deferred map[*deployConfig.Config]struct{}) map[*deployConfig.Config]struct{} {
	for _, dc := range req.DeployConfigs {
		if stages.WebhookEventFilterMatches(req.JobTrigger, dc.WebhookEventFilter, req.Payload) {
			continue
		}

		if deferred == nil {
			deferred = make(map[*deployConfig.Config]struct{})
		}

		deferred[dc] = struct{}{}
	}

	return deferred
}

// predatesJob reports whether the revision of req is proven to predate the one
// of the request a reconciliation job was created for, both resolved for the
// same reference.
func predatesJob(req, job DeployRequest) bool {
	mirrorDir := req.Repository.MirrorDir
	if mirrorDir == "" || mirrorDir != job.Repository.MirrorDir {
		return false
	}

	reference, jobReference := req.Repository.ResolvedReference, job.Repository.ResolvedReference
	if !git.ReferenceMatches(reference, jobReference) && !git.ReferenceMatches(jobReference, reference) {
		return false
	}

	return stages.IsStaleRevision(mirrorDir, req.Repository.Revision, job.Repository.Revision, nil,
		slog.New(slog.DiscardHandler))
}

type deployedStack struct {
	config  *deployConfig.Config
	request *DeployRequest
	// recovered is set while the revision is only known from the labels of Compose containers. Compose keeps the old
	// labels on services that a deployment did not change, so the last deployment can be newer than the labels of the
	// remaining containers. A drift check must not restore such a revision. Later jobs inherit the entry until
	// a deployment or an unchanged stack confirms it.
	recovered bool
}

func deployedStacks(req DeployRequest, deferred map[*deployConfig.Config]struct{}, previous *job) map[string]deployedStack {
	deployed := make(map[string]deployedStack)
	snapshot := req
	snapshot.DeployConfigs = nil
	snapshot.unchangedRevisions = nil

	for _, dc := range req.DeployConfigs {
		key := lock.StackKey(dc.Context, dc.Name)
		_, isDeferred := deferred[dc]

		if revision, verified := req.recoveryRevisions[key]; !isDeferred && verified {
			if revision != "" {
				deployed[key] = deployedStack{config: dc, request: &snapshot}
			}

			continue
		}

		if previous != nil {
			if old, ok := previous.deployed[key]; ok {
				if unchanged := req.unchangedRevisions[key]; unchanged != "" && unchanged == old.request.recoveryRevisions[key] {
					old.recovered = false
				}

				deployed[key] = old
			}
		}
	}

	return deployed
}

// reconciliationJobInfo returns the request a new reconciliation job for req
// watches, the deploy configs it carries over from the previous job, and the
// deferred deploy configs it pins.
//
// Stacks in deferred were not deployed. Reconciling them with req could deploy
// the new revision instead of restoring the deployed revision.
// They keep their last deployed config and immutable revision. Stacks without
// a known deployment are not reconciled or removed as obsolete.
func reconciliationJobInfo(req DeployRequest, deferred map[*deployConfig.Config]struct{}, previous *job) (DeployRequest, map[*deployConfig.Config]*DeployRequest, []*deployConfig.Config) {
	info := req
	info.recoveryRevisions = nil
	info.unchangedRevisions = nil

	if len(deferred) == 0 {
		return info, nil, nil
	}

	info.DeployConfigs = make([]*deployConfig.Config, 0, len(req.DeployConfigs))

	var (
		carried map[*deployConfig.Config]*DeployRequest
		pinned  []*deployConfig.Config
		known   map[string]deployedStack
	)

	if previous != nil {
		known = previous.deployed
	}

	for _, dc := range req.DeployConfigs {
		if _, isDeferred := deferred[dc]; !isDeferred {
			info.DeployConfigs = append(info.DeployConfigs, dc)

			continue
		}

		old, ok := known[lock.StackKey(dc.Context, dc.Name)]
		if !ok {
			pinned = append(pinned, dc)
			continue
		}

		if _, already := carried[old.config]; already {
			continue
		}

		if carried == nil {
			carried = make(map[*deployConfig.Config]*DeployRequest)
		}

		carried[old.config] = old.request
		info.DeployConfigs = append(info.DeployConfigs, old.config)
	}

	return info, carried, pinned
}

// sameStack reports whether two deploy configs target the same stack.
func sameStack(a, b *deployConfig.Config) bool {
	return a != nil && b != nil && a.Name == b.Name &&
		docker.NormalizeContextName(a.Context) == docker.NormalizeContextName(b.Context)
}

func getDeployConfigGroupByEvent(dcs []*deployConfig.Config) map[string][]*deployConfig.Config {
	m := make(map[string][]*deployConfig.Config)

	for _, dc := range dcs {
		if r := dc.Reconciliation; r.Enabled {
			for _, event := range r.Events {
				action := normalizeReconciliationEventAction(event)
				if action == "" {
					continue
				}

				m[action] = append(m[action], dc)
			}
		}
	}

	return m
}
