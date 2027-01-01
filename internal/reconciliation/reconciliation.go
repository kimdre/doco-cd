package reconciliation

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/events"

	"github.com/kimdre/doco-cd/internal/common/id"
	"github.com/kimdre/doco-cd/internal/common/lifecycle"

	deployConfig "github.com/kimdre/doco-cd/internal/config/deploy"

	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/lock"
	"github.com/kimdre/doco-cd/internal/logger"
	"github.com/kimdre/doco-cd/internal/notification"
	"github.com/kimdre/doco-cd/internal/stages"
	"github.com/kimdre/doco-cd/internal/syncwindow"
)

const reconciliationTraceIDAttr = "doco_cd_reconciliation_trace_id"

// Rewind the Docker events since-cursor slightly to avoid precision edge cases
// around listener restarts and startup recovery.
const reconciliationSinceSafetySkew = 3 * time.Second

// contextualEvent pairs a Docker daemon event with the context name it originated from.
type contextualEvent struct {
	event       events.Message
	contextName string
	swarmMode   bool
}

// initContextCLIs populates j.contextCLIs with a Docker CLI entry for the default context
// and for every unique non-default context referenced in the job's deploy configs.
func (j *job) initContextCLIs(ctx context.Context) {
	contextCLIs := make(map[string]contextCLIEntry)

	for _, dc := range j.info.DeployConfigs {
		if lifecycle.IsCanceled(ctx.Err()) {
			j.info.Logger.Debug("reconciliation event listener initialization canceled during application shutdown",
				logger.ErrAttr(ctx.Err()),
			)

			break
		}

		ctxName := docker.NormalizeContextName(dc.Context)
		if _, already := contextCLIs[ctxName]; already {
			continue
		}

		entry := resolveDeployContext(ctx, j.manager.contexts, ctxName)
		if entry.err != nil {
			if lifecycle.IsCanceled(entry.err) {
				j.info.Logger.Debug("reconciliation event listener initialization canceled during application shutdown",
					slog.String("context", docker.DisplayContextName(ctxName)),
					logger.ErrAttr(entry.err),
				)

				break
			}

			j.info.Logger.Error("failed to create Docker CLI for context; skipping event listener for that context",
				slog.String("context", docker.DisplayContextName(ctxName)),
				logger.ErrAttr(entry.err),
			)

			continue
		}

		contextCLIs[ctxName] = contextCLIEntry{
			cli:       entry.cli,
			swarmMode: entry.swarmMode,
		}
	}

	j.contextCLIs = contextCLIs
}

// cliForContext returns the Docker CLI for the given context name, falling back to the
// default CLI if the context is not found.
func (j *job) cliForContext(contextName string) command.Cli {
	contextName = docker.NormalizeContextName(contextName)
	if j.contextCLIs != nil {
		if e, ok := j.contextCLIs[contextName]; ok {
			return e.cli
		}
	}

	return j.manager.dockerCli
}

// swarmModeForContext returns the capability resolved when this job initialized
// the requested Docker context.
func (j *job) swarmModeForContext(contextName string) bool {
	contextName = docker.NormalizeContextName(contextName)
	if j.contextCLIs != nil {
		if e, ok := j.contextCLIs[contextName]; ok {
			return e.swarmMode
		}
	}

	return false
}

// deployConfigsForContext returns the subset of the job's deploy configs that target contextName.
func (j *job) deployConfigsForContext(contextName string) []*deployConfig.Config {
	return filterConfigsByContext(j.info.DeployConfigs, contextName)
}

func (j *job) deployConfigsForContextMode(contextName string, swarmMode bool) []*deployConfig.Config {
	return filterConfigsByMode(j.deployConfigsForContext(contextName), j.swarmModeForContext(contextName), swarmMode)
}

// cleanupConfigsForContextMode returns the deploy configs whose stacks the
// obsolete-stack cleanup treats as present, with the current ownership policy.
// Deferred stacks retain their old configs only for recovery, not cleanup.
func (j *job) cleanupConfigsForContextMode(contextName string, swarmMode bool) []*deployConfig.Config {
	return filterConfigsByMode(filterConfigsByContext(j.cleanupConfigs, contextName), j.swarmModeForContext(contextName), swarmMode)
}

// cleanupRequest returns the latest observed cleanup request of the repository.
// Without an observation, it uses the cleanup configs of the job, not its recovery configs.
func (j *job) cleanupRequest() DeployRequest {
	fallback := j.info
	fallback.DeployConfigs = j.cleanupConfigs

	return j.manager.currentCleanupRequest(fallback)
}

func (j *job) run(ctx context.Context) {
	jobLog := j.info.Logger

	j.initContextCLIs(ctx)

	// Startup recovery: run for every configured context in parallel.
	// Run both checks concurrently per context, then wait for all to finish
	// before subscribing to Docker events so startup healing happens against
	// a stable initial view of the daemon state.
	var startupRecoveryWG sync.WaitGroup

	for ctxName, entry := range j.contextCLIs {
		for swarmMode, configs := range groupDeployConfigsByMode(j.deployConfigsForContext(ctxName), entry.swarmMode) {
			if len(configs) == 0 {
				continue
			}

			// The drift check scans recovered and deferred stacks after the listener starts.
			unhealthyConfigs := slices.DeleteFunc(j.manager.recoveryGroupByEvent(j.info, configs)["unhealthy"], j.needsStartupDriftCheck)

			startupRecoveryWG.Add(2)

			go func(ctxName string, entry contextCLIEntry, swarmMode bool, unhealthyConfigs []*deployConfig.Config) {
				defer startupRecoveryWG.Done()
				defer func() {
					if recovered := recover(); recovered != nil {
						logger.LogRecoveredPanic(jobLog, "restart unhealthy containers on startup", recovered)
					}
				}()

				j.restartUnhealthyContainersOnStartup(ctx, jobLog, ctxName, entry.cli, swarmMode, unhealthyConfigs)
			}(ctxName, entry, swarmMode, unhealthyConfigs)

			go func(ctxName string, entry contextCLIEntry, swarmMode bool, configs []*deployConfig.Config) {
				defer startupRecoveryWG.Done()
				defer func() {
					if recovered := recover(); recovered != nil {
						logger.LogRecoveredPanic(jobLog, "redeploy missing services on startup", recovered)
					}
				}()

				j.redeployMissingServicesOnStartup(ctx, jobLog, ctxName, entry.cli, swarmMode, configs)
			}(ctxName, entry, swarmMode, configs)
		}
	}

	startupRecoveryWG.Wait()

	// Fan-in Docker events from all contexts into a single inbox processed serially.
	inbox := newEventInbox()
	streams := j.manager.eventStreams.attach(ctx, j, j.eventSubscriptions(), inbox)

	defer func() {
		for _, stream := range streams {
			stream.detach(inbox)
		}
	}()

	go func() {
		for _, stream := range streams {
			select {
			case <-ctx.Done():
				return
			case <-j.closeChan:
				return
			case <-stream.started:
			}
		}

		if !j.isClosed() {
			j.signalReady()
		}
	}()

	j.requestStartupDriftChecks()

	for {
		if !j.waitForWork(ctx, inbox) {
			return
		}

		for _, ce := range inbox.drain() {
			if ctx.Err() != nil || j.isClosed() {
				return
			}

			j.handleEvent(ctx, jobLog, ce.event, ce.contextName, ce.swarmMode)
		}

		if ctx.Err() == nil && !j.isClosed() {
			j.runDueDriftChecks(ctx, jobLog)
		}
	}
}

// waitForWork waits for an event or the next drift check. It returns false when the job must stop.
func (j *job) waitForWork(ctx context.Context, inbox *eventInbox) bool {
	var checkDue <-chan time.Time

	next, changed := j.driftChecks.next()
	if !next.IsZero() {
		timer := time.NewTimer(time.Until(next))
		defer timer.Stop()

		checkDue = timer.C
	}

	select {
	case <-ctx.Done():
		return false
	case <-j.closeChan:
		return false
	case <-inbox.notify:
	case <-changed:
	case <-checkDue:
	}

	return true
}

// reconciliationLock returns the lock that allows one reconciliation per stack at a time.
func (j *job) reconciliationLock(contextName, stackName string) *lock.RepoLock {
	return lock.GetRepoLock(j.info.Metadata.Repository + "/" + contextName + "/" + stackName)
}

// eventSubscriptions returns one Swarm stream and one Compose stream per source label in each context.
func (j *job) eventSubscriptions() []eventSubscription {
	var subscriptions []eventSubscription

	for ctxName, entry := range j.contextCLIs {
		for swarmMode, configs := range groupDeployConfigsByMode(j.deployConfigsForContext(ctxName), entry.swarmMode) {
			groupByEvent := j.manager.recoveryGroupByEvent(j.info, configs)
			if len(groupByEvent) == 0 {
				continue
			}

			// Swarm service events have no source labels. Multiple streams would deliver each event repeatedly.
			repositories := []string{""}
			if !swarmMode {
				repositories = j.repositoryNames(configs)
			}

			for _, repository := range repositories {
				subscriptions = append(subscriptions, eventSubscription{
					key: newEventStreamKey(entry.cli.Client(), ctxName, swarmMode, repository, mapsKeys(groupByEvent)),
					// An SSH connection has no short keepalive, so a dead one can stay
					// unnoticed for hours. A new connection per job repairs it.
					reusable: !strings.HasPrefix(entry.cli.DockerEndpoint().Host, "ssh://"),
				})
			}
		}
	}

	return subscriptions
}

// dockerEventsSinceValue returns a string representation of the given time to be used as the "since" parameter for the Docker events API.
// If the given time is zero, it returns an empty string to indicate no "since" filter.
func dockerEventsSinceValue(cursor time.Time) string {
	if cursor.IsZero() {
		return ""
	}

	return strconv.FormatInt(cursor.UTC().Unix(), 10)
}

func dockerEventTime(event events.Message) time.Time {
	if event.TimeNano > 0 {
		return time.Unix(0, event.TimeNano).UTC()
	}

	if event.Time > 0 {
		return time.Unix(event.Time, 0).UTC()
	}

	return time.Time{}
}

func (j *job) handleEvent(ctx context.Context, jobLog *slog.Logger, event events.Message, contextName string, swarmMode bool) {
	action := normalizeReconciliationEventAction(string(event.Action))
	if event.Type == events.ContainerEventType && event.Actor.Attributes[api.HookLabel] != "" {
		jobLog.Debug("skipping reconciliation for lifecycle-hook runner",
			slog.String("event", action),
			slog.String("container_name", event.Actor.Attributes["name"]),
			slog.String("hook", event.Actor.Attributes[api.HookLabel]),
		)

		return
	}

	// Restrict candidates to the context the event originated from, since stack
	// names are only guaranteed to be unique within a single Docker context.
	dcs := filterConfigsByMode(filterConfigsByContext(j.deployConfigGroupByEvent[action], contextName), j.swarmModeForContext(contextName), swarmMode)

	if len(dcs) == 0 {
		return
	}

	stackName := stackNameFromEvent(event, dcs)
	if stackName == "" {
		return
	}

	stackDCs := deployConfigsByName(dcs, stackName)

	stackDCs = j.manager.recoveryConfigs(j.info, stackDCs)
	if len(stackDCs) == 0 {
		return
	}

	contextCLI := j.cliForContext(contextName)
	eventServiceName := ""

	if swarmMode {
		var nameErr error

		eventServiceName, nameErr = swarmEventServiceName(ctx, contextCLI, event)

		jobLog = withSwarmServiceIdentity(jobLog, eventServiceName, event.Actor.ID)
		if nameErr != nil {
			jobLog.Debug("could not resolve swarm service name for reconciliation event",
				logger.ErrAttr(nameErr))
		}
	}

	// Skip reconciliation if all matching configs have destroy enabled
	// to prevent attempting to redeploy stacks that are being destroyed
	allDestroyEnabled := true

	for _, dc := range stackDCs {
		if !dc.Destroy.Enabled {
			allDestroyEnabled = false
			break
		}
	}

	if allDestroyEnabled {
		jobLog.Debug("skipping reconciliation for stack with destroy enabled",
			slog.String("event", action),
			slog.String("stack", stackName),
		)

		return
	}

	// Scheduler stop holds are only registered for Compose-mode jobs, keyed by
	// project/service. A Swarm service on the same context can carry matching
	// labels, so restricting the check to Compose events avoids suppressing an
	// unrelated Swarm event.
	if !swarmMode && j.manager.schedulerHolds.isHeld(contextName, event.Actor.Attributes) {
		jobLog.Debug("suppressing reconciliation event for service intentionally held stopped by job scheduler",
			slog.String("event", action),
			slog.String("stack", stackName),
			slog.String("container_name", event.Actor.Attributes["name"]),
		)

		return
	}

	if suppress, remaining := j.shouldSuppressRestartFollowupEvent(action, event); suppress {
		jobLog.Debug("suppressing follow-up event from self-initiated container restart",
			slog.String("event", action),
			slog.String("container_name", event.Actor.Attributes["name"]),
			slog.String("restart_delay_remaining", remaining.Truncate(time.Second).String()),
			slog.String("stack", stackName),
		)

		return
	}

	if shouldIgnoreRestartReconciliationForScheduledJob(action, event.Actor.Attributes) {
		jobLog.Debug("skipping reconciliation for scheduled restart-mode job completion",
			slog.String("event", action),
			slog.String("stack", stackName),
			slog.String("container_name", event.Actor.Attributes["name"]),
		)

		return
	}

	if shouldIgnoreOneShotCompletionReconciliation(action, event.Actor.Attributes) {
		jobLog.Debug("skipping reconciliation for successful one-shot service completion",
			slog.String("event", action),
			slog.String("stack", stackName),
			slog.String("container_name", event.Actor.Attributes["name"]),
		)

		return
	}

	// The deployment can finish before it sees the change behind this event, so the stack is checked again afterwards.
	// This runs after the checks for intentional events, which need no further check.
	if j.manager.deployments.isInProgress(j.info.Metadata.Repository, contextName, stackName) {
		jobLog.Debug("suppressing reconciliation event while stack deployment is in progress",
			slog.String("event", action),
			slog.String("stack", stackName),
		)
		j.requestDriftCheck(contextName, swarmMode, stackName)

		return
	}

	stackLock := j.reconciliationLock(contextName, stackName)

	if !stackLock.TryLock(id.New()) {
		jobLog.Debug("skipping reconciliation, already in progress for this stack", slog.String("stack", stackName))
		j.requestDriftCheck(contextName, swarmMode, stackName)

		return
	}
	defer stackLock.Unlock()

	actorGroupName := "container"
	actorName := event.Actor.Attributes["name"]

	if swarmMode {
		actorGroupName = "service"
		actorName = eventServiceName
	}

	traceID := id.New()

	event = withReconciliationTraceID(event, traceID)
	if swarmMode {
		event.Actor.Attributes["name"] = eventServiceName
	}

	eventLog := logger.
		WithoutAttr(jobLog, "job_id").
		With(
			slog.Group("reconciliation",
				slog.String("event", action),
				slog.Group(actorGroupName,
					slog.String("id", shortID(event.Actor.ID)),
					slog.String("name", actorName),
				),
				slog.String("trace_id", traceID),
			),
			slog.String("stack", stackName),
		)

	if contextName != "" {
		eventLog = eventLog.With(slog.String("context", contextName))
	}

	// For restart-oriented events the container is still present, so restart it
	// directly instead of going through a full redeploy pipeline.
	if isRestartReconciliationAction(action) {
		restartDC := selectRestartDeployConfig(stackDCs, event.Actor.Attributes)
		if restartDC == nil {
			eventLog.Warn("skipping restart reconciliation, no deploy config matched stack")
			return
		}

		if len(stackDCs) > 1 {
			eventLog.Warn("multiple deploy configs matched restart event, using first match", slog.Int("deploy_config_count", len(stackDCs)))
		}

		restartResult := j.restartContainer(ctx, eventLog, event, restartDC, contextCLI, swarmMode)
		if restartResult.fallbackToDeploy {
			if event.Actor.ID != "" {
				j.waitForContainerRemovalSettled(ctx, eventLog, contextCLI.Client(), event.Actor.ID, containerRemovalSettleTimeout)
			}

			j.deploy(ctx, eventLog, stackDCs, action, event, traceID, contextName, swarmMode)
		}

		return
	}

	// When the event references a container that is being force-removed, Docker may
	// still report it as "Removing" by the time we begin reconciliation, which causes
	// docker compose to fail with "container is marked for removal and cannot be
	// started". Wait briefly for the container to either be fully removed or settle
	// into a stable state before re-deploying.
	if event.Actor.ID != "" {
		j.waitForContainerRemovalSettled(ctx, eventLog, contextCLI.Client(), event.Actor.ID, containerRemovalSettleTimeout)
	}

	j.deploy(ctx, eventLog, stackDCs, action, event, traceID, contextName, swarmMode)
}

// deploy runs reconciliation without a repository-wide lock. Immutable artifacts allow concurrent prepares; per-stack
// locks serialize deployments of the same stack.
func (j *job) deploy(ctx context.Context, jobLog *slog.Logger, dcs []*deployConfig.Config, action string, event events.Message, traceID string, contextName string, swarmMode bool) {
	jobLog.Info("reconciliation started")
	defer jobLog.Info("reconciliation completed")

	if !j.recovered {
		j.cleanupObsoleteStacks(ctx, jobLog, contextName, swarmMode)
	}

	// Stacks carried over from a previous job are restored from the request
	// of the revision that is actually deployed, see reconciliationJobInfo.
	for _, group := range j.groupByRequest(dcs) {
		// handleDeploy accepts the base CLI; it handles per-context routing internally.
		req := group.request
		req.Metadata = reconciliationMetadata(req.Metadata, action, traceID, swarmMode, event.Actor)
		// Bypass no-change skips to restore missing containers without
		// forcing recreation of healthy services.
		req.DeployConfigs = cloneDeployConfigsWithForcedRecreate(group.configs)
		req.Origin = syncwindow.OriginReconciliation

		results, err := j.manager.handleDeploy(ctx, req)
		j.requestLockedDriftChecks(results, swarmMode)

		if errors.Is(err, stages.ErrSkipDeployment) {
			// Skips such as sync window deferrals, retry suppression, and pause are logged where they occur.
			continue
		}

		if err != nil {
			jobLog.Error("failed to deploy", logger.ErrAttr(err))
		}
	}
}

// reconciliationMetadata adds the reconciliation event to the metadata of deploy notifications.
func reconciliationMetadata(metadata notification.Metadata, action, traceID string, swarmMode bool, actor events.Actor) notification.Metadata {
	metadata.ReconciliationEvent = action
	metadata.TraceID = strings.TrimSpace(traceID)
	metadata.AffectedActorKind = "container"
	metadata.AffectedActorID = shortID(actor.ID)
	metadata.AffectedActorName = strings.TrimSpace(actor.Attributes["name"])

	if swarmMode {
		metadata.AffectedActorKind = "service"
	}

	return metadata
}

// cleanupObsoleteStacks removes auto-discovered stacks that are no longer part of the job's source.
func (j *job) cleanupObsoleteStacks(ctx context.Context, jobLog *slog.Logger, contextName string, swarmMode bool) {
	// Use the context-specific CLI and only the deploy configs targeting this context
	// for cleanup, so we inspect the correct remote daemon for obsolete containers.
	contextCLI := j.cliForContext(contextName)
	cleanupReq := j.cleanupRequest()

	defer j.manager.releaseStackCompletions(cleanupReq.key())

	contextDCs := filterConfigsByMode(filterConfigsByContext(cleanupReq.DeployConfigs, contextName), j.swarmModeForContext(contextName), swarmMode)

	// Removing an obsolete stack is a change, not the recovery of a deployed
	// revision, so sync windows apply to it like to any automatic deployment.
	removalReq := j.info
	removalReq.DeployConfigs = nil
	removalReq.Origin = syncwindow.OriginAutomatic
	removalGate := j.manager.newSyncWindowGate(removalReq, time.Now())

	pending, cleanupErr := cleanupObsoleteAutoDiscoveredContainersResult(ctx, jobLog,
		contextCLI, swarmMode, contextName, cleanupReq,
		contextDCs, j.manager.notifier, j.manager.removalPredicate(cleanupReq, contextName, removalGate),
		j.manager.removalRecorder(cleanupReq, contextName))
	// This event covers one context. It must not clear retries for other contexts.
	if pending || cleanupErr != nil {
		j.manager.scheduleCleanupRetry(ctx, cleanupReq, true)
	}

	if cleanupErr != nil {
		jobLog.Error("failed to clean up obsolete auto-discovered containers", logger.ErrAttr(cleanupErr))
	}
}

// requestGroup is a set of deploy configs deployed with the same request.
type requestGroup struct {
	request DeployRequest
	configs []*deployConfig.Config
}

// groupByRequest partitions dcs by source request. The old listener can only
// restore confirmed deployments while a newer run checks dependencies.
func (j *job) groupByRequest(dcs []*deployConfig.Config) []requestGroup {
	var (
		own     []*deployConfig.Config
		order   []*DeployRequest
		carried = make(map[*DeployRequest][]*deployConfig.Config)
	)

	for _, dc := range dcs {
		source, ok := j.carried[dc]
		if j.manager != nil && j.manager.needsPinnedRecovery(j.info, dc) {
			deployed, known := j.deployed[lock.StackKey(dc.Context, dc.Name)]
			if !known || !deployed.config.Reconciliation.Enabled {
				continue
			}

			source, dc, ok = deployed.request, deployed.config, true
		}

		if !ok {
			own = append(own, dc)

			continue
		}

		if _, seen := carried[source]; !seen {
			order = append(order, source)
		}

		carried[source] = append(carried[source], dc)
	}

	groups := make([]requestGroup, 0, len(order)+1)
	if len(own) > 0 || len(dcs) == 0 {
		groups = append(groups, requestGroup{request: j.info, configs: own})
	}

	for _, source := range order {
		groups = append(groups, requestGroup{request: *source, configs: carried[source]})
	}

	return groups
}

func withReconciliationTraceID(event events.Message, traceID string) events.Message {
	if strings.TrimSpace(traceID) == "" {
		return event
	}

	attributes := make(map[string]string, len(event.Actor.Attributes)+1)

	maps.Copy(attributes, event.Actor.Attributes)

	attributes[reconciliationTraceIDAttr] = traceID

	event.Actor.Attributes = attributes

	return event
}

func reconciliationTraceIDFromEvent(event events.Message) string {
	if event.Actor.Attributes == nil {
		return ""
	}

	return strings.TrimSpace(event.Actor.Attributes[reconciliationTraceIDAttr])
}

// isFatalConnectionError reports whether err represents a permanent, non-retryable
// connection failure (e.g. a required transport binary like "ssh" is missing from PATH).
// These errors will not resolve on their own, so the event listener should stop instead
// of retrying indefinitely.
func isFatalConnectionError(err error) bool {
	if err == nil {
		return false
	}

	msg := err.Error()

	fatalSubstrings := []string{
		"executable file not found in $PATH",
		"no such file or directory",
	}

	return slices.ContainsFunc(fatalSubstrings, func(s string) bool {
		return strings.Contains(msg, s)
	})
}
