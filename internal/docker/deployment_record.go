package docker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/common/types/set"
	"github.com/kimdre/doco-cd/internal/filesystem"
	"github.com/kimdre/doco-cd/internal/lock"
	"github.com/kimdre/doco-cd/internal/logger"
	"github.com/kimdre/doco-cd/internal/selfupdate"
	sourcecache "github.com/kimdre/doco-cd/internal/source/cache"
)

const (
	deploymentRecordVersion = 1
	deploymentRecordDir     = "deployment-records"
	deploymentRecordSuffix  = ".json"
)

// deploymentRecordLabels are the labels that describe a whole deployment and not a single service.
// Recovery and garbage collection read them from a record in the same way as from a container.
var deploymentRecordLabels = []string{
	DocoCDLabels.Metadata.Manager,
	DocoCDLabels.Deployment.Name,
	DocoCDLabels.Deployment.Timestamp,
	DocoCDLabels.Deployment.ComposeHash,
	DocoCDLabels.Deployment.WorkingDir,
	DocoCDLabels.Deployment.ConfigTarget,
	DocoCDLabels.Deployment.TargetRef,
	DocoCDLabels.Deployment.CommitSHA,
	DocoCDLabels.Deployment.ConfigHash,
	DocoCDLabels.Deployment.InlineFingerprint,
	DocoCDLabels.Source.Type,
	DocoCDLabels.Source.Name,
	DocoCDLabels.Source.URL,
	DocoCDLabels.Source.ConfigRevision,
	DocoCDLabels.Source.ConfigWorkingDir,
	api.ProjectLabel,
	api.ServiceLabel,
	api.WorkingDirLabel,
	api.ConfigFilesLabel,
}

// DeploymentRecord holds the labels of the last successful deployment of a Compose stack.
//
// Compose keeps the old labels on services that a deployment does not change. If a deployment only removes a
// service, or if the containers that it changed are lost, no container has the labels of that deployment.
type DeploymentRecord struct {
	Version int `json:"version"`
	// Context is the normalized Docker context name.
	Context string `json:"context"`
	Stack   string `json:"stack"`
	// Repository is the repository key of the deploy status cache.
	Repository string            `json:"repository"`
	Labels     map[string]string `json:"labels"`
	// WithoutContainers is set if the deployment creates no containers, because all services are scaled to zero.
	// Then a missing container does not mean that the stack was removed. Versions without this field ignore it.
	WithoutContainers *ComposeResources `json:"without_containers,omitempty"`
}

// ComposeResources are the names of the networks and volumes that Compose created for a stack.
type ComposeResources struct {
	Networks []string `json:"networks,omitempty"`
	Volumes  []string `json:"volumes,omitempty"`
}

func (r DeploymentRecord) timestamp() time.Time {
	// An invalid timestamp stays zero, so any valid one is newer.
	timestamp, _ := time.Parse(time.RFC3339, strings.TrimSpace(r.Labels[DocoCDLabels.Deployment.Timestamp]))

	return timestamp
}

func (r DeploymentRecord) valid() bool {
	return r.Version == deploymentRecordVersion && r.Stack != "" &&
		r.Labels[DocoCDLabels.Deployment.Name] == r.Stack &&
		r.Labels[DocoCDLabels.Deployment.CommitSHA] != "" && !r.timestamp().IsZero()
}

// DeploymentRecords stores one file per Compose stack in the data mount. A missing or unreadable record is not an
// error for a deployment. The container labels then describe the stack, as in versions without records.
type DeploymentRecords struct {
	root string
}

// NewDeploymentRecords returns the records in the data mount. An empty path disables them.
func NewDeploymentRecords(dataMountPath string) DeploymentRecords {
	dataMountPath = strings.TrimSpace(dataMountPath)
	if dataMountPath == "" {
		return DeploymentRecords{}
	}

	return DeploymentRecords{root: filepath.Join(dataMountPath, deploymentRecordDir)}
}

func (r DeploymentRecords) enabled() bool {
	return r.root != ""
}

// lock makes reading a record and then replacing or removing it one step. Startup recovery and the end of a self-update
// do this without the stack lock, and during a self-update two doco-cd processes use the same records. It fails if it
// cannot exclude another process. The records must then stay unchanged.
func (r DeploymentRecords) lock() (func(), error) {
	unlock, err := sourcecache.AcquireRequiredExclusivePathLock(r.root)
	if err != nil {
		return nil, fmt.Errorf("lock deployment records: %w", err)
	}

	return unlock, nil
}

func (r DeploymentRecords) path(contextName, stack string) string {
	sum := sha256.Sum256([]byte(lock.StackKey(contextName, stack)))

	return filepath.Join(r.root, hex.EncodeToString(sum[:])+deploymentRecordSuffix)
}

// save replaces the record of a stack with the deployment that labels describe. If it cannot store the new record, it
// removes the previous one, which does not describe this deployment.
func (r DeploymentRecords) save(repository, contextName, stack string, labels map[string]string, withoutContainers *ComposeResources) error {
	if !r.enabled() {
		return nil
	}

	unlock, err := r.lock()
	if err != nil {
		return err
	}
	defer unlock()

	if err = r.saveLocked(repository, contextName, stack, labels, withoutContainers); err != nil {
		return errors.Join(err, r.removeLocked(contextName, stack))
	}

	return nil
}

func (r DeploymentRecords) saveLocked(repository, contextName, stack string, labels map[string]string, withoutContainers *ComposeResources) error {
	record := DeploymentRecord{
		Version:           deploymentRecordVersion,
		Context:           NormalizeContextName(contextName),
		Stack:             stack,
		Repository:        repository,
		Labels:            make(map[string]string, len(deploymentRecordLabels)),
		WithoutContainers: withoutContainers,
	}

	for _, key := range deploymentRecordLabels {
		if value, ok := labels[key]; ok {
			record.Labels[key] = value
		}
	}

	if !record.valid() {
		return errors.New("deployment labels are incomplete")
	}

	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode deployment record: %w", err)
	}

	return r.write(r.path(contextName, stack), data)
}

// write replaces the file atomically, so a crash or a second doco-cd process during a self-update never
// leaves or reads a partial record.
func (r DeploymentRecords) write(path string, data []byte) error {
	if err := os.MkdirAll(r.root, filesystem.PermDir); err != nil {
		return fmt.Errorf("create deployment record directory: %w", err)
	}

	file, err := os.CreateTemp(r.root, ".record-*")
	if err != nil {
		return fmt.Errorf("create temporary deployment record: %w", err)
	}

	defer func() { _ = os.Remove(file.Name()) }()

	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}

	if err = errors.Join(err, file.Close()); err != nil {
		return fmt.Errorf("write deployment record: %w", err)
	}

	if err = os.Rename(file.Name(), path); err != nil {
		return fmt.Errorf("publish deployment record: %w", err)
	}

	return nil
}

// removeUnchanged removes a record unless another deployment has replaced it.
func (r DeploymentRecords) removeUnchanged(record DeploymentRecord) error {
	unlock, err := r.lock()
	if err != nil {
		return err
	}
	defer unlock()

	latest, err := r.read(r.path(record.Context, record.Stack))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	if !latest.timestamp().Equal(record.timestamp()) {
		return nil
	}

	return r.removeLocked(record.Context, record.Stack)
}

func (r DeploymentRecords) removeLocked(contextName, stack string) error {
	if err := os.Remove(r.path(contextName, stack)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove deployment record: %w", err)
	}

	return nil
}

func (r DeploymentRecords) load(contextName, stack string) (DeploymentRecord, bool) {
	if !r.enabled() {
		return DeploymentRecord{}, false
	}

	record, err := r.read(r.path(contextName, stack))

	return record, err == nil
}

// latestLabels returns labels with the deployment labels of the last successful deployment of the stack.
// It returns labels unchanged if they are newer than the record or if there is no record. It fails if it cannot use an
// existing record, because labels can then describe an older revision.
func (r DeploymentRecords) latestLabels(contextName string, labels map[string]string) (map[string]string, error) {
	stack := strings.TrimSpace(labels[DocoCDLabels.Deployment.Name])
	if !r.enabled() || stack == "" {
		return labels, nil
	}

	record, err := r.read(r.path(contextName, stack))
	if errors.Is(err, os.ErrNotExist) {
		return labels, nil
	}

	if err != nil {
		return nil, fmt.Errorf("read the last deployment of stack %s, deploy it again to replace the record: %w", stack, err)
	}

	if (DeploymentRecord{Labels: labels}).timestamp().After(record.timestamp()) {
		return labels, nil
	}

	latest := maps.Clone(labels)
	for _, key := range deploymentRecordLabels {
		delete(latest, key)
	}

	maps.Copy(latest, record.Labels)

	return latest, nil
}

func (r DeploymentRecords) read(path string) (DeploymentRecord, error) {
	data, err := os.ReadFile(path) // #nosec G304: the path is a hashed file name in the data mount.
	if err != nil {
		return DeploymentRecord{}, err
	}

	var record DeploymentRecord
	if err = json.Unmarshal(data, &record); err != nil {
		return DeploymentRecord{}, fmt.Errorf("decode deployment record: %w", err)
	}

	if !record.valid() {
		return DeploymentRecord{}, errors.New("deployment record is incomplete or has an unknown version")
	}

	if r.path(record.Context, record.Stack) != path {
		return DeploymentRecord{}, errors.New("deployment record file name does not match its context and stack")
	}

	return record, nil
}

// List returns the records of all stacks in a Docker context. It skips records with invalid content.
// If a file cannot be read, List returns the other records and an error.
func (r DeploymentRecords) List(contextName string) ([]DeploymentRecord, error) {
	if !r.enabled() {
		return nil, nil
	}

	entries, err := os.ReadDir(r.root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("list deployment records: %w", err)
	}

	var (
		records []DeploymentRecord
		errs    []error
	)

	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != deploymentRecordSuffix {
			continue
		}

		record, err := r.read(filepath.Join(r.root, entry.Name()))
		if errors.Is(err, os.ErrNotExist) {
			continue // removed in the meantime
		}

		if pathErr := new(fs.PathError); errors.As(err, &pathErr) {
			errs = append(errs, fmt.Errorf("read deployment record: %w", err))

			continue
		}

		if err != nil {
			slog.Default().Warn("ignoring unusable deployment record", slog.String("file", entry.Name()), logger.ErrAttr(err))

			continue
		}

		if record.Context == NormalizeContextName(contextName) {
			records = append(records, record)
		}
	}

	return records, errors.Join(errs...)
}

// recordDeployment stores the deployment that just succeeded. The caller must hold the stack lock.
func recordDeployment(ctx context.Context, req runtimeDeployRequest) {
	records := NewDeploymentRecords(req.request.ComposeLoad.DataMountPath)
	deployConfig := req.request.DeployConfig

	services := slices.Sorted(maps.Keys(req.project.Services))
	if len(services) == 0 {
		return
	}

	var withoutContainers *ComposeResources

	if createsNoContainers(req.project) {
		resources, err := listComposeResources(ctx, req.request.DockerCLI.Client(), deployConfig.Name)
		if err != nil {
			req.stackLog.Warn("failed to list the networks and volumes of a stack without containers, it is deployed again after a restart",
				logger.ErrAttr(err))
		} else {
			withoutContainers = &resources
		}
	}

	err := records.save(deploymentStateRepositoryKey(req.request), deployConfig.Context, deployConfig.Name,
		req.project.Services[services[0]].CustomLabels, withoutContainers)
	if err != nil {
		req.stackLog.Warn("failed to store the deployed revision, after a restart reconciliation can use an older one", logger.ErrAttr(err))
	}
}

// createsNoContainers reports whether all services of the project are scaled to zero. Scheduled jobs do not count as
// scaled to zero, because the scheduler needs their containers.
func createsNoContainers(project *types.Project) bool {
	for _, svc := range project.Services {
		if !isScaledToZero(svc) || hasJobLabels(svc) {
			return false
		}
	}

	return true
}

// listComposeResources returns the networks and volumes that Compose created for a project.
func listComposeResources(ctx context.Context, apiClient client.APIClient, projectName string) (ComposeResources, error) {
	filters := make(client.Filters).Add("label", api.ProjectLabel+"="+projectName)

	networks, err := apiClient.NetworkList(ctx, client.NetworkListOptions{Filters: filters})
	if err != nil {
		return ComposeResources{}, fmt.Errorf("list networks: %w", err)
	}

	volumes, err := apiClient.VolumeList(ctx, client.VolumeListOptions{Filters: filters})
	if err != nil {
		return ComposeResources{}, fmt.Errorf("list volumes: %w", err)
	}

	var resources ComposeResources

	for _, network := range networks.Items {
		resources.Networks = append(resources.Networks, network.Name)
	}

	for _, volume := range volumes.Items {
		resources.Volumes = append(resources.Volumes, volume.Name)
	}

	return resources, nil
}

// contains reports whether r has all networks and volumes of other.
func (r ComposeResources) contains(other ComposeResources) bool {
	return set.New(other.Networks...).Difference(set.New(r.Networks...)).IsEmpty() &&
		set.New(other.Volumes...).Difference(set.New(r.Volumes...)).IsEmpty()
}

// ConfirmDeployment updates the record of a Compose stack that a deployment run found unchanged. This adds the record
// of a stack that a version without records deployed, and keeps the record current after the containers were
// recreated, for example with new certificates. The caller must hold the stack lock.
func (r DeploymentRecords) ConfirmDeployment(repository, contextName, stack string, state LatestServiceStatus) error {
	if !r.enabled() || state.deploymentCommitSHA == "" || len(state.deploymentLabels) == 0 {
		return nil
	}

	// The compose hash can change without a new commit, for example with an external secret.
	deployed := func(labels map[string]string) bool {
		return labels[DocoCDLabels.Deployment.CommitSHA] == state.deploymentCommitSHA &&
			labels[DocoCDLabels.Deployment.ComposeHash] == state.deploymentComposeHash
	}

	unlock, err := r.lock()
	if err != nil {
		return err
	}
	defer unlock()

	repository = normalizeRepositoryForLabelMatch(repository)
	labels := map[string]string(state.deploymentLabels)
	current := DeploymentRecord{Labels: labels}

	if record, ok := r.load(contextName, stack); ok && deployed(record.Labels) {
		newer := current.timestamp().After(record.timestamp())
		if !newer && record.Repository == repository {
			return nil
		}

		labels = maps.Clone(record.Labels)
		if newer {
			labels[DocoCDLabels.Deployment.Timestamp] = current.Labels[DocoCDLabels.Deployment.Timestamp]
		}
	} else if !deployed(labels) {
		return nil
	}

	// The labels come from containers, so the stack has some.
	return r.saveLocked(repository, contextName, stack, labels, nil)
}

// SaveSelfUpdate stores the deployment that a self-update completed. The process that started it stops before it can
// store the record. A later deployment of the stack can already have stored a newer one.
func (r DeploymentRecords) SaveSelfUpdate(update selfupdate.Record) error {
	stack := strings.TrimSpace(update.Labels[DocoCDLabels.Deployment.Name])

	// Labels without the new revision come from the replaced container.
	if !r.enabled() || stack == "" || update.Labels[DocoCDLabels.Deployment.CommitSHA] != update.Source.CommitSHA {
		return nil
	}

	unlock, err := r.lock()
	if err != nil {
		return err
	}
	defer unlock()

	if current, ok := r.load(update.Context, stack); ok &&
		current.timestamp().After(DeploymentRecord{Labels: update.Labels}.timestamp()) {
		return nil
	}

	return r.saveLocked(r.SelfUpdateRepository(update), update.Context, stack, update.Labels, nil)
}

// SelfUpdateRepository returns the repository key of the deploy status cache for a stack that a self-update deployed.
func (r DeploymentRecords) SelfUpdateRepository(update selfupdate.Record) string {
	if update.Source.RepoKey != "" {
		return update.Source.RepoKey
	}

	// Older versions do not set the key, and neither does recreating a stack without repository_url. The labels only have
	// the repository of the deploy config, which is not the deployed one if the config sets repository_url.
	if record, ok := r.load(update.Context, update.Stack); ok && record.Repository != "" {
		return record.Repository
	}

	return normalizeRepositoryForLabelMatch(update.Labels[DocoCDLabels.Source.URL])
}
