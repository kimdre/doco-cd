package swarm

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

	"github.com/containerd/errdefs"
	"github.com/docker/cli/cli/command"

	"github.com/kimdre/doco-cd/internal/common/lifecycle"
	"github.com/kimdre/doco-cd/internal/common/types/set"
	"github.com/kimdre/doco-cd/internal/selfupdate"

	"github.com/kimdre/doco-cd/internal/docker/options"
	"github.com/kimdre/doco-cd/internal/docker/registryauth"

	"github.com/docker/cli/cli/compose/convert"
	composetypes "github.com/docker/cli/cli/compose/types"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	swarmTypes "github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
)

func deployCompose(ctx context.Context, dockerCli command.Cli, opts *options.Deploy, config *composetypes.Config) (retErr error) {
	isSwarmManager, err := checkDaemonIsSwarmManager(ctx, dockerCli.Client())
	if err != nil {
		return err
	}

	if !isSwarmManager {
		return errors.New("this node is not a swarm manager")
	}

	// The Info call above negotiated the API version, so the check normally uses
	// the daemon version. See checkServicePrivilegesSupported for a pinned version.
	if err = checkServicePrivilegesSupported(dockerCli.Client().ClientVersion(), opts.ServicePrivileges); err != nil {
		return err
	}

	namespace := convert.NewNamespace(opts.Namespace)

	serviceNetworks := getServicesDeclaredNetworks(config.Services)

	networks, externalNetworks := convert.Networks(namespace, config.Networks, serviceNetworks)
	if err = validateExternalNetworks(ctx, dockerCli.Client(), externalNetworks); err != nil {
		return err
	}

	fileSecrets, memorySecrets := splitMemorySecrets(namespace, config.Secrets, opts.SecretValues)

	secrets, err := convert.Secrets(namespace, fileSecrets)
	if err != nil {
		return err
	}

	secrets = append(secrets, memorySecrets...)

	fileConfigs, memoryConfigs := splitMemoryConfigs(namespace, config.Configs, opts.ConfigValues)

	configs, err := convert.Configs(namespace, fileConfigs)
	if err != nil {
		return err
	}

	configs = append(configs, memoryConfigs...)

	if opts.PrepareVolumes != nil {
		if err = opts.PrepareVolumes(ctx); err != nil {
			return err
		}
	}

	if err = createNetworks(ctx, dockerCli, namespace, networks); err != nil {
		return err
	}

	acquiredSecrets, err := createSecrets(ctx, dockerCli, namespace, secrets)
	if err != nil {
		return err
	}

	acquiredConfigs, err := createConfigs(ctx, dockerCli, namespace, configs)
	if err != nil {
		return err
	}

	// Wait for all resources to be ready before deploying services
	if err = waitForResources(ctx, dockerCli.Client(), networks, secrets, configs); err != nil {
		return err
	}

	services, err := convert.Services(ctx, namespace, config, dockerCli.Client())
	if err != nil {
		return err
	}

	applyServicePrivileges(services, opts.ServicePrivileges)

	// Scheduled job services must not run as a side effect of the deployment.
	// Pin replicated scheduled services to 0 replicas (recording the intended
	// count) so only the scheduler runs them on their schedule.
	applyScheduledJobDeployReplicas(services)

	deployedServices, err := deployServices(ctx, dockerCli, services, namespace, opts)
	defer func() {
		retErr = selfUpdateHandoverError(ctx, retErr, opts.SelfService, deployedServices)
	}()

	if err != nil {
		// No service was updated, so nothing prunes the new revisions.
		if errors.Is(err, errServicesRejected) {
			releaseAcquiredObjects(ctx, secretStore(dockerCli.Client()), opts.Logger, namespace.Name(), acquiredSecrets)
			releaseAcquiredObjects(ctx, configStore(dockerCli.Client()), opts.Logger, namespace.Name(), acquiredConfigs)
		}

		return err
	}

	if opts.Detach {
		return nil
	}

	// Exclude job-mode and scheduler-managed services from the wait.
	// Job-mode services converge only after completions, and scheduler-managed
	// services are intentionally allowed to be non-running at deploy time.
	waitServices := make([]deployedService, 0, len(deployedServices))

	for _, entry := range deployedServices {
		if shouldWaitForService(entry) {
			waitServices = append(waitServices, entry)
		}
	}

	return waitOnServicesWith(ctx, waitServices, opts.Timeout, func(ctx context.Context, service deployedService) error {
		logService(opts.Logger, "waiting for service to converge", service)
		_, _ = fmt.Fprintf(dockerCli.Out(), "Waiting for service %s to converge\n", ServiceIdentity(service.name, service.id))

		var err error
		if service.pending != nil {
			err = updateAfterRunning(ctx, dockerCli, service)
		} else {
			err = waitOnService(ctx, dockerCli, service.id)
		}

		if lifecycle.IsCanceledOnly(err) {
			logServiceDebug(opts.Logger, "stopped waiting for service to converge", service, err)
		} else if err != nil {
			logServiceError(opts.Logger, "service convergence failed", service, err)
		}

		return err
	})
}

// selfUpdateHandoverError requires an accepted self-service update. Earlier failures
// must retain retry state because Swarm has not yet been asked to replace this task.
func selfUpdateHandoverError(ctx context.Context, err error, selfService string, deployed []deployedService) error {
	if ctx.Err() == context.Canceled && selfService != "" && lifecycle.IsCanceledOnly(err) && slices.ContainsFunc(deployed, func(service deployedService) bool {
		return service.name == selfService
	}) {
		return errors.Join(selfupdate.ErrHandover, err)
	}

	return err
}

func getServicesDeclaredNetworks(serviceConfigs []composetypes.ServiceConfig) set.Set[string] {
	serviceNetworks := set.New[string]()

	for _, serviceConfig := range serviceConfigs {
		if len(serviceConfig.Networks) == 0 {
			serviceNetworks.Add("default")
			continue
		}

		for nw := range serviceConfig.Networks {
			serviceNetworks.Add(nw)
		}
	}

	return serviceNetworks
}

func validateExternalNetworks(ctx context.Context, apiClient client.NetworkAPIClient, externalNetworks []string) error {
	for _, networkName := range externalNetworks {
		if !container.NetworkMode(networkName).IsUserDefined() {
			// Networks that are not user defined always exist on all nodes as
			// local-scoped networks, so there's no need to inspect them.
			continue
		}

		result, err := apiClient.NetworkInspect(ctx, networkName, client.NetworkInspectOptions{})
		switch {
		case errdefs.IsNotFound(err):
			return fmt.Errorf("network %q is declared as external, but could not be found. You need to create a swarm-scoped network before the stack is deployed", networkName)
		case err != nil:
			return err
		case result.Network.Scope != "swarm":
			return fmt.Errorf("network %q is declared as external, but it is not in the right scope: %q instead of \"swarm\"", networkName, result.Network.Scope)
		}
	}

	return nil
}

// splitMemorySecrets separates the secrets that doco-cd creates from memory values.
// It returns the other secrets for convert.Secrets and the specs of the memory secrets.
// The config keeps all secrets, so service references still resolve.
func splitMemorySecrets(namespace convert.Namespace, secrets map[string]composetypes.SecretConfig, values map[string][]byte) (map[string]composetypes.SecretConfig, []swarmTypes.SecretSpec) {
	if len(values) == 0 {
		return secrets, nil
	}

	fileSecrets := make(map[string]composetypes.SecretConfig, len(secrets))

	var specs []swarmTypes.SecretSpec

	for _, key := range slices.Sorted(maps.Keys(secrets)) {
		secret := secrets[key]

		value, ok := values[key]
		if !ok || secret.External.External {
			fileSecrets[key] = secret
			continue
		}

		spec := swarmTypes.SecretSpec{
			Annotations: memoryObjectAnnotations(namespace, key, composetypes.FileObjectConfig(secret)),
			Data:        slices.Clone(value),
		}
		if secret.TemplateDriver != "" {
			spec.Templating = &swarmTypes.Driver{Name: secret.TemplateDriver}
		}

		specs = append(specs, spec)
	}

	return fileSecrets, specs
}

// splitMemoryConfigs separates the configs that doco-cd creates from memory values.
// It returns the other configs for convert.Configs and the specs of the memory configs.
// The config keeps all configs, so service references still resolve.
func splitMemoryConfigs(namespace convert.Namespace, configs map[string]composetypes.ConfigObjConfig, values map[string][]byte) (map[string]composetypes.ConfigObjConfig, []swarmTypes.ConfigSpec) {
	if len(values) == 0 {
		return configs, nil
	}

	fileConfigs := make(map[string]composetypes.ConfigObjConfig, len(configs))

	var specs []swarmTypes.ConfigSpec

	for _, key := range slices.Sorted(maps.Keys(configs)) {
		cfg := configs[key]

		value, ok := values[key]
		if !ok || cfg.External.External {
			fileConfigs[key] = cfg
			continue
		}

		spec := swarmTypes.ConfigSpec{
			Annotations: memoryObjectAnnotations(namespace, key, composetypes.FileObjectConfig(cfg)),
			Data:        slices.Clone(value),
		}
		if cfg.TemplateDriver != "" {
			spec.Templating = &swarmTypes.Driver{Name: cfg.TemplateDriver}
		}

		specs = append(specs, spec)
	}

	return fileConfigs, specs
}

// memoryObjectLabel marks secrets and configs that doco-cd creates from an
// environment or content source. checkMemoryObjectOwner uses it.
const memoryObjectLabel = "cd.doco.swarm.memory_object"

// memoryObjectAnnotations returns the name and labels for a memory object.
// The stack namespace label lets prune and stack removal find the object.
// A shared object gets an owner label for the stack instead. Then the prune
// and removal of one stack do not remove an object that other stacks use.
func memoryObjectAnnotations(namespace convert.Namespace, key string, obj composetypes.FileObjectConfig) swarmTypes.Annotations {
	name := obj.Name
	if name == "" {
		name = namespace.Scope(key)
	}

	labels := make(map[string]string, len(obj.Labels)+3)
	maps.Copy(labels, obj.Labels)
	labels[memoryObjectLabel] = "true"

	// LoadSwarmStack already rejected invalid label values.
	if shared, _ := SharedObjectEnabled(obj.Labels); shared {
		delete(labels, convert.LabelNamespace)
		maps.DeleteFunc(labels, func(key, _ string) bool {
			return strings.HasPrefix(key, sharedOwnerLabelPrefix)
		})
		labels[SharedObjectLabel] = "true"
		labels[sharedOwnerLabel(namespace.Name())] = "true"
	} else {
		labels[convert.LabelNamespace] = namespace.Name()
	}

	return swarmTypes.Annotations{Name: name, Labels: labels}
}

// checkMemoryObjectOwner prevents an update from transferring ownership.
// Check both specs so a file-based definition cannot take over a memory object.
// A stack can take back a shared object when no other stack uses it.
func checkMemoryObjectOwner(kind string, desired, current swarmTypes.Annotations) error {
	if desired.Labels[memoryObjectLabel] != "true" && current.Labels[memoryObjectLabel] != "true" {
		return nil
	}

	stack := desired.Labels[convert.LabelNamespace]

	if isSharedObject(current.Labels) {
		others := slices.DeleteFunc(sharedOwners(current.Labels), func(owner string) bool {
			return owner == stack
		})
		if stack != "" && len(others) == 0 {
			return nil
		}

		if len(others) == 0 {
			return fmt.Errorf("%s %q already exists, is shared, and is not owned by stack %q; choose a different name", kind, desired.Name, stack)
		}

		return fmt.Errorf("%s %q already exists, is shared by stacks %s, and is not owned by stack %q; set the label %s: \"true\" or choose a different name",
			kind, desired.Name, quoteNames(others), stack, SharedObjectLabel)
	}

	if stack != "" && current.Labels[convert.LabelNamespace] == stack {
		return nil
	}

	return fmt.Errorf("%s %q already exists and is not owned by stack %q; choose a different name", kind, desired.Name, stack)
}

// errServicesRejected marks a deployment that CheckServices stopped.
var errServicesRejected = errors.New("deployment rejected the current services")

// releaseAcquiredObjects removes the secrets or configs that a stopped deployment created.
// If other stacks use a shared object, it only removes stack as a user of the object.
func releaseAcquiredObjects(ctx context.Context, store sharedObjectStore, log *slog.Logger, stack string, objects []sharedObject) {
	for _, obj := range objects {
		var err error
		if isSharedObject(obj.Annotations.Labels) {
			err = releaseSharedObject(ctx, store, obj, stack)
		} else {
			err = store.remove(ctx, obj.ID)
		}

		if err != nil && !errdefs.IsNotFound(err) && log != nil {
			log.Warn("failed to release unused "+store.kind+" of stopped deployment",
				slog.String("name", obj.Annotations.Name), slog.Any("error", err))
		}
	}
}

// createSecrets creates or updates the secrets of a stack.
// It returns the secrets that it created and the existing shared secrets that the stack did not use before.
func createSecrets(ctx context.Context, dockerCLI command.Cli, namespace convert.Namespace, secrets []swarmTypes.SecretSpec) ([]sharedObject, error) {
	apiClient := dockerCLI.Client()
	store := secretStore(apiClient)

	var acquired []sharedObject

	for _, secretSpec := range secrets {
		if isSharedObject(secretSpec.Labels) {
			desired := sharedObjectSpec{Annotations: secretSpec.Annotations, Data: secretSpec.Data, Templating: secretSpec.Templating}

			id, err := ensureSharedObject(ctx, store, dockerCLI.Out(), desired, namespace.Name(), func(ctx context.Context) (string, error) {
				result, err := apiClient.SecretCreate(ctx, client.SecretCreateOptions{Spec: secretSpec})
				return result.ID, err
			})
			if err != nil {
				return acquired, err
			}

			if id != "" {
				acquired = append(acquired, sharedObject{ID: id, Annotations: secretSpec.Annotations})
			}

			continue
		}

		result, err := apiClient.SecretInspect(ctx, secretSpec.Name, client.SecretInspectOptions{})
		switch {
		case err == nil:
			if err = checkMemoryObjectOwner("secret", secretSpec.Annotations, result.Secret.Spec.Annotations); err != nil {
				return acquired, err
			}

			// secret already exists, then we update that
			if _, err := apiClient.SecretUpdate(ctx, result.Secret.ID, client.SecretUpdateOptions{
				Version: result.Secret.Version,
				Spec:    secretSpec,
			}); err != nil {
				return acquired, fmt.Errorf("failed to update secret %s: %w", secretSpec.Name, err)
			}
		case errdefs.IsNotFound(err):
			// secret does not exist, then we create a new one.
			_, _ = fmt.Fprintln(dockerCLI.Out(), "Creating secret", secretSpec.Name)

			result, err := apiClient.SecretCreate(ctx, client.SecretCreateOptions{Spec: secretSpec})
			if err != nil {
				return acquired, fmt.Errorf("failed to create secret %s: %w", secretSpec.Name, err)
			}

			acquired = append(acquired, sharedObject{ID: result.ID, Annotations: secretSpec.Annotations})
		default:
			return acquired, err
		}
	}

	return acquired, nil
}

// createConfigs creates or updates the configs of a stack.
// It returns the configs that it created and the existing shared configs that the stack did not use before.
func createConfigs(ctx context.Context, dockerCLI command.Cli, namespace convert.Namespace, configs []swarmTypes.ConfigSpec) ([]sharedObject, error) {
	apiClient := dockerCLI.Client()
	store := configStore(apiClient)

	var acquired []sharedObject

	for _, configSpec := range configs {
		if isSharedObject(configSpec.Labels) {
			desired := sharedObjectSpec{Annotations: configSpec.Annotations, Data: configSpec.Data, Templating: configSpec.Templating}

			id, err := ensureSharedObject(ctx, store, dockerCLI.Out(), desired, namespace.Name(), func(ctx context.Context) (string, error) {
				result, err := apiClient.ConfigCreate(ctx, client.ConfigCreateOptions{Spec: configSpec})
				return result.ID, err
			})
			if err != nil {
				return acquired, err
			}

			if id != "" {
				acquired = append(acquired, sharedObject{ID: id, Annotations: configSpec.Annotations})
			}

			continue
		}

		result, err := apiClient.ConfigInspect(ctx, configSpec.Name, client.ConfigInspectOptions{})
		switch {
		case err == nil:
			if err = checkMemoryObjectOwner("config", configSpec.Annotations, result.Config.Spec.Annotations); err != nil {
				return acquired, err
			}

			// config already exists, then we update that
			if _, err := apiClient.ConfigUpdate(ctx, result.Config.ID, client.ConfigUpdateOptions{
				Version: result.Config.Version,
				Spec:    configSpec,
			}); err != nil {
				return acquired, fmt.Errorf("failed to update config %s: %w", configSpec.Name, err)
			}
		case errdefs.IsNotFound(err):
			// config does not exist, then we create a new one.
			_, _ = fmt.Fprintln(dockerCLI.Out(), "Creating config", configSpec.Name)

			result, err := apiClient.ConfigCreate(ctx, client.ConfigCreateOptions{Spec: configSpec})
			if err != nil {
				return acquired, fmt.Errorf("failed to create config %s: %w", configSpec.Name, err)
			}

			acquired = append(acquired, sharedObject{ID: result.ID, Annotations: configSpec.Annotations})
		default:
			return acquired, err
		}
	}

	return acquired, nil
}

func createNetworks(ctx context.Context, dockerCLI command.Cli, namespace convert.Namespace, networks map[string]client.NetworkCreateOptions) error {
	apiClient := dockerCLI.Client()

	existingNetworks, err := getStackNetworks(ctx, apiClient, namespace.Name())
	if err != nil {
		return err
	}

	existingNetworkMap := make(map[string]network.Summary)
	for _, nw := range existingNetworks {
		existingNetworkMap[nw.Name] = nw
	}

	for name, createOpts := range networks {
		if _, exists := existingNetworkMap[name]; exists {
			continue
		}

		if createOpts.Driver == "" {
			createOpts.Driver = defaultNetworkDriver
		}

		_, _ = fmt.Fprintln(dockerCLI.Out(), "Creating network", name)
		if _, err := apiClient.NetworkCreate(ctx, name, createOpts); err != nil {
			return fmt.Errorf("failed to create network %s: %w", name, err)
		}
	}

	return nil
}

type deployedService struct {
	id          string
	name        string
	isJobMode   bool
	isScheduled bool
	// pending is set if the deployment did not update the service yet.
	pending *pendingUpdate
}

// UnavailableIdentity marks a service name or ID that could not be determined.
const UnavailableIdentity = "unavailable"

// OrUnavailable returns value, or UnavailableIdentity when value is blank.
func OrUnavailable(value string) string {
	if strings.TrimSpace(value) == "" {
		return UnavailableIdentity
	}

	return value
}

// ServiceIdentity preserves the full Docker identifier alongside its name.
func ServiceIdentity(name, id string) string {
	return fmt.Sprintf("%s (id=%s)", OrUnavailable(name), OrUnavailable(id))
}

// ServiceLogAttrs returns the structured service name and ID fields.
func ServiceLogAttrs(name, id string) []any {
	return []any{slog.String("service", OrUnavailable(name)), slog.String("service_id", OrUnavailable(id))}
}

func logService(log *slog.Logger, message string, service deployedService) {
	if log != nil {
		log.Debug(message, ServiceLogAttrs(service.name, service.id)...)
	}
}

func logServiceDebug(log *slog.Logger, message string, service deployedService, err error) {
	if log != nil {
		log.Debug(message, append(ServiceLogAttrs(service.name, service.id), slog.Any("reason", err))...)
	}
}

func logServiceError(log *slog.Logger, message string, service deployedService, err error) {
	if log != nil {
		if lifecycle.IsCanceledOnly(err) {
			logServiceDebug(log, "service operation canceled", service, err)
		} else {
			log.Error(message, append(ServiceLogAttrs(service.name, service.id), slog.Any("error", err))...)
		}
	}
}

const scheduledJobEnabledLabel = "cd.doco.job.enabled"

// scheduledJobRestartReplicasLabel stores the intended replica count for a
// restart-mode scheduled job. The service is deployed at 0 replicas so it does
// not run on deployment; the scheduler scales it up to this count when the job
// runs on its schedule.
//
// This must stay in sync with docker.DocoCDJobLabels.JobRestartReplicas. It is
// duplicated here because the docker package imports this package, so the label
// definitions cannot be imported from there without creating an import cycle.
const scheduledJobRestartReplicasLabel = "cd.doco.job.swarm.restart_replicas"

// PreserveReplicasLabel lets an external tool own the replica count of a replicated service.
const PreserveReplicasLabel = "cd.doco.deployment.preserve_replicas"

// applyScheduledJobDeployReplicas ensures scheduled job services do not run as a
// side effect of a deployment. Classic replicated scheduled services are pinned
// to 0 replicas and their intended replica count is recorded in a label so the
// scheduler can scale them up when the job runs on its schedule.
//
// Global-mode scheduled services cannot be scaled to 0 (a global service always
// runs one task per node) and are left unchanged.
func applyScheduledJobDeployReplicas(services map[string]swarmTypes.ServiceSpec) {
	for name, spec := range services {
		if !isScheduledServiceSpec(spec) {
			continue
		}

		if spec.Mode.Replicated == nil || spec.TaskTemplate.ContainerSpec == nil {
			continue
		}

		replicas := uint64(1)
		if spec.Mode.Replicated.Replicas != nil {
			replicas = *spec.Mode.Replicated.Replicas
		}

		if spec.TaskTemplate.ContainerSpec.Labels == nil {
			spec.TaskTemplate.ContainerSpec.Labels = map[string]string{}
		}

		spec.TaskTemplate.ContainerSpec.Labels[scheduledJobRestartReplicasLabel] = strconv.FormatUint(replicas, 10)

		zero := uint64(0)
		spec.Mode.Replicated.Replicas = &zero

		services[name] = spec
	}
}

func deployServices(ctx context.Context, dockerCLI command.Cli, services map[string]swarmTypes.ServiceSpec, namespace convert.Namespace, opts *options.Deploy) ([]deployedService, error) {
	apiClient := dockerCLI.Client()
	out := dockerCLI.Out()
	log := opts.Logger

	existingServices, err := GetStackServices(ctx, apiClient, namespace.Name())
	if err != nil {
		return nil, fmt.Errorf("list services for stack %s: %w", namespace.Name(), err)
	}

	// Updates use the versions from this list, so Docker rejects them if a service changes after this check.
	if opts.CheckServices != nil {
		if err := opts.CheckServices(existingServices); err != nil {
			return nil, fmt.Errorf("%w: %w", errServicesRejected, err)
		}
	}

	existingServiceMap := make(map[string]swarmTypes.Service)
	for _, service := range existingServices {
		existingServiceMap[service.Spec.Name] = service
	}

	var deployed []deployedService

	keepServices := set.New(opts.KeepServices...)
	serviceNames := slices.DeleteFunc(slices.Sorted(maps.Keys(services)), keepServices.Contains)
	selfName := namespace.Descope(opts.SelfService)

	// Validate all eligible services before submitting any service changes.
	preserveReplicas := set.New[string]()
	authByService := make(map[string]string)

	for _, internalName := range serviceNames {
		spec := services[internalName]
		if spec.TaskTemplate.ContainerSpec == nil {
			return nil, fmt.Errorf("service %s: missing container spec", internalName)
		}

		if opts.SendRegistryAuth {
			image := spec.TaskTemplate.ContainerSpec.Image

			auth, err := command.RetrieveAuthTokenFromImage(dockerCLI.ConfigFile(), image)
			if err != nil {
				return nil, registryauth.WrapLookupError(dockerCLI.ConfigFile(), image, err)
			}

			authByService[internalName] = auth
		}

		if spec.Mode.Replicated == nil || internalName == selfName {
			continue
		}

		enabled, err := PreserveReplicasEnabled(spec.TaskTemplate.ContainerSpec.Labels)
		if err != nil {
			return nil, fmt.Errorf("service %s: %w", internalName, err)
		}

		if enabled {
			preserveReplicas.Add(internalName)
		}
	}

	// Remove orphans after validation but before replacements need their ports.
	if opts.Prune {
		var orphans []swarmTypes.Service

		for _, service := range existingServices {
			internalName := namespace.Descope(service.Spec.Name)
			if _, ok := services[internalName]; !ok && !keepServices.Contains(internalName) {
				orphans = append(orphans, service)
			}
		}

		if err := removeServices(ctx, dockerCLI, orphans, log); err != nil {
			return nil, fmt.Errorf("prune stack %s: %w", namespace.Name(), err)
		}
	}

	// Submit other services first because the self update can stop this process.
	if index := slices.Index(serviceNames, selfName); opts.SelfService != "" && index >= 0 {
		serviceNames = append(slices.Delete(serviceNames, index, index+1), selfName)
	}

	for _, internalName := range serviceNames {
		serviceSpec := services[internalName]

		var (
			name        = namespace.Scope(internalName)
			image       = serviceSpec.TaskTemplate.ContainerSpec.Image
			encodedAuth = authByService[internalName]
		)

		isJob := serviceSpec.Mode.ReplicatedJob != nil || serviceSpec.Mode.GlobalJob != nil
		isScheduled := isScheduledServiceSpec(serviceSpec)

		if service, exists := existingServiceMap[name]; exists {
			identity := deployedService{id: service.ID, name: name, isJobMode: isJob, isScheduled: isScheduled}
			_, _ = fmt.Fprintf(out, "Updating service %s\n", ServiceIdentity(name, service.ID))

			logService(log, "updating service", identity)

			updateOpts := client.ServiceUpdateOptions{
				Version:             service.Version,
				Spec:                serviceSpec,
				EncodedRegistryAuth: encodedAuth,
			}

			switch opts.ResolveImage {
			case ResolveImageAlways:
				// The Docker client resolves the image unless this already did.
				updateOpts.QueryRegistry = !resolveUnchangedImage(ctx, apiClient, log, identity, &serviceSpec, service.Spec, encodedAuth)
			case ResolveImageChanged:
				if image != service.Spec.Labels[convert.LabelImage] {
					// Query the registry to resolve digest for the updated image
					updateOpts.QueryRegistry = true
				} else {
					// image has not changed; update the serviceSpec with the
					// existing information that was set by QueryRegistry on the
					// previous deploy. Otherwise this will trigger an incorrect
					// service update.
					serviceSpec.TaskTemplate.ContainerSpec.Image = service.Spec.TaskTemplate.ContainerSpec.Image
				}
			default:
				if image == service.Spec.Labels[convert.LabelImage] {
					// image has not changed; update the serviceSpec with the
					// existing information that was set by QueryRegistry on the
					// previous deploy. Otherwise this will trigger an incorrect
					// service update.
					serviceSpec.TaskTemplate.ContainerSpec.Image = service.Spec.TaskTemplate.ContainerSpec.Image
				}
			}

			serviceSpec.TaskTemplate.ForceUpdate = service.Spec.TaskTemplate.ForceUpdate
			// Recover stale mounts in the same update as deployment metadata, so a failed
			// restart cannot erase the timestamp-based recovery signal.
			if !isJob && slices.Contains(opts.ForceUpdateServices, internalName) {
				serviceSpec.TaskTemplate.ForceUpdate++
			}

			if preserveReplicas.Contains(internalName) {
				if replicas, ok := applyLivePreservedReplicas(&serviceSpec, service.Spec); ok && log != nil {
					log.Debug("keeping live replica count of service",
						append(ServiceLogAttrs(identity.name, identity.id), slog.Uint64("replicas", replicas))...)
				}
			}

			if name == opts.SelfService && opts.PrepareSelfUpdate != nil {
				waitIDs := make([]string, 0, len(deployed)+1)
				for _, entry := range deployed {
					if shouldWaitForService(entry) {
						waitIDs = append(waitIDs, entry.id)
					}
				}

				waitIDs = append(waitIDs, service.ID)

				if err := opts.PrepareSelfUpdate(ctx, service, &serviceSpec, waitIDs); err != nil {
					return deployed, err
				}
			}

			updateOpts.Spec = serviceSpec

			rollbackFirst := false

			// A rollback of this instance's stack could stop this process before it submits the new update.
			if opts.SelfService == "" && !opts.Detach && shouldWaitForService(identity) && replacesRollbackTarget(service) {
				same, err := sameServiceVersion(ctx, apiClient, serviceSpec, service.Spec)
				if err != nil {
					return deployed, fmt.Errorf("compare service %s with its running update: %w", ServiceIdentity(name, service.ID), err)
				}

				if same {
					logService(log, "waiting for the running update of the same version", identity)

					identity.pending = &pendingUpdate{opts: updateOpts, running: service.Spec, preserveReplicas: preserveReplicas.Contains(internalName)}
					deployed = append(deployed, identity)

					continue
				}

				rollbackFirst = true
			}

			var (
				response client.ServiceUpdateResult
				err      error
			)

			if rollbackFirst {
				response, err = updateAfterRollback(ctx, apiClient, log, identity, service, updateOpts)
			} else {
				response, err = apiClient.ServiceUpdate(ctx, service.ID, updateOpts)
			}

			if err != nil {
				logServiceError(log, "failed to update service", identity, err)
				return deployed, fmt.Errorf("failed to update service %s: %w", ServiceIdentity(name, service.ID), err)
			}

			for _, warning := range response.Warnings {
				_, _ = fmt.Fprintln(dockerCLI.Err(), warning)
			}

			deployed = append(deployed, identity)
		} else {
			_, _ = fmt.Fprintln(out, "Creating service", ServiceIdentity(name, ""))
			createOpts := client.ServiceCreateOptions{
				Spec:                serviceSpec,
				EncodedRegistryAuth: encodedAuth,
			}

			// query registry if flag disabling it was not set
			if opts.ResolveImage == ResolveImageAlways || opts.ResolveImage == ResolveImageChanged {
				createOpts.QueryRegistry = true
			}

			response, err := apiClient.ServiceCreate(ctx, createOpts)
			if err != nil {
				logServiceError(log, "failed to create service", deployedService{name: name}, err)
				return deployed, fmt.Errorf("failed to create service %s: %w", ServiceIdentity(name, ""), err)
			}

			identity := deployedService{id: response.ID, name: name, isJobMode: isJob, isScheduled: isScheduled}
			_, _ = fmt.Fprintln(out, "Created service", ServiceIdentity(name, response.ID))

			logService(log, "created service", identity)
			deployed = append(deployed, identity)
		}
	}

	return deployed, nil
}

func shouldWaitForService(svc deployedService) bool {
	return !svc.isJobMode && !svc.isScheduled
}

func isScheduledServiceSpec(spec swarmTypes.ServiceSpec) bool {
	if spec.TaskTemplate.ContainerSpec == nil {
		return false
	}

	return isScheduledService(spec.TaskTemplate.ContainerSpec.Labels)
}

func isScheduledService(labels map[string]string) bool {
	enabled, err := strconv.ParseBool(strings.TrimSpace(labels[scheduledJobEnabledLabel]))

	return err == nil && enabled
}

// PreserveReplicasEnabled checks service labels for the replica opt-in.
// The scheduler controls replicas for scheduled jobs, so it ignores the opt-in.
func PreserveReplicasEnabled(labels map[string]string) (bool, error) {
	if isScheduledService(labels) {
		return false, nil
	}

	raw, ok := labels[PreserveReplicasLabel]
	if !ok {
		return false, nil
	}

	enabled, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return false, fmt.Errorf("invalid %s label value %q", PreserveReplicasLabel, raw)
	}

	return enabled, nil
}

// applyLivePreservedReplicas copies the live replica count into an opted-in
// spec. Both specs must use replicated mode, so a mode change uses Compose.
func applyLivePreservedReplicas(spec *swarmTypes.ServiceSpec, live swarmTypes.ServiceSpec) (uint64, bool) {
	if spec == nil || spec.Mode.Replicated == nil {
		return 0, false
	}

	if live.Mode.Replicated == nil || live.Mode.Replicated.Replicas == nil {
		return 0, false
	}

	replicas := *live.Mode.Replicated.Replicas

	// Replace the pointer so the caller's services map keeps the Compose value.
	replicated := *spec.Mode.Replicated
	replicated.Replicas = &replicas
	spec.Mode.Replicated = &replicated

	return replicas, true
}

// WaitOnServices waits for the specified Swarm services to converge.
func WaitOnServices(ctx context.Context, dockerCli command.Cli, serviceIDs []string) error {
	return waitOnServices(ctx, servicesFromIDs(serviceIDs), func(ctx context.Context, service deployedService) error {
		return waitOnService(ctx, dockerCli, service.id)
	})
}

// WaitOnServicesWithTimeout waits for Swarm services to converge within timeout.
func WaitOnServicesWithTimeout(
	ctx context.Context,
	dockerCli command.Cli,
	serviceIDs []string,
	timeout time.Duration,
) error {
	return waitOnServicesWith(ctx, servicesFromIDs(serviceIDs), timeout, func(ctx context.Context, service deployedService) error {
		return waitOnService(ctx, dockerCli, service.id)
	})
}

func servicesFromIDs(ids []string) []deployedService {
	services := make([]deployedService, 0, len(ids))
	for _, id := range ids {
		services = append(services, deployedService{id: id})
	}

	return services
}

// waitOnServices waits for every service and joins their errors.
func waitOnServices(
	ctx context.Context,
	services []deployedService,
	wait func(context.Context, deployedService) error,
) error {
	var (
		errs          []error
		cancellations []error
	)

	for _, service := range services {
		if err := wait(ctx, service); err != nil {
			wrapped := fmt.Errorf("service %s: %w", ServiceIdentity(service.name, service.id), err)
			if lifecycle.IsCanceledOnly(err) {
				cancellations = append(cancellations, wrapped)
			} else {
				errs = append(errs, wrapped)
			}
		}
	}

	// Keep failures observed before shutdown visible to failure reporting and retries.
	if len(errs) == 0 {
		return errors.Join(cancellations...)
	}

	return errors.Join(errs...)
}

// waitOnServicesWith applies one timeout across all service waits.
func waitOnServicesWith(
	ctx context.Context,
	services []deployedService,
	timeout time.Duration,
	wait func(context.Context, deployedService) error,
) error {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	err := waitOnServices(waitCtx, services, wait)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return fmt.Errorf("timed out after %s waiting for swarm services to converge: %w", timeout, err)
	}

	return err
}
