package reconciliation

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"

	"github.com/kimdre/doco-cd/internal/common/id"
	"github.com/kimdre/doco-cd/internal/common/types/clone"
	"github.com/kimdre/doco-cd/internal/common/types/set"
	"github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/lock"
	"github.com/kimdre/doco-cd/internal/logger"
	"github.com/kimdre/doco-cd/internal/stages"
	"github.com/kimdre/doco-cd/internal/syncwindow"
)

const (
	// driftCheckEvent is the reconciliation event name of a drift check in logs and notifications.
	driftCheckEvent = "drift_check"
	// driftCheckDelay lets containers settle before a check, and is the time until a busy stack is checked again.
	driftCheckDelay = 5 * time.Second
	// driftCheckUnreachableDelay is the time until a check runs again if Docker did not answer.
	driftCheckUnreachableDelay = 30 * time.Second
	// driftCheckProbeTimeout limits how long an unresponsive Docker context can delay the job.
	driftCheckProbeTimeout = 30 * time.Second
	// driftCheckReconnectInterval limits the checks of a stream that disconnects often, for example
	// because a socket proxy closes idle connections.
	driftCheckReconnectInterval = 3 * time.Minute
)

// driftCheckScope is a Docker context and deployment mode.
type driftCheckScope struct {
	contextName string
	swarmMode   bool
}

// driftCheckTarget is a stack to check. An empty stack selects all stacks in the scope.
type driftCheckTarget struct {
	driftCheckScope

	stack string
}

type driftCheckMark struct {
	due time.Time
	// version changes with each request, so a request made during a check causes another check.
	version uint64
	// checking is set while a job runs the check.
	checking bool
}

// Successive jobs for the same key share a registry. A check stays here until it finishes,
// so a replacement job repeats checks that it canceled.
type driftCheckRegistry struct {
	mu      sync.Mutex
	version uint64
	marks   map[driftCheckTarget]driftCheckMark
	changed chan struct{}
}

// request schedules a check of target. An earlier check that has not started stays earlier.
func (r *driftCheckRegistry) request(target driftCheckTarget, due time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()

	target.contextName = docker.NormalizeContextName(target.contextName)

	if mark, exists := r.marks[target]; exists && !mark.checking && !due.Before(mark.due) {
		return
	}

	if r.marks == nil {
		r.marks = make(map[driftCheckTarget]driftCheckMark)
	}

	r.version++
	r.marks[target] = driftCheckMark{due: due, version: r.version}

	// A handler of the previous job can still request a check while its successor waits.
	if r.changed != nil {
		close(r.changed)
		r.changed = nil
	}
}

// next returns the earliest deadline (zero if idle) and a signal to recheck it.
func (r *driftCheckRegistry) next() (time.Time, <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.changed == nil {
		r.changed = make(chan struct{})
	}

	var next time.Time

	for _, mark := range r.marks {
		if next.IsZero() || mark.due.Before(next) {
			next = mark.due
		}
	}

	return next, r.changed
}

// startDue returns the checks that are due and their versions.
func (r *driftCheckRegistry) startDue() map[driftCheckTarget]uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()

	due := make(map[driftCheckTarget]uint64)
	now := time.Now()

	for target, mark := range r.marks {
		if mark.due.After(now) {
			continue
		}

		mark.checking = true
		r.marks[target] = mark
		due[target] = mark.version
	}

	return due
}

// finish removes a check unless it was requested again after it started.
func (r *driftCheckRegistry) finish(target driftCheckTarget, version uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.marks[target].version == version {
		delete(r.marks, target)
	}
}

// postpone runs a started check again after delay.
func (r *driftCheckRegistry) postpone(target driftCheckTarget, version uint64, delay time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if mark, exists := r.marks[target]; exists && mark.version == version {
		mark.due = time.Now().Add(delay)
		mark.checking = false
		r.marks[target] = mark
	}
}

// requestDriftCheck schedules a check of one stack, because the job did not react to an event of it.
func (j *job) requestDriftCheck(contextName string, swarmMode bool, stack string) {
	j.driftChecks.request(driftCheckTarget{
		contextName: contextName, swarmMode: swarmMode,
		stack: stack,
	}, time.Now().Add(driftCheckDelay))
}

// A startup poll did not check recovered or deferred stacks.
func (j *job) needsStartupDriftCheck(dc *deploy.Config) bool {
	_, carried := j.carried[dc]

	return carried || j.recovered
}

func (j *job) requestStartupDriftChecks() {
	for contextName, entry := range j.contextCLIs {
		for swarmMode, configs := range groupDeployConfigsByMode(j.deployConfigsForContext(contextName), entry.swarmMode) {
			for _, dc := range configs {
				if j.needsStartupDriftCheck(dc) {
					j.requestDriftCheck(contextName, swarmMode, dc.Name)
				}
			}
		}
	}
}

// Only retry lock conflicts. Retrying a blocked dependent alone would bypass its failed dependency.
func (j *job) requestLockedDriftChecks(results []stackResult, swarmMode bool) {
	for _, result := range results {
		if errors.Is(result.err, stages.ErrStackLocked) {
			j.requestDriftCheck(result.context, swarmMode, result.name)
		}
	}
}

// driftCheckConfigs are the stacks of one scope that a drift check can repair.
type driftCheckConfigs struct {
	// redeploy are the stacks with an event that redeploys them.
	redeploy []*deploy.Config
	// unhealthy are the stacks that restart unhealthy containers.
	unhealthy []*deploy.Config
}

func (c driftCheckConfigs) names() set.Set[string] {
	names := set.New[string]()

	for _, dc := range slices.Concat(c.redeploy, c.unhealthy) {
		names.Add(dc.Name)
	}

	return names
}

func (c driftCheckConfigs) only(stacks set.Set[string]) driftCheckConfigs {
	other := func(dc *deploy.Config) bool { return !stacks.Contains(dc.Name) }

	return driftCheckConfigs{
		redeploy:  slices.DeleteFunc(slices.Clone(c.redeploy), other),
		unhealthy: slices.DeleteFunc(slices.Clone(c.unhealthy), other),
	}
}

func (j *job) driftCheckConfigs(scope driftCheckScope) driftCheckConfigs {
	configs := slices.DeleteFunc(j.deployConfigsForContextMode(scope.contextName, scope.swarmMode),
		func(dc *deploy.Config) bool { return dc.Destroy.Enabled })
	grouped := j.manager.recoveryGroupByEvent(j.info, configs)

	result := driftCheckConfigs{redeploy: uniqueRedeployDCsFromGroupByEvent(grouped)}
	if !scope.swarmMode {
		result.unhealthy = grouped["unhealthy"]
	}

	return result
}

// runDueDriftChecks compares the running services of all due stacks with their deployed revision
// and repairs the differences. Only problems that a configured event would repair are checked.
func (j *job) runDueDriftChecks(ctx context.Context, jobLog *slog.Logger) {
	registry := j.driftChecks

	// Replace checks of a whole context with checks of its stacks, because each stack can be busy on its own.
	for target, version := range registry.startDue() {
		if target.stack != "" {
			continue
		}

		if _, connected := j.contextCLIs[target.contextName]; !connected {
			continue
		}

		for name := range j.driftCheckConfigs(target.driftCheckScope).names() {
			registry.request(driftCheckTarget{driftCheckScope: target.driftCheckScope, stack: name}, time.Now())
		}

		registry.finish(target, version)
	}

	scopes := make(map[driftCheckScope]map[string]uint64)

	for target, version := range registry.startDue() {
		if _, connected := j.contextCLIs[target.contextName]; !connected {
			if len(j.deployConfigsForContext(target.contextName)) == 0 {
				registry.finish(target, version)
			} else {
				// This job has no client for the context. The next job may have one.
				registry.postpone(target, version, driftCheckUnreachableDelay)
			}

			continue
		}

		// This check was requested after the loop above. It stays due and runs in the next round.
		if target.stack == "" {
			continue
		}

		if scopes[target.driftCheckScope] == nil {
			scopes[target.driftCheckScope] = make(map[string]uint64)
		}

		scopes[target.driftCheckScope][target.stack] = version
	}

	for scope, versions := range scopes {
		if ctx.Err() != nil || j.isClosed() {
			return
		}

		j.checkDrift(ctx, jobLog, scope, versions)
	}
}

// checkDrift checks the given stacks of one scope. versions maps the stack names to their check versions.
func (j *job) checkDrift(ctx context.Context, jobLog *slog.Logger, scope driftCheckScope, versions map[string]uint64) {
	registry := j.driftChecks
	target := func(stack string) driftCheckTarget { return driftCheckTarget{driftCheckScope: scope, stack: stack} }
	postpone := func(stack string, delay time.Duration) {
		registry.postpone(target(stack), versions[stack], delay)
		delete(versions, stack)
	}

	configs := j.driftCheckConfigs(scope)
	known := configs.names()

	claimed := set.New[string]()

	var releases []func()

	defer func() {
		for _, release := range releases {
			release()
		}
	}()

	for stack, version := range versions {
		if !known.Contains(stack) {
			registry.finish(target(stack), version)

			continue
		}

		release, ok := j.claimStackForDriftCheck(scope.contextName, stack)
		if !ok {
			postpone(stack, driftCheckDelay)

			continue
		}

		claimed.Add(stack)

		releases = append(releases, release)
	}

	if len(claimed) == 0 {
		return
	}

	configs = configs.only(claimed)
	entry := j.contextCLIs[scope.contextName]
	traceID := id.New()

	checkLog := logger.WithoutAttr(jobLog, "job_id").With(slog.Group("reconciliation",
		slog.String("event", driftCheckEvent),
		slog.String("trace_id", traceID),
	))
	if scope.contextName != "" {
		checkLog = checkLog.With(slog.String("context", scope.contextName))
	}

	// A deployment that cannot reach Docker fails and sends a notification. Wait until Docker answers instead.
	containers, err := j.probeDriftCheckScope(ctx, entry, scope, slices.Concat(configs.redeploy, configs.unhealthy))
	if err != nil {
		// The job was replaced. Its checks stay due for the new job.
		if ctx.Err() != nil {
			return
		}

		checkLog.Warn("docker did not answer, drift check runs later", logger.ErrAttr(err))

		for stack := range claimed {
			postpone(stack, driftCheckUnreachableDelay)
		}

		return
	}

	checkLog.Debug("checking stacks for drift", slog.Any("stacks", claimed.ToSlice()))

	if len(configs.unhealthy) > 0 {
		j.restartUnhealthyContainers(ctx, jobLog, scope.contextName, entry.cli, configs.unhealthy, containers, driftCheckEvent)
	}

	for _, result := range j.redeployDrifted(ctx, checkLog, scope, configs.redeploy, traceID) {
		if errors.Is(result.err, stages.ErrStackLocked) {
			postpone(result.name, driftCheckDelay)
		}
	}

	// A job that was replaced did not finish its checks. The new job repeats them.
	if ctx.Err() != nil || j.isClosed() {
		return
	}

	for stack := range claimed {
		if version, pending := versions[stack]; pending {
			registry.finish(target(stack), version)
		}
	}
}

// claimStackForDriftCheck keeps other reconciliations away from the stack. It returns false if the stack is busy.
func (j *job) claimStackForDriftCheck(contextName, stack string) (func(), bool) {
	if j.manager.deployments.isInProgress(j.info.Metadata.Repository, contextName, stack) {
		return nil, false
	}

	if _, held := lock.StackLockHolder(lock.StackKey(contextName, stack)); held {
		return nil, false
	}

	stackLock := j.reconciliationLock(contextName, stack)
	if !stackLock.TryLock(id.New()) {
		return nil, false
	}

	return stackLock.Unlock, true
}

// Reuse the running containers from the probe for the unhealthy scan.
func (j *job) probeDriftCheckScope(ctx context.Context, entry contextCLIEntry, scope driftCheckScope, configs []*deploy.Config) ([]container.Summary, error) {
	ctx, cancel := context.WithTimeout(ctx, driftCheckProbeTimeout)
	defer cancel()

	if scope.swarmMode {
		_, err := j.listRepositoryServices(ctx, entry.cli, configs)

		return nil, err
	}

	return j.listRepositoryContainers(ctx, entry.cli, configs, false)
}

// redeployDrifted deploys the last deployed revision of each stack whose services differ from it.
// The pre-deploy stage finds the differences and skips all other stacks.
func (j *job) redeployDrifted(ctx context.Context, checkLog *slog.Logger, scope driftCheckScope, configs []*deploy.Config, traceID string) []stackResult {
	var (
		order  []*DeployRequest
		groups = make(map[*DeployRequest][]*deploy.Config)
		// Each recovered stack has its own request, so a group is either confirmed or not.
		unconfirmed = make(map[*DeployRequest]bool)
	)

	for _, dc := range configs {
		// Without a known deployment there is no state to restore.
		deployed, known := j.deployed[lock.StackKey(dc.Context, dc.Name)]
		if !known || deployed.config.Destroy.Enabled ||
			(j.manager.needsPinnedRecovery(j.info, dc) && !deployed.config.Reconciliation.Enabled) {
			continue
		}

		if _, seen := groups[deployed.request]; !seen {
			order = append(order, deployed.request)
		}

		groups[deployed.request] = append(groups[deployed.request], clone.New(deployed.config))
		// A Swarm deployment updates the labels of all services, so the remaining ones have the deployed revision.
		unconfirmed[deployed.request] = deployed.recovered && !scope.swarmMode
	}

	var results []stackResult

	for _, source := range order {
		req := *source
		req.Metadata = reconciliationMetadata(req.Metadata, driftCheckEvent, traceID, scope.swarmMode, events.Actor{})
		req.DeployConfigs = groups[source]
		req.Origin = syncwindow.OriginReconciliation
		req.driftCheck = true
		req.unconfirmedRevision = unconfirmed[source]

		groupResults, err := j.manager.handleDeploy(ctx, req)
		if err != nil && !errors.Is(err, stages.ErrSkipDeployment) {
			checkLog.Error("failed to restore drifted stacks", logger.ErrAttr(err))
		}

		results = append(results, groupResults...)
	}

	return results
}
