package swarm

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/docker/cli/cli/compose/convert"
	swarmTypes "github.com/moby/moby/api/types/swarm"
	"gotest.tools/v3/assert"

	"github.com/kimdre/doco-cd/internal/common/types/set"
	"github.com/kimdre/doco-cd/internal/docker/options"
	"github.com/kimdre/doco-cd/internal/test"
)

func TestSharedSwarmObjectLifecycle(t *testing.T) {
	t.Parallel()

	dockerCLI := getDockerCli(t)
	apiClient := dockerCLI.Client()

	if !resolveTestSwarmMode(t, apiClient) {
		t.Skip("requires a Swarm manager")
	}

	ctx := t.Context()
	base := test.ConvertTestName(t.Name())
	stackA, stackB := base+"-a", base+"-b"
	oldName, newName := base+"_old", base+"_new"

	t.Cleanup(func() {
		err := RunRemove(context.Background(), dockerCLI, options.Remove{Namespaces: []string{stackA, stackB}, Detach: true})
		if err != nil {
			t.Error(err)
		}
	})

	templateDriver := &swarmTypes.Driver{Name: "golang"}

	create := func(stack, name, value string) {
		t.Helper()

		ns := convert.NewNamespace(stack)
		annotations := swarmTypes.Annotations{Name: name, Labels: sharedLabels(stack)}
		assert.NilError(t, createSecrets(ctx, dockerCLI, ns, []swarmTypes.SecretSpec{{Annotations: annotations, Data: []byte(value), Templating: templateDriver}}))
		assert.NilError(t, createConfigs(ctx, dockerCLI, ns, []swarmTypes.ConfigSpec{{Annotations: annotations, Data: []byte(value), Templating: templateDriver}}))
	}

	stores := []sharedObjectStore{secretStore(apiClient), configStore(apiClient)}
	checkOwners := func(name string, owners ...string) {
		t.Helper()

		for _, store := range stores {
			obj, err := store.inspect(ctx, name)
			if len(owners) == 0 {
				assert.Check(t, errdefs.IsNotFound(err), "%s %s still exists: %v", store.kind, name, err)
				continue
			}

			assert.NilError(t, err)
			assert.DeepEqual(t, sharedOwners(obj.Annotations.Labels), owners)
		}
	}

	create(stackA, oldName, "first")

	nsB := convert.NewNamespace(stackB)
	annotationsB := swarmTypes.Annotations{Name: oldName, Labels: sharedLabels(stackB)}
	otherData := []byte("different value with the same revision name")
	assert.ErrorContains(t, createSecrets(ctx, dockerCLI, nsB, []swarmTypes.SecretSpec{{Annotations: annotationsB, Data: otherData, Templating: templateDriver}}), "with matching data")
	assert.ErrorContains(t, createConfigs(ctx, dockerCLI, nsB, []swarmTypes.ConfigSpec{{Annotations: annotationsB, Data: otherData, Templating: templateDriver}}), "with matching data")
	assert.ErrorContains(t, createSecrets(ctx, dockerCLI, nsB, []swarmTypes.SecretSpec{{Annotations: annotationsB, Data: []byte("first")}}), "template drivers differ")
	assert.ErrorContains(t, createConfigs(ctx, dockerCLI, nsB, []swarmTypes.ConfigSpec{{Annotations: annotationsB, Data: []byte("first")}}), "template drivers differ")
	checkOwners(oldName, stackA)

	create(stackB, oldName, "first")
	checkOwners(oldName, stackA, stackB)

	revisionGroup := func(string) string { return base }
	assert.NilError(t, PruneSharedSecrets(ctx, apiClient, stackB, 1, nil, revisionGroup))
	assert.NilError(t, PruneSharedConfigs(ctx, apiClient, stackB, 1, nil, revisionGroup))
	checkOwners(oldName, stackA)

	create(stackB, oldName, "first")
	checkOwners(oldName, stackA, stackB)

	// If removing a service fails, the stack still needs its shared objects.
	failingClient := &serviceIdentityClient{
		APIClient: apiClient,
		services:  []swarmTypes.Service{{ID: "test-service"}},
		removeErr: errors.New("service removal failed"),
	}
	failingCLI := testServiceIdentityCLI(failingClient, io.Discard, io.Discard)
	assert.ErrorContains(t, RunRemove(ctx, failingCLI, options.Remove{Namespaces: []string{stackA}, Detach: true}), "failed to remove some resources")
	checkOwners(oldName, stackA, stackB)

	create(stackA, newName, "second")

	declared := set.New(base)
	assert.NilError(t, PruneSharedSecrets(ctx, apiClient, stackA, 1, declared, revisionGroup))
	assert.NilError(t, PruneSharedConfigs(ctx, apiClient, stackA, 1, declared, revisionGroup))
	checkOwners(newName, stackA)
	checkOwners(oldName, stackB)

	assert.NilError(t, RunRemove(ctx, dockerCLI, options.Remove{Namespaces: []string{stackA}, Detach: true}))
	checkOwners(newName)
	checkOwners(oldName, stackB)

	assert.NilError(t, RunRemove(ctx, dockerCLI, options.Remove{Namespaces: []string{stackB}, Detach: true}))
	checkOwners(oldName)
}
