package docker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	swarmTypes "github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/common/lifecycle"
	"github.com/kimdre/doco-cd/internal/common/types/set"
	"github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/docker/swarm"
)

// waitForRunningJobs checks if there are any running scheduled jobs that are configured to be waited for before deployment,
// and waits until they are finished or the timeout is reached.
func waitForRunningJobs(
	ctx context.Context,
	dockerCli command.Cli,
	deployConfig *deploy.Config,
	project *types.Project,
	log *slog.Logger,
	swarmMode bool,
) error {
	jobServices, err := getScheduledJobServicesToWait(project, deployConfig.WaitRunningJobs)
	if err != nil {
		return err
	}

	if len(jobServices) == 0 {
		return nil
	}

	timeout := deployConfig.Timeout.Duration()
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	deadline := time.Now().Add(timeout)

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	lastWaitLogAt := time.Time{}

	for {
		running, err := getRunningScheduledJobServices(ctx, dockerCli, deployConfig.Name, jobServices, swarmMode)
		if err != nil {
			return fmt.Errorf("failed to inspect running scheduled jobs: %w", err)
		}

		if len(running) == 0 {
			return nil
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s waiting for running scheduled jobs to finish: %s", timeout, strings.Join(running, ", "))
		}

		now := time.Now()
		if lastWaitLogAt.IsZero() || now.Sub(lastWaitLogAt) >= 5*time.Second {
			log.Info("waiting for running scheduled jobs to finish before deployment",
				slog.Any("jobs", running),
			)

			lastWaitLogAt = now
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func getScheduledJobServicesToWait(project *types.Project, defaultWait bool) (set.Set[string], error) {
	ret := set.New[string]()

	if project == nil {
		return ret, nil
	}

	for _, svc := range project.Services {
		enabledRaw, ok := svc.Labels[DocoCDJobLabels.JobEnabled]
		if !ok {
			continue
		}

		enabled, err := strconv.ParseBool(strings.TrimSpace(enabledRaw))
		if err != nil || !enabled {
			continue
		}

		waitForService := defaultWait

		if waitRaw, waitLabelSet := svc.Labels[DocoCDJobLabels.JobWaitRunning]; waitLabelSet {
			waitForService, err = strconv.ParseBool(strings.TrimSpace(waitRaw))
			if err != nil {
				return nil, fmt.Errorf("invalid %s label value %q on service %s", DocoCDJobLabels.JobWaitRunning, waitRaw, svc.Name)
			}
		}

		if !waitForService {
			continue
		}

		ret.Add(svc.Name)
	}

	return ret, nil
}

func getRunningScheduledJobServices(
	ctx context.Context,
	dockerCli command.Cli,
	stackName string,
	configuredJobServices set.Set[string],
	swarmMode bool,
) ([]string, error) {
	runningSet := set.New[string]()

	if swarmMode {
		services, err := swarm.GetStackServices(ctx, dockerCli.Client(), stackName)
		if err != nil {
			return nil, err
		}

		for _, svc := range services {
			if svc.Spec.TaskTemplate.ContainerSpec == nil {
				continue
			}

			serviceName := strings.TrimSpace(svc.Spec.TaskTemplate.ContainerSpec.Labels[api.ServiceLabel])
			if serviceName == "" || !configuredJobServices.Contains(serviceName) {
				continue
			}

			tasks, taskErr := dockerCli.Client().TaskList(ctx, client.TaskListOptions{
				Filters: make(client.Filters).Add("service", svc.ID),
			})
			if taskErr != nil {
				return nil, taskErr
			}

			for _, task := range tasks.Items {
				if task.DesiredState == swarmTypes.TaskStateRunning && task.Status.State == swarmTypes.TaskStateRunning {
					runningSet.Add(serviceName)
					break
				}
			}
		}
	} else {
		containers, err := GetLabeledContainers(ctx, dockerCli.Client(), api.ProjectLabel, stackName, true)
		if err != nil {
			return nil, err
		}

		for _, cont := range containers {
			serviceName := strings.TrimSpace(cont.Labels[api.ServiceLabel])
			if serviceName == "" || !configuredJobServices.Contains(serviceName) {
				continue
			}

			if cont.State == "running" {
				runningSet.Add(serviceName)
			}
		}
	}

	running := set.SortedSlice(runningSet)

	return running, nil
}

func getAutostartDisabledServices(project *types.Project) (set.Set[string], error) {
	disabled := set.New[string]()
	if project == nil {
		return disabled, nil
	}

	for serviceName, svc := range project.Services {
		enabled, err := serviceAutostartEnabled(serviceName, svc)
		if err != nil {
			return nil, err
		}

		if !enabled {
			disabled.Add(serviceName)
		}
	}

	return disabled, nil
}

// serviceAutostartEnabled checks if a service has the autostart label set to false.
func serviceAutostartEnabled(serviceName string, svc types.ServiceConfig) (bool, error) {
	raw, ok := getServiceSchedulerLabels(svc)[DocoCDLabels.Deployment.Autostart]
	if !ok {
		return true, nil
	}

	enabled, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return false, fmt.Errorf("service %s: invalid %s label value %q",
			serviceName, DocoCDLabels.Deployment.Autostart, raw)
	}

	return enabled, nil
}

func getRunningServices(containers []api.ContainerSummary) set.Set[string] {
	running := set.New[string]()

	for _, cont := range containers {
		if !isAuxiliaryContainer(cont.Labels) && strings.EqualFold(strings.TrimSpace(string(cont.State)), "running") {
			if serviceName := strings.TrimSpace(cont.Labels[api.ServiceLabel]); serviceName != "" {
				running.Add(serviceName)
			}
		}
	}

	return running
}

func getStartServicesForDeploy(project *types.Project, autostartDisabledServices, runningServices set.Set[string]) ([]string, error) {
	startServices := make([]string, 0, len(project.Services))

	for serviceName, svc := range project.Services {
		labels := getServiceSchedulerLabels(svc)
		_, hasScheduleLabel := labels[docoCDJobLabelNames.JobEnabled]

		_, enabled, err := ParseJobScheduleLabels(labels)
		if err != nil {
			return nil, fmt.Errorf("service %s: %w", serviceName, err)
		}

		if enabled || hasScheduleLabel {
			continue
		}

		if svc.GetScale() == 0 {
			continue
		}

		if autostartDisabledServices.Contains(serviceName) && !runningServices.Contains(serviceName) {
			continue
		}

		startServices = append(startServices, serviceName)
	}

	return startServices, nil
}

// getOneShotServices returns services that are expected to complete successfully instead of remaining running.
func getOneShotServices(project *types.Project) (set.Set[string], error) {
	oneShot := set.New[string]()

	if project == nil {
		return oneShot, nil
	}

	for serviceName, svc := range project.Services {
		labels := getServiceSchedulerLabels(svc)
		if raw, ok := labels[DocoCDLabels.Deployment.OneShot]; ok {
			enabled, err := strconv.ParseBool(strings.TrimSpace(raw))
			if err != nil {
				return nil, fmt.Errorf("service %s: invalid %s value %q: %w",
					serviceName, DocoCDLabels.Deployment.OneShot, raw, err)
			}

			if enabled {
				oneShot.Add(serviceName)
			}
		}

		for depName, dep := range svc.DependsOn {
			if strings.TrimSpace(dep.Condition) == types.ServiceConditionCompletedSuccessfully {
				oneShot.Add(depName)
			}
		}
	}

	for serviceName := range oneShot {
		svc, ok := project.Services[serviceName]
		if !ok {
			continue
		}

		switch strings.ToLower(strings.TrimSpace(svc.Restart)) {
		case types.RestartPolicyAlways, types.RestartPolicyUnlessStopped:
			return nil, fmt.Errorf("service %s: effective restart policy %q is incompatible with %s; use no or on-failure for restart, or none or on-failure for deploy.restart_policy.condition",
				serviceName, svc.Restart, DocoCDLabels.Deployment.OneShot)
		}
	}

	return oneShot, nil
}

// addOneShotServiceLabels adds the one-shot label to services that are expected to complete successfully instead of remaining running.
func addOneShotServiceLabels(project *types.Project, oneShotServices set.Set[string]) {
	for serviceName, svc := range project.Services {
		if !oneShotServices.Contains(serviceName) &&
			(svc.Name == "" || !oneShotServices.Contains(svc.Name)) {
			continue
		}

		if svc.CustomLabels == nil {
			svc.CustomLabels = make(types.Labels)
		}

		svc.CustomLabels[DocoCDLabels.Deployment.OneShot] = strconv.FormatBool(true)
		project.Services[serviceName] = svc
	}
}

func getJobServices(project *types.Project) (set.Set[string], error) {
	jobServices := set.New[string]()

	if project == nil {
		return jobServices, nil
	}

	for serviceName, svc := range project.Services {
		labels := getServiceSchedulerLabels(svc)

		_, enabled, err := ParseJobScheduleLabels(labels)
		if err != nil {
			return nil, fmt.Errorf("service %s: %w", serviceName, err)
		}

		if !enabled {
			continue
		}

		if svc.Name != "" {
			jobServices.Add(svc.Name)
		} else {
			jobServices.Add(serviceName)
		}
	}

	return jobServices, nil
}

func getNonJobServices(startServices []string, jobServices set.Set[string]) set.Set[string] {
	nonJobServices := set.New[string]()

	for _, serviceName := range startServices {
		if jobServices.Contains(serviceName) {
			continue
		}

		nonJobServices.Add(serviceName)
	}

	return nonJobServices
}

// projectForStart returns a copy containing only services that may start during deployment.
// Docker Compose's Start ignores StartOptions.Services and starts every service in the project.
func projectForStart(project *types.Project, jobServices, stoppedAutostartServices set.Set[string]) (*types.Project, error) {
	nonJobServiceNames := make([]string, 0, len(project.Services))

	for serviceName, svc := range project.Services {
		if jobServices.Contains(serviceName) || (svc.Name != "" && jobServices.Contains(svc.Name)) ||
			stoppedAutostartServices.Contains(serviceName) ||
			(svc.Name != "" && stoppedAutostartServices.Contains(svc.Name)) {
			continue
		}

		nonJobServiceNames = append(nonJobServiceNames, serviceName)
	}

	// WithSelectedServices treats an empty selection as "all services", which
	// would re-include job services. Return an explicit empty-service project
	// instead so nothing is started.
	if len(nonJobServiceNames) == 0 {
		emptyProject := *project
		emptyProject.Services = types.Services{}

		return &emptyProject, nil
	}

	// IgnoreDependencies keeps the selection to exactly the non-job services and
	// strips any depends_on edges pointing at excluded (job) services, so a job
	// service is never pulled back in as a dependency.
	startProject, err := project.WithSelectedServices(nonJobServiceNames, types.IgnoreDependencies)
	if err != nil {
		return nil, fmt.Errorf("failed to select services to start: %w", err)
	}

	return startProject, nil
}

type serviceStartStatus struct {
	terminal       string
	seen           int
	completed      int
	failedExitCode int
	running        bool
	unhealthy      bool
	dead           bool
	failedExit     bool
}

func assessStartedServiceStates(containers []api.ContainerSummary, targetServices, oneShotServices set.Set[string]) (bool, []string, error) {
	statusByService := make(map[string]serviceStartStatus, targetServices.Len())
	for svc := range targetServices {
		statusByService[svc] = serviceStartStatus{}
	}

	for _, cont := range containers {
		serviceName := strings.TrimSpace(cont.Labels[api.ServiceLabel])
		if serviceName == "" || !targetServices.Contains(serviceName) || isAuxiliaryContainer(cont.Labels) {
			continue
		}

		status := statusByService[serviceName]
		status.seen++

		state := strings.ToLower(strings.TrimSpace(string(cont.State)))
		health := strings.ToLower(strings.TrimSpace(string(cont.Health)))

		switch state {
		case "running":
			if oneShotServices.Contains(serviceName) {
				break
			}

			switch health {
			case "", "healthy":
				status.running = true
			case "unhealthy":
				status.unhealthy = true
			}
		case "exited":
			status.terminal = state
			if oneShotServices.Contains(serviceName) {
				if cont.ExitCode == 0 {
					status.completed++
				} else if !status.failedExit {
					status.failedExit = true
					status.failedExitCode = cont.ExitCode
				}
			}
		case "restarting":
			if !oneShotServices.Contains(serviceName) {
				status.terminal = state
			}
		case "dead":
			if oneShotServices.Contains(serviceName) {
				status.dead = true
			} else {
				status.terminal = state
			}
		}

		statusByService[serviceName] = status
	}

	waiting := make([]string, 0, len(statusByService))

	var (
		stateErr       error
		oneShotErr     error
		oneShotFailed  string
		failedServices []string
		oneShotPending bool
	)

	for _, serviceName := range set.SortedSlice(targetServices) {
		status := statusByService[serviceName]

		if oneShotServices.Contains(serviceName) {
			if status.failedExit {
				if oneShotErr == nil {
					oneShotErr = &oneShotExitError{service: serviceName, code: status.failedExitCode}
					oneShotFailed = serviceName
				}

				continue
			}

			if status.dead {
				if oneShotErr == nil {
					oneShotErr = fmt.Errorf("one-shot service %s has a dead container", serviceName)
					oneShotFailed = serviceName
				}

				continue
			}

			if status.seen == 0 || status.completed != status.seen {
				waiting = append(waiting, serviceName)
				oneShotPending = true
			}

			continue
		}

		if status.unhealthy {
			if stateErr == nil {
				stateErr = fmt.Errorf("service %s is unhealthy", serviceName)
			}

			failedServices = append(failedServices, serviceName)

			continue
		}

		if status.terminal != "" && !status.running {
			if stateErr == nil {
				stateErr = fmt.Errorf("service %s has a container in state %s", serviceName, status.terminal)
			}

			failedServices = append(failedServices, serviceName)

			continue
		}

		if !status.running {
			waiting = append(waiting, serviceName)
		}
	}

	if oneShotErr != nil {
		return false, []string{oneShotFailed}, oneShotErr
	}

	if stateErr != nil {
		// Incomplete one-shot work still needs conservative retry recovery.
		if !oneShotPending && !hasUnstartableContainer(containers, failedServices) {
			stateErr = &ServiceReadinessError{Services: failedServices, Cause: stateErr}
		}

		return false, failedServices, stateErr
	}

	return len(waiting) == 0, waiting, nil
}

// hasUnstartableContainer reports whether one of the services has a dead or paused container.
// Compose convergence tries to start these containers and Docker rejects the start,
// so a retry must recreate them.
func hasUnstartableContainer(containers []api.ContainerSummary, services []string) bool {
	for _, cont := range containers {
		if isAuxiliaryContainer(cont.Labels) || !slices.Contains(services, strings.TrimSpace(cont.Labels[api.ServiceLabel])) {
			continue
		}

		switch strings.ToLower(strings.TrimSpace(string(cont.State))) {
		case "dead", "paused":
			return true
		}
	}

	return false
}

// startReadyStableSamples is how many consecutive ready samples (1s apart)
// services must hold before start counts as successful. A service that
// crashes moments after start spends most of each crash cycle in a short
// "running" window - one lucky sample used to mark the deploy successful,
// and every following poll redeployed the crashed container as drift.
const startReadyStableSamples = 3

const oneShotFailureStableSamples = 2

type oneShotExitError struct {
	service string
	code    int
}

func (e *oneShotExitError) Error() string {
	return fmt.Sprintf("one-shot service %s exited with code %d", e.service, e.code)
}

// ServiceReadinessError reports a post-start failure of only long-running services.
// A retry can converge the project without forcing container recreation.
type ServiceReadinessError struct {
	Services []string
	Cause    error
}

func (e *ServiceReadinessError) Error() string {
	if e.Cause == nil {
		return "services are not ready: " + strings.Join(e.Services, ", ")
	}

	return e.Cause.Error()
}

func (e *ServiceReadinessError) Unwrap() error {
	return e.Cause
}

// ReadinessFailureServices returns an independent copy of the services in a readiness-only failure.
func ReadinessFailureServices(err error) []string {
	if readinessErr, ok := errors.AsType[*ServiceReadinessError](err); ok {
		return slices.Clone(readinessErr.Services)
	}

	return nil
}

// projectContainerLister abstracts container listing so the wait loop can be
// tested without a Docker daemon.
type projectContainerLister func(ctx context.Context) ([]api.ContainerSummary, error)

func waitForStartedServices(ctx context.Context, dockerCli command.Cli, projectName string,
	startServices []string, jobServices, oneShotServices set.Set[string], timeout time.Duration,
) error {
	listContainers := func(ctx context.Context) ([]api.ContainerSummary, error) {
		return GetProjectContainers(ctx, dockerCli, projectName)
	}

	return waitForStartedServicesWith(ctx, dockerCli.Client(), listContainers, startServices, jobServices, oneShotServices, timeout)
}

func waitForStartedServicesWith(ctx context.Context, cli client.ContainerAPIClient, listContainers projectContainerLister,
	startServices []string, jobServices, oneShotServices set.Set[string], timeout time.Duration,
) error {
	nonJobServices := getNonJobServices(startServices, jobServices)
	if nonJobServices.IsEmpty() {
		return nil
	}

	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	deadline := time.Now().Add(timeout)

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	readyStreak := 0
	oneShotFailureStreak := 0
	lastOneShotFailure := ""

	for {
		containers, err := listContainers(ctx)
		if err != nil {
			return fmt.Errorf("failed to inspect project containers: %w", err)
		}

		ready, waiting, stateErr := assessStartedServiceStates(containers, nonJobServices, oneShotServices)
		switch {
		case stateErr != nil:
			readyStreak = 0

			if _, ok := errors.AsType[*oneShotExitError](stateErr); ok {
				if stateErr.Error() == lastOneShotFailure {
					oneShotFailureStreak++
				} else {
					lastOneShotFailure = stateErr.Error()
					oneShotFailureStreak = 1
				}

				if oneShotFailureStreak < oneShotFailureStableSamples && !time.Now().After(deadline) {
					break
				}
			}

			return describeStartFailure(ctx, cli, stateErr, containers, waiting, oneShotServices)
		case ready:
			oneShotFailureStreak = 0
			lastOneShotFailure = ""

			readyStreak++
			if readyStreak >= startReadyStableSamples {
				return nil
			}
		default:
			readyStreak = 0
			oneShotFailureStreak = 0
			lastOneShotFailure = ""

			if time.Now().After(deadline) {
				timeoutErr := fmt.Errorf("timed out after %s waiting for services to become ready: %s",
					timeout, strings.Join(waiting, ", "))

				// One-shot timeouts and unstartable containers need more than convergence.
				if !slices.ContainsFunc(waiting, oneShotServices.Contains) && !hasUnstartableContainer(containers, waiting) {
					timeoutErr = &ServiceReadinessError{Services: waiting, Cause: timeoutErr}
				}

				return describeStartFailure(ctx, cli, lifecycle.MarkTimedOut(timeoutErr), containers, waiting, oneShotServices)
			}
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// ContainerDiagnostic contains only fields safe to expose in deployment reports.
type ContainerDiagnostic struct {
	Service               string `json:"service"`
	Container             string `json:"container"`
	State                 string `json:"state"`
	Health                string `json:"health,omitempty"`
	ExitCode              *int   `json:"exit_code,omitempty"`
	OOMKilled             *bool  `json:"oom_killed,omitempty"`
	RestartCount          *int   `json:"restart_count,omitempty"`
	MemoryLimitBytes      int64  `json:"memory_limit_bytes,omitempty"`
	InspectionUnavailable bool   `json:"inspection_unavailable,omitempty"`
}

// ContainerStartError preserves the underlying readiness or timeout error.
type ContainerStartError struct {
	Cause       error
	Diagnostics []ContainerDiagnostic
}

func (e *ContainerStartError) Error() string { return e.Cause.Error() }
func (e *ContainerStartError) Unwrap() error { return e.Cause }

// Inspect only after failure. Keep the original error for retry and timeout handling.
func describeStartFailure(ctx context.Context, cli client.ContainerAPIClient, cause error, containers []api.ContainerSummary,
	services []string, oneShot set.Set[string],
) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	var details []ContainerDiagnostic

	for _, c := range containers {
		if len(details) == 3 || ctx.Err() != nil {
			break
		}

		service := strings.TrimSpace(c.Labels[api.ServiceLabel])
		if c.ID == "" || !slices.Contains(services, service) || isAuxiliaryContainer(c.Labels) {
			continue
		}

		if oneShot.Contains(service) {
			if c.State == "exited" && c.ExitCode == 0 {
				continue
			}
		} else if c.State == "running" && (c.Health == "" || c.Health == "healthy") {
			continue
		}

		name := strings.TrimPrefix(c.Name, "/")
		if name == "" {
			name = c.ID
		}

		detail := ContainerDiagnostic{Service: service, Container: name, State: string(c.State), Health: string(c.Health)}

		if c.State == "exited" || c.State == "dead" {
			detail.ExitCode = new(c.ExitCode)
		}

		result, err := cli.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
		if err != nil {
			detail.InspectionUnavailable = true
			details = append(details, detail)

			continue
		}

		inspected := result.Container
		if state := inspected.State; state != nil && state.Status == c.State {
			if c.State == "restarting" {
				detail.ExitCode = new(state.ExitCode)
			}

			detail.OOMKilled = new(state.OOMKilled)
		}

		detail.RestartCount = new(inspected.RestartCount)
		if host := inspected.HostConfig; host != nil && host.Memory > 0 {
			detail.MemoryLimitBytes = host.Memory
		}

		details = append(details, detail)
	}

	if len(details) == 0 {
		return cause
	}

	return &ContainerStartError{Cause: cause, Diagnostics: details}
}

// isSwarmScheduledJobService reports whether a service is a scheduled job in Swarm mode.
// Swarm reads only Compose service labels, so custom labels are ignored here.
func isSwarmScheduledJobService(svc types.ServiceConfig) bool {
	return isTrueLabel(svc.Labels[DocoCDJobLabels.JobEnabled])
}

func getServiceSchedulerLabels(svc types.ServiceConfig) map[string]string {
	if len(svc.CustomLabels) == 0 {
		return svc.Labels
	}

	labels := make(map[string]string, len(svc.Labels))
	maps.Copy(labels, svc.Labels)

	maps.Copy(labels, svc.CustomLabels)

	return labels
}
