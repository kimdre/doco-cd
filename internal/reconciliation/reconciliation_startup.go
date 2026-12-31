package reconciliation

import (
	"context"
	"log/slog"
	"maps"
	"strings"

	"github.com/docker/cli/cli/command"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/swarm"

	"github.com/kimdre/doco-cd/internal/common/id"
	"github.com/kimdre/doco-cd/internal/common/types/set"

	deployConfig "github.com/kimdre/doco-cd/internal/config/deploy"

	"github.com/kimdre/doco-cd/internal/docker"
	gitInternal "github.com/kimdre/doco-cd/internal/git"
	"github.com/kimdre/doco-cd/internal/logger"
)

// requestRepositoryName returns the value of the source name label on stacks deployed with req.
func requestRepositoryName(req DeployRequest) string {
	if req.Payload != nil && strings.TrimSpace(req.Payload.FullName) != "" {
		return req.Payload.FullName
	}

	return gitInternal.GetFullName(req.Repository.SourceUrl)
}

// listRepositoryContainers lists Compose replicas for the stacks in this scan.
func (j *job) listRepositoryContainers(ctx context.Context, cli command.Cli, configs []*deployConfig.Config, all bool) ([]container.Summary, error) {
	var result []container.Summary

	for _, repository := range j.repositoryNames(configs) {
		containers, err := j.manager.runtimeQueries.ListManagedRepositoryContainers(ctx, cli.Client(), repository, all)
		if err != nil {
			return nil, err
		}

		for _, c := range containers {
			if docker.IsComposeReplica(c.Labels) {
				result = append(result, c)
			}
		}
	}

	return result, nil
}

// listRepositoryServices lists the managed Swarm services for the stacks in this scan.
func (j *job) listRepositoryServices(ctx context.Context, cli command.Cli, configs []*deployConfig.Config) ([]swarm.Service, error) {
	var result []swarm.Service

	for _, repository := range j.repositoryNames(configs) {
		services, err := j.manager.runtimeQueries.ListManagedRepositoryServices(ctx, cli.Client(), repository)
		if err != nil {
			return nil, err
		}

		result = append(result, services...)
	}

	return result, nil
}

func (j *job) restartUnhealthyContainersOnStartup(ctx context.Context, jobLog *slog.Logger, contextName string, cli command.Cli, swarmMode bool, unhealthyDCs []*deployConfig.Config) {
	if len(unhealthyDCs) == 0 || swarmMode {
		return
	}

	containers, err := j.listRepositoryContainers(ctx, cli, unhealthyDCs, true)
	if err != nil {
		jobLog.Error("failed to list containers for startup unhealthy scan", logger.ErrAttr(err))
		return
	}

	j.restartUnhealthyContainers(ctx, jobLog, contextName, cli, unhealthyDCs, containers, "startup_unhealthy")
}

func (j *job) restartUnhealthyContainers(ctx context.Context, jobLog *slog.Logger, contextName string, cli command.Cli,
	unhealthyDCs []*deployConfig.Config, containers []container.Summary, eventName string,
) {
	for _, c := range containers {
		stackName := strings.TrimSpace(c.Labels[docker.DocoCDLabels.Deployment.Name])
		if stackName == "" {
			continue
		}

		stackDCs := deployConfigsByName(unhealthyDCs, stackName)

		restartDC := selectRestartDeployConfig(stackDCs, c.Labels)
		if restartDC == nil {
			continue
		}

		containerName := ""
		if len(c.Names) > 0 {
			containerName = strings.TrimPrefix(c.Names[0], "/")
		}

		// A scheduled job stopped this service on purpose. Do not start it during the stop window.
		if j.manager.schedulerHolds.isHeld(contextName, c.Labels) {
			jobLog.Debug("skipping unhealthy restart for service intentionally held stopped by job scheduler",
				slog.String("stack", stackName),
				slog.String("container_name", containerName),
			)

			continue
		}

		state, err := j.manager.runtimeQueries.InspectContainerState(ctx, cli.Client(), c.ID)
		if err != nil {
			jobLog.Debug("failed to inspect container during unhealthy scan",
				slog.String("container_id", shortID(c.ID)),
				logger.ErrAttr(err),
			)

			continue
		}

		// Docker keeps the last health status of a stopped container. That status is stale,
		// so only a running container can be unhealthy.
		if state == nil || !state.Running || state.Health == nil ||
			strings.ToLower(strings.TrimSpace(string(state.Health.Status))) != "unhealthy" {
			continue
		}

		traceID := id.New()

		eventLog := logger.
			WithoutAttr(jobLog, "job_id").
			With(
				// Keep one trace ID for both logs and notifications for this reconciliation action.
				slog.Group("reconciliation",
					slog.String("event", eventName),
					slog.Group("container",
						slog.String("id", shortID(c.ID)),
						slog.String("name", containerName),
					),
					slog.String("trace_id", traceID),
				),
				slog.String("stack", stackName),
			)

		// Docker events contain the container labels as attributes. The restart reads the Compose labels
		// from them to find the lifecycle hooks, so this event must contain them too.
		attributes := make(map[string]string, len(c.Labels)+1)
		maps.Copy(attributes, c.Labels)
		attributes["name"] = containerName

		restartEvent := withReconciliationTraceID(events.Message{
			Action: events.Action("unhealthy"),
			Actor: events.Actor{
				ID:         c.ID,
				Attributes: attributes,
			},
		}, traceID)

		j.restartContainer(ctx, eventLog, restartEvent, restartDC, cli, false)
	}
}

// uniqueRedeployDCsFromGroupByEvent returns a deduplicated slice (by Docker context and stack name)
// of deploy configs that have at least one non-restart reconciliation event configured (e.g. "die",
// "destroy", "update"). These are the stacks that should be redeployed when their containers/services
// go missing.
func uniqueRedeployDCsFromGroupByEvent(grouped map[string][]*deployConfig.Config) []*deployConfig.Config {
	seen := set.New[string]()

	var result []*deployConfig.Config

	for action, dcs := range grouped {
		if isRestartReconciliationAction(action) {
			continue
		}

		for _, dc := range dcs {
			if dc == nil {
				continue
			}

			key := dc.Context + "\x00" + dc.Name
			if !seen.Contains(key) {
				seen.Add(key)

				result = append(result, dc)
			}
		}
	}

	return result
}

// redeployMissingServicesOnStartup performs a one-time startup check for stacks whose
// reconciliation is configured for redeploy-oriented events (e.g., "die", "destroy", "update")
// and triggers a redeploy for any stacks that are completely missing their containers/services.
func (j *job) redeployMissingServicesOnStartup(ctx context.Context, jobLog *slog.Logger, contextName string, cli command.Cli, swarmMode bool, modeConfigs []*deployConfig.Config) {
	allCandidates := uniqueRedeployDCsFromGroupByEvent(j.manager.recoveryGroupByEvent(j.info, modeConfigs))

	candidates := filterConfigsByContext(allCandidates, contextName)
	if len(candidates) == 0 {
		return
	}

	var missingDCs []*deployConfig.Config

	if swarmMode {
		missingDCs = j.findMissingSwarmServicesOnStartup(ctx, jobLog, cli, candidates)
	} else {
		missingDCs = j.findMissingContainersOnStartup(ctx, jobLog, contextName, cli, candidates)
	}

	if len(missingDCs) == 0 {
		return
	}

	traceID := id.New()

	eventLog := logger.
		WithoutAttr(jobLog, "job_id").
		With(
			slog.Group("reconciliation",
				slog.String("event", "startup_missing"),
				slog.String("trace_id", traceID),
			),
		)

	j.deploy(ctx, eventLog, missingDCs, "startup_missing", events.Message{}, traceID, contextName, swarmMode)
}

// findMissingContainersOnStartup lists all running containers for this repository and returns
// deploy configs whose stacks have no running containers at all. A stack with a container that
// a scheduled job holds stopped is not missing.
func (j *job) findMissingContainersOnStartup(ctx context.Context, jobLog *slog.Logger, contextName string, cli command.Cli, candidates []*deployConfig.Config) []*deployConfig.Config {
	containers, err := j.listRepositoryContainers(ctx, cli, candidates, false)
	if err != nil {
		jobLog.Error("failed to list containers for startup missing scan", logger.ErrAttr(err))
		return nil
	}

	runningStacks := set.New[string]()

	for _, c := range containers {
		if stackName := strings.TrimSpace(c.Labels[docker.DocoCDLabels.Deployment.Name]); stackName != "" {
			runningStacks.Add(stackName)
		}
	}

	var missing []*deployConfig.Config

	for _, dc := range candidates {
		if !runningStacks.Contains(dc.Name) {
			missing = append(missing, dc)
		}
	}

	if len(missing) == 0 {
		return nil
	}

	heldStacks, err := j.schedulerHeldStacks(ctx, contextName, cli, missing)
	if err != nil {
		jobLog.Error("failed to list containers for scheduler hold check", logger.ErrAttr(err))
		return nil
	}

	result := make([]*deployConfig.Config, 0, len(missing))

	for _, dc := range missing {
		if heldStacks.Contains(dc.Name) {
			jobLog.Debug("skipping startup redeploy of stack held stopped by job scheduler", slog.String("stack", dc.Name))
			continue
		}

		jobLog.Debug("detected missing containers on startup", slog.String("stack", dc.Name))
		result = append(result, dc)
	}

	return result
}

// schedulerHeldStacks returns the names of the stacks that have a container which a scheduled
// job holds stopped. It lists stopped containers only when contextName has an active hold,
// because held containers are not running.
func (j *job) schedulerHeldStacks(ctx context.Context, contextName string, cli command.Cli, missing []*deployConfig.Config) (set.Set[string], error) {
	heldStacks := set.New[string]()
	if !j.manager.schedulerHolds.hasActiveForContext(contextName) {
		return heldStacks, nil
	}

	containers, err := j.listRepositoryContainers(ctx, cli, missing, true)
	if err != nil {
		return nil, err
	}

	for _, c := range containers {
		stackName := strings.TrimSpace(c.Labels[docker.DocoCDLabels.Deployment.Name])
		if stackName != "" && j.manager.schedulerHolds.isHeld(contextName, c.Labels) {
			heldStacks.Add(stackName)
		}
	}

	return heldStacks, nil
}

// findMissingSwarmServicesOnStartup lists all swarm services for this repository and returns
// deploy configs whose stacks have no deployed services at all.
func (j *job) findMissingSwarmServicesOnStartup(ctx context.Context, jobLog *slog.Logger, cli command.Cli, candidates []*deployConfig.Config) []*deployConfig.Config {
	services, err := j.listRepositoryServices(ctx, cli, candidates)
	if err != nil {
		jobLog.Error("failed to list swarm services for startup missing scan", logger.ErrAttr(err))
		return nil
	}

	existingStacks := set.New[string]()

	for _, svc := range services {
		labels := docker.SwarmServiceLabels(svc)

		if stackName := strings.TrimSpace(labels[docker.DocoCDLabels.Deployment.Name]); stackName != "" {
			existingStacks.Add(stackName)
		}
	}

	var missing []*deployConfig.Config

	for _, dc := range candidates {
		if !existingStacks.Contains(dc.Name) {
			jobLog.Debug("detected missing swarm services on startup", slog.String("stack", dc.Name))
			missing = append(missing, dc)
		}
	}

	return missing
}

// filterConfigsByContext returns the subset of dcs whose Context field matches contextName.
// The empty string matches configs with no explicit context (i.e. the default Docker context).
func filterConfigsByContext(dcs []*deployConfig.Config, contextName string) []*deployConfig.Config {
	var result []*deployConfig.Config

	for _, dc := range dcs {
		if dc != nil && docker.NormalizeContextName(dc.Context) == docker.NormalizeContextName(contextName) {
			result = append(result, dc)
		}
	}

	return result
}

func filterConfigsByMode(dcs []*deployConfig.Config, swarmAvailable, swarmMode bool) []*deployConfig.Config {
	result := make([]*deployConfig.Config, 0, len(dcs))

	for _, dc := range dcs {
		if dc == nil {
			continue
		}

		selected, err := dc.ResolveSwarmMode(swarmAvailable)
		if err == nil && selected == swarmMode {
			result = append(result, dc)
		}
	}

	return result
}
