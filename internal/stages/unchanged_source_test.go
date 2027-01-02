package stages

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	swarmTypes "github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/config"
	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/selfupdate"
)

// unchangedSourceClient returns the services and the image of a deployed stack.
type unchangedSourceClient struct {
	readinessRetryTestClient

	imageDigest string
	services    []swarmTypes.Service
}

func (c *unchangedSourceClient) ImageInspect(context.Context, string, ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	return client.ImageInspectResult{InspectResponse: image.InspectResponse{RepoDigests: []string{"test@" + c.imageDigest}}}, nil
}

func (c *unchangedSourceClient) ServiceList(context.Context, client.ServiceListOptions) (client.ServiceListResult, error) {
	return client.ServiceListResult{Items: c.services}, nil
}

// newUnchangedSourceManager prepares a stack with the services app and sibling. It returns the labels
// of a service that was deployed from the same source.
func newUnchangedSourceManager(t *testing.T, stack string, source config.SourceType, apiClient client.APIClient, imageRef string, swarmMode bool) (*StageManager, map[string]string) {
	t.Helper()

	sm := newRetryTestManager(t, stack)
	sm.Repository.Source = source

	sm.Repository.Revision = strings.Repeat("a", 40)
	if source == config.SourceTypeOCI {
		sm.Repository.Revision = "sha256:" + strings.Repeat("a", 64)
	}

	sourceDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(sourceDir, "compose.yaml"), []byte(
		"services:\n  app:\n    image: "+imageRef+"\n    restart: always\n  sibling:\n    image: "+imageRef+"\n    restart: always\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sm.Repository.PathInternal = sourceDir
	sm.Repository.PathExternal = sourceDir
	sm.Docker.Project = nil
	sm.Docker.ProjectHash = ""
	sm.Docker.SwarmMode = swarmMode
	sm.Docker.Cmd = destroyOwnershipTestCli{apiClient: apiClient}

	hash, err := sm.loadComposeProjectHash(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	return sm, map[string]string{
		docker.DocoCDLabels.Source.Name:                    sm.Repository.Name,
		docker.DocoCDLabels.Deployment.CommitSHA:           sm.Repository.Revision,
		docker.DocoCDLabels.Deployment.ComposeHash:         hash,
		docker.DocoCDLabels.Deployment.AutoDiscoveryConfig: docker.MarshalAutoDiscoveryConfig(sm.DeployConfig.AutoDiscovery),
	}
}

func unchangedSourceContainer(stack, service string, labels map[string]string) container.Summary {
	containerLabels := map[string]string{api.ProjectLabel: stack, api.ServiceLabel: service, api.ConfigHashLabel: "hash"}
	for key, value := range labels {
		containerLabels[key] = value
	}

	return container.Summary{
		ID: service, Names: []string{"/" + stack + "-" + service + "-1"}, State: container.StateRunning, Labels: containerLabels,
	}
}

// TestPreDeployChecksServicesOfUnchangedSource verifies that an unchanged source does not hide
// missing services and, with force_image_pull, images that moved.
func TestPreDeployChecksServicesOfUnchangedSource(t *testing.T) {
	t.Parallel()

	current, previous := "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("b", 64)

	for _, tc := range []struct {
		name           string
		running        []string
		deployedImage  string
		forceImagePull bool
		held           bool
		keepOrphans    bool
		want           []DeploymentReason
	}{
		{name: "matching services", running: []string{"app", "sibling"}, deployedImage: previous},
		{
			name: "missing service", running: []string{"app"}, deployedImage: current,
			want: []DeploymentReason{{Code: ReasonServiceMissing, Service: "sibling"}},
		},
		{name: "missing service held by the scheduler", running: []string{"app"}, deployedImage: current, held: true},
		{
			name: "orphan", running: []string{"app", "sibling", "removed"}, deployedImage: current,
			want: []DeploymentReason{{Code: ReasonServiceObsolete, Service: "removed"}},
		},
		{name: "kept orphan", running: []string{"app", "sibling", "removed"}, deployedImage: current, keepOrphans: true},
		{
			name: "kept orphan and missing service", running: []string{"app", "removed"}, deployedImage: current, keepOrphans: true,
			want: []DeploymentReason{{Code: ReasonServiceMissing, Service: "sibling"}},
		},
		{name: "current image", running: []string{"app", "sibling"}, deployedImage: current, forceImagePull: true},
		{
			name: "moved image", running: []string{"app", "sibling"}, deployedImage: previous, forceImagePull: true,
			want: []DeploymentReason{
				{Code: ReasonImageDigestChanged, Service: "app"},
				{Code: ReasonImageDigestChanged, Service: "sibling"},
			},
		},
	} {
		for _, source := range []config.SourceType{config.SourceTypeGit, config.SourceTypeOCI} {
			t.Run(tc.name+"/"+string(source), func(t *testing.T) {
				t.Parallel()

				stack := "unchanged-" + string(source) + "-" + strings.ReplaceAll(tc.name, " ", "-")
				apiClient := &unchangedSourceClient{imageDigest: tc.deployedImage}
				// A reference with a digest needs no registry to find the desired image.
				sm, labels := newUnchangedSourceManager(t, stack, source, apiClient, "test@"+current, false)
				sm.DeployConfig.ForceImagePull = tc.forceImagePull
				sm.DeployConfig.RemoveOrphans = !tc.keepOrphans

				if tc.held {
					sm.SchedulerHolds = &fakeSchedulerHolds{held: map[string]bool{"/" + stack + "/sibling": true}}
				}

				for _, service := range tc.running {
					apiClient.containers = append(apiClient.containers, unchangedSourceContainer(stack, service, labels))
				}

				assertUnchangedSourceDecision(t, sm, tc.want)
			})
		}
	}
}

func TestPreDeployChecksReplicasOfUnchangedSource(t *testing.T) {
	t.Parallel()

	for _, source := range []config.SourceType{config.SourceTypeGit, config.SourceTypeOCI} {
		t.Run(string(source), func(t *testing.T) {
			t.Parallel()

			stack := "unchanged-replicas-" + string(source)
			apiClient := &unchangedSourceClient{}
			sm, labels := newUnchangedSourceManager(t, stack, source, apiClient, "test", true)

			for service, replicas := range map[string]uint64{"app": 1, "sibling": 3} {
				apiClient.services = append(apiClient.services, swarmTypes.Service{ID: service, Spec: swarmTypes.ServiceSpec{
					Name: stack + "_" + service, Labels: labels,
					Mode:         swarmTypes.ServiceMode{Replicated: &swarmTypes.ReplicatedService{Replicas: &replicas}},
					TaskTemplate: swarmTypes.TaskSpec{ContainerSpec: &swarmTypes.ContainerSpec{Image: "test"}},
				}})
			}

			// This service is not in the Compose project and has to be kept.
			orphan := apiClient.services[0]
			orphan.ID, orphan.Spec.Name = "removed", stack+"_removed"
			apiClient.services = append(apiClient.services, orphan)
			sm.DeployConfig.RemoveOrphans = false

			assertUnchangedSourceDecision(t, sm, []DeploymentReason{{Code: ReasonReplicaDrift, Service: "sibling"}})
		})
	}
}

// assertUnchangedSourceDecision expects a deployment for exactly the given reasons, or a skip without reasons.
func assertUnchangedSourceDecision(t *testing.T, sm *StageManager, want []DeploymentReason) {
	t.Helper()

	err := sm.RunPreDeployStage(t.Context(), sm.Log, acquireTestStack(t, sm))
	if (len(want) > 0) != (err == nil) || (err != nil && !errors.Is(err, ErrSkipDeployment)) {
		t.Errorf("pre-deploy error = %v, want deployment %t", err, len(want) > 0)
	}

	if len(want) == 0 {
		want = []DeploymentReason{{Code: ReasonNoChanges}}
	}

	if got := sm.DeployState.Decision.Reasons; !slices.Equal(got, want) {
		t.Errorf("reasons = %+v, want %+v", got, want)
	}
}

// A self-update that fails is rolled back to the old image. Without the check, each poll would try it again.
func TestPreDeploySkipsFailedSelfUpdateOfUnchangedSource(t *testing.T) {
	store := selfupdate.NewStore(t.TempDir())
	previous := docker.SelfUpdateConfig()

	t.Cleanup(func() { docker.ConfigureSelfUpdate(previous) })

	for _, source := range []config.SourceType{config.SourceTypeGit, config.SourceTypeOCI} {
		t.Run(string(source), func(t *testing.T) {
			stack := "unchanged-self-" + string(source)

			docker.ConfigureSelfUpdate(docker.SelfUpdateOptions{
				Enabled: true, Store: store,
				Identity: selfupdate.Identity{OK: true, Project: stack, Service: "app"},
			})

			apiClient := &unchangedSourceClient{imageDigest: "sha256:" + strings.Repeat("b", 64)}
			sm, labels := newUnchangedSourceManager(t, stack, source, apiClient, "test@sha256:"+strings.Repeat("c", 64), false)
			sm.DeployConfig.ForceImagePull = true

			for _, service := range []string{"app", "sibling"} {
				apiClient.containers = append(apiClient.containers, unchangedSourceContainer(stack, service, labels))
			}

			if err := store.AddPoison(selfupdate.Poison{
				Stack: stack, CommitSHA: sm.Repository.Revision, ProjectHash: sm.Docker.ProjectHash, Reason: "the successor never became healthy",
			}); err != nil {
				t.Fatal(err)
			}

			err := sm.RunPreDeployStage(t.Context(), sm.Log, acquireTestStack(t, sm))
			if skip, ok := errors.AsType[*SkipError](err); !ok || skip.Reason != SkipReasonSelfUpdate {
				t.Errorf("pre-deploy error = %v, want a skip because the self-update failed", err)
			}
		})
	}
}
