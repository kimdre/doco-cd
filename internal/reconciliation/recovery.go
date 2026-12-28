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
	groups := make(map[string][]RecoveredStack)

	var keys []string

	for _, stack := range stacks {
		if stack.Config == nil || stack.Revision == "" || stack.Config.Destroy.Enabled {
			continue
		}

		key := stack.Request.key()
		if _, ok := groups[key]; !ok {
			keys = append(keys, key)
		}

		groups[key] = append(groups[key], stack)
	}

	registered := 0

	for _, key := range keys {
		registered += m.registerRecoveredJob(key, groups[key])
	}

	return registered
}

// registerRecoveredJob creates or extends the inactive job for key. It returns the number of added stacks.
func (m *Manager) registerRecoveredJob(key string, stacks []RecoveredStack) int {
	m.jobs.mu.Lock()
	defer m.jobs.mu.Unlock()

	if m.jobs.closed {
		return 0
	}

	var known []RecoveredStack

	if existing := m.jobs.jobs[key]; existing != nil {
		if !existing.recovered || existing.cancel != nil {
			return 0
		}

		known = existing.recoveredStacks()
	}

	merged := slices.Clone(known)

	for _, stack := range stacks {
		stackKey := lock.StackKey(stack.Config.Context, stack.Config.Name)
		if !slices.ContainsFunc(merged, func(other RecoveredStack) bool {
			return lock.StackKey(other.Config.Context, other.Config.Name) == stackKey
		}) {
			merged = append(merged, stack)
		}
	}

	added := len(merged) - len(known)
	if added > 0 {
		m.jobs.jobs[key] = newRecoveredJob(m, merged)
	}

	return added
}

// recoveredStacks returns the stacks that a recovered job was created from.
func (j *job) recoveredStacks() []RecoveredStack {
	stacks := make([]RecoveredStack, 0, len(j.info.DeployConfigs))

	for _, dc := range j.info.DeployConfigs {
		request := j.requestFor(dc)

		stacks = append(stacks, RecoveredStack{
			Config:   dc,
			Request:  request,
			Revision: request.recoveryRevisions[lock.StackKey(dc.Context, dc.Name)],
		})
	}

	return stacks
}

// newRecoveredJob returns a job for stacks of the same repository and config target. The stacks can have
// different revisions, so each stack keeps its own request.
func newRecoveredJob(manager *Manager, stacks []RecoveredStack) *job {
	info := stacks[0].Request
	info.DeployConfigs = make([]*deployConfig.Config, 0, len(stacks))
	info.recoveryRevisions = nil

	carried := make(map[*deployConfig.Config]*DeployRequest, len(stacks))
	deployed := make(map[string]deployedStack, len(stacks))

	for _, stack := range stacks {
		key := lock.StackKey(stack.Config.Context, stack.Config.Name)

		request := stack.Request
		request.DeployConfigs = nil
		request.recoveryRevisions = map[string]string{key: stack.Revision}

		info.DeployConfigs = append(info.DeployConfigs, stack.Config)
		carried[stack.Config] = &request
		deployed[key] = deployedStack{config: stack.Config, request: &request}
	}

	j := newJob(manager, info, manager.recoveryGroupByEvent(info, info.DeployConfigs))
	j.recovered = true
	j.carried = carried
	j.deployed = deployed

	return j
}

// ActivateRecovered starts the recovered jobs that no deployment has replaced yet. It returns their number.
// Call it after the startup polls, so that they can deploy a new revision first. The scheduler must also have
// restored its holds. Otherwise a service that a scheduled job stopped on purpose is started again.
func (m *Manager) ActivateRecovered(ctx context.Context) int {
	m.jobs.mu.Lock()
	defer m.jobs.mu.Unlock()

	if m.jobs.closed || ctx.Err() != nil {
		return 0
	}

	activated := 0

	for _, j := range m.jobs.jobs {
		// A job without events only keeps the deployed revisions for later deployments.
		if !j.recovered || j.cancel != nil || j.isClosed() || len(j.deployConfigGroupByEvent) == 0 {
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

// repositoryNames returns the values of the source name label on the job's stacks.
// Deployments with a repository_url have the name of that repository, so a recovered job can have several names.
func (j *job) repositoryNames() []string {
	if !j.recovered {
		return []string{requestRepositoryName(j.info)}
	}

	var names []string

	add := func(name string) {
		if name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}

	for _, dc := range j.info.DeployConfigs {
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
