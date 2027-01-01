package controlplane

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/docker/cli/cli/command"

	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/lock"
	"github.com/kimdre/doco-cd/internal/restapi"
	"github.com/kimdre/doco-cd/internal/secretprovider"
)

const (
	// DefaultProjectActionTimeout is the default timeout, in seconds, for project actions.
	DefaultProjectActionTimeout = 30
	// MaxProjectActionTimeout is the largest whole-second timeout representable as time.Duration.
	MaxProjectActionTimeout = math.MaxInt64 / int64(time.Second)
)

var (
	// ErrProjectNotFound indicates that no containers belong to the requested project.
	ErrProjectNotFound = errors.New("project not found")
	// ErrInvalidProjectTimeout indicates a timeout outside the supported duration range.
	ErrInvalidProjectTimeout = errors.New("invalid project timeout")
)

// ProjectLookupError wraps a Docker lookup failure with the requested project name.
type ProjectLookupError struct {
	projectName string
	cause       error
}

// Error reports the project lookup failure.
func (e *ProjectLookupError) Error() string {
	return fmt.Sprintf("failed to get project: %s: %v", e.projectName, e.cause)
}

// Unwrap exposes the underlying Docker lookup error.
func (e *ProjectLookupError) Unwrap() error {
	return e.cause
}

// DestroyProjectResult describes a successful project removal.
type DestroyProjectResult struct {
	ProjectName string
	Message     string
	Volumes     bool
	Images      bool
}

// ProjectActionResult describes a successful project lifecycle action.
type ProjectActionResult struct {
	ProjectName string
	Action      string
	Message     string
}

// ProjectAction is a validated project operation ready to execute.
type ProjectAction struct {
	projectName string
	action      string
	message     string
	lockKey     string
	execute     func(context.Context, time.Duration, *slog.Logger) error
}

// ProjectActionOptions contains optional inputs for project lifecycle actions.
type ProjectActionOptions struct {
	Context        string
	Service        string
	SecretProvider secretprovider.SecretProvider
	Compose        docker.ScheduledComposeOptions
}

// DestroyProject removes a Compose project and optionally its volumes and images.
// It waits for a running deployment or scheduled job of the project.
func DestroyProject(
	ctx context.Context,
	dockerCLI command.Cli,
	contextName string,
	projectName string,
	timeoutSeconds int,
	removeVolumes bool,
	removeImages bool,
	log *slog.Logger,
) (DestroyProjectResult, error) {
	timeout, err := projectActionTimeout(timeoutSeconds)
	if err != nil {
		return DestroyProjectResult{}, err
	}

	if dockerCLI == nil {
		return DestroyProjectResult{}, errors.New("docker cli is required")
	}

	stackLock, err := lockStackForAction(ctx, log, contextName, projectName, "project action remove")
	if err != nil {
		return DestroyProjectResult{}, err
	}
	defer stackLock.Release()

	log.Info("removing project", slog.String("project", projectName), slog.Bool("remove_volumes", removeVolumes), slog.Bool("remove_images", removeImages))

	if err := docker.RemoveProject(ctx, dockerCLI, projectName, timeout, removeVolumes, removeImages); err != nil {
		return DestroyProjectResult{}, err
	}

	return DestroyProjectResult{
		ProjectName: projectName,
		Message:     "project removed: " + projectName,
		Volumes:     removeVolumes,
		Images:      removeImages,
	}, nil
}

// RunProjectAction resolves and executes a supported project lifecycle action.
func RunProjectAction(
	ctx context.Context,
	dockerCLI command.Cli,
	contextName string,
	projectName string,
	action string,
	timeoutSeconds int,
	log *slog.Logger,
) (ProjectActionResult, error) {
	operation, err := ResolveProjectAction(ctx, dockerCLI, projectName, action, ProjectActionOptions{
		Context: contextName,
	})
	if err != nil {
		return ProjectActionResult{}, err
	}

	return ExecuteProjectAction(ctx, operation, timeoutSeconds, log)
}

// ResolveProjectAction validates a project and prepares its requested lifecycle action.
func ResolveProjectAction(ctx context.Context, dockerCLI command.Cli, projectName, action string, opts ProjectActionOptions) (ProjectAction, error) {
	if err := requireProject(ctx, dockerCLI, projectName); err != nil {
		return ProjectAction{}, err
	}

	operation := ProjectAction{
		projectName: projectName,
		action:      action,
		lockKey:     lock.StackKey(opts.Context, projectName),
	}

	switch action {
	case "start":
		operation.message = "project started: " + projectName
		operation.execute = func(ctx context.Context, timeout time.Duration, log *slog.Logger) error {
			log.Info("starting project", slog.String("project", projectName))

			return docker.StartProject(ctx, dockerCLI, projectName, timeout)
		}
	case "stop":
		operation.message = "project stopped: " + projectName
		operation.execute = func(ctx context.Context, timeout time.Duration, log *slog.Logger) error {
			log.Info("stopping project", slog.String("project", projectName))

			return docker.StopProject(ctx, dockerCLI, projectName, timeout)
		}
	case "restart":
		operation.message = "project restarted: " + projectName
		operation.execute = func(ctx context.Context, timeout time.Duration, log *slog.Logger) error {
			log.Info("restarting project", slog.String("project", projectName))

			return docker.RestartProject(ctx, dockerCLI, projectName, timeout)
		}
	case "recreate":
		operation.message = "project recreated: " + projectName
		if opts.Service != "" {
			operation.message = "service recreated: " + projectName + "/" + opts.Service
		}

		operation.execute = func(ctx context.Context, timeout time.Duration, log *slog.Logger) error {
			log.Info("recreating project", slog.String("project", projectName), slog.String("service", opts.Service))

			return docker.RecreateProject(ctx, opts.Context, dockerCLI, projectName, opts.Service, timeout, opts.SecretProvider, opts.Compose)
		}
	default:
		return ProjectAction{}, fmt.Errorf("%w: action not supported: %s", restapi.ErrInvalidAction, action)
	}

	return operation, nil
}

// ExecuteProjectAction runs a previously resolved project action with a validated timeout.
func ExecuteProjectAction(ctx context.Context, operation ProjectAction, timeoutSeconds int, log *slog.Logger) (ProjectActionResult, error) {
	timeout, err := projectActionTimeout(timeoutSeconds)
	if err != nil {
		return ProjectActionResult{}, err
	}

	// RecreateProject takes this lock itself while it resolves the deployed
	// source revision. Other lifecycle actions must serialize with deployments.
	if operation.action != "recreate" {
		if err := lock.LockStackContext(ctx, operation.lockKey, "project action "+operation.action); err != nil {
			return ProjectActionResult{}, fmt.Errorf("acquire stack lock: %w", err)
		}

		defer lock.UnlockStack(operation.lockKey)
	}

	if err := operation.execute(ctx, timeout, log); err != nil {
		return ProjectActionResult{}, err
	}

	return ProjectActionResult{
		ProjectName: operation.projectName,
		Action:      operation.action,
		Message:     operation.message,
	}, nil
}

func projectActionTimeout(timeoutSeconds int) (time.Duration, error) {
	if timeoutSeconds < 1 || int64(timeoutSeconds) > MaxProjectActionTimeout {
		return 0, fmt.Errorf("%w: must be between 1 and %d seconds", ErrInvalidProjectTimeout, MaxProjectActionTimeout)
	}

	return time.Duration(timeoutSeconds) * time.Second, nil
}

func requireProject(ctx context.Context, dockerCLI command.Cli, projectName string) error {
	if dockerCLI == nil {
		return errors.New("docker cli is required")
	}

	containers, err := docker.GetProjectContainers(ctx, dockerCLI, projectName)
	if err != nil {
		return &ProjectLookupError{projectName: projectName, cause: err}
	}

	if len(containers) == 0 {
		return fmt.Errorf("%w: %s", ErrProjectNotFound, projectName)
	}

	return nil
}
