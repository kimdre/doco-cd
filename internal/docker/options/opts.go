package options

import (
	"context"
	"log/slog"
	"time"

	"github.com/docker/cli/opts"
	"github.com/moby/moby/api/types/swarm"
)

// Deploy holds docker stack deploy options.
type Deploy struct {
	Namespace        string
	ResolveImage     string
	SendRegistryAuth bool
	Prune            bool
	Detach           bool
	Quiet            bool
	// SecretValues holds the values of secrets with an `environment` or `content`
	// source, by secret key. doco-cd creates these secrets from memory.
	// Never log these values.
	SecretValues map[string][]byte
	// ConfigValues holds the values of configs with an `environment` or `content`
	// source, by config key. doco-cd creates these configs from memory.
	// Never log these values.
	ConfigValues map[string][]byte
	// ServicePrivileges holds the privileges from the security_opt entries of the
	// services, by service name without the stack namespace. The Docker CLI converter
	// ignores security_opt, so doco-cd applies these privileges after the conversion.
	ServicePrivileges map[string]swarm.Privileges
	Timeout           time.Duration
	Logger            *slog.Logger
	// ForceUpdateServices names the services whose unchanged tasks must be recreated.
	ForceUpdateServices []string
	// KeepServices names existing services, without the stack namespace, that the deployment
	// must neither update nor prune.
	KeepServices []string
	// CheckServices receives the current services of the stack before the deployment changes
	// any of them. An error stops the deployment, removes the secrets and configs it created,
	// and releases the shared ones that the stack did not use before.
	CheckServices func([]swarm.Service) error
	// PrepareVolumes makes volume changes after the Swarm compatibility checks.
	PrepareVolumes func(context.Context) error
	// SelfService is this instance's full Swarm service name. An accepted update
	// can replace this process, so later cancellation is a handover.
	SelfService string
	// PrepareSelfUpdate persists reporting metadata before the manager can replace this task.
	PrepareSelfUpdate func(context.Context, swarm.Service, *swarm.ServiceSpec, []string) error
}

// Config holds docker stack config options.
type Config struct {
	Composefiles      []string
	SkipInterpolation bool
}

// List holds docker stack ls options.
type List struct {
	Format        string
	AllNamespaces bool
}

// PS holds docker stack ps options.
type PS struct {
	Filter    opts.FilterOpt
	Namespace string
	Format    string
	NoTrunc   bool
	NoResolve bool
	Quiet     bool
}

// Remove holds docker stack remove options.
type Remove struct {
	Namespaces []string
	Detach     bool
	Logger     *slog.Logger
}

// Services holds docker stack services options.
type Services struct {
	Quiet     bool
	Format    string
	Filter    opts.FilterOpt
	Namespace string
}
