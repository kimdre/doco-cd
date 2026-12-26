package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"slices"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/containerd/errdefs"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/common/types/set"
)

const composeSecretsDir = "/run/secrets"

// startSelfService starts the self service through Compose. Compose writes
// secrets and configs with an environment or content source into a container
// only when it starts it, so a plain container start would lose them.
// Compose leaves replicas that already run alone.
func startSelfService(ctx context.Context, service api.Compose, project *types.Project, name string) error {
	// Dependencies are already deployed. Drop them so the start does not wait for them.
	selfProject, err := project.WithSelectedServices([]string{name}, types.IgnoreDependencies)
	if err != nil {
		return fmt.Errorf("select the self service: %w", err)
	}

	return service.Start(ctx, project.Name, api.StartOptions{Project: selfProject, Services: []string{name}})
}

// Relative secret targets already fall under /run/secrets. Compose extracts
// relative config targets from the container root.
func injectedFileTargets(service types.ServiceConfig) []string {
	var targets []string

	for _, secret := range service.Secrets {
		if path.IsAbs(secret.Target) {
			targets = append(targets, secret.Target)
		}
	}

	for _, config := range service.Configs {
		target := config.Target
		if target == "" {
			target = config.Source
		}

		targets = append(targets, path.Join("/", target))
	}

	return targets
}

// findInjectedFiles returns the files that Compose wrote into a running
// container. They exist only in its writable layer, so a container created from
// the same settings does not have them. A changed file counts as injected when
// it is below /run/secrets, is named by a *_FILE setting, or is listed in targets.
func findInjectedFiles(
	ctx context.Context, apiClient client.APIClient, inspect container.InspectResponse, targets []string, log *slog.Logger,
) ([]string, error) {
	diff, err := apiClient.ContainerDiff(ctx, inspect.ID, client.ContainerDiffOptions{})
	if err != nil {
		// A restricted socket proxy can deny this call. Setups without injected
		// files must keep working there.
		if errdefs.IsPermissionDenied(err) && (inspect.Config == nil || inspect.Config.Labels[DocoCDLabels.Deployment.ContentDigest] == "") {
			log.Warn("self-update: Docker denied listing changed files, secrets and configs with an environment or content source are not carried over",
				slog.Any("error", err))

			return nil, nil
		}

		return nil, fmt.Errorf("list changed files: %w", err)
	}

	candidates := set.New[string]()
	for _, target := range targets {
		candidates.Add(cleanContainerPath(target))
	}

	if inspect.Config != nil {
		for _, env := range inspect.Config.Env {
			if key, value, _ := strings.Cut(env, "="); strings.HasSuffix(key, "_FILE") && path.IsAbs(value) {
				candidates.Add(cleanContainerPath(value))
			}
		}
	}

	var files []string

	for _, change := range diff.Changes {
		file := cleanContainerPath(change.Path)
		if change.Kind == container.ChangeDelete || !path.IsAbs(file) {
			continue
		}

		if (!candidates.Contains(file) && !strings.HasPrefix(file, composeSecretsDir+"/")) || isMounted(inspect.Mounts, file) {
			continue
		}

		stat, err := apiClient.ContainerStatPath(ctx, inspect.ID, client.ContainerStatPathOptions{Path: file})
		if errdefs.IsNotFound(err) {
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("inspect injected file %s: %w", file, err)
		}

		if stat.Stat.Mode.IsRegular() {
			files = append(files, file)
		}
	}

	slices.Sort(files)

	return slices.Compact(files), nil
}

// cleanContainerPath resolves the /var/run link, so that a mount declared below
// /var/run matches the changed path that Docker reports below /run.
func cleanContainerPath(file string) string {
	file = path.Clean(file)
	if file == "/var/run" {
		return "/run"
	}

	if rest, ok := strings.CutPrefix(file, "/var/run/"); ok {
		return "/run/" + rest
	}

	return file
}

// isMounted reports whether file is a mount or lies below one. Mounts are
// recreated from the container settings. Writing to them would change host data.
func isMounted(mounts []container.MountPoint, file string) bool {
	return slices.ContainsFunc(mounts, func(mount container.MountPoint) bool {
		destination := cleanContainerPath(mount.Destination)

		return file == destination || strings.HasPrefix(file, strings.TrimSuffix(destination, "/")+"/")
	})
}

// copyInjectedFiles copies files between containers and keeps their owner and
// mode. The content only passes through memory and is never written to disk.
func copyInjectedFiles(ctx context.Context, apiClient client.APIClient, fromID, toID string, files []string) error {
	if len(files) == 0 {
		return nil
	}

	var archive bytes.Buffer

	writer := tar.NewWriter(&archive)

	for _, file := range files {
		if err := appendContainerFile(ctx, apiClient, writer, fromID, file); err != nil {
			return fmt.Errorf("read injected file %s: %w", file, err)
		}
	}

	if err := writer.Close(); err != nil {
		return fmt.Errorf("pack injected files: %w", err)
	}

	if _, err := apiClient.CopyToContainer(ctx, toID, client.CopyToContainerOptions{
		DestinationPath: "/",
		Content:         &archive,
	}); err != nil {
		return fmt.Errorf("write injected files: %w", err)
	}

	return nil
}

// appendContainerFile adds one regular file to the archive under its full path.
func appendContainerFile(ctx context.Context, apiClient client.APIClient, writer *tar.Writer, containerID, file string) error {
	source, err := apiClient.CopyFromContainer(ctx, containerID, client.CopyFromContainerOptions{SourcePath: file})
	if err != nil {
		return err
	}
	defer source.Content.Close() // nolint:errcheck

	reader := tar.NewReader(source.Content)

	header, err := reader.Next()
	if err != nil {
		return err
	}

	if header.Typeflag != tar.TypeReg {
		return errors.New("not a regular file")
	}

	header.Name = strings.TrimPrefix(file, "/")

	if err = writer.WriteHeader(header); err != nil {
		return err
	}

	_, err = io.Copy(writer, reader) // #nosec G110 -- the archive comes from the local Docker daemon.

	return err
}
