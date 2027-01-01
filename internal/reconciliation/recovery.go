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
	// Confirmed is set if Revision is known to be the last deployed revision, see deployedStack.recovered.
	Confirmed bool
}

// BeginRecovery keeps all listeners inactive until ActivateRecovered. Call it once before accepting deployments.
func (m *Manager) BeginRecovery() {
	m.jobs.mu.Lock()
	defer m.jobs.mu.Unlock()

	m.jobs.recovering = true
}

// RegisterRecovered records deployed revisions until ActivateRecovered starts the listeners.
// If a poll has already run, only fill in missing revisions for stacks it deferred.
func (m *Manager) RegisterRecovered(stacks []RecoveredStack) int {
	m.jobs.mu.Lock()
	defer m.jobs.mu.Unlock()

	if m.jobs.closed || !m.jobs.recovering {
		return 0
	}

	registered := 0

	for _, stack := range stacks {
		if stack.Config == nil || stack.Revision == "" || stack.Config.Destroy.Enabled {
			continue
		}

		key := stack.Request.key()

		j := m.jobs.jobs[key]
		if j == nil {
			info := stack.Request
			info.DeployConfigs = nil
			info.recoveryRevisions = nil
			j = newJob(m, info, nil)
			j.recovered = true
			j.deployed = make(map[string]deployedStack)
			m.jobs.jobs[key] = j
		}

		stackKey := lock.StackKey(stack.Config.Context, stack.Config.Name)
		if _, known := j.deployed[stackKey]; known {
			continue
		}

		if !j.recovered {
			i := slices.IndexFunc(j.pinned, func(dc *deployConfig.Config) bool {
				return sameStack(dc, stack.Config)
			})
			if i < 0 {
				continue
			}

			j.pinned = slices.Delete(j.pinned, i, i+1)
		}

		// Stacks from the same repository can have different deployed revisions.
		request := stack.Request
		request.DeployConfigs = nil
		request.recoveryRevisions = map[string]string{stackKey: stack.Revision}

		if j.carried == nil {
			j.carried = make(map[*deployConfig.Config]*DeployRequest)
		}

		j.info.DeployConfigs = append(j.info.DeployConfigs, stack.Config)
		j.carried[stack.Config] = &request
		j.deployed[stackKey] = deployedStack{config: stack.Config, request: &request, recovered: !stack.Confirmed}
		registered++
	}

	return registered
}

// ActivateRecovered starts the latest job for each repository and returns the number started.
// The scheduler must have restored its holds before any job scans for missing services.
func (m *Manager) ActivateRecovered(ctx context.Context) int {
	m.jobs.mu.Lock()
	defer m.jobs.mu.Unlock()

	if m.jobs.closed || ctx.Err() != nil || !m.jobs.recovering {
		return 0
	}

	m.jobs.recovering = false
	activated := 0

	for key, j := range m.jobs.jobs {
		j.deployConfigGroupByEvent = m.recoveryGroupByEvent(j.info, j.info.DeployConfigs)
		if len(j.deployConfigGroupByEvent) == 0 {
			if !j.recovered && !m.hasPause(j.cleanupRequest()) {
				delete(m.jobs.jobs, key)
			}

			j.signalReady()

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

	if m.jobs.running == nil {
		m.jobs.running = make(map[*job]struct{})
	}

	m.jobs.running[j] = struct{}{}

	m.jobWG.Add(1)

	go func() {
		defer func() {
			if r := recover(); r != nil {
				j.info.Logger.Error("reconciliation job panicked", slog.Any("recover", r))
			}
		}()

		defer m.jobWG.Done()
		defer m.finishJob(j)

		j.run(jobCtx)
	}()
}

// finishJob releases the state that only the finished job needed.
func (m *Manager) finishJob(j *job) {
	m.jobs.mu.Lock()
	delete(m.jobs.running, j)
	m.jobs.mu.Unlock()

	m.releaseStackCompletions(j.info.key())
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
