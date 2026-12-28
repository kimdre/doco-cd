package docker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/config"
	"github.com/kimdre/doco-cd/internal/config/app"
	"github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/filesystem"
	"github.com/kimdre/doco-cd/internal/source/store"
)

var (
	// ErrDeployedStackAmbiguous means that the labels of a stack name more than one current revision.
	ErrDeployedStackAmbiguous = errors.New("deployed revision of the stack is ambiguous")
	// ErrDeployedStackMismatch means that the reloaded deploy config does not describe the deployed stack.
	ErrDeployedStackMismatch = errors.New("deploy config does not match the deployed stack")
)

// swarmTaskServiceLabel is the label Docker sets on the containers of Swarm tasks.
const swarmTaskServiceLabel = "com.docker.swarm.service.name"

// DeployedStack is a stack that doco-cd deployed, as described by its Docker labels.
type DeployedStack struct {
	Context           string // normalized Docker context name
	Name              string
	SwarmMode         bool   // the stack runs as Swarm services
	SourceName        string // value of the source name label, which event streams filter by
	SourceURL         string // source that contains the deploy config
	ConfigTarget      string
	TargetRef         string
	CommitSHA         string // deployed revision, empty if the label is missing
	InlineFingerprint string // set only for inline deployments

	configHash     string
	swarmAvailable bool
	ambiguous      bool
	timestamp      time.Time
	ref            composeScheduledServiceRef
}

// DeployedStackSource is the local source data that a deployed stack was created from.
type DeployedStackSource struct {
	Config         *deploy.Config
	SourceType     config.SourceType
	StoreDir       string // store directory of the source that contains the deploy config
	MirrorDir      string // Git mirror of that source, empty for OCI sources
	ConfigPath     string // published artifact that contains the deploy config
	ConfigRevision string
	Revision       string // deployed revision
}

// ListDeployedStacks returns the stacks that doco-cd deployed to one Docker context.
// A Swarm manager can also run Compose projects, so both kinds are listed there.
func ListDeployedStacks(ctx context.Context, contextClient ContextClient) ([]DeployedStack, error) {
	apiClient := contextClient.Cli.Client()
	collector := deployedStackCollector{
		contextName:    NormalizeContextName(contextClient.Name),
		swarmAvailable: contextClient.SwarmMode,
		stacks:         make(map[string]*DeployedStack),
	}

	// Stopped containers count too. A stack that stopped while doco-cd was down must be found.
	containers, err := GetLabeledContainers(ctx, apiClient, DocoCDLabels.Metadata.Manager, app.Name, true)
	if err != nil {
		return nil, fmt.Errorf("list deployed containers: %w", err)
	}

	for _, cont := range containers {
		if isAuxiliaryContainer(cont.Labels) || cont.Labels[swarmTaskServiceLabel] != "" {
			continue
		}

		ref, metadataErr := composeScheduledServiceRefFromLabels(cont.Labels)
		if metadataErr != nil {
			continue
		}

		collector.add(cont.Labels, ref, false)
	}

	if contextClient.SwarmMode {
		services, err := apiClient.ServiceList(ctx, client.ServiceListOptions{
			Filters: make(client.Filters).Add("label", DocoCDLabels.Metadata.Manager+"="+app.Name),
		})
		if err != nil {
			return nil, fmt.Errorf("list deployed services: %w", err)
		}

		for _, service := range services.Items {
			labels := SwarmServiceLabels(service)
			if ephemeral, _ := strconv.ParseBool(strings.TrimSpace(labels[DocoCDJobLabels.JobEphemeral])); ephemeral {
				continue
			}

			ref, metadataErr := composeScheduledServiceRefFromSwarmLabels(labels)
			if metadataErr != nil {
				continue
			}

			collector.add(labels, ref, true)
		}
	}

	return collector.result(), nil
}

// deployedStackCollector merges the labels of all containers or services of a stack.
type deployedStackCollector struct {
	contextName    string
	swarmAvailable bool
	stacks         map[string]*DeployedStack
}

// add records one container or service. Compose keeps the old labels on services that a deployment did not
// change, so only the labels with the newest deployment timestamp describe the current state.
func (c *deployedStackCollector) add(labels map[string]string, ref composeScheduledServiceRef, swarmMode bool) {
	if ref.DeploymentName == "" {
		return
	}

	// An invalid timestamp stays zero, so any valid one wins.
	timestamp, _ := time.Parse(time.RFC3339, strings.TrimSpace(labels[DocoCDLabels.Deployment.Timestamp]))

	stack := &DeployedStack{
		Context:           c.contextName,
		Name:              ref.DeploymentName,
		SwarmMode:         swarmMode,
		SourceName:        strings.TrimSpace(labels[DocoCDLabels.Source.Name]),
		SourceURL:         ref.RepositoryURL,
		ConfigTarget:      ref.ConfigTarget,
		TargetRef:         ref.Reference,
		CommitSHA:         strings.TrimSpace(labels[DocoCDLabels.Deployment.CommitSHA]),
		InlineFingerprint: strings.TrimSpace(labels[DocoCDLabels.Deployment.InlineFingerprint]),
		configHash:        strings.TrimSpace(labels[DocoCDLabels.Deployment.ConfigHash]),
		swarmAvailable:    c.swarmAvailable,
		timestamp:         timestamp,
		ref:               ref,
	}

	key := strconv.FormatBool(swarmMode) + "\x00" + stack.Name

	known, ok := c.stacks[key]

	switch {
	case !ok || timestamp.After(known.timestamp):
		c.stacks[key] = stack
	case timestamp.Equal(known.timestamp) && !known.sameDeployment(stack):
		known.ambiguous = true
	}
}

func (s *DeployedStack) sameDeployment(other *DeployedStack) bool {
	return s.CommitSHA == other.CommitSHA && s.SourceURL == other.SourceURL && s.SourceName == other.SourceName &&
		s.ConfigTarget == other.ConfigTarget && s.ref.ConfigRevision == other.ref.ConfigRevision &&
		s.InlineFingerprint == other.InlineFingerprint
}

func (c *deployedStackCollector) result() []DeployedStack {
	stacks := make([]DeployedStack, 0, len(c.stacks))
	for _, stack := range c.stacks {
		stacks = append(stacks, *stack)
	}

	slices.SortFunc(stacks, func(a, b DeployedStack) int {
		if order := cmp.Compare(a.Name, b.Name); order != 0 {
			return order
		}

		return cmp.Compare(strconv.FormatBool(a.SwarmMode), strconv.FormatBool(b.SwarmMode))
	})

	return stacks
}

// LoadDeployedStackSource reloads the deploy config of a deployed stack from the local source artifacts.
// It does not fetch the source and does not resolve external secrets.
// It fails if the artifacts are not in this instance's data mount, for example because another instance deployed the stack.
// inlineDeployments must contain the definition from the app config if the stack is an inline deployment.
func LoadDeployedStackSource(ctx context.Context, stack DeployedStack, inlineDeployments []*deploy.Config,
	opts ScheduledComposeOptions,
) (DeployedStackSource, error) {
	if stack.ambiguous {
		return DeployedStackSource{}, ErrDeployedStackAmbiguous
	}

	if err := validateComposeScheduledRefMetadata(stack.ref); err != nil {
		return DeployedStackSource{}, err
	}

	dataMountPath := opts.ComposeLoad.DataMountPath

	storeDir, sourceType, err := resolveScheduledSourceRepo(stack.ref, dataMountPath)
	if err != nil {
		return DeployedStackSource{}, fmt.Errorf("resolve source of stack %s: %w", stack.Name, err)
	}

	deploymentArtifact, deploymentStore, found := artifactAndStoreFromWorkingDir(stack.ref.WorkingDir, dataMountPath)
	if !found {
		return DeployedStackSource{}, fmt.Errorf("%w: working directory %s is not a published artifact",
			ErrComposeScheduledSourceUnavailable, stack.ref.WorkingDir)
	}

	unlock, err := lockScheduledSource(ctx, stack.ref, dataMountPath, storeDir)
	if err != nil {
		return DeployedStackSource{}, fmt.Errorf("lock source of stack %s: %w", stack.Name, err)
	}
	defer unlock()

	deployConfig, configPath, _, err := loadLabeledDeployConfig(ctx, stack.ref, inlineDeployments, opts)
	if err != nil {
		return DeployedStackSource{}, err
	}

	if configContext := NormalizeContextName(deployConfig.Context); configContext != stack.Context {
		return DeployedStackSource{}, fmt.Errorf("%w: config uses docker context %q", ErrDeployedStackMismatch,
			DisplayContextName(configContext))
	}

	swarmMode, err := deployConfig.ResolveSwarmMode(stack.swarmAvailable)
	if err != nil {
		return DeployedStackSource{}, fmt.Errorf("resolve swarm mode of stack %s: %w", stack.Name, err)
	}

	if swarmMode != stack.SwarmMode {
		return DeployedStackSource{}, fmt.Errorf("%w: config selects another deployment mode", ErrDeployedStackMismatch)
	}

	// The restart of an unhealthy container finds its deploy config by this hash.
	deployConfig.Internal.Hash = stack.configHash

	configRoot, configRevision, ok := store.ArtifactRoot(storeDir, configPath)
	if !ok {
		return DeployedStackSource{}, fmt.Errorf("%w: %s is not a published artifact",
			ErrComposeScheduledSourceUnavailable, configPath)
	}

	mirrorDir := ""

	if sourceType == config.SourceTypeGit {
		mirrorDir = filepath.Join(storeDir, store.MirrorSubdir)
		if !filesystem.IsDir(mirrorDir) {
			return DeployedStackSource{}, fmt.Errorf("%w: git mirror %s", ErrComposeScheduledSourceUnavailable, mirrorDir)
		}
	}

	// The commit label is the deployed revision. The artifact can be older, because a deployment
	// that changes no service files keeps the published directory.
	revision := stack.CommitSHA
	if revision == "" {
		_, artifactRevision, _ := store.ArtifactRoot(deploymentStore, deploymentArtifact)
		revision = string(artifactRevision)
	}

	return DeployedStackSource{
		Config:         deployConfig,
		SourceType:     sourceType,
		StoreDir:       storeDir,
		MirrorDir:      mirrorDir,
		ConfigPath:     configRoot,
		ConfigRevision: string(configRevision),
		Revision:       revision,
	}, nil
}
