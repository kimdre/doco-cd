package docker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/common/types/set"
	"github.com/kimdre/doco-cd/internal/config"
	"github.com/kimdre/doco-cd/internal/config/app"
	"github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/filesystem"
	"github.com/kimdre/doco-cd/internal/logger"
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

// IsComposeReplica excludes temporary containers and Swarm tasks that can carry the same deployment labels.
func IsComposeReplica(labels Labels) bool {
	return labels[swarmTaskServiceLabel] == "" && !isAuxiliaryContainer(labels)
}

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
	// Confirmed is set if CommitSHA is known to be the last deployed revision. Otherwise, it comes from the labels of
	// Compose containers, which can be older, see DeploymentRecord.
	Confirmed bool
	// WithoutContainers is set if the stack has no containers because all its services are scaled to zero. Only its
	// deployment record describes it, and there is nothing to reconcile.
	WithoutContainers bool

	// record is the deployment record that confirmed the revision.
	record         *DeploymentRecord
	configHash     string
	composeHash    string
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
// It removes the deployment records of stacks that no longer have containers, unless all their services are scaled to
// zero and their networks and volumes still exist.
func ListDeployedStacks(ctx context.Context, contextClient ContextClient, records DeploymentRecords) ([]DeployedStack, error) {
	// List the records first. A stack that is deployed for the first time in the meantime then keeps its record.
	recorded, err := records.List(contextClient.Name)
	if err != nil {
		slog.Default().Warn("failed to read all deployment records, using the container labels of the other stacks", logger.ErrAttr(err))
	}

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
		if !IsComposeReplica(cont.Labels) {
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

	// The startup does not wait long for the recovery, so all stacks share one list.
	listResources := sync.OnceValues(func() (existingResources, error) {
		existing, err := listExistingResources(ctx, apiClient)
		if err != nil {
			slog.Default().Warn("failed to check the networks and volumes of stacks without containers, they are deployed again",
				logger.ErrAttr(err))
		}

		if len(existing.volumeWarnings) > 0 {
			slog.Default().Warn("the list of volumes is incomplete, stacks without containers are deployed again if one of their volumes is not listed",
				slog.Any("warnings", existing.volumeWarnings))
		}

		return existing, err
	})

	for _, record := range recorded {
		if collector.applyRecord(record) {
			continue
		}

		if collector.mayHaveNoContainers(record) {
			existing, err := listResources()
			if err != nil {
				continue
			}

			hasNetworks, hasVolumes := existing.contain(*record.WithoutContainers)
			if hasNetworks && hasVolumes && collector.addWithoutContainers(record) {
				continue
			}

			// A volume that is not in an incomplete list can still exist.
			if hasNetworks && !hasVolumes && len(existing.volumeWarnings) > 0 {
				continue
			}
		}

		if err = records.removeUnchanged(record); err != nil {
			slog.Default().Warn("failed to remove the deployment record of a removed stack",
				slog.String("stack", record.Stack), logger.ErrAttr(err))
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

	stack := c.newStack(labels, ref, swarmMode)
	key := deployedStackKey(stack.Name, swarmMode)

	known, ok := c.stacks[key]

	switch {
	case !ok || stack.timestamp.After(known.timestamp):
		c.stacks[key] = stack
	case stack.timestamp.Equal(known.timestamp) && !known.sameDeployment(stack):
		known.ambiguous = true
	}
}

// applyRecord uses the deployment record of a Compose stack unless a container has newer labels, for example because
// a later deployment failed or another doco-cd instance deployed the stack. It returns false if the stack has no
// containers.
func (c *deployedStackCollector) applyRecord(record DeploymentRecord) bool {
	key := deployedStackKey(record.Stack, false)

	known, ok := c.stacks[key]
	if !ok {
		return false
	}

	ref, err := composeScheduledServiceRefFromLabels(record.Labels)
	if err != nil {
		return true
	}

	stack := c.newStack(record.Labels, ref, false)
	// Containers that were recreated from the recorded deployment have a newer timestamp, but the same revision.
	if known.timestamp.After(stack.timestamp) && (known.ambiguous || !known.sameDeployment(stack)) {
		return true
	}

	stack.Confirmed = true
	stack.record = &record
	c.stacks[key] = stack

	return true
}

// mayHaveNoContainers reports whether the recorded deployment created no containers. The record is outdated if the stack
// now runs as Swarm services.
func (c *deployedStackCollector) mayHaveNoContainers(record DeploymentRecord) bool {
	_, swarmStack := c.stacks[deployedStackKey(record.Stack, true)]

	return record.WithoutContainers != nil && !swarmStack
}

// addWithoutContainers adds a stack that has no containers because its deployment creates none. It returns false if the
// labels of the record are unusable.
func (c *deployedStackCollector) addWithoutContainers(record DeploymentRecord) bool {
	ref, err := composeScheduledServiceRefFromLabels(record.Labels)
	if err != nil {
		return false
	}

	stack := c.newStack(record.Labels, ref, false)
	stack.Confirmed = true
	stack.WithoutContainers = true
	stack.record = &record
	c.stacks[deployedStackKey(stack.Name, false)] = stack

	return true
}

// existingResources are the names of all networks and volumes of a Docker context.
type existingResources struct {
	networks, volumes set.Set[string]
	// volumeWarnings is set if Docker could not list all volumes, for example because a volume driver does not respond.
	volumeWarnings []string
}

func listExistingResources(ctx context.Context, apiClient client.APIClient) (existingResources, error) {
	networks, err := apiClient.NetworkList(ctx, client.NetworkListOptions{})
	if err != nil {
		return existingResources{}, fmt.Errorf("list networks: %w", err)
	}

	volumes, err := apiClient.VolumeList(ctx, client.VolumeListOptions{})
	if err != nil {
		return existingResources{}, fmt.Errorf("list volumes: %w", err)
	}

	existing := existingResources{networks: set.New[string](), volumes: set.New[string](), volumeWarnings: volumes.Warnings}

	for _, network := range networks.Items {
		existing.networks.Add(network.Name)
	}

	for _, volume := range volumes.Items {
		existing.volumes.Add(volume.Name)
	}

	return existing, nil
}

// contain reports whether all networks and whether all volumes of a stack exist.
func (r existingResources) contain(resources ComposeResources) (networks, volumes bool) {
	missing := func(existing set.Set[string]) func(string) bool {
		return func(name string) bool { return !existing.Contains(name) }
	}

	return !slices.ContainsFunc(resources.Networks, missing(r.networks)), !slices.ContainsFunc(resources.Volumes, missing(r.volumes))
}

func deployedStackKey(name string, swarmMode bool) string {
	return strconv.FormatBool(swarmMode) + "\x00" + name
}

func (c *deployedStackCollector) newStack(labels map[string]string, ref composeScheduledServiceRef, swarmMode bool) *DeployedStack {
	// An invalid timestamp stays zero, so any valid one wins.
	timestamp, _ := time.Parse(time.RFC3339, strings.TrimSpace(labels[DocoCDLabels.Deployment.Timestamp]))

	return &DeployedStack{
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
		composeHash:       strings.TrimSpace(labels[DocoCDLabels.Deployment.ComposeHash]),
		// A Swarm deployment updates the labels of all services.
		Confirmed:      swarmMode,
		swarmAvailable: c.swarmAvailable,
		timestamp:      timestamp,
		ref:            ref,
	}
}

// RestoreDeployStatus lets deployment runs compare the stack with its last deployed revision instead of the revision in
// the container labels. It keeps the status of a deployment that already ran in this process.
func (s *DeployedStack) RestoreDeployStatus() {
	if s.record == nil || s.record.Repository == "" {
		return
	}

	restoreDeployStatus(s.record.Repository, s.Context, s.Name, deployStatus{
		CommitSHA:   s.CommitSHA,
		ComposeHash: strings.TrimSpace(s.record.Labels[DocoCDLabels.Deployment.ComposeHash]),
	})
}

func (s *DeployedStack) sameDeployment(other *DeployedStack) bool {
	return s.CommitSHA == other.CommitSHA && s.SourceURL == other.SourceURL && s.SourceName == other.SourceName &&
		s.ConfigTarget == other.ConfigTarget && s.ref.ConfigRevision == other.ref.ConfigRevision &&
		s.InlineFingerprint == other.InlineFingerprint && s.composeHash == other.composeHash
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

	deployConfig, configPath, _, err := loadLabeledDeployConfig(ctx, stack.ref, &stack.Context, inlineDeployments, opts)
	if err != nil {
		return DeployedStackSource{}, err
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
