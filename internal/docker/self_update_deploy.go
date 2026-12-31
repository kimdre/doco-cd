package docker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strconv"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/containerd/errdefs"
	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/google/uuid"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/commitstatus"
	"github.com/kimdre/doco-cd/internal/common/lifecycle"
	"github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/selfupdate"
)

// SelfApplierLabel marks a throwaway applier container with its journal ID.
const SelfApplierLabel = "cd.doco.self.applier"

// SelfStackLabel names the stack an applier container is updating.
const SelfStackLabel = "cd.doco.self.stack"

// selfUpdatePlan is how deployCompose continues once a project contains this
// instance.
type selfUpdatePlan struct {
	// Services is the forced-service list without the self service.
	Services []string
	// Step performs the handover after the rest of the project deployed.
	Step func() error
	// DeferToApplier means the whole project must deploy in the applier
	// because its networks change underneath this instance.
	DeferToApplier bool
}

// selfHealthTimeout is how long the successor may take to become healthy. The
// applier's freshly loaded deploy config takes precedence over the journal.
func selfHealthTimeout(record selfupdate.Record, deployConfig *deploy.Config) time.Duration {
	if deployConfig != nil && deployConfig.Timeout > 0 {
		return selfupdate.HealthTimeout(deployConfig.Timeout.Seconds())
	}

	return record.Deploy.HealthTimeout()
}

// guardSelfUpdate refuses a deploy of the stack that contains this instance
// when self-update cannot run. An unchanged service still has to pass it:
// turning self-update off refuses the whole stack deploy.
func guardSelfUpdate(project *types.Project, target *selfTarget, self *SelfDeployInput) error {
	opts := SelfUpdateConfig()

	if !opts.Enabled {
		return fmt.Errorf(
			"%w: stack %q contains this doco-cd instance (service %q); set SELF_UPDATE_ENABLED=true to let it update itself",
			selfupdate.ErrDisabled, project.Name, target.Service)
	}

	if opts.Store == nil {
		return fmt.Errorf("%w: no self-update journal is configured", selfupdate.ErrUnsupported)
	}

	// One handover at a time. A record that is still being converged means the
	// stack has two containers, and a second attempt would race the first.
	active, err := opts.Store.Active()
	if err != nil {
		return err
	}

	if active == nil {
		return nil
	}

	// The successor finishes the handover's check. Close only the check this run opened.
	self.stopPhaseReports()

	if !legacyCommitStatusShared(self, active) {
		self.concludeOwnStatus()
	}

	// Not a failure: the handover this instance is part of is still being
	// converged. Reporting it as one would record a failed deploy and make
	// the next poll force-recreate the stack.
	selfUpdateLogger(self).Info("self-update: a handover is still in progress, skipping this attempt",
		slog.String("id", active.ID),
		slog.String("state", string(active.State)),
	)

	return selfupdate.ErrHandover
}

// legacyCommitStatusShared reports whether this run posts to the handover's
// legacy commit status. Closing that status would replace the pending result.
func legacyCommitStatusShared(self *SelfDeployInput, active *selfupdate.Record) bool {
	if self == nil || self.CommitStatus == nil || active.Source.CommitStatus == nil {
		return false
	}

	own := self.CommitStatus
	theirs := active.Source.CommitStatus

	if own.CommitSHA == "" || own.CommitSHA != theirs.CommitSHA || own.Context != theirs.Context {
		return false
	}

	return own.Target == nil || own.Target.Backend != commitstatus.BackendChecks
}

func selfUpdateLogger(self *SelfDeployInput) *slog.Logger {
	if self != nil && self.Log != nil {
		return self.Log
	}

	return slog.Default()
}

// planSelfHandover returns a handover plan, or a skipped plan when the running
// doco-cd service is unchanged. A skipped plan leaves the service in the project.
func planSelfHandover(
	ctx context.Context,
	dockerCli command.Cli,
	project *types.Project,
	deployConfig *deploy.Config,
	target *selfTarget,
	recreateMode string,
	services []string,
	self *SelfDeployInput,
	opts composeDeployOptions,
) (selfUpdatePlan, bool, error) {
	if err := guardSelfUpdate(project, target, self); err != nil {
		return selfUpdatePlan{}, false, err
	}

	if err := pinUnchangedComposeServices(ctx, dockerCli.Client(), project, opts.ArtifactRoot, recreateMode, services, opts.logger()); err != nil {
		opts.logger().Warn("failed to keep unchanged services on their current artifact", slog.Any("error", err))
	}

	skip, err := selfServiceUnchanged(ctx, dockerCli.Client(), project, target, recreateMode, services)
	if err != nil {
		return selfUpdatePlan{}, false, err
	}

	if skip {
		if err = refuseSkippedSelfUpdate(ctx, dockerCli, project, target, self); err != nil {
			return selfUpdatePlan{}, false, err
		}

		return selfUpdatePlan{}, true, nil
	}

	plan, err := prepareSelfUpdate(ctx, dockerCli, project, deployConfig, target, services, self)

	return plan, false, err
}

// recheckSelfSkip repeats the unchanged check after images are pulled.
// The digest compared before the pull can change once the image exists.
func recheckSelfSkip(
	ctx context.Context,
	dockerCli command.Cli,
	project *types.Project,
	deployConfig *deploy.Config,
	kept *selfTarget,
	recreateMode string,
	services []string,
	self *SelfDeployInput,
	plan selfUpdatePlan,
	pendingSkip bool,
) (selfUpdatePlan, error) {
	if !pendingSkip {
		return plan, nil
	}

	stillSkip, err := selfServiceUnchanged(ctx, dockerCli.Client(), project, kept, recreateMode, services)
	if err != nil {
		return selfUpdatePlan{}, err
	}

	if stillSkip {
		svc := project.Services[kept.Service]
		// A confirmed skip sets pull_policy to missing so Create does not pull a newer digest.
		svc.PullPolicy = types.PullPolicyMissing
		project.Services[kept.Service] = svc

		selfUpdateLogger(self).Info(
			"self-update: self service configuration is unchanged",
			slog.String("service", kept.Service),
			slog.String("stack", kept.Project),
		)

		return plan, nil
	}

	plan, err = prepareSelfUpdate(ctx, dockerCli, project, deployConfig, kept, services, self)
	if err != nil {
		return selfUpdatePlan{}, err
	}

	if plan.DeferToApplier {
		return plan, plan.Step()
	}

	return plan, nil
}

// refuseSkippedSelfUpdate runs the handover refusals that do not need a successor.
// A skip that later becomes a handover must already have failed these, before pull.
func refuseSkippedSelfUpdate(
	ctx context.Context,
	dockerCli command.Cli,
	project *types.Project,
	target *selfTarget,
	self *SelfDeployInput,
) error {
	if err := validatePredecessorRestartPolicy(ctx, dockerCli.Client(), SelfUpdateConfig().Identity.ContainerID); err != nil {
		return err
	}

	sourceType := ""
	if self != nil {
		sourceType = self.SourceType
	}

	_, _, err := selfupdate.Select(project.Services[target.Service], sourceType, target.Context, SelfUpdateConfig().Strategy, selfupdate.Constraints{})
	if err != nil {
		return err
	}

	return validateSelfUpdateVolumes(ctx, dockerCli.Client(), project)
}

// applySelfPlan removes the self service from the project Compose creates when
// a handover will recreate it. An unchanged service stays in that create.
func applySelfPlan(project *types.Project, services []string, selfService string, plan selfUpdatePlan) (*types.Project, []string) {
	if plan.Step == nil {
		return project, services
	}

	return project.WithServicesDisabled(selfService), plan.Services
}

// prepareSelfUpdate splits a project that contains this instance into the part
// that deploys normally and a closure that performs the handover afterwards.
func prepareSelfUpdate(
	ctx context.Context,
	dockerCli command.Cli,
	project *types.Project,
	deployConfig *deploy.Config,
	target *selfTarget,
	services []string,
	self *SelfDeployInput,
) (selfUpdatePlan, error) {
	if err := guardSelfUpdate(project, target, self); err != nil {
		return selfUpdatePlan{}, err
	}

	opts := SelfUpdateConfig()

	log := selfUpdateLogger(self)

	if err := validatePredecessorRestartPolicy(ctx, dockerCli.Client(), opts.Identity.ContainerID); err != nil {
		return selfUpdatePlan{}, err
	}

	sourceType := ""
	if self != nil {
		sourceType = self.SourceType
	}

	strategy, drift, err := selectSelfStrategy(ctx, dockerCli, project, target, sourceType, log)
	if err != nil {
		return selfUpdatePlan{}, err
	}

	if err := validateSelfUpdateVolumes(ctx, dockerCli.Client(), project); err != nil {
		return selfUpdatePlan{}, err
	}

	reduced := make([]string, 0, len(services))

	for _, name := range services {
		if name != target.Service {
			reduced = append(reduced, name)
		}
	}

	return selfUpdatePlan{
		Services: reduced,
		Step: func() error {
			return runSelfUpdate(ctx, dockerCli, project, deployConfig, target, strategy, drift, self, log)
		},
		DeferToApplier: drift,
	}, nil
}

// runSelfUpdate performs the handover for the self service.
func runSelfUpdate(
	ctx context.Context,
	dockerCli command.Cli,
	project *types.Project,
	deployConfig *deploy.Config,
	target *selfTarget,
	strategy selfupdate.Strategy,
	drift bool,
	self *SelfDeployInput,
	log *slog.Logger,
) error {
	// The successor reports the final commit status from the journal, so no
	// phase may be published after it could have started.
	self.stopPhaseReports()

	opts := SelfUpdateConfig()
	apiClient := dockerCli.Client()

	predecessor, err := apiClient.ContainerInspect(ctx, opts.Identity.ContainerID, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("inspect own container: %w", err)
	}

	record := &selfupdate.Record{
		ID:       uuid.NewString(),
		State:    selfupdate.StateStaged,
		Strategy: strategy,
		Stack:    target.Project,
		Context:  target.Context,
		Service:  target.Service,
		Predecessor: selfupdate.ContainerRef{
			ID:     opts.Identity.ContainerID,
			Name:   opts.Identity.ContainerName,
			Number: opts.Identity.Number,
		},
		Source: selfSourceInfo(self),
		Deploy: selfupdate.DeployInfo{
			TimeoutSeconds: deployConfig.Timeout.Seconds(),
			RecreateMode:   api.RecreateForce,
			Services:       []string{target.Service},
			NetworkDrift:   drift,
		},
		Labels: successorLabels(project, target.Service, opts.Identity.Labels),
	}

	if deployConfig.PruneImages {
		record.Deploy.PruneImageID = predecessor.Container.Image
	}

	if err = opts.Store.Create(record); err != nil {
		return fmt.Errorf("create self-update record: %w", err)
	}

	if err = opts.Store.WriteSnapshot(record.ID, predecessor.Container); err != nil {
		err = fmt.Errorf("write self-update snapshot: %w", err)
	} else if drift {
		record.Drift, err = captureSelfDriftSnapshot(ctx, apiClient, project)
		if err == nil {
			if self != nil {
				record.Deploy.RecreateMode = self.RecreateMode
				record.Deploy.Services = self.Services
				record.Deploy.RemoveOrphans = self.RemoveOrphans
			} else {
				record.Deploy.RecreateMode = api.RecreateDiverged
				record.Deploy.Services = nil
			}

			err = opts.Store.Save(*record)
		}

		if err != nil {
			err = fmt.Errorf("snapshot self stack before network drift: %w", err)
		}
	}

	scaleOutAttempted := false

	if err == nil {
		switch strategy {
		case selfupdate.StrategyScaleOut:
			scaleOutAttempted = true
			err = selfUpdateScaleOut(ctx, dockerCli, project, deployConfig, target, record, log)
		case selfupdate.StrategyApplier:
			err = selfUpdateStageApplier(ctx, apiClient, project, record, log)
		default:
			err = fmt.Errorf("%w: strategy %q", selfupdate.ErrUnsupported, strategy)
		}
	}

	if err != nil {
		preserveRecord := false
		if scaleOutAttempted {
			preserveRecord, err = cleanupFailedScaleOut(ctx, apiClient, opts.Store, record, target, err)
		}

		if strategy == selfupdate.StrategyApplier && record.Applier.ID != "" {
			preserveRecord, err = cleanupFailedApplierStage(ctx, apiClient, opts.Store, record, err)
		}

		if !preserveRecord {
			if removeErr := opts.Store.RemoveIfUnchanged(*record); removeErr != nil {
				err = errors.Join(err, fmt.Errorf("remove failed self-update record: %w", removeErr))
			}
		}

		poisonErr := opts.Store.AddPoison(selfupdate.Poison{
			Context:     target.Context,
			Stack:       target.Project,
			CommitSHA:   record.Source.CommitSHA,
			ProjectHash: record.Source.ProjectHash,
			Reason:      err.Error(),
		})
		if poisonErr != nil {
			log.Warn("self-update: failed to record the poison entry", slog.Any("error", poisonErr))
		}

		if preserveRecord {
			// This only wakes recovery. The coordinator must check the
			// journal; neither a staging failure nor an Applying record
			// grants permission to drain a healthy predecessor.
			selfupdate.RequestDrain()
		}

		return err
	}

	selfupdate.RequestDrain()

	return selfupdate.ErrHandover
}

// cleanupFailedScaleOut only drops the journal after it can confirm there is
// no surviving candidate. Otherwise an aborted record lets the predecessor
// retry cleanup now or on its next boot.
func cleanupFailedScaleOut(
	ctx context.Context,
	apiClient client.APIClient,
	store *selfupdate.Store,
	record *selfupdate.Record,
	target *selfTarget,
	cause error,
) (bool, error) {
	cleanupCtx := context.WithoutCancel(ctx)
	if record.Successor.ID == "" {
		candidates, err := listSelfSuccessors(cleanupCtx, apiClient, target, record.Predecessor.ID)
		switch {
		case err != nil:
			cause = errors.Join(cause, fmt.Errorf("find failed scale-out candidates: %w", err))
		case len(candidates) == 1:
			record.Successor = candidates[0]
		case len(candidates) > 1:
			cause = errors.Join(cause, fmt.Errorf("found %d failed scale-out candidates; manual cleanup is unsafe", len(candidates)))
		default:
			return false, cause
		}
	}

	if record.Successor.ID != "" {
		err := removeContainerWithRetry(cleanupCtx, apiClient, record.Successor.ID)
		if err == nil {
			return false, cause
		}

		cause = errors.Join(cause, fmt.Errorf("remove failed scale-out successor %s: %w", record.Successor.ID, err))
	}

	record.Error = cause.Error()

	record.TimedOut = lifecycle.IsTimeout(cause)
	if err := store.Save(*record); err != nil {
		return true, errors.Join(cause, fmt.Errorf("save failed scale-out for recovery: %w", err))
	}

	updated, err := store.Update(*record, selfupdate.StateAborted, selfupdate.ActorPredecessor)
	if err != nil {
		return true, errors.Join(cause, fmt.Errorf("mark failed scale-out aborted: %w", err))
	}

	*record = updated

	return true, cause
}

// cleanupFailedApplierStage removes a clone even if recording or starting it
// failed. If removal remains uncertain, the journal retains its ID and a
// terminal failure so the healthy predecessor can retry cleanup.
func cleanupFailedApplierStage(
	ctx context.Context,
	apiClient client.APIClient,
	store *selfupdate.Store,
	record *selfupdate.Record,
	cause error,
) (bool, error) {
	removeErr := removeContainerWithRetry(context.WithoutCancel(ctx), apiClient, record.Applier.ID)
	if removeErr != nil {
		cause = errors.Join(cause, fmt.Errorf("remove failed applier %s: %w", record.Applier.ID, removeErr))
	}

	current, err := reloadUnchangedApplierRecord(store, record)
	if err != nil {
		return true, errors.Join(cause, err)
	}

	if removeErr == nil {
		return false, cause
	}

	current.Applier = record.Applier

	current.Error = cause.Error()

	current.TimedOut = lifecycle.IsTimeout(cause)
	if err = store.Save(current); err != nil {
		return true, errors.Join(cause, fmt.Errorf("save failed applier for recovery: %w", err))
	}

	to := selfupdate.StateAborted
	if current.State == selfupdate.StateApplying {
		to = selfupdate.StateFailed
	}

	updated, err := store.Update(current, to, selfupdate.ActorPredecessor)
	if err != nil {
		return true, errors.Join(cause, fmt.Errorf("mark failed applier for recovery: %w", err))
	}

	*record = updated

	return true, cause
}

// removeContainerWithRetry force-removes a container, treating an already
// removed one as success.
func removeContainerWithRetry(ctx context.Context, apiClient client.APIClient, id string) error {
	return selfupdate.Retry(ctx, func() error {
		_, err := apiClient.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true})
		if errdefs.IsNotFound(err) {
			return nil
		}

		return err
	}, nil)
}

// reloadUnchangedApplierRecord returns the persisted record unless another
// process advanced it or assigned another applier. In that case, record is
// replaced with the persisted version and the error wraps ErrStaleRecord.
func reloadUnchangedApplierRecord(store *selfupdate.Store, record *selfupdate.Record) (selfupdate.Record, error) {
	current, err := store.Load(record.ID)
	if err != nil {
		return current, fmt.Errorf("reload journal for applier cleanup: %w", err)
	}

	if !current.SameProgress(*record) {
		*record = current
		return current, fmt.Errorf("%w: applier journal changed during clone cleanup", selfupdate.ErrStaleRecord)
	}

	if current.Applier.ID != "" && current.Applier.ID != record.Applier.ID {
		*record = current
		return current, fmt.Errorf("%w: journal tracks another applier %s", selfupdate.ErrStaleRecord, current.Applier.ID)
	}

	return current, nil
}

// successorLabels returns the labels the successor is deployed with. Sources are
// immutable per revision now, so the predecessor's own labels still point at the
// artifact it was started from; the applier must reload the new one instead.
func successorLabels(project *types.Project, service string, fallback map[string]string) map[string]string {
	if svc, ok := project.Services[service]; ok && len(svc.CustomLabels) > 0 {
		return maps.Clone(svc.CustomLabels)
	}

	return fallback
}

// selfUpdateScaleOut creates a second container from the new config, waits for
// it to become healthy, then hands over. The predecessor stays alive and fully
// functional until the successor proves itself, so a rollback costs one remove.
func selfUpdateScaleOut(
	ctx context.Context,
	dockerCli command.Cli,
	project *types.Project,
	deployConfig *deploy.Config,
	target *selfTarget,
	record *selfupdate.Record,
	log *slog.Logger,
) error {
	opts := SelfUpdateConfig()
	apiClient := dockerCli.Client()

	service, err := newComposeService(dockerCli)
	if err != nil {
		return err
	}

	scaleProject := *project
	scaleProject.Services = maps.Clone(project.Services)

	svc := scaleProject.Services[target.Service]
	two := 2
	svc.Scale = &two
	scaleProject.Services[target.Service] = svc

	if err := validateSelfUpdateVolumes(ctx, apiClient, &scaleProject); err != nil {
		return err
	}

	// RecreateNever leaves the diverged predecessor untouched, so compose only
	// plans the scale-up node and creates container #2 with the new config.
	err = service.Create(ctx, &scaleProject, api.CreateOptions{
		Services:             []string{target.Service},
		Recreate:             api.RecreateNever,
		RecreateDependencies: api.RecreateNever,
		IgnoreOrphans:        true,
		QuietPull:            true,
	})
	if err != nil {
		return fmt.Errorf("create successor container: %w", err)
	}

	successor, err := findSelfSuccessor(ctx, apiClient, target, opts.Identity.ContainerID)
	if err != nil {
		return err
	}

	record.Successor = successor

	if err = opts.Store.Save(*record); err != nil {
		return fmt.Errorf("record successor: %w", err)
	}

	if err = startSelfService(ctx, service, &scaleProject, target.Service); err != nil {
		return removeSuccessorAndFail(ctx, apiClient, successor.ID, fmt.Errorf("start successor: %w", err), log)
	}

	updated, err := opts.Store.Update(*record, selfupdate.StateStarted, selfupdate.ActorPredecessor)
	if err != nil {
		return err
	}

	*record = updated

	selfupdate.MaybeCrash(opts.DataMountPath, string(selfupdate.StateStarted), log)

	log.Info("self-update: successor started, waiting for health",
		slog.String("successor_id", successor.ID),
		slog.Int("timeout_seconds", deployConfig.Timeout.Seconds()),
	)

	if err = selfupdate.WaitHealthy(ctx, apiClient, successor.ID, selfHealthTimeout(*record, deployConfig), log); err != nil {
		return removeSuccessorAndFail(ctx, apiClient, successor.ID, err, log)
	}

	updated, err = opts.Store.Update(*record, selfupdate.StateHandover, selfupdate.ActorPredecessor)
	if err != nil {
		return err
	}

	*record = updated

	log.Info("self-update: successor healthy, handing over", slog.String("successor_id", successor.ID))

	selfupdate.MaybeCrash(opts.DataMountPath, string(selfupdate.StateHandover), log)

	return nil
}

// removeSuccessorAndFail rolls a failed scale-out back. Nothing was stopped, so
// removing the successor restores the state from before the attempt.
func removeSuccessorAndFail(ctx context.Context, apiClient client.APIClient, successorID string, cause error, log *slog.Logger) error {
	removeCtx := context.WithoutCancel(ctx)

	if _, err := apiClient.ContainerRemove(removeCtx, successorID, client.ContainerRemoveOptions{Force: true}); err != nil {
		log.Warn("self-update: failed to remove the unhealthy successor",
			slog.String("successor_id", successorID), slog.Any("error", err))
	}

	return fmt.Errorf("self-update rolled back, this instance keeps running: %w", cause)
}

// findSelfSuccessor returns the project container of the self service that is
// not this instance.
func findSelfSuccessor(ctx context.Context, apiClient client.APIClient, target *selfTarget, ownID string) (selfupdate.ContainerRef, error) {
	found, err := listSelfSuccessors(ctx, apiClient, target, ownID)
	if err != nil {
		return selfupdate.ContainerRef{}, err
	}

	if len(found) != 1 {
		return selfupdate.ContainerRef{}, fmt.Errorf("expected exactly one successor container, found %d", len(found))
	}

	return found[0], nil
}

// listSelfSuccessors finds replacement containers for the self service while
// excluding the running predecessor.
func listSelfSuccessors(ctx context.Context, apiClient client.APIClient, target *selfTarget, ownID string) ([]selfupdate.ContainerRef, error) {
	list, err := apiClient.ContainerList(ctx, client.ContainerListOptions{
		All: true,
		Filters: make(client.Filters).
			Add("label", api.ProjectLabel+"="+target.Project).
			Add("label", api.ServiceLabel+"="+target.Service),
	})
	if err != nil {
		return nil, fmt.Errorf("list self service containers: %w", err)
	}

	var found []selfupdate.ContainerRef

	for _, c := range list.Items {
		if c.ID != ownID && !isAuxiliaryContainer(c.Labels) {
			ref := selfupdate.ContainerRef{ID: c.ID}
			if len(c.Names) > 0 {
				ref.Name = c.Names[0]
				if len(ref.Name) > 0 && ref.Name[0] == '/' {
					ref.Name = ref.Name[1:]
				}
			}

			if number, convErr := strconv.Atoi(c.Labels[api.ContainerNumberLabel]); convErr == nil {
				ref.Number = number
			}

			found = append(found, ref)
		}
	}

	return found, nil
}

func selfSourceInfo(self *SelfDeployInput) selfupdate.SourceInfo {
	if self == nil {
		return selfupdate.SourceInfo{}
	}

	return selfupdate.SourceInfo{
		RepoName:     self.RepoName,
		RepoKey:      self.RepoKey,
		SourceURL:    self.SourceURL,
		FullName:     self.FullName,
		SourceType:   self.SourceType,
		Reference:    self.Reference,
		ConfigTarget: self.ConfigTarget,
		CommitSHA:    self.CommitSHA,
		ProjectHash:  self.ProjectHash,
		JobID:        self.JobID,
		Trigger:      self.Trigger,
		CommitStatus: self.CommitStatus,
	}
}
