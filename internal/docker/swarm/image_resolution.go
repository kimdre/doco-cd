package swarm

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/distribution/reference"
	"github.com/docker/cli/cli/compose/convert"
	swarmTypes "github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
)

// resolveUnchangedImage pins the image in spec to its current registry digest.
// If the registry lookup fails, it keeps the digest and the platforms of the
// live service. Otherwise, Swarm would replace running tasks with tasks for a
// bare tag, which nodes reject while they cannot reach the registry.
//
// It returns false without a lookup if the image reference changed or if the
// live service has no digest. The Docker client must resolve the image then.
//
// The lookup replaces the one of the Docker client. The client reports a failed
// lookup only after it has submitted the update, and a second lookup could fail
// on its own and would count against registry rate limits.
func resolveUnchangedImage(ctx context.Context, apiClient client.DistributionAPIClient, log *slog.Logger,
	service deployedService, spec *swarmTypes.ServiceSpec, live swarmTypes.ServiceSpec, encodedAuth string,
) bool {
	image := spec.TaskTemplate.ContainerSpec.Image

	if live.TaskTemplate.ContainerSpec == nil || image != live.Labels[convert.LabelImage] {
		return false
	}

	liveRef, err := reference.ParseNormalizedNamed(live.TaskTemplate.ContainerSpec.Image)
	if err != nil {
		return false
	}

	if _, pinned := liveRef.(reference.Digested); !pinned {
		return false
	}

	ref, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return false
	}

	ref = reference.TagNameOnly(ref)

	result, err := apiClient.DistributionInspect(ctx, reference.FamiliarString(ref),
		client.DistributionInspectOptions{EncodedRegistryAuth: encodedAuth})
	if err != nil {
		if log != nil {
			log.Warn("failed to resolve image digest, keeping the deployed image",
				append(ServiceLogAttrs(service.name, service.id),
					slog.String("image", live.TaskTemplate.ContainerSpec.Image), slog.Any("error", err))...)
		}

		spec.TaskTemplate.ContainerSpec.Image = live.TaskTemplate.ContainerSpec.Image

		if live.TaskTemplate.Placement != nil {
			setPlatforms(&spec.TaskTemplate, live.TaskTemplate.Placement.Platforms)
		}

		return true
	}

	if _, pinned := ref.(reference.Digested); !pinned {
		pinnedRef, err := reference.WithDigest(ref, result.Descriptor.Digest)
		if err != nil {
			return false
		}

		ref = pinnedRef
	}

	spec.TaskTemplate.ContainerSpec.Image = reference.FamiliarString(ref)

	// Convert platforms like the Docker client, so a successful lookup does not
	// change the submitted spec.
	var platforms []swarmTypes.Platform

	for _, p := range result.Platforms {
		// Skip attestations in the image index.
		if p.OS == "unknown" || p.Architecture == "unknown" {
			continue
		}

		platform := swarmTypes.Platform{Architecture: p.Architecture, OS: p.OS}
		// Nodes report a variant such as armv7l instead of arm.
		// See https://github.com/moby/swarmkit/issues/2294.
		if strings.EqualFold(p.Architecture, "arm") {
			platform.Architecture = ""
		}

		if !slices.Contains(platforms, platform) {
			platforms = append(platforms, platform)
		}
	}

	setPlatforms(&spec.TaskTemplate, platforms)

	return true
}

// setPlatforms replaces the placement so that it does not change a shared one.
func setPlatforms(task *swarmTypes.TaskSpec, platforms []swarmTypes.Platform) {
	if len(platforms) == 0 {
		return
	}

	placement := swarmTypes.Placement{}
	if task.Placement != nil {
		placement = *task.Placement
	}

	placement.Platforms = platforms
	task.Placement = &placement
}
