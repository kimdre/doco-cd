package docker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	swarmTypes "github.com/moby/moby/api/types/swarm"
	dockerClient "github.com/moby/moby/client"
	"go.yaml.in/yaml/v4"

	"github.com/kimdre/doco-cd/internal/common/types/set"
	"github.com/kimdre/doco-cd/internal/config/app"
	"github.com/kimdre/doco-cd/internal/config/deploy"

	swarmInternal "github.com/kimdre/doco-cd/internal/docker/swarm"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/cli/cli/command"
	composetypes "github.com/docker/cli/cli/compose/types"

	"github.com/kimdre/doco-cd/internal/docker/options"

	"github.com/kimdre/doco-cd/internal/webhook"
)

const (
	swarmResourceNameMaxLen = 64
	swarmHashSuffixLen      = 8
	swarmBaseNameMaxLen     = swarmResourceNameMaxLen - (1 + swarmHashSuffixLen) // "_" + hash
	swarmStopWaitBuffer     = 5 * time.Second
)

var (
	ErrNotAJobService                = errors.New("service is not a job-mode service")
	ErrJobServiceRestartNotSupported = errors.New("restart not supported for job services")
	swarmContentHashSuffixPattern    = regexp.MustCompile(fmt.Sprintf(`_[a-f0-9]{%d}$`, swarmHashSuffixLen))

	// ErrGlobalSwarmServiceNotScalable indicates a global/global-job service was
	// targeted by an operation that scales replicas, which Swarm does not allow.
	ErrGlobalSwarmServiceNotScalable = errors.New("global-mode swarm service cannot be scaled")
)

func marshalResolvedSwarmCompose(project *types.Project, secrets, configs map[string][]byte) ([]byte, error) {
	// The Swarm loader takes these definitions from the project. Omit their
	// values from the YAML passed to the legacy parser.
	resolved := *project
	resolved.Secrets = maps.Clone(project.Secrets)
	resolved.Configs = maps.Clone(project.Configs)

	for key := range secrets {
		delete(resolved.Secrets, key)
	}

	for key := range configs {
		delete(resolved.Configs, key)
	}

	// MarshalYAML (rather than MarshalJSON) is required here: fields such as
	// Command/Entrypoint can't use `omitempty` for JSON (compose-go needs to
	// distinguish an explicitly empty value from an unset one across file
	// merges), so unset commands would round-trip as a literal JSON `null`,
	// which the Docker CLI's stack schema rejects. YAML marshaling honors
	// each field's IsZero()/omitempty and simply omits unset fields instead.
	content, err := resolved.MarshalYAML()
	if err != nil {
		return nil, fmt.Errorf("failed to marshal resolved compose project: %w", err)
	}

	return normalizeComposeForSwarmSchema(content)
}

// normalizeComposeForSwarmSchema adapts a compose-go-marshaled project document so
// it passes the Docker CLI's older, stricter stack-file JSON schema (used only by
// the Swarm deploy path), without changing its meaning:
//
//   - Drops top-level keys the schema doesn't recognize (e.g. "name", which
//     compose-go always sets on a resolved *types.Project but which has no
//     equivalent/effect in a Swarm stack deployment).
//   - Rewrites each service's "env_file" entries back into their plain-string
//     short form. compose-go always marshals env_file entries as
//     {path: ..., required: ..., format: ...} objects, but the Docker CLI's
//     stack schema (unlike its configs/secrets schema) only accepts a string
//     or a list of strings, so the object form would otherwise fail
//     validation. The "required" and "format" long-form options have no
//     equivalent in that legacy schema, so they're dropped; that's an
//     existing Swarm limitation, not something introduced by resolving
//     includes.
func normalizeComposeForSwarmSchema(content []byte) ([]byte, error) {
	var doc map[string]any

	if err := yaml.Unmarshal(content, &doc); err != nil {
		return nil, fmt.Errorf("failed to parse resolved compose project: %w", err)
	}

	// Only "version", "services", "networks", "volumes", "secrets", "configs"
	// and "x-*" extension fields are valid at the document root in the legacy
	// stack-file schema.
	for key := range doc {
		switch {
		case key == "version" || key == "services" || key == "networks" ||
			key == "volumes" || key == "secrets" || key == "configs":
			continue
		case strings.HasPrefix(key, "x-"):
			continue
		default:
			delete(doc, key)
		}
	}

	if services, ok := doc["services"].(map[string]any); ok {
		for name, rawService := range services {
			service, ok := rawService.(map[string]any)
			if !ok {
				continue
			}

			envFiles, ok := service["env_file"].([]any)
			if !ok {
				continue
			}

			for i, rawEntry := range envFiles {
				entry, ok := rawEntry.(map[string]any)
				if !ok {
					continue
				}

				if path, ok := entry["path"].(string); ok {
					envFiles[i] = path
				}
			}

			service["env_file"] = envFiles
			services[name] = service
		}

		doc["services"] = services
	}

	// The document is fed back into a loader that interpolates again (the
	// Docker CLI stack loader has no skip-interpolation path here), but its
	// values are already resolved. Escaping "$" as "$$" makes that second pass
	// a no-op, instead of silently mangling any resolved value that legitimately
	// contains "$" - bcrypt hashes, generated passwords, literal "${...}".
	escapeComposeInterpolation(doc)

	normalized, err := yaml.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("failed to re-marshal resolved compose project: %w", err)
	}

	return normalized, nil
}

// escapeComposeInterpolation rewrites every string scalar in the document so a
// subsequent interpolation pass reproduces it verbatim.
func escapeComposeInterpolation(node any) {
	switch typed := node.(type) {
	case map[string]any:
		for key, value := range typed {
			if str, ok := value.(string); ok {
				typed[key] = strings.ReplaceAll(str, "$", "$$")
				continue
			}

			escapeComposeInterpolation(value)
		}
	case map[any]any:
		for key, value := range typed {
			if str, ok := value.(string); ok {
				typed[key] = strings.ReplaceAll(str, "$", "$$")
				continue
			}

			escapeComposeInterpolation(value)
		}
	case []any:
		for i, value := range typed {
			if str, ok := value.(string); ok {
				typed[i] = strings.ReplaceAll(str, "$", "$$")
				continue
			}

			escapeComposeInterpolation(value)
		}
	}
}

// composeFilesUseInclude reports whether any of the given compose files declares
// a top-level "include" key. It parses each file's raw YAML directly (not the
// already-resolved project, which no longer has an "include" key once resolved)
// and ignores read/parse errors so the regular compose loader can surface them.
func composeFilesUseInclude(files []string) bool {
	for _, file := range files {
		data, err := os.ReadFile(file) //nolint:gosec // compose file paths are resolved by doco-cd itself
		if err != nil {
			continue
		}

		var doc map[string]any
		if err = yaml.Unmarshal(data, &doc); err != nil {
			continue
		}

		if _, ok := doc["include"]; ok {
			return true
		}
	}

	return false
}

// SwarmServiceReplicas returns the desired replica count before a service is
// scaled down. Global services return ErrGlobalSwarmServiceNotScalable.
func SwarmServiceReplicas(ctx context.Context, dockerCLI command.Cli, serviceName string) (uint64, error) {
	result, err := dockerCLI.Client().ServiceInspect(ctx, serviceName, dockerClient.ServiceInspectOptions{
		InsertDefaults: true,
	})
	if err != nil {
		return 0, fmt.Errorf("inspect service %s: %w", serviceName, err)
	}

	svc := result.Service
	if svc.Spec.Mode.Global != nil || svc.Spec.Mode.GlobalJob != nil {
		return 0, ErrGlobalSwarmServiceNotScalable
	}

	switch {
	case svc.Spec.Mode.Replicated != nil && svc.Spec.Mode.Replicated.Replicas != nil:
		return *svc.Spec.Mode.Replicated.Replicas, nil
	case svc.Spec.Mode.ReplicatedJob != nil && svc.Spec.Mode.ReplicatedJob.TotalCompletions != nil:
		return *svc.Spec.Mode.ReplicatedJob.TotalCompletions, nil
	default:
		return 1, nil
	}
}

// LoadSwarmStack loads a Docker Swarm stack using the provided project and deploy configuration.
func LoadSwarmStack(dockerCli command.Cli, project *types.Project,
	deployConfig *deploy.Config, externalWorkingDir string,
) (*composetypes.Config, *options.Deploy, error) {
	return loadSwarmStack(dockerCli, project, deployConfig, externalWorkingDir, slog.Default().With("stack", deployConfig.Name))
}

func loadSwarmStack(dockerCli command.Cli, project *types.Project,
	deployConfig *deploy.Config, externalWorkingDir string, log *slog.Logger,
) (*composetypes.Config, *options.Deploy, error) {
	secretValues, configValues, err := swarmObjectValues(project)
	if err != nil {
		return nil, nil, err
	}

	if err = validateSharedSwarmObjects(project, secretValues, configValues); err != nil {
		return nil, nil, err
	}

	servicePrivileges, err := swarmServicePrivileges(project)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to apply security_opt: %w", err)
	}

	// The Docker CLI's own stack loader used below doesn't understand the
	// Compose Specification's "include" directive, so a file that still
	// contains a literal "include:" key would be rejected by that loader's
	// schema. Only when includes are actually used do we substitute the
	// already-resolved project (with includes merged in) for the original
	// files; the common, include-free case keeps using project.ComposeFiles
	// directly and is unaffected by the resolved-project round trip.
	var resolved []byte

	if composeFilesUseInclude(project.ComposeFiles) {
		resolved, err = marshalResolvedSwarmCompose(project, secretValues, configValues)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to prepare resolved compose file: %w", err)
		}
	}

	opts := options.Deploy{
		Namespace:         deployConfig.Name,
		ResolveImage:      swarmInternal.ResolveImageAlways,
		SendRegistryAuth:  true,
		Prune:             deployConfig.RemoveOrphans,
		Detach:            false,
		SecretValues:      secretValues,
		ConfigValues:      configValues,
		ServicePrivileges: servicePrivileges,
		Timeout:           deployConfig.Timeout.Duration(),
	}

	cfg, err := swarmInternal.LoadComposefile(dockerCli, project, deployConfig.Internal.Environment, externalWorkingDir, resolved, log)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to load compose file: %w", err)
	}

	// The Swarm loader reads the original files, which omit the inferred job instance.
	for i := range cfg.Services {
		svc := &cfg.Services[i]
		if instance, ok := project.Services[svc.Name].Labels[DocoCDJobLabels.JobInstance]; ok {
			if svc.Labels == nil {
				svc.Labels = make(map[string]string)
			}

			svc.Labels[DocoCDJobLabels.JobInstance] = instance
		}
	}

	if err = setConfigHashPrefixes(cfg, opts.Namespace, opts.ConfigValues); err != nil {
		return nil, nil, fmt.Errorf("failed to set config hash prefixes: %w", err)
	}

	if err = setSecretHashPrefixes(cfg, opts.Namespace, opts.SecretValues); err != nil {
		return nil, nil, fmt.Errorf("failed to set secret hash prefixes: %w", err)
	}

	return cfg, &opts, nil
}

// validateSharedSwarmObjects checks the secrets and configs with the shared label.
// A shared object must have an environment or content source and an explicit
// name. The default name contains the stack name, so other stacks cannot use it.
func validateSharedSwarmObjects(project *types.Project, secretValues, configValues map[string][]byte) error {
	if project == nil {
		return nil
	}

	for _, key := range slices.Sorted(maps.Keys(project.Secrets)) {
		if err := validateSharedSwarmObject(project.Name, contentDigestKindSecret, key, types.FileObjectConfig(project.Secrets[key]), secretValues); err != nil {
			return err
		}
	}

	for _, key := range slices.Sorted(maps.Keys(project.Configs)) {
		if err := validateSharedSwarmObject(project.Name, contentDigestKindConfig, key, types.FileObjectConfig(project.Configs[key]), configValues); err != nil {
			return err
		}
	}

	return nil
}

func validateSharedSwarmObject(projectName, kind, key string, obj types.FileObjectConfig, values map[string][]byte) error {
	shared, err := swarmInternal.SharedObjectEnabled(obj.Labels)
	if err != nil {
		return fmt.Errorf("%s %q: %w", kind, key, err)
	}

	if !shared {
		return nil
	}

	if obj.External {
		return fmt.Errorf("%s %q: an external %s cannot use the %s label", kind, key, kind, swarmInternal.SharedObjectLabel)
	}

	if _, ok := values[key]; !ok {
		return fmt.Errorf("%s %q: the %s label needs an environment or content source", kind, key, swarmInternal.SharedObjectLabel)
	}

	if obj.Name == "" || obj.Name == projectName+"_"+key {
		return fmt.Errorf("%s %q: a shared %s needs an explicit name that all stacks use", kind, key, kind)
	}

	return nil
}

// DeploySwarmStack deploys a Docker Swarm stack using the provided project and deploy configuration.
func DeploySwarmStack(ctx context.Context, dockerCli command.Cli, cfg *composetypes.Config, opts *options.Deploy) error {
	return swarmInternal.RunDeploy(ctx, dockerCli, opts, cfg)
}

// RemoveSwarmStack removes a Docker Swarm stack using the provided deploy configuration.
func RemoveSwarmStack(ctx context.Context, dockerCli command.Cli, namespace string) error {
	return RemoveSwarmStackWithLogger(ctx, dockerCli, namespace, nil)
}

// RemoveSwarmStackWithLogger records per-service removal details with the caller's logger.
func RemoveSwarmStackWithLogger(ctx context.Context, dockerCli command.Cli, namespace string, log *slog.Logger) error {
	opts := options.Remove{
		Namespaces: []string{namespace},
		Detach:     false,
		Logger:     log,
	}

	return swarmInternal.RunRemove(ctx, dockerCli, opts)
}

// stableSwarmMetadataLabels returns the subset of the deployment metadata that stays
// the same between deployments of an unchanged stack.
//
// These labels are safe to write into the task template (container labels, volume
// labels). Labels may only be added here if they change together with a change that
// legitimately recreates the tasks anyway (e.g. a renamed deployment or a re-pointed
// reference). Labels that differ between deployments of the same stack, such as the
// timestamp, the commit SHA or the source URL (which differs between webhook and poll
// triggers for the same repository), must never be added: swarm would recreate all
// tasks of every service on each deployment, see
// https://github.com/kimdre/doco-cd/issues/1153.
//
// The working directory is not stable either: every revision is deployed from its own
// immutable artifact directory, so it changes with every new commit, see
// https://github.com/kimdre/doco-cd/issues/1909.
func stableSwarmMetadataLabels(deployConfig *deploy.Config, payload *webhook.ParsedPayload) map[string]string {
	return map[string]string{
		DocoCDLabels.Metadata.Manager:        app.Name,
		DocoCDLabels.Deployment.Name:         deployConfig.Name,
		DocoCDLabels.Deployment.ConfigTarget: deployConfig.Internal.ConfigTarget,
		DocoCDLabels.Deployment.TargetRef:    ExtractOciArtifactTag(deployConfig.Reference),
		DocoCDLabels.Source.Type:             SourceTypeLabelValue(string(payload.Source), string(deployConfig.Source)),
		DocoCDLabels.Source.Name:             payload.FullName,
	}
}

// addSwarmServiceLabels adds custom labels to the services in a Docker Swarm stack.
//
// The full deployment metadata is set as service-level labels (ServiceSpec.Labels)
// via Deploy.Labels. Container labels are part of the task template, so updating
// them on every deployment would make swarm recreate the tasks of every service in
// the stack, even when nothing about the service actually changed.
//
// The stable subset of the metadata is additionally set as container labels (via
// s.Labels), so the containers remain identifiable via e.g.
// `docker ps --filter label=cd.doco.deployment.name=...` on worker nodes, where the
// service spec is not available.
//
// Cert expiry/rotatable/state labels are applied per-service via
// applyCertRotationLabelsToService, so only services actually using a rotated certificate carry
// them. project resolves those references and may be nil, in which case no cert labels are added.
func addSwarmServiceLabels(stack *composetypes.Config, project *types.Project, deployConfig *deploy.Config, payload *webhook.ParsedPayload,
	sourceURL, repoDir, appVersion, timestamp, latestCommit, projectHash string,
) {
	stableLabels := stableSwarmMetadataLabels(deployConfig, payload)

	sharedServiceSpecLabels := map[string]string{
		DocoCDLabels.Metadata.Version:               appVersion,
		DocoCDLabels.Deployment.Timestamp:           timestamp,
		DocoCDLabels.Deployment.WorkingDir:          repoDir,
		DocoCDLabels.Deployment.ComposeHash:         projectHash,
		DocoCDLabels.Deployment.Trigger:             payload.TriggerString(),
		DocoCDLabels.Deployment.CommitSHA:           latestCommit,
		DocoCDLabels.Deployment.ConfigHash:          deployConfig.Internal.Hash,
		DocoCDLabels.Deployment.AutoDiscovery:       strconv.FormatBool(deployConfig.AutoDiscovery.Enabled),
		DocoCDLabels.Deployment.AutoDiscoveryConfig: MarshalAutoDiscoveryConfig(deployConfig.AutoDiscovery),
		DocoCDLabels.Source.URL:                     resolveSourceURLLabel(sourceURL, payload),
		DocoCDLabels.Source.ConfigRevision:          deployConfig.Internal.ConfigSourceRevision,
		DocoCDLabels.Source.ConfigWorkingDir:        deployConfig.Internal.ConfigSourceWorkingDir,
	}

	// Only a service-level label: a changed definition must not recreate the tasks.
	if deployConfig.Internal.InlineFingerprint != "" {
		sharedServiceSpecLabels[DocoCDLabels.Deployment.InlineFingerprint] = deployConfig.Internal.InlineFingerprint
	}

	maps.Copy(sharedServiceSpecLabels, stableLabels)

	for i, s := range stack.Services {
		if s.Deploy.Labels == nil {
			s.Deploy.Labels = make(map[string]string)
		}

		maps.Copy(s.Deploy.Labels, sharedServiceSpecLabels)

		if project != nil {
			if projectService, ok := project.Services[s.Name]; ok {
				applyCertRotationLabelsToService(s.Deploy.Labels, projectService, project, deployConfig)
			}
		}

		if s.Labels == nil {
			s.Labels = make(map[string]string)
		}

		maps.Copy(s.Labels, stableLabels)

		stack.Services[i] = s
	}
}

// addSwarmVolumeLabels adds custom labels to the volumes in a Docker Swarm stack.
//
// Volume labels end up in the mount options of the task template, so only the stable
// subset of the deployment metadata may be set here. Volumes are looked up by their
// stack namespace label and doco-cd labels are ignored when comparing volume configs,
// so deployment metadata such as the timestamp is intentionally left out.
func addSwarmVolumeLabels(stack *composetypes.Config, deployConfig *deploy.Config, payload *webhook.ParsedPayload) {
	customLabels := stableSwarmMetadataLabels(deployConfig, payload)

	for i, v := range stack.Volumes {
		if v.Labels == nil {
			v.Labels = make(map[string]string)
		}

		maps.Copy(v.Labels, customLabels)

		stack.Volumes[i] = v
	}
}

// addSwarmConfigLabels adds custom labels to the configs in a Docker Swarm stack.
func addSwarmConfigLabels(stack *composetypes.Config, deployConfig *deploy.Config, payload *webhook.ParsedPayload,
	sourceURL, repoDir, appVersion, timestamp, latestCommit string,
) {
	customLabels := map[string]string{
		DocoCDLabels.Metadata.Manager:      app.Name,
		DocoCDLabels.Metadata.Version:      appVersion,
		DocoCDLabels.Deployment.Name:       deployConfig.Name,
		DocoCDLabels.Deployment.Timestamp:  timestamp,
		DocoCDLabels.Deployment.WorkingDir: repoDir,
		DocoCDLabels.Deployment.Trigger:    payload.TriggerString(),
		DocoCDLabels.Deployment.CommitSHA:  latestCommit,
		DocoCDLabels.Deployment.TargetRef:  ExtractOciArtifactTag(deployConfig.Reference),
		DocoCDLabels.Source.Type:           SourceTypeLabelValue(string(payload.Source), string(deployConfig.Source)),
		DocoCDLabels.Source.Name:           payload.FullName,
		DocoCDLabels.Source.URL:            resolveSourceURLLabel(sourceURL, payload),
	}

	for i, c := range stack.Configs {
		if c.Labels == nil {
			c.Labels = make(map[string]string)
		}

		maps.Copy(c.Labels, swarmObjectLabels(c.Labels, customLabels))

		stack.Configs[i] = c
	}
}

func addSwarmSecretLabels(stack *composetypes.Config, deployConfig *deploy.Config, payload *webhook.ParsedPayload,
	sourceURL, repoDir, appVersion, timestamp, latestCommit string,
) {
	customLabels := map[string]string{
		DocoCDLabels.Metadata.Manager:      app.Name,
		DocoCDLabels.Metadata.Version:      appVersion,
		DocoCDLabels.Deployment.Name:       deployConfig.Name,
		DocoCDLabels.Deployment.Timestamp:  timestamp,
		DocoCDLabels.Deployment.WorkingDir: repoDir,
		DocoCDLabels.Deployment.Trigger:    payload.TriggerString(),
		DocoCDLabels.Deployment.CommitSHA:  latestCommit,
		DocoCDLabels.Deployment.TargetRef:  ExtractOciArtifactTag(deployConfig.Reference),
		DocoCDLabels.Source.Type:           SourceTypeLabelValue(string(payload.Source), string(deployConfig.Source)),
		DocoCDLabels.Source.Name:           payload.FullName,
		DocoCDLabels.Source.URL:            resolveSourceURLLabel(sourceURL, payload),
	}

	for i, s := range stack.Secrets {
		if s.Labels == nil {
			s.Labels = make(map[string]string)
		}

		maps.Copy(s.Labels, swarmObjectLabels(s.Labels, customLabels))

		stack.Secrets[i] = s
	}
}

// swarmObjectLabels returns the doco-cd labels for a secret or config.
// A shared object gets only the manager and version labels. The other labels
// describe one deployment, and the first stack that creates the object sets them.
func swarmObjectLabels(objectLabels, customLabels map[string]string) map[string]string {
	if shared, _ := swarmInternal.SharedObjectEnabled(objectLabels); !shared {
		return customLabels
	}

	return map[string]string{
		DocoCDLabels.Metadata.Manager: customLabels[DocoCDLabels.Metadata.Manager],
		DocoCDLabels.Metadata.Version: customLabels[DocoCDLabels.Metadata.Version],
	}
}

// SetConfigHashPrefixes generates hashes for the config definitions in the stack config
// and adds them to the config names as suffixes to trigger a redeployment when they change (Only works in Docker Swarm mode).
func SetConfigHashPrefixes(stack *composetypes.Config, namespace string) error {
	return setConfigHashPrefixes(stack, namespace, nil)
}

// setConfigHashPrefixes works like SetConfigHashPrefixes. For a config with an
// entry in values, it hashes the value instead of the file, and the default
// name uses the config key.
func setConfigHashPrefixes(stack *composetypes.Config, namespace string, values map[string][]byte) error {
	for key, c := range stack.Configs {
		if c.External.External {
			// Skip external configs, they are not managed by the stack
			continue
		}

		content, baseName, err := hashPrefixSource(key, c.File, values, "config")
		if err != nil {
			return err
		}

		hash, err := generateShortHash(content)
		if err != nil {
			return fmt.Errorf("failed to generate hash for config %s: %w", c.Name, err)
		}

		if c.Name == "" {
			c.Name = fmt.Sprintf("%s_%s", namespace, baseName)
		}

		if err := validateSwarmBaseNameLength(c.Name, "config"); err != nil {
			return err
		}

		// The converter looks up the config by key, then uses its hashed name.
		c.Name = fmt.Sprintf("%s_%s", c.Name, hash)
		stack.Configs[key] = c
	}

	return nil
}

// SetSecretHashPrefixes generates hashes for the secret definitions in the stack config
// and adds them to the secret names as suffixes to trigger a redeployment when they change (Only works in Docker Swarm mode).
func SetSecretHashPrefixes(stack *composetypes.Config, namespace string) error {
	return setSecretHashPrefixes(stack, namespace, nil)
}

// setSecretHashPrefixes works like SetSecretHashPrefixes. For a secret with an
// entry in values, it hashes the value instead of the file, and the default
// name uses the secret key.
func setSecretHashPrefixes(stack *composetypes.Config, namespace string, values map[string][]byte) error {
	for key, s := range stack.Secrets {
		if s.External.External {
			// Skip external secrets, they are not managed by the stack
			continue
		}

		content, baseName, err := hashPrefixSource(key, s.File, values, "secret")
		if err != nil {
			return err
		}

		hash, err := generateShortHash(content)
		if err != nil {
			return fmt.Errorf("failed to generate hash for secret %s: %w", s.Name, err)
		}

		if s.Name == "" {
			s.Name = fmt.Sprintf("%s_%s", namespace, baseName)
		}

		if err := validateSwarmBaseNameLength(s.Name, "secret"); err != nil {
			return err
		}

		s.Name = fmt.Sprintf("%s_%s", s.Name, hash)
		stack.Secrets[key] = s
	}

	return nil
}

// hashPrefixSource returns the data to hash and the default base name for a
// Swarm secret or config. A value from the environment or content source wins
// over the file. Its base name is the object key, because it has no file.
func hashPrefixSource(key, file string, values map[string][]byte, kind string) (io.Reader, string, error) {
	if value, ok := values[key]; ok {
		return bytes.NewReader(value), key, nil
	}

	contentBytes, err := os.ReadFile(file)
	if err != nil {
		return nil, "", fmt.Errorf("failed to read %s file %s: %w", kind, file, err)
	}

	return bytes.NewReader(contentBytes), filepath.Base(file), nil
}

// generateShortHash generates a short hash from the provided data reader.
func generateShortHash(data io.Reader) (hash string, err error) {
	const length = 8

	h := sha256.New()

	_, err = io.Copy(h, data)
	if err != nil {
		return "", fmt.Errorf("failed to generate hash: %w", err)
	}

	hash = hex.EncodeToString(h.Sum(nil))
	if len(hash) > length {
		hash = hash[:length] // Shorten hash to n characters
	} else if hash == "" {
		return "", errors.New("empty hash")
	}

	return hash, nil
}

// validateSwarmBaseNameLength checks if the base name of a Swarm resource (config or secret)
// is within the allowed length limit (swarmBaseNameMaxLen).
func validateSwarmBaseNameLength(name, resourceType string) error {
	if name == "" {
		return fmt.Errorf("%s name must not be empty", resourceType)
	}

	if len(name) <= swarmBaseNameMaxLen {
		return nil
	}

	return fmt.Errorf(
		"%s name %q is too long (%d chars): max %d chars allowed before hash suffix (%d chars) to stay within Docker Swarm limit (%d)",
		resourceType, name, len(name), swarmBaseNameMaxLen, swarmHashSuffixLen, swarmResourceNameMaxLen)
}

// stripSwarmContentHashSuffix removes the content hash suffix from a Swarm config or secret name.
func stripSwarmContentHashSuffix(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}

	return swarmContentHashSuffixPattern.ReplaceAllString(name, "")
}

func declaredSharedSwarmGroups[T composetypes.SecretConfig | composetypes.ConfigObjConfig](objects map[string]T) set.Set[string] {
	groups := set.New[string]()

	for _, object := range objects {
		obj := composetypes.FileObjectConfig(object)
		if shared, _ := swarmInternal.SharedObjectEnabled(obj.Labels); shared && !obj.External.External {
			groups.Add(stripSwarmContentHashSuffix(obj.Name))
		}
	}

	return groups
}

// PruneStackConfigs removes old revisions of configs in a Docker Swarm stack,
// keeping only the specified number of recent revisions.
func PruneStackConfigs(ctx context.Context, client dockerClient.APIClient, namespace string, keepOldRevisions int, definitions map[string]composetypes.ConfigObjConfig) error {
	if keepOldRevisions < 0 {
		return nil
	}

	keepTotalRevisions := keepOldRevisions + 1

	// List all configs in the swarm
	configs, err := GetLabeledConfigs(ctx, client, swarmInternal.StackNamespaceLabel, namespace)
	if err != nil {
		return fmt.Errorf("failed to list configs: %w", err)
	}

	groupedConfigs := make(map[string][]swarmTypes.Config)

	for _, c := range configs {
		if c.Spec.Labels[swarmInternal.StackNamespaceLabel] == namespace {
			key := stripSwarmContentHashSuffix(c.Spec.Name)
			groupedConfigs[key] = append(groupedConfigs[key], c)
		}
	}

	for _, group := range groupedConfigs {
		sort.Slice(group, func(i, j int) bool {
			return group[i].Version.Index < group[j].Version.Index
		})

		removeTarget := len(group) - keepTotalRevisions
		if removeTarget <= 0 {
			continue
		}

		for _, c := range group[:removeTarget] {
			_, err = client.ConfigRemove(ctx, c.ID, dockerClient.ConfigRemoveOptions{})
			if err != nil {
				if strings.Contains(err.Error(), ErrIsInUse.Error()) {
					continue
				}

				return fmt.Errorf("failed to remove config %s: %w", c.ID, err)
			}
		}
	}

	return swarmInternal.PruneSharedConfigs(ctx, client, namespace, keepTotalRevisions, declaredSharedSwarmGroups(definitions), stripSwarmContentHashSuffix)
}

// PruneStackSecrets removes old revisions of secrets in a Docker Swarm stack,
// keeping only the specified number of recent revisions.
func PruneStackSecrets(ctx context.Context, client dockerClient.APIClient, namespace string, keepOldRevisions int, definitions map[string]composetypes.SecretConfig) error {
	if keepOldRevisions < 0 {
		return nil
	}

	keepTotalRevisions := keepOldRevisions + 1

	// List all secrets in the swarm
	secrets, err := GetLabeledSecrets(ctx, client, swarmInternal.StackNamespaceLabel, namespace)
	if err != nil {
		return fmt.Errorf("failed to list secrets: %w", err)
	}

	groupedSecrets := make(map[string][]swarmTypes.Secret)

	for _, s := range secrets {
		if s.Spec.Labels[swarmInternal.StackNamespaceLabel] == namespace {
			key := stripSwarmContentHashSuffix(s.Spec.Name)
			groupedSecrets[key] = append(groupedSecrets[key], s)
		}
	}

	for _, group := range groupedSecrets {
		sort.Slice(group, func(i, j int) bool {
			return group[i].Version.Index < group[j].Version.Index
		})

		removeTarget := len(group) - keepTotalRevisions
		if removeTarget <= 0 {
			continue
		}

		for _, s := range group[:removeTarget] {
			_, err = client.SecretRemove(ctx, s.ID, dockerClient.SecretRemoveOptions{})
			if err != nil {
				if strings.Contains(err.Error(), ErrIsInUse.Error()) {
					continue
				}

				return fmt.Errorf("failed to remove secret %s: %w", s.ID, err)
			}
		}
	}

	return swarmInternal.PruneSharedSecrets(ctx, client, namespace, keepTotalRevisions, declaredSharedSwarmGroups(definitions), stripSwarmContentHashSuffix)
}

// RestartService restarts long-running Swarm services by bumping ForceUpdate.
// For job-mode services (replicated-job/global-job), it returns ErrJobServiceRestartNotSupported.
func RestartService(ctx context.Context, cli dockerClient.APIClient, serviceName string) error {
	result, err := cli.ServiceInspect(ctx, serviceName, dockerClient.ServiceInspectOptions{
		InsertDefaults: true,
	})
	if err != nil {
		return fmt.Errorf("inspect service %s: %w", serviceName, err)
	}

	svc := result.Service

	// Job services cannot be updated with UpdateConfig present; treat restart as a no-op.
	if svc.Spec.Mode.ReplicatedJob != nil || svc.Spec.Mode.GlobalJob != nil {
		return ErrJobServiceRestartNotSupported
	}

	spec := svc.Spec
	if spec.TaskTemplate.ForceUpdate == 0 {
		spec.TaskTemplate.ForceUpdate = 1
	} else {
		spec.TaskTemplate.ForceUpdate++
	}

	_, err = cli.ServiceUpdate(ctx, svc.ID, dockerClient.ServiceUpdateOptions{
		Version: svc.Version,
		Spec:    spec,
	})
	if err != nil {
		return fmt.Errorf("update service %s: %w", swarmInternal.ServiceIdentity(svc.Spec.Name, svc.ID), err)
	}

	return nil
}

// scheduledRestartReplicas returns the intended replica count for a restart-mode
// scheduled Swarm service, read from the JobRestartReplicas label that is set at
// deploy time when the service is pinned to 0 replicas. Defaults to 1.
func scheduledRestartReplicas(spec swarmTypes.ServiceSpec) uint64 {
	replicas := uint64(1)

	if spec.TaskTemplate.ContainerSpec == nil || spec.TaskTemplate.ContainerSpec.Labels == nil {
		return replicas
	}

	raw, ok := spec.TaskTemplate.ContainerSpec.Labels[docoCDJobLabelNames.JobRestartReplicas]
	if !ok {
		return replicas
	}

	if v, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64); err == nil && v > 0 {
		replicas = v
	}

	return replicas
}

// RestartScheduledSwarmService runs a restart-mode scheduled Swarm service on its
// schedule. Classic replicated scheduled services are deployed at 0 replicas so
// they do not run on deployment; this scales them up to their intended replica
// count (forcing a task re-run) when the schedule fires. Services that cannot be
// scaled to 0 (e.g. global) fall back to a ForceUpdate bump.
func RestartScheduledSwarmService(ctx context.Context, dockerCLI command.Cli, serviceName string) error {
	apiClient := dockerCLI.Client()

	result, err := apiClient.ServiceInspect(ctx, serviceName, dockerClient.ServiceInspectOptions{
		InsertDefaults: true,
	})
	if err != nil {
		return fmt.Errorf("inspect service %s: %w", serviceName, err)
	}

	svc := result.Service

	if svc.Spec.Mode.Replicated != nil {
		replicas := scheduledRestartReplicas(svc.Spec)
		_, err = swarmInternal.ScaleService(ctx, dockerCLI, serviceName, replicas, false, true)

		return err
	}

	return RestartService(ctx, apiClient, serviceName)
}

// RerunJobService attempts to retrigger a Swarm job service (`replicated-job` or `global-job`)
// by updating the service spec (bumping a dummy label), causing Swarm to create new job tasks.
//
// Note: Swarm does not allow UpdateConfig / RollbackConfig on job-mode services, so we must
// strip those fields before calling ServiceUpdate.
func RerunJobService(ctx context.Context, cli dockerClient.APIClient, serviceName string) error {
	result, err := cli.ServiceInspect(ctx, serviceName, dockerClient.ServiceInspectOptions{
		InsertDefaults: true,
	})
	if err != nil {
		return fmt.Errorf("inspect service %s: %w", serviceName, err)
	}

	svc := result.Service

	isReplicatedJob := svc.Spec.Mode.ReplicatedJob != nil

	isGlobalJob := svc.Spec.Mode.GlobalJob != nil
	if !isReplicatedJob && !isGlobalJob {
		return ErrNotAJobService
	}

	spec := svc.Spec
	if spec.Labels == nil {
		spec.Labels = map[string]string{}
	}

	// Change a no-op label to force a spec update.
	spec.Labels[docoCDJobLabelNames.JobLastRun] = time.Now().UTC().Format(time.RFC3339)

	// Jobs may not have an update config (daemon returns InvalidArgument otherwise).
	spec.UpdateConfig = nil
	spec.RollbackConfig = nil

	_, err = cli.ServiceUpdate(ctx, svc.ID, dockerClient.ServiceUpdateOptions{
		Version: svc.Version,
		Spec:    spec,
	})
	if err != nil {
		return fmt.Errorf("update (rerun) job service %s: %w", swarmInternal.ServiceIdentity(svc.Spec.Name, svc.ID), err)
	}

	return nil
}

// ErrSwarmServiceAlreadyStopped indicates a replicated service was already
// scaled to 0 replicas, so there is nothing to stop or restore.
var ErrSwarmServiceAlreadyStopped = errors.New("swarm service is already scaled to 0 replicas")

// StopSwarmService temporarily stops a swarm service by scaling it to 0 replicas
// and waiting until its tasks have actually terminated.
// It returns the original replica count so the caller can restore it later via
// StartSwarmService.
//
// Waiting matters for the primary use case of this feature (consistent cold
// backups): ServiceUpdate only records the intent to scale down, so without
// waiting the scheduled job would start while the target's containers are
// still shutting down and flushing to disk.
//
// timeoutOverride, when non-nil, is used explicitly as the wait deadline
// (this is how cd.doco.job.stop_services.timeout is applied). When nil, the
// service's own configured Spec.TaskTemplate.ContainerSpec.StopGracePeriod is
// honored (plus a small buffer for scheduling overhead), falling back to
// DefaultStopServicesTimeout if the service has no grace period configured.
// This prevents a service declaring a long grace period from having its
// shutdown wait time out prematurely.
//
// Global-mode services cannot be scaled to 0; the function returns
// (0, ErrGlobalSwarmServiceNotScalable) so the caller can skip them gracefully.
// A replicated service that is already at 0 replicas returns
// (0, ErrSwarmServiceAlreadyStopped).
//
// The serviceName must be the full swarm-scoped name (e.g. "mystack_myservice").
// In the cd.doco.job.stop_services label, cross-stack services are expressed as
// "stack/service" and resolved to "stack_service" before calling this function.
func StopSwarmService(ctx context.Context, dockerCLI command.Cli, serviceName string, timeoutOverride *time.Duration) (originalReplicas uint64, err error) {
	result, err := dockerCLI.Client().ServiceInspect(ctx, serviceName, dockerClient.ServiceInspectOptions{})
	if err != nil {
		return 0, fmt.Errorf("inspect service %s: %w", serviceName, err)
	}

	svc := result.Service

	// Global and global-job services cannot be scaled to 0.
	if svc.Spec.Mode.Global != nil || svc.Spec.Mode.GlobalJob != nil {
		return 0, ErrGlobalSwarmServiceNotScalable
	}

	// Determine the current (intended) replica count.
	var replicas uint64

	switch {
	case svc.Spec.Mode.Replicated != nil && svc.Spec.Mode.Replicated.Replicas != nil:
		replicas = *svc.Spec.Mode.Replicated.Replicas
	case svc.Spec.Mode.ReplicatedJob != nil && svc.Spec.Mode.ReplicatedJob.TotalCompletions != nil:
		replicas = *svc.Spec.Mode.ReplicatedJob.TotalCompletions
	default:
		replicas = 1
	}

	if replicas == 0 {
		return 0, ErrSwarmServiceAlreadyStopped
	}

	// Scale to 0.
	if _, err := swarmInternal.ScaleService(ctx, dockerCLI, serviceName, 0, false, false); err != nil {
		return 0, fmt.Errorf("scale to 0: %w", err)
	}

	waitTimeout := resolveSwarmStopWaitTimeout(timeoutOverride, svc.Spec.TaskTemplate.ContainerSpec)

	if err := waitForSwarmServiceTasksStopped(ctx, dockerCLI, svc.ID, serviceName, waitTimeout); err != nil {
		return replicas, err
	}

	return replicas, nil
}

// resolveSwarmStopWaitTimeout determines the wait deadline used by waitForSwarmServiceTasksStopped:
// an explicit override always wins; failing that, the service's own configured StopGracePeriod plus a small observation
// buffer is used, falling back to DefaultStopServicesTimeout when unset.
func resolveSwarmStopWaitTimeout(timeoutOverride *time.Duration, containerSpec *swarmTypes.ContainerSpec) time.Duration {
	if timeoutOverride != nil {
		return *timeoutOverride
	}

	if containerSpec != nil && containerSpec.StopGracePeriod != nil {
		return *containerSpec.StopGracePeriod + swarmStopWaitBuffer
	}

	return DefaultStopServicesTimeout
}

// waitForSwarmServiceTasksStopped blocks until the given service has no tasks
// left in a live state, or until timeout elapses.
//
// swarm.ScaleService(wait=true) is not sufficient here: it delegates to the
// Docker CLI progress writer, which short-circuits for a service scaled to 0
// and therefore returns before the tasks have actually shut down.
func waitForSwarmServiceTasksStopped(ctx context.Context, dockerCLI command.Cli, serviceID, serviceName string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = DefaultStopServicesTimeout
	}

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(swarmTaskPollInterval)
	defer ticker.Stop()

	for {
		tasks, err := dockerCLI.Client().TaskList(waitCtx, dockerClient.TaskListOptions{
			Filters: make(dockerClient.Filters).Add("service", serviceID),
		})
		if err != nil {
			if waitCtx.Err() != nil && ctx.Err() == nil {
				return fmt.Errorf("timed out after %s waiting for task(s) of service %s to stop", timeout, swarmInternal.ServiceIdentity(serviceName, serviceID))
			}

			return fmt.Errorf("list tasks of service %s: %w", swarmInternal.ServiceIdentity(serviceName, serviceID), err)
		}

		live := 0

		for _, task := range tasks.Items {
			// A task still occupies resources (and may still be writing to
			// volumes) until it reaches a terminal state.
			if !swarmTaskIsTerminal(task.Status.State) {
				live++
			}
		}

		if live == 0 {
			return nil
		}

		select {
		case <-waitCtx.Done():
			return fmt.Errorf("timed out after %s waiting for %d task(s) of service %s to stop", timeout, live, swarmInternal.ServiceIdentity(serviceName, serviceID))
		case <-ticker.C:
		}
	}
}

// StartSwarmService restores a previously stopped swarm service to the given
// replica count. It is the counterpart to StopSwarmService and is typically
// called in a deferred function to guarantee the service is restarted even when
// the scheduled job fails.
//
// A replicas value of 0 means StopSwarmService never actually stopped the
// service (global-mode, or already scaled to 0), so there is nothing to restore.
//
// The serviceName must be the full swarm-scoped name (e.g. "mystack_myservice").
func StartSwarmService(ctx context.Context, dockerCLI command.Cli, serviceName string, replicas uint64) error {
	if replicas == 0 {
		return nil
	}

	if _, err := swarmInternal.ScaleService(ctx, dockerCLI, serviceName, replicas, false, false); err != nil {
		return fmt.Errorf("scale back to %d: %w", replicas, err)
	}

	return nil
}
