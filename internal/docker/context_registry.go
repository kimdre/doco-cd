package docker

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/docker/cli/cli/command"
	contextstore "github.com/docker/cli/cli/context/store"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/common/types/set"
	dockerSwarm "github.com/kimdre/doco-cd/internal/docker/swarm"
)

const DefaultContextName = "default"

var (
	ErrDockerContextNotFound = errors.New("docker context not found")
	ErrContextRegistryClosed = errors.New("docker context registry is closed")
)

type ContextClient struct {
	Name      string
	Cli       command.Cli
	SwarmMode bool
}

func (c ContextClient) DisplayName() string {
	return DisplayContextName(c.Name)
}

type ContextClientResult struct {
	ContextClient
	Err error
}

type ContextRegistryOptions struct {
	Quiet         bool
	SwarmFeatures bool
}

type ContextRegistry struct {
	mu sync.RWMutex

	baseCli command.Cli
	options ContextRegistryOptions
	closed  bool

	available set.Set[string]
	clients   map[string]command.Cli

	listContexts func() ([]contextstore.Metadata, error)
	createCli    func(bool, string) (command.Cli, error)
	resolveSwarm func(context.Context, client.APIClient) (bool, error)
}

// NewContextRegistry creates a new ContextRegistry for the configured Docker runtime features.
func NewContextRegistry(baseCli command.Cli, options ContextRegistryOptions) *ContextRegistry {
	registry := &ContextRegistry{
		baseCli:   baseCli,
		options:   options,
		available: set.New(""),
		clients:   make(map[string]command.Cli),
		createCli: CreateDockerCliWithContext,
		resolveSwarm: func(ctx context.Context, dockerClient client.APIClient) (bool, error) {
			if !options.SwarmFeatures {
				return false, nil
			}

			return dockerSwarm.ResolveModeEnabled(ctx, dockerClient)
		},
	}

	if baseCli != nil {
		registry.listContexts = func() ([]contextstore.Metadata, error) {
			return baseCli.ContextStore().List()
		}
	}

	return registry
}

// NormalizeContextName normalizes the given context name by trimming whitespace
// and converting the default context name to an empty string.
func NormalizeContextName(name string) string {
	name = strings.TrimSpace(name)
	if strings.EqualFold(name, DefaultContextName) {
		return ""
	}

	return name
}

// DisplayContextName returns the display name for the given context name.
// If the name is empty, it returns the default context name.
func DisplayContextName(name string) string {
	name = NormalizeContextName(name)
	if name == "" {
		return DefaultContextName
	}

	return name
}

// Refresh refreshes the list of available docker contexts in the registry.
func (r *ContextRegistry) Refresh() error {
	if r == nil {
		return errors.New("docker context registry is required")
	}

	r.mu.RLock()
	closed := r.closed
	listContexts := r.listContexts
	r.mu.RUnlock()

	if closed {
		return ErrContextRegistryClosed
	}

	available := set.New("")

	if listContexts != nil {
		contexts, err := listContexts()
		if err != nil {
			return fmt.Errorf("failed to list docker contexts: %w", err)
		}

		for _, metadata := range contexts {
			name := NormalizeContextName(metadata.Name)
			if name != "" {
				available.Add(name)
			}
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return ErrContextRegistryClosed
	}

	r.available = available

	return nil
}

// Names returns the names of all available docker contexts in the registry.
func (r *ContextRegistry) Names() ([]string, error) {
	if err := r.Refresh(); err != nil {
		return nil, err
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	names := make([]string, 0, len(r.available))
	for name := range r.available {
		names = append(names, name)
	}

	sort.Slice(names, func(i, j int) bool {
		return DisplayContextName(names[i]) < DisplayContextName(names[j])
	})

	return names, nil
}

// Get returns a ContextClient for the given context name.
func (r *ContextRegistry) Get(ctx context.Context, name string) (ContextClient, error) {
	name = NormalizeContextName(name)
	if name != "" {
		if err := r.Refresh(); err != nil {
			return ContextClient{}, err
		}
	}

	return r.getKnown(ctx, name)
}

// getKnown returns a ContextClient for a normalized context name without a refresh.
// Use it after Names, so the context store is not read again for each context.
func (r *ContextRegistry) getKnown(ctx context.Context, name string) (ContextClient, error) {
	cli, err := r.clientForKnownContext(name)
	if err != nil {
		return ContextClient{}, err
	}

	swarmMode, err := r.resolveSwarm(ctx, cli.Client())
	if err != nil {
		return ContextClient{}, fmt.Errorf("failed to check swarm mode for docker context %q: %w", DisplayContextName(name), err)
	}

	return ContextClient{Name: name, Cli: cli, SwarmMode: swarmMode}, nil
}

// List returns a list of ContextClientResult for all available docker contexts in the registry.
func (r *ContextRegistry) List(ctx context.Context) ([]ContextClientResult, error) {
	names, err := r.Names()
	if err != nil {
		return nil, err
	}

	// Probe in parallel so a slow daemon cannot consume the deadline of the next context.
	results := make([]ContextClientResult, len(names))

	var wg sync.WaitGroup

	for i, name := range names {
		cli, cliErr := r.clientForKnownContext(name)

		results[i].Name = name
		if cliErr != nil {
			results[i].Err = cliErr

			continue
		}

		results[i].Cli = cli

		wg.Go(func() {
			swarmMode, swarmErr := r.resolveSwarm(ctx, cli.Client())
			if swarmErr != nil {
				results[i].Err = fmt.Errorf("failed to check swarm mode for docker context %q: %w", DisplayContextName(name), swarmErr)
			}

			results[i].SwarmMode = swarmMode
		})
	}

	wg.Wait()

	return results, nil
}

// clientForKnownContext returns a command.Cli for the given context name if it is known.
func (r *ContextRegistry) clientForKnownContext(name string) (command.Cli, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return nil, ErrContextRegistryClosed
	}

	if !r.available.Contains(name) {
		return nil, fmt.Errorf("%w: %s", ErrDockerContextNotFound, DisplayContextName(name))
	}

	if name == "" {
		if r.baseCli == nil {
			return nil, errors.New("default docker cli is required")
		}

		return r.baseCli, nil
	}

	if cli := r.clients[name]; cli != nil {
		return cli, nil
	}

	cli, err := r.createCli(r.options.Quiet, name)
	if err != nil {
		return nil, fmt.Errorf("failed to create docker client for context %q: %w", name, err)
	}

	r.clients[name] = cli

	return cli, nil
}

// Close closes all docker clients in the registry and marks the registry as closed.
func (r *ContextRegistry) Close() error {
	if r == nil {
		return nil
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}

	r.closed = true

	clients := make([]command.Cli, 0, len(r.clients))
	for _, cli := range r.clients {
		clients = append(clients, cli)
	}

	r.clients = nil
	r.mu.Unlock()

	var errs []error

	for _, cli := range clients {
		if cli == nil || cli.Client() == nil {
			continue
		}

		if err := cli.Client().Close(); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}
