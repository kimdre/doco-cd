package docker

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/cli/cli/compose/convert"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/opencontainers/go-digest"

	"github.com/kimdre/doco-cd/internal/common/types/set"

	swarmInternal "github.com/kimdre/doco-cd/internal/docker/swarm"
	"github.com/kimdre/doco-cd/internal/git"
)

type ServiceStatus struct {
	// Swarm service identity, unavailable for Compose containers.
	ID   string
	Name string

	// In non-Swarm mode:
	// Labels may differ between containers within a service, but most of them should be identical for the same service,
	// except for com.docker.compose.container-number, com.docker.compose.replace, and potentially others.
	Labels Labels

	// swarm deploy mode.
	// Empty if not in swarm mode.
	SwarmMode swarmInternal.DeployMode

	// Non-swarm mode: number of running containers
	// Swarm mode: number of service replicas
	Replicas uint64

	// Non-swarm mode: number of containers in any state.
	// Swarm mode: not used.
	Containers uint64
}

type LatestServiceStatus struct {
	deploymentCommitSHA   string
	deploymentComposeHash string
	// deploymentLabels are the container or service labels with the newest deployment timestamp.
	deploymentLabels Labels

	DeployedStatus map[Service]ServiceStatus
}

func (l LatestServiceStatus) GetDeploymentCommitSHA() string {
	return l.deploymentCommitSHA
}

func (l LatestServiceStatus) GetDeploymentComposeHash() string {
	return l.deploymentComposeHash
}

// normalizeRepositoryForLabelMatch normalizes repository strings for label matching by trimming whitespace,
// converting to host/owner/repo format when possible, and stripping OCI digest and tag suffixes.
func normalizeRepositoryForLabelMatch(repository string) string {
	repository = strings.TrimSpace(repository)
	if repository == "" {
		return ""
	}

	// Strip an OCI digest suffix (repo@sha256:...) first, since GetRepoName reads it as an scp-like Git URL (user@host:path).
	if idx := strings.LastIndex(repository, "@"); idx > 0 {
		if _, err := digest.Parse(repository[idx+1:]); err == nil {
			repository = repository[:idx]
		}
	}

	// Normalize scheme/scp-like urls to host/owner/repo when possible.
	repository = git.GetRepoName(repository)

	// Strip OCI digest suffix if present (repo@sha256:...).
	if idx := strings.LastIndex(repository, "@"); idx > 0 {
		repository = repository[:idx]
	}

	// Strip OCI tag suffix from the last path segment (repo:tag).
	parts := strings.Split(repository, "/")
	if len(parts) > 0 {
		last := parts[len(parts)-1]
		if idx := strings.LastIndex(last, ":"); idx > 0 {
			parts[len(parts)-1] = last[:idx]
		}

		repository = strings.Join(parts, "/")
	}

	return strings.TrimSpace(repository)
}

// NormalizeRepositoryLabel exposes normalizeRepositoryForLabelMatch for
// callers outside this package that need to map a deployed container or
// service's cd.doco.source.name label back to the on-disk repository
// directory name (git.GetRepoName for Git sources, the repository portion
// of an OCI artifact reference for OCI sources) - the same normalization
// GetLatestDeployStatus already relies on for label matching. Used by
// artifact garbage collection (internal/gc) to build its live-revision set.
func NormalizeRepositoryLabel(repository string) string {
	return normalizeRepositoryForLabelMatch(repository)
}

// RepositoryLabelMatches reports whether label, a cd.doco.source.name label value, names one of
// repositories, matched like GetLatestDeployStatus matches it. A repository can be a repository name or
// URL, or an OCI artifact reference whose tag or digest is ignored.
func RepositoryLabelMatches(label string, repositories ...string) bool {
	label = strings.TrimSpace(label)
	if label == "" {
		return false
	}

	for _, repository := range repositories {
		if strings.TrimSpace(repository) != "" && buildRepositoryLabelCandidates(repository).Contains(label) {
			return true
		}
	}

	return false
}

// buildRepositoryLabelCandidates generates a set of candidate repository label values
// for matching by normalizing the input repository string.
func buildRepositoryLabelCandidates(repository string) set.Set[string] {
	if strings.TrimSpace(repository) == "" {
		return set.New("")
	}

	candidates := set.New[string]()

	add := func(v string) {
		v = strings.TrimSpace(v)
		if v != "" {
			candidates.Add(v)
		}
	}

	normalized := normalizeRepositoryForLabelMatch(repository)
	add(normalized)
	add(git.GetFullName(normalized))

	return candidates
}

// GetLatestDeployStatus retrieves the deployed status for a given repository and deploy name.
// It returns no compose hash if the last deployment used the other deployment mode. Without containers, nothing else
// shows that the services were not created in this mode.
func GetLatestDeployStatus(ctx context.Context, client client.APIClient, swarmMode bool, cloneURL, contextName, deployName string) (LatestServiceStatus, error) {
	serviceLabels, err := getDeployStatus(ctx, client, swarmMode, deployName)
	if err != nil {
		return LatestServiceStatus{}, fmt.Errorf("failed to retrieve service labels: %w", err)
	}

	status := getLatestServiceStatus(&deployStatusCache, serviceLabels, cloneURL, contextName, deployName)

	cached, ok := getDeployStatusFromCache(&deployStatusCache, normalizeRepositoryForLabelMatch(cloneURL), contextName, deployName)
	if ok && cached.SwarmMode != swarmMode {
		status.deploymentComposeHash = ""
	}

	return status, nil
}

func getLatestServiceStatus(cacheMap *sync.Map, statusMap map[Service]ServiceStatus, repository, contextName, deployName string) LatestServiceStatus {
	ret := LatestServiceStatus{
		DeployedStatus: make(map[Service]ServiceStatus),
	}

	repositoryLabelCandidates := buildRepositoryLabelCandidates(repository)

	var (
		latestLabels    Labels
		latestTimestamp string
	)

	for serviceName, state := range statusMap {
		// Always include the service in the deployed inventory, regardless of whether it has
		// cd.doco.* labels. Containers that are missing those labels (e.g. started via the
		// Docker CLI directly or deployed before doco-cd stamped them) are still genuinely
		// running and must not be reported as "service not deployed" by CheckServiceMismatch.
		ret.DeployedStatus[serviceName] = state

		// Only use containers that carry doco-cd repository labels for deployment metadata
		// (latest commit SHA, compose hash). This keeps the two concerns separate.
		labels := state.Labels

		name, ok := labels[DocoCDLabels.Source.Name]
		if !ok {
			// When a service matches and others don't,
			// using 'break' will return a random result.
			continue
		}

		if _, matches := repositoryLabelCandidates[strings.TrimSpace(name)]; !matches {
			// When a service matches and others don't,
			// using 'break' will return a random result.
			continue
		}

		timestamp := labels[DocoCDLabels.Deployment.Timestamp]
		// Get the candidate with the latest timestamp for the most recent deployment comparison.
		// Use 'equal' here; ensure latestLabels is not empty if timestamp is empty.
		// TODO: If timestamps are equal, the result may be random for simultaneous deployments.
		if deploymentTimestampAtLeast(timestamp, latestTimestamp) {
			latestTimestamp = timestamp
			latestLabels = labels
		}
	}

	ret.deploymentLabels = latestLabels

	cache, ok := getDeployStatusFromCache(cacheMap, normalizeRepositoryForLabelMatch(repository), contextName, deployName)
	if ok {
		ret.deploymentCommitSHA = cache.CommitSHA
		ret.deploymentComposeHash = cache.ComposeHash
	} else {
		ret.deploymentCommitSHA, _ = latestLabels.getDeploymentCommitSHA()
		ret.deploymentComposeHash, _ = latestLabels.getDeploymentComposeHash()
	}

	return ret
}

func deploymentTimestampAtLeast(timestamp, previous string) bool {
	current, currentErr := time.Parse(time.RFC3339, timestamp)

	old, oldErr := time.Parse(time.RFC3339, previous)
	if currentErr != nil || oldErr != nil {
		return timestamp >= previous
	}

	return !current.Before(old)
}

func getDeployStatus(ctx context.Context, client client.APIClient, swarmMode bool, deployName string) (map[Service]ServiceStatus, error) {
	result := make(map[Service]ServiceStatus)

	if swarmMode {
		services, err := swarmInternal.GetStackServices(ctx, client, deployName)
		if err != nil {
			return nil, fmt.Errorf("failed to get services for stack %s: %w", deployName, err)
		}

		ns := convert.NewNamespace(deployName)

		for _, service := range services {
			status := ServiceStatus{ID: service.ID, Name: service.Spec.Name, Labels: SwarmServiceLabels(service)}

			mode := service.Spec.Mode
			switch {
			case mode.Replicated != nil:
				status.SwarmMode = swarmInternal.DeployModeReplicated
				status.Replicas = *mode.Replicated.Replicas
			case mode.Global != nil:
				status.SwarmMode = swarmInternal.DeployModeGlobal
			case mode.ReplicatedJob != nil:
				status.SwarmMode = swarmInternal.DeployModeReplicatedJob
				status.Replicas = *mode.ReplicatedJob.TotalCompletions
			case mode.GlobalJob != nil:
				status.SwarmMode = swarmInternal.DeployModeGlobalJob
			}

			name := ns.Descope(service.Spec.Name)
			result[Service(name)] = status
		}
	} else {
		containers, err := GetLabeledContainers(ctx, client, api.ProjectLabel, deployName, true)
		if err != nil {
			return nil, fmt.Errorf("failed to get containers for project %s: %w", deployName, err)
		}

		result = getServiceStatusFromContainerStatus(deployName, containers)
	}

	return result, nil
}

// getServiceStatusFromContainerStatus returns a map of service names to their current status.
// Compose lifecycle-hook runners are not service replicas and do not carry the doco-cd deployment labels,
// so they are excluded.
// One-off containers are also excluded. This includes scheduler job runs, which share the service label
// but do not carry the doco-cd deployment labels. Docker lists the newest container first, so a running
// one-off would otherwise supply the service labels and make the stack look changed on every poll.
// Runs of native Compose jobs are also excluded. The Docker Engine jobs extension creates them with the job name
// as service label, and they do not carry the doco-cd deployment labels either.
// Containers without a Compose service label are also excluded. They are not replicas of any service,
// for example helper containers that other tools start with only the project label.
// Compose ignores them too, so a deployment cannot remove them and they must not count as drift.
func getServiceStatusFromContainerStatus(projectName string, containers []container.Summary) map[Service]ServiceStatus {
	result := make(map[Service]ServiceStatus)

	for _, cont := range containers {
		if cont.Labels[api.ProjectLabel] != projectName || isAuxiliaryContainer(cont.Labels) {
			continue
		}

		serviceName := cont.Labels[api.ServiceLabel]
		if strings.TrimSpace(serviceName) == "" {
			continue
		}

		status, ok := result[Service(serviceName)]
		if !ok {
			// the labels may be different between containers, but they should be the same for the same service,
			// except com.docker.compose.container-number, com.docker.compose.replace
			// so just use the labels of the first container we encounter for each service
			status = ServiceStatus{
				Labels: cont.Labels,
			}
		}

		status.Containers++
		if cont.State == container.StateRunning {
			status.Replicas++
		}

		// Keep service presence even when all containers are stopped.
		result[Service(serviceName)] = status
	}

	return result
}

func isAuxiliaryContainer(labels Labels) bool {
	return labels[api.HookLabel] != "" || isOneOffContainer(labels) || isEngineJobRun(labels)
}

// isOneOffContainer reports whether labels belong to a one-off container.
// Compose marks "compose run" containers with oneoff=True. The scheduler marks its job runs as ephemeral.
// Containers without the oneoff label are not one-off containers.
func isOneOffContainer(labels Labels) bool {
	if isEphemeral, err := strconv.ParseBool(strings.TrimSpace(labels[DocoCDJobLabels.JobEphemeral])); err == nil && isEphemeral {
		return true
	}

	return strings.EqualFold(strings.TrimSpace(labels[api.OneoffLabel]), "true")
}

// engineJobRunLabel is the reserved label of the Docker Engine jobs extension on the container of a job run.
const engineJobRunLabel = "com.docker.job.id"

// isEngineJobRun reports whether labels belong to a run of a native Compose job.
// The Docker Engine jobs extension creates these containers. They are not replicas of a service.
func isEngineJobRun(labels Labels) bool {
	if _, ok := labels[engineJobRunLabel]; ok {
		return true
	}

	_, ok := labels[api.JobLabel]

	return ok
}

const (
	ServiceMismatchReasonNotDeployed = "service not deployed"
	ServiceMismatchReasonUnnecessary = "service is unnecessary"
	ServiceMismatchReasonSwarmMode   = "swarm mode mismatch"
	ServiceMismatchReasonReplicas    = "replicas mismatch"
	ServiceMismatchReasonContainers  = "containers mismatch"
	oneOffServiceNameSeparator       = "-doco-job-"
)

type ServiceMismatch struct {
	ServiceName string                  `json:"service_name"`
	Reasons     []ServiceMismatchReason `json:"reasons"`
}

// checkSwarmReplicas returns the expected replica count for drift reporting and
// whether the deployed count is valid.
func checkSwarmReplicas(svcMode swarmInternal.DeployMode, svc types.ServiceConfig, deployed uint64) (want int, matches bool) {
	want = svc.GetScale()
	scale := uint64(want) //nolint:gosec // Compose scale is never negative.

	if svcMode != swarmInternal.DeployModeReplicated || !isSwarmScheduledJobService(svc) {
		return want, deployed == scale
	}

	// Only restart-mode runs scale the source service. One-off runs use a
	// temporary service, so their source must stay at zero replicas.
	if mode, ok := svc.Labels[DocoCDJobLabels.JobExecutionMode]; ok &&
		JobExecutionMode(strings.TrimSpace(mode)) != JobExecutionModeRestart {
		return 0, deployed == 0
	}

	return want, deployed == 0 || deployed == max(scale, 1)
}

type ServiceMismatchReason struct {
	Reason string `json:"reason"`
	Want   any    `json:"want"`
	Got    any    `json:"got"`
}

// CheckServiceMismatch checks replicas, Swarm modes, and service presence.
// In standalone mode, services with autostart disabled may remain stopped,
// but all of their containers must exist.
// Invalid autostart labels return an error in standalone mode.
// In Swarm mode, replicated services with the preserve_replicas label skip the
// replica count check, except for the local doco-cd service and scheduled jobs.
func CheckServiceMismatch(swarmModeEnabled bool, deployed map[Service]ServiceStatus, services types.Services, selfSwarmService string) ([]ServiceMismatch, error) {
	var mismatches []ServiceMismatch

	// In non-Swarm mode, services with unset, "on-failure", or "no" restart policy can be considered as "stopped" and won't cause a mismatch.
	allowStoppedForRestartPolicy := func(svc types.ServiceConfig) bool {
		restart := strings.ToLower(strings.TrimSpace(svc.Restart))
		return restart == "" || strings.HasPrefix(restart, "on-failure") || restart == "no"
	}

	// isScaledToZeroForMode reports whether a service is scaled to zero in a
	// deploy mode where scale is meaningful. Global/global-job services have
	// no scale concept, so they are never considered scaled to zero here.
	isScaledToZeroForMode := func(svcMode swarmInternal.DeployMode, svc types.ServiceConfig) bool {
		if svcMode != swarmInternal.DeployModeReplicated && svcMode != swarmInternal.DeployModeReplicatedJob {
			return false
		}

		return isScaledToZero(svc)
	}

	// getSvcMode returns the swarm deploy mode for a service, defaulting to "replicated" if not specified.
	getSvcMode := func(svc types.ServiceConfig) swarmInternal.DeployMode {
		if !swarmModeEnabled {
			return ""
		}

		if svc.Deploy == nil || svc.Deploy.Mode == "" {
			return swarmInternal.DeployModeReplicated
		}

		return swarmInternal.DeployMode(svc.Deploy.Mode)
	}
	for svcName, svc := range services {
		status, ok := deployed[Service(svcName)]

		var reasons []ServiceMismatchReason

		if swarmModeEnabled {
			svcMode := getSvcMode(svc)

			if !ok {
				if !isScaledToZeroForMode(svcMode, svc) {
					reasons = append(reasons, ServiceMismatchReason{
						Reason: ServiceMismatchReasonNotDeployed,
					})
				}
			} else {
				if status.SwarmMode != svcMode {
					reasons = append(reasons, ServiceMismatchReason{
						Reason: ServiceMismatchReasonSwarmMode,
						Want:   svcMode,
						Got:    status.SwarmMode,
					})
				} else {
					switch svcMode {
					case swarmInternal.DeployModeReplicated, swarmInternal.DeployModeReplicatedJob:
						preserveReplicas := false

						if svcMode == swarmInternal.DeployModeReplicated && (selfSwarmService == "" || status.Name != selfSwarmService) {
							var err error

							preserveReplicas, err = swarmInternal.PreserveReplicasEnabled(svc.Labels)
							if err != nil {
								return nil, fmt.Errorf("service %s: %w", svcName, err)
							}
						}

						if want, matches := checkSwarmReplicas(svcMode, svc, status.Replicas); !preserveReplicas && !matches {
							reasons = append(reasons, ServiceMismatchReason{
								Reason: ServiceMismatchReasonReplicas,
								Want:   want,
								Got:    status.Replicas,
							})
						}
					}
				}
			}
		} else {
			autostartEnabled, err := serviceAutostartEnabled(svcName, svc)
			if err != nil {
				return nil, err
			}

			enforceReplicas := !allowStoppedForRestartPolicy(svc)

			switch {
			case !ok:
				if (!autostartEnabled || enforceReplicas) && !isScaledToZeroForMode(swarmInternal.DeployModeReplicated, svc) {
					reasons = append(reasons, ServiceMismatchReason{
						Reason: ServiceMismatchReasonNotDeployed,
					})
				}
			case enforceReplicas && (autostartEnabled || status.Replicas > 0) &&
				uint64(svc.GetScale()) != status.Replicas: //nolint:gosec
				reasons = append(reasons, ServiceMismatchReason{
					Reason: ServiceMismatchReasonReplicas,
					Want:   svc.GetScale(),
					Got:    status.Replicas,
				})
			// A stopped service still needs all of its containers. Extra containers are not
			// reported because one-off containers can share the service label.
			case !autostartEnabled && status.Replicas == 0 &&
				status.Containers < uint64(svc.GetScale()): //nolint:gosec
				reasons = append(reasons, ServiceMismatchReason{
					Reason: ServiceMismatchReasonContainers,
					Want:   svc.GetScale(),
					Got:    status.Containers,
				})
			}
		}

		if len(reasons) > 0 {
			mismatches = append(mismatches, ServiceMismatch{
				ServiceName: svcName,
				Reasons:     reasons,
			})
		}
	}

	deployedSet := set.New[string]()
	for name := range maps.Keys(deployed) {
		deployedSet.Add(string(name))
	}

	wantSet := set.New[string]()
	for name := range maps.Keys(services) {
		wantSet.Add(name)
	}

	for name := range deployedSet.Difference(wantSet) {
		if isEphemeralOneOffService(name, deployed[Service(name)], wantSet) {
			continue
		}

		mismatches = append(mismatches, ServiceMismatch{
			ServiceName: name,
			Reasons: []ServiceMismatchReason{
				{
					Reason: ServiceMismatchReasonUnnecessary,
				},
			},
		})
	}

	return mismatches, nil
}

func isEphemeralOneOffService(name string, status ServiceStatus, declaredServices set.Set[string]) bool {
	labels := status.Labels
	if labels == nil {
		labels = Labels{}
	}

	if raw, ok := labels[DocoCDJobLabels.JobEphemeral]; ok {
		isEphemeral, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err == nil {
			return isEphemeral
		}
	}

	mode := strings.TrimSpace(labels[DocoCDJobLabels.JobExecutionMode])
	if mode != string(JobExecutionModeOneOff) {
		return false
	}

	idx := strings.LastIndex(name, oneOffServiceNameSeparator)
	if idx <= 0 || idx+len(oneOffServiceNameSeparator) >= len(name) {
		return false
	}

	baseName := strings.TrimSpace(name[:idx])

	suffix := strings.TrimSpace(name[idx+len(oneOffServiceNameSeparator):])
	if baseName == "" || suffix == "" {
		return false
	}

	if _, err := strconv.ParseInt(suffix, 10, 64); err != nil {
		return false
	}

	return declaredServices.Contains(baseName)
}
