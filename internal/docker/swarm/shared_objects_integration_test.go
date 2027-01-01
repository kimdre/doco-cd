package swarm

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/docker/cli/cli/compose/convert"
	composetypes "github.com/docker/cli/cli/compose/types"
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
		_, err := createSecrets(ctx, dockerCLI, ns, []swarmTypes.SecretSpec{{Annotations: annotations, Data: []byte(value), Templating: templateDriver}})
		assert.NilError(t, err)
		_, err = createConfigs(ctx, dockerCLI, ns, []swarmTypes.ConfigSpec{{Annotations: annotations, Data: []byte(value), Templating: templateDriver}})
		assert.NilError(t, err)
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
	_, err := createSecrets(ctx, dockerCLI, nsB, []swarmTypes.SecretSpec{{Annotations: annotationsB, Data: otherData, Templating: templateDriver}})
	assert.ErrorContains(t, err, "with matching data")
	_, err = createConfigs(ctx, dockerCLI, nsB, []swarmTypes.ConfigSpec{{Annotations: annotationsB, Data: otherData, Templating: templateDriver}})
	assert.ErrorContains(t, err, "with matching data")
	_, err = createSecrets(ctx, dockerCLI, nsB, []swarmTypes.SecretSpec{{Annotations: annotationsB, Data: []byte("first")}})
	assert.ErrorContains(t, err, "template drivers differ")
	_, err = createConfigs(ctx, dockerCLI, nsB, []swarmTypes.ConfigSpec{{Annotations: annotationsB, Data: []byte("first")}})
	assert.ErrorContains(t, err, "template drivers differ")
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

// TestSwarmRemoveCreatedObjectsIntegration verifies that a stopped deployment only removes the
// objects that it created and that no other stack uses.
func TestSwarmRemoveCreatedObjectsIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("requires a Swarm manager")
	}

	dockerCLI := getDockerCli(t)

	apiClient := dockerCLI.Client()
	if !resolveTestSwarmMode(t, apiClient) {
		t.Skip("requires a Swarm manager")
	}

	ctx := t.Context()
	stackA := test.ConvertTestName(t.Name())
	stackB := stackA + "-b"

	annotations := func(stack, name string, shared bool) swarmTypes.Annotations {
		obj := composetypes.FileObjectConfig{Name: stackA + "_" + name}
		if shared {
			obj.Labels = map[string]string{SharedObjectLabel: "true"}
		}

		return memoryObjectAnnotations(convert.NewNamespace(stack), name, obj)
	}

	deploy := func(stack string, objects ...swarmTypes.Annotations) (secrets, configs []sharedObject) {
		t.Helper()

		secretSpecs := make([]swarmTypes.SecretSpec, 0, len(objects))
		configSpecs := make([]swarmTypes.ConfigSpec, 0, len(objects))

		for _, object := range objects {
			secretSpecs = append(secretSpecs, swarmTypes.SecretSpec{Annotations: object, Data: []byte("value")})
			configSpecs = append(configSpecs, swarmTypes.ConfigSpec{Annotations: object, Data: []byte("value")})
		}

		secrets, err := createSecrets(ctx, dockerCLI, convert.NewNamespace(stack), secretSpecs)
		assert.NilError(t, err)
		configs, err = createConfigs(ctx, dockerCLI, convert.NewNamespace(stack), configSpecs)
		assert.NilError(t, err)

		return secrets, configs
	}

	t.Cleanup(func() {
		for _, stack := range []string{stackA, stackB} {
			_ = RunRemove(context.Background(), dockerCLI, options.Remove{Namespaces: []string{stack}, Detach: true})
		}
	})

	deploy(stackA, annotations(stackA, "existing", false), annotations(stackA, "existing-shared", true))

	secrets, configs := deploy(stackA,
		annotations(stackA, "existing", false), annotations(stackA, "existing-shared", true),
		annotations(stackA, "new", false), annotations(stackA, "new-shared", true), annotations(stackA, "claimed", true))

	// Another stack starts to use a new shared object before the deployment stops.
	deploy(stackB, annotations(stackB, "claimed", true))

	for store, created := range map[*sharedObjectStore][]sharedObject{
		new(secretStore(apiClient)): secrets,
		new(configStore(apiClient)): configs,
	} {
		assert.Equal(t, len(created), 3, store.kind)
		removeCreatedObjects(ctx, *store, nil, stackA, created)

		for name, exists := range map[string]bool{"existing": true, "existing-shared": true, "new": false, "new-shared": false, "claimed": true} {
			obj, err := store.inspect(ctx, stackA+"_"+name)
			if !exists {
				assert.Check(t, errdefs.IsNotFound(err), "%s %s still exists: %v", store.kind, name, err)
				continue
			}

			assert.NilError(t, err)

			if name == "claimed" {
				assert.DeepEqual(t, sharedOwners(obj.Annotations.Labels), []string{stackB})
			}
		}
	}
}
