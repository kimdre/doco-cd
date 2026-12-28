package reconciliation

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/cli/cli/command"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/common/types/clone"
	"github.com/kimdre/doco-cd/internal/common/types/set"

	deployConfig "github.com/kimdre/doco-cd/internal/config/deploy"

	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/docker/swarm"
	"github.com/kimdre/doco-cd/internal/logger"
)

func dockerEventTypeForMode(swarmMode bool) string {
	if swarmMode {
		return "service"
	}

	return "container"
}

func swarmEventServiceName(ctx context.Context, cli command.Cli, event events.Message) (string, error) {
	for _, key := range []string{"name", "com.docker.swarm.service.name", "service"} {
		if name := strings.TrimSpace(event.Actor.Attributes[key]); name != "" {
			return name, nil
		}
	}

	if event.Actor.ID == "" || cli == nil {
		return swarm.UnavailableIdentity, nil
	}

	lookupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	result, err := cli.Client().ServiceInspect(lookupCtx, event.Actor.ID, client.ServiceInspectOptions{})
	if err != nil {
		return swarm.UnavailableIdentity, err
	}

	return swarm.OrUnavailable(result.Service.Spec.Name), nil
}

func withSwarmServiceIdentity(log *slog.Logger, name, id string) *slog.Logger {
	return log.With(swarm.ServiceLogAttrs(name, id)...)
}

func dockerEventFiltersForActions(actions []string, swarmMode bool) []string {
	filters := set.New[string]()

	for _, rawAction := range actions {
		action := normalizeReconciliationEventAction(rawAction)
		if action == "" {
			continue
		}

		switch action {
		case "unhealthy":
			// Only subscribe to unhealthy health transitions, not healthy ones.
			filters.Add("health_status: unhealthy")
		case "destroy":
			if swarmMode {
				filters.Add("remove")
				continue
			}

			filters.Add("destroy")
		default:
			filters.Add(action)
		}
	}

	return filters.ToSlice()
}

// containerRemovalSettleTimeout caps how long handleEvent waits for a force-removed
// container to be fully gone before kicking off a reconciliation deploy.
const containerRemovalSettleTimeout = 15 * time.Second

// waitForContainerRemovalSettled polls the given container until it is either gone
// (inspect returns not-found) or no longer reported as "removing", or until the
// timeout elapses. This prevents a race between Docker's async container teardown
// and docker compose trying to recreate the container.
func (j *job) waitForContainerRemovalSettled(ctx context.Context, jobLog *slog.Logger, cli client.APIClient, containerID string, timeout time.Duration) {
	if containerID == "" || timeout <= 0 {
		return
	}

	deadline := time.Now().Add(timeout)

	for {
		state, err := j.manager.runtimeQueries.InspectContainerState(ctx, cli, containerID)
		if err != nil {
			// Treat any inspect error (most importantly "no such container") as
			// "container is gone, safe to proceed".
			if errdefs.IsNotFound(err) {
				return
			}

			jobLog.Debug("failed to inspect container while waiting for removal to settle",
				slog.String("container_id", shortID(containerID)),
				logger.ErrAttr(err),
			)

			return
		}

		if state == nil || !strings.EqualFold(strings.TrimSpace(string(state.Status)), "removing") {
			return
		}

		if !time.Now().Before(deadline) {
			jobLog.Debug("timed out waiting for container removal to settle",
				slog.String("container_id", shortID(containerID)),
				slog.Duration("timeout", timeout),
			)

			return
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// deployConfigsByName filters the given slice of deployConfig.Config pointers
// to only those with a matching Name field.
func deployConfigsByName(dcs []*deployConfig.Config, name string) []*deployConfig.Config {
	result := make([]*deployConfig.Config, 0, len(dcs))

	for _, dc := range dcs {
		if dc.Name == name {
			result = append(result, dc)
		}
	}

	return result
}

// stackNameFromEvent attempts to determine the stack name referenced by the given Docker event
// by examining various event attributes and matching them against the candidate config.DeployConfig configs.
// Returns an empty string when no stack name could be determined or matched.
func stackNameFromEvent(event events.Message, candidates []*deployConfig.Config) string {
	attrs := event.Actor.Attributes

	// These labels contain the exact stack name. A prefix match could select another stack here,
	// for example "app" for an event of "app-db".
	for _, key := range []string{docker.DocoCDLabels.Deployment.Name, swarm.StackNamespaceLabel} {
		identifier := strings.TrimSpace(attrs[key])
		if identifier == "" {
			continue
		}

		for _, dc := range candidates {
			if dc != nil && strings.TrimSpace(dc.Name) == identifier {
				return dc.Name
			}
		}

		return ""
	}

	for _, key := range []string{
		"name",
		"service",
		"com.docker.swarm.service.name",
		"com.docker.swarm.task.name",
	} {
		identifier := strings.TrimSpace(attrs[key])
		if identifier == "" {
			continue
		}

		if matched := matchCandidateStackName(identifier, candidates); matched != "" {
			return matched
		}
	}

	return ""
}

// matchCandidateStackName checks if the given identifier matches any of the candidate DeployConfig stack names,
// either as an exact match or as a prefix followed by typical Docker naming separators.
// The longest name wins, because one stack name can be the prefix of another one.
func matchCandidateStackName(identifier string, candidates []*deployConfig.Config) string {
	identifier = strings.TrimSpace(identifier)
	if identifier == "" {
		return ""
	}

	matched := ""

	for _, dc := range candidates {
		if dc == nil {
			continue
		}

		name := strings.TrimSpace(dc.Name)
		if name == "" {
			continue
		}

		if identifier == name {
			return name
		}

		// Docker Swarm service names are typically formatted as <stack>_<service>.
		// Some event attributes can also contain task/container names such as
		// <stack>_<service>.<slot>.<id>, so matching by prefix keeps this resilient.
		if len(dc.Name) > len(matched) && (strings.HasPrefix(identifier, name+"_") ||
			strings.HasPrefix(identifier, name+".") ||
			strings.HasPrefix(identifier, name+"-")) {
			matched = dc.Name
		}
	}

	return matched
}

// cloneDeployConfigsWithForcedRecreate creates a deep copy of the given slice of deployConfig.Config pointers,
// setting the ForceRecreate field to true for each copied config. This ensures that a reconciliation deploy is
// not skipped when there are no Git/compose changes, so missing or diverged containers/services are restored.
// Unless force_recreate was set in the deploy config, the copy is marked so that Compose does not recreate
// the containers that are still up to date.
func cloneDeployConfigsWithForcedRecreate(dcs []*deployConfig.Config) []*deployConfig.Config {
	reconcileDCs := make([]*deployConfig.Config, len(dcs))

	for i, dc := range dcs {
		dcCopy := clone.New(dc)
		dcCopy.Internal.ForceRecreateByReconciliation = !dc.ExplicitForceRecreate()
		dcCopy.ForceRecreate = true
		reconcileDCs[i] = dcCopy
	}

	return reconcileDCs
}

// shouldIgnoreRestartReconciliationForScheduledJob determines whether a reconciliation event for a scheduled job
// that is stopping should be ignored. This is to prevent unnecessary redeploys for scheduled jobs that are stopping.
func shouldIgnoreRestartReconciliationForScheduledJob(action string, labels map[string]string) bool {
	action = normalizeReconciliationEventAction(action)
	if action != "stop" {
		return false
	}

	_, enabled, err := docker.ParseJobScheduleLabels(labels)
	if err != nil || !enabled {
		return false
	}

	return true
}

// shouldIgnoreOneShotCompletionReconciliation determines whether a reconciliation event for a one-shot container
// that exited successfully (exit code 0) should be ignored. This is to prevent unnecessary redeploys for
// one-shot containers that complete their work successfully.
func shouldIgnoreOneShotCompletionReconciliation(action string, labels map[string]string) bool {
	if normalizeReconciliationEventAction(action) != "die" || strings.TrimSpace(labels["exitCode"]) != "0" {
		return false
	}

	oneShot, err := strconv.ParseBool(strings.TrimSpace(labels[docker.DocoCDLabels.Deployment.OneShot]))

	return err == nil && oneShot
}

// normalizeReconciliationEventAction normalizes the given Docker event action string to a canonical form.
func normalizeReconciliationEventAction(action string) string {
	action = strings.ToLower(strings.TrimSpace(action))
	action = strings.Join(strings.Fields(action), " ")

	switch action {
	case "remove", "delete":
		return "destroy"
	case "health_status: unhealthy":
		return "unhealthy"
	}

	return action
}

// shortID returns the first 12 characters of a container ID, matching the Docker CLI convention.
func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}

	return id
}

// mapsKeys returns the keys of the given map as a slice.
func mapsKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))

	for key := range m {
		keys = append(keys, key)
	}

	return keys
}
