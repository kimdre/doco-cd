package reconciliation

import (
	"context"
	"log/slog"
	"slices"

	"github.com/kimdre/doco-cd/internal/config"
	deployConfig "github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/git"
	"github.com/kimdre/doco-cd/internal/lock"
)

// RecoveredStack is a stack that a previous doco-cd process deployed.
type RecoveredStack struct {
	Config *deployConfig.Config
	// Request describes the source the stack was deployed from.
	Request DeployRequest
	// Revision is the deployed revision. Reconciliation restores this revision only.
	Revision string
}

// RegisterRecovered creates reconciliation jobs for stacks that a previous process deployed.
// It returns the number of registered stacks. Later calls can add stacks to a job that is not active yet.
//
// The jobs do not watch the stacks before ActivateRecovered is called. Until then a deployment can
// replace a job, and it inherits the known revisions of the stacks that it defers.
// A repository that already has a job from a deployment is skipped, because that job has newer information.
func (m *Manager) RegisterRecovered(stacks []RecoveredStack) int {
	m.jobs.mu.Lock()
	defer m.jobs.mu.Unlock()

	if m.jobs.closed || m.jobs.deferredRecovery == nil {
		return 0
	}

	registered := 0

	for _, stack := range stacks {
		if stack.Config == nil || stack.Revision == "" || stack.Config.Destroy.Enabled {
			continue
		}

		key := stack.Request.key()
		if deferred, polled := m.jobs.deferredRecovery[key]; polled && !slices.ContainsFunc(deferred, func(dc *deployConfig.Config) bool {
			return sameStack(dc, stack.Config)
		}) {
			continue
		}

		j := m.jobs.jobs[key]
		if j == nil {
			info := stack.Request
			info.DeployConfigs = nil
			info.recoveryRevisions = nil
			j = newJob(m, info, nil)
			j.recovered = true
			j.carried = make(map[*deployConfig.Config]*DeployRequest)
			j.deployed = make(map[string]deployedStack)
			m.jobs.jobs[key] = j
		} else if !j.recovered {
			continue
		}

		stackKey := lock.StackKey(stack.Config.Context, stack.Config.Name)
		if _, known := j.deployed[stackKey]; known {
			continue
		}

		// Stacks from the same repository can have different deployed revisions.
		request := stack.Request
		request.DeployConfigs = nil
		request.recoveryRevisions = map[string]string{stackKey: stack.Revision}

		j.info.DeployConfigs = append(j.info.DeployConfigs, stack.Config)
		j.carried[stack.Config] = &request
		j.deployed[stackKey] = deployedStack{config: stack.Config, request: &request}
		registered++
	}

	return registered
}

// ActivateRecovered starts the recovered jobs that no deployment has replaced yet. It returns their number.
// Call it after the startup polls, so that they can deploy a new revision first. The scheduler must also have
// restored its holds. Otherwise a service that a scheduled job stopped on purpose is started again.
func (m *Manager) ActivateRecovered(ctx context.Context) int {
	m.jobs.mu.Lock()
	defer m.jobs.mu.Unlock()

	if m.jobs.closed || ctx.Err() != nil || m.jobs.deferredRecovery == nil {
		return 0
	}

	m.jobs.deferredRecovery = nil
	activated := 0

	for _, j := range m.jobs.jobs {
		if !j.recovered {
			continue
		}

		// A job without events only keeps the deployed revisions for later deployments.
		j.deployConfigGroupByEvent = m.recoveryGroupByEvent(j.info, j.info.DeployConfigs)
		if len(j.deployConfigGroupByEvent) == 0 {
			continue
		}

		j.info.Logger.Info("resuming reconciliation of deployed stacks", slog.Int("stacks", len(j.info.DeployConfigs)))
		m.startJobLocked(ctx, j)

		activated++
	}

	return activated
}

// startJobLocked runs j until it is closed. The caller must hold m.jobs.mu.
func (m *Manager) startJobLocked(ctx context.Context, j *job) {
	jobCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	j.cancel = cancel

	m.jobWG.Add(1)

	go func() {
		defer func() {
			if r := recover(); r != nil {
				j.info.Logger.Error("reconciliation job panicked", slog.Any("recover", r))
			}
		}()

		defer m.jobWG.Done()

		j.run(jobCtx)
	}()
}

// repositoryNames includes the original source labels of stacks deferred by a later deployment.
func (j *job) repositoryNames(configs []*deployConfig.Config) []string {
	if len(j.carried) == 0 {
		return []string{requestRepositoryName(j.info)}
	}

	var names []string

	add := func(name string) {
		if name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}

	for _, dc := range configs {
		request := j.requestFor(dc)
		add(requestRepositoryName(request))

		// A recovered stack is redeployed like a poll. The new labels can then differ from the name
		// that a webhook payload supplied, and the job must also see the events of the new containers.
		switch {
		case dc.RepositoryUrl != "":
			add(git.GetFullName(string(dc.RepositoryUrl)))
		case request.Repository.Source == config.SourceTypeOCI:
			add(request.Repository.Name)
		default:
			add(git.GetFullName(request.Repository.SourceUrl))
		}
	}

	return names
}
