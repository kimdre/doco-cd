package swarm

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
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

// TestStoppedDeploymentObjects verifies that a deployment stopped by CheckServices
// gives back the secrets and configs that it created or claimed, and keeps those that the stack had before.
func TestStoppedDeploymentObjects(t *testing.T) {
	t.Parallel()

	if testing.Short() {
		t.Skip("requires a Swarm manager")
	}

	dockerCLI := getDockerCli(t)

	apiClient := dockerCLI.Client()
	if !resolveTestSwarmMode(t, apiClient) {
		t.Skip("requires a Swarm manager")
	}

	ctx := t.Context()
	base := test.ConvertTestName(t.Name())
	stackA, stackB := base+"-a", base+"-b"

	// deploy deploys secrets and configs with these names. Names with the prefix "shared" are shared objects.
	deploy := func(stack string, checkServices func([]swarmTypes.Service) error, names ...string) error {
		cfg := &composetypes.Config{
			Secrets: make(map[string]composetypes.SecretConfig, len(names)),
			Configs: make(map[string]composetypes.ConfigObjConfig, len(names)),
		}
		values := make(map[string][]byte, len(names))

		for _, name := range names {
			obj := composetypes.FileObjectConfig{Name: base + "_" + name}
			if strings.HasPrefix(name, "shared") {
				obj.Labels = map[string]string{SharedObjectLabel: "true"}
			}

			cfg.Secrets[name] = composetypes.SecretConfig(obj)
			cfg.Configs[name] = composetypes.ConfigObjConfig(obj)
			values[name] = []byte("value")
		}

		return deployCompose(ctx, dockerCLI, &options.Deploy{
			Namespace: stack, ResolveImage: ResolveImageNever, SecretValues: values, ConfigValues: values, CheckServices: checkServices,
		}, cfg)
	}

	remove := func(ctx context.Context, stack string) error {
		return RunRemove(ctx, dockerCLI, options.Remove{Namespaces: []string{stack}, Detach: true})
	}

	t.Cleanup(func() {
		_ = remove(context.Background(), stackA)
		_ = remove(context.Background(), stackB)
	})

	checkObjects := func(want map[string][]string) {
		t.Helper()

		for _, store := range []sharedObjectStore{secretStore(apiClient), configStore(apiClient)} {
			for name, owners := range want {
				obj, err := store.inspect(ctx, base+"_"+name)
				if owners == nil {
					assert.Check(t, errdefs.IsNotFound(err), "%s %s still exists: %v", store.kind, name, err)
					continue
				}

				assert.NilError(t, err, "%s %s", store.kind, name)

				got := sharedOwners(obj.Annotations.Labels)
				if !isSharedObject(obj.Annotations.Labels) {
					got = []string{obj.Annotations.Labels[convert.LabelNamespace]}
				}

				assert.Check(t, slices.Equal(got, owners), "owners of %s %s = %v, want %v", store.kind, name, got, owners)
			}
		}
	}

	assert.NilError(t, deploy(stackA, nil, "existing", "shared-existing", "shared-both"))
	assert.NilError(t, deploy(stackB, nil, "shared-both", "shared-other"))

	errStopped := errors.New("stopped")
	err := deploy(stackA, func([]swarmTypes.Service) error {
		checkObjects(map[string][]string{"shared-other": {stackA, stackB}, "new": {stackA}, "shared-new": {stackA}})
		// Another stack starts to use a new shared object before the deployment stops.
		assert.NilError(t, deploy(stackB, nil, "shared-claimed"))

		return errStopped
	}, "existing", "shared-existing", "shared-both", "shared-other", "new", "shared-new", "shared-claimed")
	assert.ErrorIs(t, err, errStopped)

	checkObjects(map[string][]string{
		"existing":        {stackA},
		"shared-existing": {stackA},
		"shared-both":     {stackA, stackB},
		"shared-other":    {stackB},
		"new":             nil,
		"shared-new":      nil,
		"shared-claimed":  {stackB},
	})

	assert.NilError(t, remove(ctx, stackB))
	checkObjects(map[string][]string{"shared-both": {stackA}, "shared-other": nil, "shared-claimed": nil})
}
