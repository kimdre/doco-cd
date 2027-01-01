package swarm

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/docker/cli/cli/compose/convert"
	"github.com/moby/moby/api/types/registry"
	swarmTypes "github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/kimdre/doco-cd/internal/docker/options"
)

type imageResolutionClient struct {
	artifactRecoveryClient
	lookups   []string
	digest    digest.Digest
	lookupErr error
}

func (c *imageResolutionClient) DistributionInspect(_ context.Context, image string, _ client.DistributionInspectOptions) (client.DistributionInspectResult, error) {
	c.lookups = append(c.lookups, image)
	if c.lookupErr != nil {
		return client.DistributionInspectResult{}, c.lookupErr
	}

	return client.DistributionInspectResult{DistributionInspect: registry.DistributionInspect{
		Descriptor: ocispec.Descriptor{Digest: c.digest},
		Platforms: []ocispec.Platform{
			{OS: "linux", Architecture: "amd64"},
			{OS: "linux", Architecture: "arm", Variant: "v6"},
			{OS: "linux", Architecture: "arm", Variant: "v7"},
			{OS: "unknown", Architecture: "unknown"},
		},
	}}, nil
}

func TestDeployServicesResolvesImages(t *testing.T) {
	t.Parallel()

	var (
		oldDigest     = digest.FromString("old")
		newDigest     = digest.FromString("new")
		livePlatforms = []swarmTypes.Platform{{OS: "linux", Architecture: "riscv64"}}
		newPlatforms  = []swarmTypes.Platform{{OS: "linux", Architecture: "amd64"}, {OS: "linux"}}
		pinned        = "example:1@" + oldDigest.String()
		errLookup     = errors.New("toomanyrequests")

		malformedDigest = digest.Digest("sha256:invalid")
		truncatedDigest = newDigest[:len("sha256:")+32]
	)

	for _, tc := range []struct {
		name          string
		image         string
		liveLabel     string
		liveImage     string
		lookupErr     error
		badDigest     *digest.Digest // replaces newDigest in the lookup result
		want          string
		wantPlatforms []swarmTypes.Platform
		wantLookup    string // empty if the Docker client resolves the image
	}{
		{
			name: "failed lookup keeps the deployed digest", image: "example:1", liveLabel: "example:1", liveImage: pinned,
			lookupErr: errLookup, want: pinned, wantPlatforms: livePlatforms, wantLookup: "example:1",
		},
		{
			name: "failed lookup keeps the platforms of a pinned image", image: pinned, liveLabel: pinned, liveImage: pinned,
			lookupErr: errLookup, want: pinned, wantPlatforms: livePlatforms, wantLookup: pinned,
		},
		{
			name: "empty digest keeps the deployed digest", image: "example:1", liveLabel: "example:1", liveImage: pinned,
			badDigest: new(digest.Digest), want: pinned, wantPlatforms: livePlatforms, wantLookup: "example:1",
		},
		{
			name: "malformed digest keeps the deployed digest", image: "example:1", liveLabel: "example:1", liveImage: pinned,
			badDigest: &malformedDigest, want: pinned, wantPlatforms: livePlatforms, wantLookup: "example:1",
		},
		{
			name: "truncated digest keeps the deployed digest", image: "example:1", liveLabel: "example:1", liveImage: pinned,
			badDigest: &truncatedDigest, want: pinned, wantPlatforms: livePlatforms, wantLookup: "example:1",
		},
		{
			name: "failed lookup replaces another repository", image: "example:1", liveLabel: "example:1", liveImage: "other:1@" + oldDigest.String(),
			lookupErr: errLookup, want: "example:1",
		},
		{
			name: "failed lookup replaces another tag", image: "example:1", liveLabel: "example:1", liveImage: "example:2@" + oldDigest.String(),
			lookupErr: errLookup, want: "example:1",
		},
		{
			name: "failed lookup replaces an unknown tag", image: "example", liveLabel: "example", liveImage: "example@" + oldDigest.String(),
			lookupErr: errLookup, want: "example",
		},
		{
			name: "failed lookup replaces another pinned digest", image: pinned, liveLabel: pinned, liveImage: "example:1@" + newDigest.String(),
			lookupErr: errLookup, want: pinned,
		},
		{
			name: "failed lookup restores the tag of a pinned image", image: pinned, liveLabel: pinned, liveImage: "example:2@" + oldDigest.String(),
			lookupErr: errLookup, want: pinned, wantPlatforms: livePlatforms, wantLookup: pinned,
		},
		{
			name: "moved tag updates the image", image: "example:1", liveLabel: "example:1", liveImage: pinned,
			want: "example:1@" + newDigest.String(), wantPlatforms: newPlatforms, wantLookup: "example:1",
		},
		{
			name: "image without a tag uses latest", image: "example", liveLabel: "example", liveImage: "example:latest@" + oldDigest.String(),
			want: "example:latest@" + newDigest.String(), wantPlatforms: newPlatforms, wantLookup: "example:latest",
		},
		{
			name: "changed tag does not keep the deployed digest", image: "example:2", liveLabel: "example:1", liveImage: pinned,
			lookupErr: errLookup, want: "example:2",
		},
		{
			name: "deployed image has no digest", image: "example:1", liveLabel: "example:1", liveImage: "example:1",
			lookupErr: errLookup, want: "example:1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			constraints := []string{"node.role==worker"}
			placement := &swarmTypes.Placement{Constraints: constraints}
			spec := swarmTypes.ServiceSpec{
				Name:   "stack_api",
				Labels: map[string]string{convert.LabelImage: tc.image},
				TaskTemplate: swarmTypes.TaskSpec{
					ContainerSpec: &swarmTypes.ContainerSpec{Image: tc.image},
					Placement:     placement,
				},
			}
			live := swarmTypes.ServiceSpec{
				Name:   "stack_api",
				Labels: map[string]string{convert.LabelImage: tc.liveLabel},
				TaskTemplate: swarmTypes.TaskSpec{
					ContainerSpec: &swarmTypes.ContainerSpec{Image: tc.liveImage},
					Placement:     &swarmTypes.Placement{Platforms: livePlatforms},
				},
			}

			apiClient := &imageResolutionClient{digest: newDigest, lookupErr: tc.lookupErr}
			apiClient.services = []swarmTypes.Service{{ID: "api-id", Spec: live}}

			if tc.badDigest != nil {
				apiClient.digest = *tc.badDigest
			}

			_, err := deployServices(t.Context(), testServiceIdentityCLI(apiClient, io.Discard, io.Discard),
				map[string]swarmTypes.ServiceSpec{"api": spec}, convert.NewNamespace("stack"),
				&options.Deploy{ResolveImage: ResolveImageAlways})
			if err != nil {
				t.Fatal(err)
			}

			if len(apiClient.updates) != 1 {
				t.Fatalf("updates = %d, want 1", len(apiClient.updates))
			}

			update := apiClient.updates[0]
			task := update.Spec.TaskTemplate

			if task.ContainerSpec.Image != tc.want {
				t.Errorf("image = %s, want %s", task.ContainerSpec.Image, tc.want)
			}

			if !slices.Equal(task.Placement.Platforms, tc.wantPlatforms) {
				t.Errorf("platforms = %v, want %v", task.Placement.Platforms, tc.wantPlatforms)
			}

			if !slices.Equal(task.Placement.Constraints, constraints) {
				t.Errorf("constraints = %v, want %v", task.Placement.Constraints, constraints)
			}

			if got := strings.Join(apiClient.lookups, ","); got != tc.wantLookup {
				t.Errorf("registry lookups = %q, want %q", got, tc.wantLookup)
			}

			// Exactly one side may query the registry.
			if update.QueryRegistry != (tc.wantLookup == "") {
				t.Errorf("QueryRegistry = %v with own lookup %q", update.QueryRegistry, tc.wantLookup)
			}
		})
	}
}
