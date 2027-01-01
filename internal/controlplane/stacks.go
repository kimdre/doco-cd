package controlplane

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/docker/cli/cli/command"
	dockerswarmtypes "github.com/moby/moby/api/types/swarm"

	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/docker/swarm"
	"github.com/kimdre/doco-cd/internal/restapi"
)

// StackActionResult reports the outcome for one service targeted by a stack action.
type StackActionResult struct {
	Service string `json:"service"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
}

var (
	// ErrStackNotFound indicates that the requested stack has no services.
	ErrStackNotFound = errors.New("stack not found")
	// ErrNoApplicableStackServices indicates that all matched services were skipped.
	ErrNoApplicableStackServices = errors.New("no applicable services found")
)

// StackServiceNotFoundError identifies a requested service absent from its stack.
type StackServiceNotFoundError struct {
	Service string
}

// Error reports the missing service.
func (e *StackServiceNotFoundError) Error() string {
	return "service not found: " + e.Service
}

// StackServiceActionError wraps an operational failure with its service name.
type StackServiceActionError struct {
	Service string
	Cause   error
}

// Error reports the failed service action.
func (e *StackServiceActionError) Error() string {
	return fmt.Sprintf("stack action failed for service %s: %v", e.Service, e.Cause)
}

// Unwrap exposes the underlying service action error.
func (e *StackServiceActionError) Unwrap() error {
	return e.Cause
}

// GetStackServices returns the services belonging to a named Swarm stack.
func GetStackServices(ctx context.Context, dockerCLI command.Cli, stack string) ([]dockerswarmtypes.Service, error) {
	if dockerCLI == nil {
		return nil, errors.New("docker cli is required")
	}

	services, err := swarm.GetStackServices(ctx, dockerCLI.Client(), stack)
	if err != nil {
		return nil, err
	}

	if len(services) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrStackNotFound, stack)
	}

	return services, nil
}

// lockStackForAction takes the lock that keeps an API or MCP action apart from deployments and scheduled jobs.
// It waits until the stack is free or ctx ends.
func lockStackForAction(ctx context.Context, log *slog.Logger, contextName, stack, holder string) (*docker.LockedStack, error) {
	stackLock, err := docker.AcquireStackLock(ctx, log, contextName, stack, docker.StackLockOptions{Holder: holder})
	if err != nil {
		return nil, fmt.Errorf("acquire stack lock: %w", err)
	}

	return stackLock, nil
}

// RunStackAction resolves a stack, applies an action to its matching services, and preserves partial results on failure.
// It waits for a running deployment or scheduled job of the stack before it changes a service.
func RunStackAction(
	ctx context.Context,
	dockerCLI command.Cli,
	contextName string,
	stack string,
	action string,
	service string,
	replicas int,
	wait bool,
	log *slog.Logger,
) ([]StackActionResult, error) {
	if action == "scale" && replicas < 0 {
		return nil, errors.New("'replicas' parameter is required and must be a non-negative integer")
	}

	if action != "scale" && action != "restart" && action != "run" {
		return nil, fmt.Errorf("%w: %s", restapi.ErrInvalidAction, action)
	}

	var services []dockerswarmtypes.Service

	withLock := func(run func() error) error {
		stackLock, err := lockStackForAction(ctx, log, contextName, stack, "stack action "+action)
		if err != nil {
			return err
		}
		defer stackLock.Release()

		return run()
	}

	// A deployment that the action waited for can change the services of the stack.
	if err := withLock(func() (err error) {
		services, err = GetStackServices(ctx, dockerCLI, stack)

		return err
	}); err != nil {
		return nil, err
	}

	results := make([]StackActionResult, 0, len(services))
	matched := false
	succeeded := false

	fullServiceName := ""
	if service != "" {
		fullServiceName = stack + "_" + service
	}

	for _, svc := range services {
		svcName := svc.Spec.Name
		if fullServiceName != "" && svcName != fullServiceName {
			continue
		}

		matched = true

		result := StackActionResult{Service: svcName, Status: "ok"}

		var err error

		switch action {
		case "scale":
			log.Info("scaling service", slog.String("service", svcName), slog.String("service_id", svc.ID), slog.Int("replicas", replicas))

			err = withLock(func() error {
				return swarm.ScaleService(ctx, dockerCLI, svcName, uint64(replicas), false, false) // #nosec G115 -- replicas is validated as non-negative above.
			})
			// A service that never converges must not block the deployment that fixes it.
			if err == nil && wait {
				err = swarm.WaitOnService(ctx, dockerCLI, svcName, svc.ID)
			}

			if errors.Is(err, swarm.ErrNotReplicatedService) {
				result.Status = "skipped"
				result.Reason = swarm.ErrNotReplicatedService.Error()
			}
		case "restart":
			if svc.Spec.Mode.ReplicatedJob != nil || svc.Spec.Mode.GlobalJob != nil {
				result.Status = "skipped"
				result.Reason = docker.ErrJobServiceRestartNotSupported.Error()
				err = docker.ErrJobServiceRestartNotSupported
			} else {
				log.Info("restarting service", slog.String("service", svcName), slog.String("service_id", svc.ID))

				err = withLock(func() error {
					return docker.RestartService(ctx, dockerCLI.Client(), svcName)
				})
				if errors.Is(err, docker.ErrJobServiceRestartNotSupported) {
					result.Status = "skipped"
					result.Reason = docker.ErrJobServiceRestartNotSupported.Error()
				}
			}
		case "run":
			log.Info("retriggering job service", slog.String("service", svcName), slog.String("service_id", svc.ID))

			err = withLock(func() error {
				return docker.RerunJobService(ctx, dockerCLI.Client(), svcName)
			})
			if errors.Is(err, docker.ErrNotAJobService) {
				result.Status = "skipped"
				result.Reason = docker.ErrNotAJobService.Error()
			}
		}

		if err != nil && result.Status != "skipped" {
			return results, &StackServiceActionError{Service: svcName, Cause: err}
		}

		if result.Status == "skipped" {
			log.Debug("skipping service for stack action", slog.String("service", svcName), slog.String("service_id", svc.ID),
				slog.String("action", action), slog.String("reason", result.Reason))
		}

		results = append(results, result)
		if result.Status == "ok" {
			succeeded = true
		}
	}

	if !matched {
		return results, &StackServiceNotFoundError{Service: fullServiceName}
	}

	if !succeeded {
		return results, ErrNoApplicableStackServices
	}

	return results, nil
}

// RemoveStack removes all resources belonging to a Swarm stack.
// It waits for a running deployment or scheduled job of the stack.
func RemoveStack(ctx context.Context, dockerCLI command.Cli, contextName, stack string, log *slog.Logger) error {
	if dockerCLI == nil {
		return errors.New("docker cli is required")
	}

	stackLock, err := lockStackForAction(ctx, log, contextName, stack, "stack action remove")
	if err != nil {
		return err
	}
	defer stackLock.Release()

	log.Info("removing stack", slog.String("stack", stack))

	return docker.RemoveSwarmStackWithLogger(ctx, dockerCLI, stack, log)
}
