package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/common/lifecycle"
	"github.com/kimdre/doco-cd/internal/common/types/clone"
)

const (
	// SwarmHandoverLabel correlates a service update with its reporting record.
	// Service annotations do not change the task template.
	SwarmHandoverLabel  = "cd.doco.self.swarm.handover"
	swarmServiceIDLabel = "cd.doco.self.swarm.service_id"
	swarmStateLabel     = "cd.doco.self.swarm.state"
	swarmOwnerLabel     = "cd.doco.self.swarm.owner_task"
	swarmErrorLabel     = "cd.doco.self.swarm.error"
	swarmTimedOutLabel  = "cd.doco.self.swarm.timed_out"

	// SwarmTaskSpecHashVersion identifies the format of SwarmTaskSpecHash.
	// Handovers from older releases have no version. Their hash uses the specification before Docker stored it.
	SwarmTaskSpecHashVersion = 2
)

// SwarmHandover survives task replacement and rollback independently of the service.
// Its Docker config has no stack namespace label, so stack config pruning excludes it.
type SwarmHandover struct {
	Record                  Record          `json:"record"`
	ServiceID               string          `json:"service_id"`
	PredecessorTaskID       string          `json:"predecessor_task_id"`
	ServiceVersion          uint64          `json:"service_version"`
	TaskTemplateHash        string          `json:"task_template_hash"`
	TaskTemplateHashVersion int             `json:"task_template_hash_version,omitempty"`
	DesiredImage            string          `json:"desired_image"`
	Recovery                json.RawMessage `json:"recovery,omitempty"`
	Config                  swarm.Config    `json:"-"`
	OwnerTaskID             string          `json:"-"`
}

func swarmHandoverName(serviceID string) (string, error) {
	if serviceID == "" || strings.ContainsAny(serviceID, "/\\ \t\r\n") {
		return "", errors.New("self-update: Swarm handover needs a valid service ID")
	}

	return "doco-cd-self-update-" + serviceID, nil
}

// CreateSwarmHandover reserves one durable reporting record per self service.
func CreateSwarmHandover(ctx context.Context, apiClient client.APIClient, handover *SwarmHandover) error {
	if handover.Record.ID == "" || handover.PredecessorTaskID == "" || handover.TaskTemplateHash == "" {
		return errors.New("self-update: Swarm handover is missing its update or task identity")
	}

	name, err := swarmHandoverName(handover.ServiceID)
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	handover.Record.Version = RecordVersion
	handover.Record.State = StateHandover
	handover.Record.Strategy = StrategySwarm
	handover.Record.CreatedAt = now
	handover.Record.UpdatedAt = now

	handover.Record.Source = *clone.New(&handover.Record.Source)

	if err := sanitizeReportingURL(&handover.Record.Source.SourceURL); err != nil {
		return err
	}

	if info := handover.Record.Source.CommitStatus; info != nil {
		for _, value := range []*string{&info.SourceURL, &info.RepoURL} {
			if err := sanitizeReportingURL(value); err != nil {
				return err
			}
		}
	}

	data, err := json.Marshal(handover)
	if err != nil {
		return fmt.Errorf("encode Swarm handover: %w", err)
	}

	spec := swarm.ConfigSpec{
		Name: name,
		Labels: map[string]string{
			SwarmHandoverLabel:  handover.Record.ID,
			swarmServiceIDLabel: handover.ServiceID,
			swarmStateLabel:     string(StateHandover),
		},
		Data: data,
	}

	result, err := apiClient.ConfigCreate(ctx, client.ConfigCreateOptions{Spec: spec})
	if err != nil {
		return fmt.Errorf("create Swarm handover: %w", err)
	}

	handover.Config = swarm.Config{ID: result.ID, Spec: spec}

	return nil
}

// LoadSwarmHandover reads the self service's pending reporting record.
func LoadSwarmHandover(ctx context.Context, apiClient client.APIClient, serviceID string) (*SwarmHandover, error) {
	name, err := swarmHandoverName(serviceID)
	if err != nil {
		return nil, err
	}

	result, err := apiClient.ConfigInspect(ctx, name, client.ConfigInspectOptions{})
	if errdefs.IsNotFound(err) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("inspect Swarm handover: %w", err)
	}

	var handover SwarmHandover
	if err := json.Unmarshal(result.Config.Spec.Data, &handover); err != nil {
		return nil, fmt.Errorf("decode Swarm handover: %w", err)
	}

	if handover.Record.Version != RecordVersion || handover.Record.Strategy != StrategySwarm ||
		handover.ServiceID != serviceID || handover.Record.ID == "" || handover.PredecessorTaskID == "" ||
		handover.TaskTemplateHash == "" || handover.DesiredImage == "" ||
		result.Config.Spec.Labels[SwarmHandoverLabel] != handover.Record.ID ||
		result.Config.Spec.Labels[swarmServiceIDLabel] != serviceID {
		return nil, errors.New("self-update: Swarm handover identity does not match its Docker config")
	}

	handover.Config = result.Config
	handover.OwnerTaskID = result.Config.Spec.Labels[swarmOwnerLabel]
	handover.Record.State = State(result.Config.Spec.Labels[swarmStateLabel])
	handover.Record.Error = result.Config.Spec.Labels[swarmErrorLabel]
	handover.Record.TimedOut = result.Config.Spec.Labels[swarmTimedOutLabel] == "true"

	if handover.Record.State != StateHandover && handover.Record.State != StateFinalising {
		return nil, fmt.Errorf("invalid Swarm handover state %q", handover.Record.State)
	}

	return &handover, nil
}

// ClaimSwarmHandover uses Docker's version check to select one reporting task.
// The result stays durable when posting the final commit status fails.
func ClaimSwarmHandover(ctx context.Context, apiClient client.APIClient, handover SwarmHandover, taskID string, resultErr error) error {
	spec := clone.New(&handover.Config.Spec)
	spec.Labels[swarmStateLabel] = string(StateFinalising)
	spec.Labels[swarmOwnerLabel] = taskID
	delete(spec.Labels, swarmErrorLabel)
	delete(spec.Labels, swarmTimedOutLabel)

	if resultErr != nil {
		spec.Labels[swarmErrorLabel] = resultErr.Error()
		spec.Labels[swarmTimedOutLabel] = strconv.FormatBool(lifecycle.IsTimeout(resultErr))
	}

	_, err := apiClient.ConfigUpdate(ctx, handover.Config.ID, client.ConfigUpdateOptions{
		Version: handover.Config.Version,
		Spec:    *spec,
	})
	if err != nil {
		return fmt.Errorf("claim Swarm handover reporting: %w", err)
	}

	return nil
}

// RemoveSwarmHandover releases the reporting record only after its outcome is known.
func RemoveSwarmHandover(ctx context.Context, apiClient client.APIClient, handover SwarmHandover) error {
	_, err := apiClient.ConfigRemove(ctx, handover.Config.ID, client.ConfigRemoveOptions{})
	if err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("remove Swarm handover: %w", err)
	}

	return nil
}

// SwarmTaskAlive includes startup states, not only running tasks.
func SwarmTaskAlive(task swarm.Task) bool {
	switch task.Status.State {
	case swarm.TaskStateComplete, swarm.TaskStateShutdown, swarm.TaskStateFailed,
		swarm.TaskStateRejected, swarm.TaskStateRemove, swarm.TaskStateOrphaned:
		return false
	default:
		return true
	}
}

// SwarmUpdateError rejects rollbacks and revisions which replaced the pending update.
// networkNames maps network IDs to names. Only handovers without a hash version need it.
func SwarmUpdateError(handover SwarmHandover, service swarm.Service, networkNames map[string]string) error {
	if status := service.UpdateStatus; status != nil {
		switch status.State {
		case swarm.UpdateStateRollbackStarted, swarm.UpdateStateRollbackPaused, swarm.UpdateStateRollbackCompleted,
			swarm.UpdateStatePaused:
			return fmt.Errorf("self-update: Swarm entered %s: %s", status.State, status.Message)
		}
	}

	if service.Spec.Labels[SwarmHandoverLabel] != handover.Record.ID {
		if service.Version.Index <= handover.ServiceVersion {
			return errors.New("self-update: Swarm did not accept the self-service update")
		}

		return errors.New("self-update: Swarm update was superseded before confirmation")
	}

	matches, err := swarmTaskSpecMatches(handover, service.Spec.TaskTemplate, networkNames)
	if err != nil {
		return err
	}

	if !matches {
		return errors.New("self-update: Swarm task specification was superseded before confirmation")
	}

	desired, err := reference.ParseNormalizedNamed(handover.DesiredImage)
	if err != nil {
		return fmt.Errorf("parse desired Swarm self-update image: %w", err)
	}

	if pinned, ok := desired.(reference.Canonical); ok {
		current, err := reference.ParseNormalizedNamed(service.Spec.TaskTemplate.ContainerSpec.Image)
		if err != nil {
			return fmt.Errorf("parse current Swarm self-update image: %w", err)
		}

		currentPinned, ok := current.(reference.Canonical)
		if !ok || pinned.Digest() != currentPinned.Digest() {
			return errors.New("self-update: Swarm image was superseded before confirmation")
		}
	}

	return nil
}

// SwarmTaskSpecHash ignores image metadata Docker resolves from the registry.
// It also ignores the fields Docker changes when it stores the specification, so the
// desired specification and the stored specification have the same hash.
// Only the hash is persisted, not environment values or other task configuration.
func SwarmTaskSpecHash(spec swarm.TaskSpec) (string, error) {
	return swarmTaskSpecHash(spec, true)
}

// swarmTaskSpecHash without normalization gives the hash of handovers without a hash version.
func swarmTaskSpecHash(spec swarm.TaskSpec, normalize bool) (string, error) {
	if spec.ContainerSpec == nil {
		return "", errors.New("self-update: Swarm task has no container specification")
	}

	copySpec := clone.New(&spec)

	// Docker fills these defaults when it accepts the service specification.
	if copySpec.Runtime == "" {
		copySpec.Runtime = "container"
	}

	if copySpec.ContainerSpec.Isolation == "" {
		copySpec.ContainerSpec.Isolation = "default"
	}

	image, err := reference.ParseNormalizedNamed(copySpec.ContainerSpec.Image)
	if err != nil {
		return "", fmt.Errorf("parse Swarm self-update image: %w", err)
	}

	copySpec.ContainerSpec.Image = image.Name()
	if tagged, ok := image.(reference.Tagged); ok {
		copySpec.ContainerSpec.Image += ":" + tagged.Tag()
	} else if _, pinned := image.(reference.Canonical); !pinned {
		copySpec.ContainerSpec.Image += ":latest"
	}

	if copySpec.Placement != nil {
		copySpec.Placement.Platforms = nil
		if len(copySpec.Placement.Constraints) == 0 && len(copySpec.Placement.Preferences) == 0 &&
			copySpec.Placement.MaxReplicas == 0 {
			copySpec.Placement = nil
		}
	}

	if normalize {
		normalizeSwarmTaskSpec(copySpec)
	}

	data, err := json.Marshal(copySpec)
	if err != nil {
		return "", fmt.Errorf("hash Swarm self-update task: %w", err)
	}

	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// normalizeSwarmTaskSpec removes the differences between a specification sent to Docker
// and the same specification returned by Docker.
func normalizeSwarmTaskSpec(spec *swarm.TaskSpec) {
	// Docker returns network IDs, but the desired specification can use network names.
	// Docker keeps the order of the attachments, and aliases and driver options stay in the hash.
	for i := range spec.Networks {
		spec.Networks[i].Target = ""
	}

	if policy := spec.RestartPolicy; policy != nil {
		if policy.Condition == "" {
			policy.Condition = swarm.RestartPolicyConditionAny
		}

		// Docker always returns the maximum attempts, also when the specification has none.
		if policy.MaxAttempts == nil {
			policy.MaxAttempts = new(uint64)
		}
	}

	for i := range spec.ContainerSpec.Mounts {
		normalizeSwarmMount(&spec.ContainerSpec.Mounts[i])
	}
}

// normalizeSwarmMount keeps only the mount fields that Swarm stores.
func normalizeSwarmMount(m *mount.Mount) {
	if m.Type == "" {
		m.Type = mount.TypeBind
	}

	m.Consistency = ""
	m.ImageOptions = nil
	m.ClusterOptions = nil

	if m.BindOptions == nil {
		return
	}

	m.BindOptions.Propagation = mount.Propagation(strings.ToLower(string(m.BindOptions.Propagation)))
	m.BindOptions.CreateMountpoint = false
	m.BindOptions.ReadOnlyNonRecursive = false
	m.BindOptions.ReadOnlyForceRecursive = false

	switch {
	case m.BindOptions.Propagation != "":
	case m.BindOptions.NonRecursive:
		// Swarm stores a non-recursive bind mount with its default propagation.
		m.BindOptions.Propagation = mount.PropagationRPrivate
	default:
		// Swarm does not store bind options without a propagation.
		m.BindOptions = nil
	}
}

// swarmTaskSpecMatches compares a specification returned by Docker with the handover hash.
func swarmTaskSpecMatches(handover SwarmHandover, spec swarm.TaskSpec, networkNames map[string]string) (bool, error) {
	if handover.TaskTemplateHashVersion == 0 {
		return legacySwarmTaskSpecMatches(handover.TaskTemplateHash, spec, networkNames)
	}

	hash, err := swarmTaskSpecHash(spec, true)
	if err != nil {
		return false, err
	}

	return hash == handover.TaskTemplateHash, nil
}

// legacySwarmTaskSpecMatches accepts handovers from releases without a hash version.
// These releases hashed the desired specification. Docker returns network IDs instead of
// names, and it changes the restart policy and bind mounts. The function undoes these
// changes and tries each combination, because the desired values are not known.
func legacySwarmTaskSpecMatches(hash string, spec swarm.TaskSpec, networkNames map[string]string) (bool, error) {
	if spec.ContainerSpec == nil {
		return false, errors.New("self-update: Swarm task has no container specification")
	}

	base := clone.New(&spec)
	for i := range base.Networks {
		if name, ok := networkNames[base.Networks[i].Target]; ok {
			base.Networks[i].Target = name
		}
	}

	undo := []func(*swarm.TaskSpec){
		func(candidate *swarm.TaskSpec) {
			if policy := candidate.RestartPolicy; policy != nil && policy.MaxAttempts != nil && *policy.MaxAttempts == 0 {
				policy.MaxAttempts = nil
			}
		},
		func(candidate *swarm.TaskSpec) {
			if policy := candidate.RestartPolicy; policy != nil && policy.Condition == swarm.RestartPolicyConditionAny {
				policy.Condition = ""
			}
		},
		func(candidate *swarm.TaskSpec) {
			for i := range candidate.ContainerSpec.Mounts {
				if m := &candidate.ContainerSpec.Mounts[i]; m.Type == mount.TypeBind && m.BindOptions == nil {
					m.BindOptions = &mount.BindOptions{}
				}
			}
		},
	}

	for variant := range 1 << len(undo) {
		candidate := clone.New(base)

		for i, apply := range undo {
			if variant&(1<<i) != 0 {
				apply(candidate)
			}
		}

		candidateHash, err := swarmTaskSpecHash(*candidate, false)
		if err != nil {
			return false, err
		}

		if candidateHash == hash {
			return true, nil
		}
	}

	return false, nil
}

// SwarmNetworkNames maps the network IDs in the specifications to network names.
// Only handovers without a hash version need the names, because their hash uses names.
// The map does not include networks that no longer exist.
func SwarmNetworkNames(ctx context.Context, apiClient client.APIClient, handover SwarmHandover, specs ...swarm.TaskSpec) (map[string]string, error) {
	if handover.TaskTemplateHashVersion != 0 {
		return nil, nil
	}

	names := make(map[string]string)

	for _, spec := range specs {
		for _, attachment := range spec.Networks {
			if _, ok := names[attachment.Target]; ok || attachment.Target == "" {
				continue
			}

			result, err := apiClient.NetworkInspect(ctx, attachment.Target, client.NetworkInspectOptions{})
			if err != nil {
				if errdefs.IsNotFound(err) {
					continue
				}

				return nil, fmt.Errorf("inspect Swarm self-update network: %w", err)
			}

			names[attachment.Target] = result.Network.Name
		}
	}

	return names, nil
}

// SwarmTaskMatches requires a running task with the current service's exact resolved image.
// networkNames maps network IDs to names. Only handovers without a hash version need it.
func SwarmTaskMatches(handover SwarmHandover, service swarm.Service, task swarm.Task, networkNames map[string]string) (bool, error) {
	if task.ServiceID != handover.ServiceID || task.ID == handover.PredecessorTaskID ||
		task.DesiredState != swarm.TaskStateRunning || task.Status.State != swarm.TaskStateRunning {
		return false, nil
	}

	matches, err := swarmTaskSpecMatches(handover, task.Spec, networkNames)
	if err != nil {
		return false, err
	}

	return matches && task.Spec.ContainerSpec.Image == service.Spec.TaskTemplate.ContainerSpec.Image, nil
}

func sanitizeReportingURL(value *string) error {
	if !strings.HasPrefix(*value, "http://") && !strings.HasPrefix(*value, "https://") {
		return nil
	}

	parsed, err := url.Parse(*value)
	if err != nil {
		return errors.New("invalid HTTP URL in Swarm handover reporting metadata")
	}

	parsed.User = nil
	parsed.RawQuery = ""
	parsed.Fragment = ""
	*value = parsed.String()

	return nil
}
