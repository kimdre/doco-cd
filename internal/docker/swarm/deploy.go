package swarm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/avast/retry-go/v5"
	"github.com/docker/cli/cli/command"
	composetypes "github.com/docker/cli/cli/compose/types"
	"github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/versions"

	"github.com/kimdre/doco-cd/internal/docker/options"
)

type DeployMode string

const (
	DeployModeReplicated    DeployMode = "replicated"
	DeployModeReplicatedJob DeployMode = "replicated-job"
	DeployModeGlobal        DeployMode = "global"
	DeployModeGlobalJob     DeployMode = "global-job"
)

const defaultNetworkDriver = "overlay"

// ResolveImage constants for controlling image resolution during deployment.
const (
	ResolveImageAlways  = "always"
	ResolveImageChanged = "changed"
	ResolveImageNever   = "never"
)

var ErrNotReplicatedService = errors.New("service is not in replicated or replicated-job mode")

// RunDeploy is the swarm implementation of docker stack deploy.
func RunDeploy(ctx context.Context, dockerCLI command.Cli, opts *options.Deploy, cfg *composetypes.Config) error {
	if err := validateResolveImageFlag(opts); err != nil {
		return err
	}
	// client side image resolution should not be done when the supported
	// server version is older than 1.30
	if versions.LessThan(dockerCLI.Client().ClientVersion(), "1.30") {
		opts.ResolveImage = ResolveImageNever
	}

	return deployCompose(ctx, dockerCLI, opts, cfg)
}

// validateResolveImageFlag validates the opts.resolveImage command line option.
func validateResolveImageFlag(opts *options.Deploy) error {
	switch opts.ResolveImage {
	case ResolveImageAlways, ResolveImageChanged, ResolveImageNever:
		return nil
	default:
		return fmt.Errorf("invalid option %s for resolve-image", opts.ResolveImage)
	}
}

// checkDaemonIsSwarmManager does an Info API call to verify that the daemon is
// a swarm manager. This is necessary because we must create networks before we
// create services, but the API call for creating a network does not return a
// proper status code when it can't create a network in the "global" scope.
func checkDaemonIsSwarmManager(ctx context.Context, dockerClient client.APIClient) (bool, error) {
	result, err := dockerClient.Info(ctx, client.InfoOptions{})
	if err != nil {
		return false, err
	}

	if !result.Info.Swarm.ControlAvailable {
		return false, nil
	}

	return true, nil
}

// ScaleService sets the replica count of a service and returns the ID of the updated service.
func ScaleService(ctx context.Context, dockerCLI command.Cli, serviceName string, replicas uint64, wait, force bool) (string, error) {
	apiClient := dockerCLI.Client()

	var serviceID string

	fullName := serviceName

	err := retry.New(
		retry.Attempts(5),
		retry.Delay(250*time.Millisecond),
		retry.DelayType(retry.BackOffDelay),
		retry.RetryIf(func(err error) bool {
			return strings.Contains(err.Error(), "update out of sequence")
		}),
	).Do(func() error {
		result, err := apiClient.ServiceInspect(ctx, serviceName, client.ServiceInspectOptions{})
		if err != nil {
			return err
		}

		service := result.Service

		serviceID = service.ID
		if service.Spec.Name != "" {
			fullName = service.Spec.Name
		}

		if force {
			service.Spec.TaskTemplate.ForceUpdate++
		}

		// Handle replicated-job services
		if service.Spec.Mode.ReplicatedJob != nil {
			// Jobs may not have an update config (daemon rejects ServiceUpdate otherwise).
			service.Spec.UpdateConfig = nil
			service.Spec.RollbackConfig = nil

			// Treat `replicas` as "how many completions to run" and allow that many concurrently.
			service.Spec.Mode.ReplicatedJob.TotalCompletions = &replicas
			service.Spec.Mode.ReplicatedJob.MaxConcurrent = &replicas

			_, err = apiClient.ServiceUpdate(ctx, service.ID, client.ServiceUpdateOptions{
				Version: service.Version,
				Spec:    service.Spec,
			})

			return err
		}

		// Handle classic replicated services
		if service.Spec.Mode.Replicated == nil {
			return fmt.Errorf("%w: %s", ErrNotReplicatedService, serviceName)
		}

		service.Spec.Mode.Replicated.Replicas = &replicas

		_, err = apiClient.ServiceUpdate(ctx, service.ID, client.ServiceUpdateOptions{
			Version: service.Version,
			Spec:    service.Spec,
		})

		return err
	})
	if err != nil {
		return serviceID, fmt.Errorf("update service %s: %w", ServiceIdentity(fullName, serviceID), err)
	}

	if wait {
		return serviceID, WaitOnService(ctx, dockerCLI, fullName, serviceID)
	}

	return serviceID, nil
}

// WaitOnService waits for a Swarm service to converge.
func WaitOnService(ctx context.Context, dockerCLI command.Cli, name, serviceID string) error {
	if err := waitOnService(ctx, dockerCLI, serviceID); err != nil {
		return fmt.Errorf("service %s: %w", ServiceIdentity(name, serviceID), err)
	}

	return nil
}
