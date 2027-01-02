package swarm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/docker/cli/cli/command"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/versions"

	"github.com/kimdre/doco-cd/internal/docker/options"
)

const (
	// networkRemoveTimeout limits how long the removal of a network that is still
	// in use by a task is repeated.
	networkRemoveTimeout  = 10 * time.Second
	networkRemoveInterval = 100 * time.Millisecond
)

// RunRemove is the swarm implementation of docker stack remove.
func RunRemove(ctx context.Context, dockerCli command.Cli, opts options.Remove) error {
	apiClient := dockerCli.Client()

	var errs []error

	for _, namespace := range opts.Namespaces {
		services, err := GetStackServices(ctx, apiClient, namespace)
		if err != nil {
			return err
		}

		networks, err := getStackNetworks(ctx, apiClient, namespace)
		if err != nil {
			return err
		}

		var (
			secrets       []swarm.Secret
			sharedSecrets []sharedObject
		)

		if versions.GreaterThanOrEqualTo(apiClient.ClientVersion(), "1.25") {
			secrets, err = getStackSecrets(ctx, apiClient, namespace)
			if err != nil {
				return err
			}

			sharedSecrets, err = listSharedObjects(ctx, secretStore(apiClient), namespace)
			if err != nil {
				return err
			}
		}

		var (
			configs       []swarm.Config
			sharedConfigs []sharedObject
		)

		if versions.GreaterThanOrEqualTo(apiClient.ClientVersion(), "1.30") {
			configs, err = getStackConfigs(ctx, apiClient, namespace)
			if err != nil {
				return err
			}

			sharedConfigs, err = listSharedObjects(ctx, configStore(apiClient), namespace)
			if err != nil {
				return err
			}
		}

		if len(services)+len(networks)+len(secrets)+len(configs)+len(sharedSecrets)+len(sharedConfigs) == 0 {
			_, _ = fmt.Fprintln(dockerCli.Err(), "Nothing found in stack:", namespace)
			continue
		}

		hasError := removeServices(ctx, dockerCli, services, opts.Logger) != nil
		// Keep the owner labels if a service could not be removed.
		if !hasError {
			hasError = releaseSharedObjects(ctx, secretStore(apiClient), dockerCli.Out(), dockerCli.Err(), namespace, sharedSecrets)
			hasError = releaseSharedObjects(ctx, configStore(apiClient), dockerCli.Out(), dockerCli.Err(), namespace, sharedConfigs) || hasError
		}

		hasError = removeSecrets(ctx, dockerCli, secrets) || hasError
		hasError = removeConfigs(ctx, dockerCli, configs) || hasError
		hasError = removeNetworks(ctx, dockerCli, networks) || hasError

		if hasError {
			errs = append(errs, errors.New("failed to remove some resources from stack: "+namespace))
			continue
		}

		if !opts.Detach {
			err = waitOnTasks(ctx, apiClient, namespace)
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to wait on tasks of stack: %s: %w", namespace, err))
			}
		}
	}

	return errors.Join(errs...)
}

func sortServiceByName(services []swarm.Service) func(i, j int) bool {
	return func(i, j int) bool {
		return services[i].Spec.Name < services[j].Spec.Name
	}
}

func removeServices(ctx context.Context, dockerCLI command.Cli, services []swarm.Service, log *slog.Logger) error {
	var errs []error

	sort.Slice(services, sortServiceByName(services))

	for _, service := range services {
		identity := deployedService{name: service.Spec.Name, id: service.ID}
		_, _ = fmt.Fprintln(dockerCLI.Out(), "Removing service", ServiceIdentity(identity.name, identity.id))
		logService(log, "removing service", identity)

		if _, err := dockerCLI.Client().ServiceRemove(ctx, service.ID, client.ServiceRemoveOptions{}); err != nil {
			errs = append(errs, fmt.Errorf("remove service %s: %w", ServiceIdentity(identity.name, identity.id), err))

			logServiceError(log, "failed to remove service", identity, err)
			_, _ = fmt.Fprintf(dockerCLI.Err(), "Failed to remove service %s: %s\n", ServiceIdentity(identity.name, identity.id), err)
		}
	}

	return errors.Join(errs...)
}

func removeNetworks(ctx context.Context, dockerCLI command.Cli, networks []network.Summary) bool {
	var hasError bool

	for _, nw := range networks {
		_, _ = fmt.Fprintln(dockerCLI.Out(), "Removing network", nw.Name)
		if err := removeNetwork(ctx, dockerCLI.Client(), nw.ID); err != nil {
			hasError = true
			_, _ = fmt.Fprintf(dockerCLI.Err(), "Failed to remove network %s: %s", nw.ID, err)
		}
	}

	return hasError
}

// removeNetwork removes a network and repeats the removal while a task uses it.
// Swarm stops the tasks of a removed service in the background and refuses to
// remove their network until then, for example right after the service was scaled.
func removeNetwork(ctx context.Context, apiClient client.APIClient, id string) error {
	deadline := time.Now().Add(networkRemoveTimeout)

	for {
		_, err := apiClient.NetworkRemove(ctx, id, client.NetworkRemoveOptions{})
		// Docker has no specific error type for this case. A network that is in
		// use by a service stays in use, so do not wait for it.
		if err == nil || !strings.Contains(err.Error(), "is in use by task") || !time.Now().Before(deadline) {
			return err
		}

		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(networkRemoveInterval):
		}
	}
}

func removeSecrets(ctx context.Context, dockerCli command.Cli, secrets []swarm.Secret) bool {
	var hasError bool

	for _, secret := range secrets {
		_, _ = fmt.Fprintln(dockerCli.Out(), "Removing secret", secret.Spec.Name)
		if _, err := dockerCli.Client().SecretRemove(ctx, secret.ID, client.SecretRemoveOptions{}); err != nil {
			hasError = true
			_, _ = fmt.Fprintf(dockerCli.Err(), "Failed to remove secret %s: %s", secret.ID, err)
		}
	}

	return hasError
}

func removeConfigs(ctx context.Context, dockerCLI command.Cli, configs []swarm.Config) bool {
	var hasError bool

	for _, config := range configs {
		_, _ = fmt.Fprintln(dockerCLI.Out(), "Removing config", config.Spec.Name)
		if _, err := dockerCLI.Client().ConfigRemove(ctx, config.ID, client.ConfigRemoveOptions{}); err != nil {
			hasError = true
			_, _ = fmt.Fprintf(dockerCLI.Err(), "Failed to remove config %s: %s", config.ID, err)
		}
	}

	return hasError
}

func terminalState(state swarm.TaskState) bool {
	switch state {
	case swarm.TaskStateComplete, swarm.TaskStateShutdown, swarm.TaskStateFailed,
		swarm.TaskStateRejected, swarm.TaskStateRemove, swarm.TaskStateOrphaned:
		return true
	default:
		return false
	}
}

func waitOnTasks(ctx context.Context, apiClient client.APIClient, namespace string) error {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		tasks, err := getStackTasks(ctx, apiClient, namespace)
		if err != nil {
			return fmt.Errorf("failed to get tasks: %w", err)
		}

		if !slices.ContainsFunc(tasks, func(task swarm.Task) bool { return !terminalState(task.Status.State) }) {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
