package swarm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"time"

	"github.com/avast/retry-go/v5"
	"github.com/distribution/reference"
	"github.com/docker/cli/cli/command"
	swarmTypes "github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/common/types/clone"
	"github.com/kimdre/doco-cd/internal/selfupdate"
)

const updateEndPollInterval = 250 * time.Millisecond

var errServiceChanged = errors.New("service changed during the deployment")

// pendingUpdate is an update that must wait until Swarm finishes the running update of the same version.
type pendingUpdate struct {
	opts             client.ServiceUpdateOptions
	running          swarmTypes.ServiceSpec
	preserveReplicas bool
}

// replacesRollbackTarget reports whether a new update would make Swarm forget the version
// that it restores if the running update of the service fails.
// Swarm only keeps the spec before the last update, even if that one never finished.
func replacesRollbackTarget(service swarmTypes.Service) bool {
	spec, previous := service.Spec, service.PreviousSpec

	if service.UpdateStatus == nil || service.UpdateStatus.State != swarmTypes.UpdateStateUpdating || previous == nil ||
		spec.UpdateConfig == nil || spec.UpdateConfig.FailureAction != swarmTypes.UpdateFailureActionRollback {
		return false
	}

	// A restart or a new replica count does not change the version.
	previousTask := previous.TaskTemplate
	previousTask.ForceUpdate = spec.TaskTemplate.ForceUpdate

	return !reflect.DeepEqual(previousTask, spec.TaskTemplate) || !reflect.DeepEqual(previous.EndpointSpec, spec.EndpointSpec)
}

// sameServiceVersion reports whether desired only changes the labels or the rollback settings of the live spec.
func sameServiceVersion(ctx context.Context, apiClient client.NetworkAPIClient, desired, live swarmTypes.ServiceSpec) (bool, error) {
	if !reflect.DeepEqual(comparableServiceSpec(desired), comparableServiceSpec(live)) ||
		differentDigests(desired.TaskTemplate.ContainerSpec.Image, live.TaskTemplate.ContainerSpec.Image) {
		return false, nil
	}

	task := desired.TaskTemplate
	if err := selfupdate.ResolveSwarmTaskNetworkIDs(ctx, apiClient, &task); err != nil {
		return false, err
	}

	desiredHash, err := selfupdate.SwarmTaskSpecHash(task)
	if err != nil {
		return false, err
	}

	liveHash, err := selfupdate.SwarmTaskSpecHash(live.TaskTemplate)
	if err != nil {
		return false, err
	}

	return desiredHash == liveHash, nil
}

// comparableServiceSpec returns the settings outside the task that affect a rollout, with the defaults that Docker stores.
func comparableServiceSpec(spec swarmTypes.ServiceSpec) swarmTypes.ServiceSpec {
	result := *clone.New(&swarmTypes.ServiceSpec{Mode: spec.Mode, UpdateConfig: spec.UpdateConfig, EndpointSpec: spec.EndpointSpec})

	if replicated := result.Mode.Replicated; replicated != nil && replicated.Replicas == nil {
		replicated.Replicas = new(uint64(1))
	}

	if config := result.UpdateConfig; config != nil {
		if config.FailureAction == "" {
			config.FailureAction = swarmTypes.UpdateFailureActionPause
		}

		if config.Order == "" {
			config.Order = swarmTypes.UpdateOrderStopFirst
		}
	}

	if result.EndpointSpec == nil {
		result.EndpointSpec = &swarmTypes.EndpointSpec{}
	}

	if result.EndpointSpec.Mode == "" {
		result.EndpointSpec.Mode = swarmTypes.ResolutionModeVIP
	}

	if len(result.EndpointSpec.Ports) == 0 {
		result.EndpointSpec.Ports = nil
	}

	for i := range result.EndpointSpec.Ports {
		port := &result.EndpointSpec.Ports[i]
		if port.Protocol == "" {
			port.Protocol = "tcp"
		}

		if port.PublishMode == "" {
			port.PublishMode = swarmTypes.PortConfigPublishModeIngress
		}
	}

	return result
}

// differentDigests reports whether both images have a digest and the digests differ.
func differentDigests(a, b string) bool {
	refA, errA := reference.ParseNormalizedNamed(a)
	refB, errB := reference.ParseNormalizedNamed(b)

	if errA != nil || errB != nil {
		return false
	}

	digestA, okA := refA.(reference.Digested)
	digestB, okB := refB.(reference.Digested)

	return okA && okB && digestA.Digest() != digestB.Digest()
}

// updateAfterRollback rolls back the running update of a service before it submits the new one,
// so Swarm can still restore the last good version if the new one fails.
func updateAfterRollback(ctx context.Context, apiClient client.ServiceAPIClient, log *slog.Logger, identity deployedService,
	service swarmTypes.Service, opts client.ServiceUpdateOptions,
) (client.ServiceUpdateResult, error) {
	if log != nil {
		log.Info("rolling back the running service update before the new update", ServiceLogAttrs(identity.name, identity.id)...)
	}

	if _, err := apiClient.ServiceUpdate(ctx, service.ID, client.ServiceUpdateOptions{
		Version:  service.Version,
		Spec:     service.Spec,
		Rollback: "previous",
	}); err != nil {
		return client.ServiceUpdateResult{}, fmt.Errorf("roll back the running update: %w", err)
	}

	var response client.ServiceUpdateResult

	// Swarm changes the service version when it finishes the rollback.
	err := retry.New(
		retry.Context(ctx),
		retry.Attempts(5),
		retry.Delay(updateEndPollInterval),
		retry.LastErrorOnly(true),
		retry.RetryIf(func(err error) bool {
			return strings.Contains(err.Error(), "update out of sequence")
		}),
	).Do(func() error {
		result, err := apiClient.ServiceInspect(ctx, service.ID, client.ServiceInspectOptions{})
		if err != nil {
			return err
		}

		if !reflect.DeepEqual(result.Service.Spec, *service.PreviousSpec) {
			return errServiceChanged
		}

		opts.Version = result.Service.Version
		response, err = apiClient.ServiceUpdate(ctx, service.ID, opts)

		return err
	})

	return response, err
}

// updateAfterRunning waits for the running update of a service and then submits the pending one.
// It fails without an update if Swarm rolls back the running one, or if the service changed in the meantime.
func updateAfterRunning(ctx context.Context, dockerCli command.Cli, service deployedService) error {
	apiClient := dockerCli.Client()
	pending := service.pending

	if err := waitOnService(ctx, dockerCli, service.id); err != nil {
		return err
	}

	live, err := waitForUpdateEnd(ctx, apiClient, service.id)
	if err != nil {
		return err
	}

	opts := pending.opts
	opts.Version = live.Version
	running := pending.running

	if pending.preserveReplicas {
		applyLivePreservedReplicas(&opts.Spec, live.Spec)
		applyLivePreservedReplicas(&running, live.Spec)
	}

	// The pending update would overwrite a change that something else made in the meantime.
	if !reflect.DeepEqual(live.Spec, running) {
		return errServiceChanged
	}

	response, err := apiClient.ServiceUpdate(ctx, service.id, opts)
	if err != nil {
		return fmt.Errorf("failed to update service: %w", err)
	}

	for _, warning := range response.Warnings {
		_, _ = fmt.Fprintln(dockerCli.Err(), warning)
	}

	updated, err := apiClient.ServiceInspect(ctx, service.id, client.ServiceInspectOptions{})
	if err != nil {
		return fmt.Errorf("failed to inspect updated service: %w", err)
	}

	// Swarm already verified the tasks if the update only changed labels.
	if reflect.DeepEqual(updated.Service.Spec.TaskTemplate, live.Spec.TaskTemplate) &&
		reflect.DeepEqual(updated.Service.Spec.Mode, live.Spec.Mode) {
		return nil
	}

	return waitOnService(ctx, dockerCli, service.id)
}

// waitForUpdateEnd waits until Swarm no longer updates the service. It returns an error if the update failed.
func waitForUpdateEnd(ctx context.Context, apiClient client.ServiceAPIClient, serviceID string) (swarmTypes.Service, error) {
	ticker := time.NewTicker(updateEndPollInterval)
	defer ticker.Stop()

	for {
		result, err := apiClient.ServiceInspect(ctx, serviceID, client.ServiceInspectOptions{})
		if err != nil {
			return swarmTypes.Service{}, fmt.Errorf("failed to inspect service update status: %w", err)
		}

		status := result.Service.UpdateStatus
		if err = rollbackUpdateStatusError(status); err != nil {
			return swarmTypes.Service{}, err
		}

		if status == nil || status.State != swarmTypes.UpdateStateUpdating {
			return result.Service, nil
		}

		select {
		case <-ctx.Done():
			return swarmTypes.Service{}, ctx.Err()
		case <-ticker.C:
		}
	}
}
