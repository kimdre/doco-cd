package swarm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/cli/cli/compose/convert"
	composetypes "github.com/docker/cli/cli/compose/types"
	swarmTypes "github.com/moby/moby/api/types/swarm"
	"gotest.tools/v3/assert"
	is "gotest.tools/v3/assert/cmp"

	"github.com/kimdre/doco-cd/internal/common/types/set"
)

const sharedTestValue = "test-value"

// fakeSharedStore keeps secrets in memory. It rejects label updates with an old
// version and refuses to remove objects in use, like Swarm does.
type fakeSharedStore struct {
	objects map[string]sharedObject
	inUse   map[string]bool
	nextID  int
	index   uint64
	updates int
	// beforeUpdate runs once before the next label update to simulate a concurrent change.
	beforeUpdate func(f *fakeSharedStore)
}

func newFakeSharedStore() *fakeSharedStore {
	return &fakeSharedStore{objects: make(map[string]sharedObject), inUse: make(map[string]bool)}
}

func (f *fakeSharedStore) add(name string, labels map[string]string) sharedObject {
	f.nextID++
	f.index++

	obj := sharedObject{
		ID:          fmt.Sprintf("id%d", f.nextID),
		Version:     swarmTypes.Version{Index: f.index},
		CreatedAt:   time.Unix(int64(f.nextID), 0),
		Annotations: swarmTypes.Annotations{Name: name, Labels: maps.Clone(labels)},
	}
	f.objects[obj.ID] = obj

	return obj
}

func (f *fakeSharedStore) get(ref string) (sharedObject, bool) {
	if obj, ok := f.objects[ref]; ok {
		return obj, true
	}

	for _, obj := range f.objects {
		if obj.Annotations.Name == ref {
			return obj, true
		}
	}

	return sharedObject{}, false
}

// setLabels changes the labels and the version like a label update of another stack.
func (f *fakeSharedStore) setLabels(id string, labels map[string]string) {
	obj := f.objects[id]
	f.index++
	obj.Version.Index = f.index
	obj.Annotations.Labels = maps.Clone(labels)
	f.objects[id] = obj
}

func (f *fakeSharedStore) store() sharedObjectStore {
	return sharedObjectStore{
		kind: "secret",
		inspect: func(_ context.Context, ref string) (sharedObject, error) {
			obj, ok := f.get(ref)
			if !ok {
				return sharedObject{}, fmt.Errorf("secret %s: %w", ref, errdefs.ErrNotFound)
			}

			obj.Annotations.Labels = maps.Clone(obj.Annotations.Labels)

			return obj, nil
		},
		updateLabels: func(_ context.Context, obj sharedObject, labels map[string]string, data []byte) error {
			if hook := f.beforeUpdate; hook != nil {
				f.beforeUpdate = nil
				hook(f)
			}

			current, ok := f.objects[obj.ID]
			if !ok {
				return fmt.Errorf("secret %s: %w", obj.ID, errdefs.ErrNotFound)
			}

			if current.Version.Index != obj.Version.Index {
				return errors.New("update out of sequence")
			}

			if data != nil && !bytes.Equal(data, []byte(sharedTestValue)) {
				return errors.New("only updates to Labels are allowed")
			}

			f.updates++
			f.setLabels(obj.ID, labels)

			return nil
		},
		remove: func(_ context.Context, id string) error {
			if f.inUse[id] {
				return fmt.Errorf("secret '%s' is in use by the following service: app", id)
			}

			if _, ok := f.objects[id]; !ok {
				return fmt.Errorf("secret %s: %w", id, errdefs.ErrNotFound)
			}

			delete(f.objects, id)

			return nil
		},
		listByLabel: func(_ context.Context, key string) ([]sharedObject, error) {
			var objects []sharedObject

			for _, obj := range f.objects {
				if _, ok := obj.Annotations.Labels[key]; ok {
					objects = append(objects, obj)
				}
			}

			return objects, nil
		},
	}
}

// createFunc returns a create callback that adds the desired object, or a
// conflict error when the name exists already.
func (f *fakeSharedStore) createFunc(desired sharedObjectSpec) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		if _, ok := f.get(desired.Name); ok {
			return "", fmt.Errorf("secret %s already exists: %w", desired.Name, errdefs.ErrConflict)
		}

		return f.add(desired.Name, desired.Labels).ID, nil
	}
}

func sharedLabels(owners ...string) map[string]string {
	labels := map[string]string{memoryObjectLabel: "true", SharedObjectLabel: "true", "team": "ops"}
	for _, owner := range owners {
		labels[sharedOwnerLabel(owner)] = "true"
	}

	return labels
}

func testSharedSpec(stack string) sharedObjectSpec {
	return sharedObjectSpec{
		Annotations: memoryObjectAnnotations(convert.NewNamespace(stack), "password", composetypes.FileObjectConfig{
			Name:   "shared_password_00000000",
			Labels: map[string]string{SharedObjectLabel: "true", "team": "ops"},
		}),
		Data: []byte(sharedTestValue),
	}
}

func TestSharedObjectEnabled(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		value   *string
		want    bool
		wantErr bool
	}{
		{value: nil},
		{value: new("true"), want: true},
		{value: new(" TRUE "), want: true},
		{value: new("1"), want: true},
		{value: new("false")},
		{value: new("0")},
		{value: new(""), wantErr: true},
		{value: new("yes"), wantErr: true},
	} {
		name := "unset"
		labels := map[string]string{}

		if tt.value != nil {
			name = fmt.Sprintf("%q", *tt.value)
			labels[SharedObjectLabel] = *tt.value
		}

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, err := SharedObjectEnabled(labels)
			if tt.wantErr {
				assert.ErrorContains(t, err, "must be true or false")
				return
			}

			assert.NilError(t, err)
			assert.Check(t, is.Equal(got, tt.want))
		})
	}
}

func TestSharedOwners(t *testing.T) {
	t.Parallel()

	labels := sharedLabels("b", "a")
	labels[sharedOwnerLabelPrefix] = "true"

	assert.Check(t, is.DeepEqual(sharedOwners(labels), []string{"a", "b"}))
	assert.Check(t, hasSharedOwner(labels, "a"))
	assert.Check(t, !hasSharedOwner(labels, "c"))
	assert.Check(t, is.Len(sharedOwners(nil), 0))
}

func TestMemoryObjectAnnotationsShared(t *testing.T) {
	t.Parallel()

	annotations := memoryObjectAnnotations(convert.NewNamespace("stack"), "password", composetypes.FileObjectConfig{
		Name: "shared_password_00000000",
		Labels: map[string]string{
			SharedObjectLabel:         "1",
			"team":                    "ops",
			convert.LabelNamespace:    "stale-stack",
			sharedOwnerLabel("other"): "true",
			sharedOwnerLabelPrefix:    "true",
		},
	})

	assert.Check(t, is.Equal(annotations.Name, "shared_password_00000000"))
	assert.Check(t, is.DeepEqual(annotations.Labels, map[string]string{
		memoryObjectLabel:         "true",
		SharedObjectLabel:         "true",
		sharedOwnerLabel("stack"): "true",
		"team":                    "ops",
	}))
	assert.Check(t, isSharedObject(annotations.Labels))

	disabled := memoryObjectAnnotations(convert.NewNamespace("stack"), "password", composetypes.FileObjectConfig{
		Labels: map[string]string{SharedObjectLabel: "false"},
	})

	assert.Check(t, is.Equal(disabled.Name, "stack_password"))
	assert.Check(t, is.Equal(disabled.Labels[convert.LabelNamespace], "stack"))
	assert.Check(t, !isSharedObject(disabled.Labels))
}

func TestCheckMemoryObjectOwnerShared(t *testing.T) {
	t.Parallel()

	single := func(stack string) swarmTypes.Annotations {
		return memoryObjectAnnotations(convert.NewNamespace(stack), "password", composetypes.FileObjectConfig{Name: "shared_password_00000000"})
	}
	shared := func(owners ...string) swarmTypes.Annotations {
		return swarmTypes.Annotations{Name: "shared_password_00000000", Labels: sharedLabels(owners...)}
	}

	for _, tt := range []struct {
		name    string
		desired swarmTypes.Annotations
		current swarmTypes.Annotations
		wantErr string
	}{
		{name: "only owner turns shared object back to single owner", desired: single("a"), current: shared("a")},
		{name: "orphaned shared object", desired: single("a"), current: shared()},
		{name: "other owners", desired: single("a"), current: shared("a", "b"), wantErr: `is shared by stacks "b"`},
		{name: "desired without stack", desired: swarmTypes.Annotations{Labels: map[string]string{memoryObjectLabel: "true"}}, current: shared(), wantErr: "is shared, and is not owned"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := checkMemoryObjectOwner("secret", tt.desired, tt.current)
			if tt.wantErr == "" {
				assert.NilError(t, err)
				return
			}

			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestClaimSharedLabels(t *testing.T) {
	t.Parallel()

	desired := testSharedSpec("a").Annotations

	for _, tt := range []struct {
		name    string
		current map[string]string
		want    map[string]string
		wantErr string
	}{
		{name: "already owner", current: sharedLabels("a", "b")},
		{name: "add owner", current: sharedLabels("b"), want: sharedLabels("a", "b")},
		{
			name:    "convert single-owner object of same stack",
			current: map[string]string{memoryObjectLabel: "true", convert.LabelNamespace: "a"},
			want:    desired.Labels,
		},
		{
			name:    "single-owner object of other stack",
			current: map[string]string{memoryObjectLabel: "true", convert.LabelNamespace: "b"},
			wantErr: `already exists in stack "b" and is not shared`,
		},
		{name: "unmanaged object", current: map[string]string{}, wantErr: "doco-cd does not manage it"},
		{
			name:    "shared label without memory label",
			current: map[string]string{SharedObjectLabel: "true", sharedOwnerLabel("b"): "true"},
			wantErr: "doco-cd does not manage it",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			current := swarmTypes.Annotations{Name: desired.Name, Labels: tt.current}
			before := maps.Clone(tt.current)

			got, err := claimSharedLabels("secret", desired, current, "a")
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}

			assert.NilError(t, err)
			assert.Check(t, is.DeepEqual(got, tt.want))
			assert.Check(t, is.DeepEqual(tt.current, before), "current labels must not change")
		})
	}
}

func TestEnsureSharedObject(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("creates missing object", func(t *testing.T) {
		t.Parallel()

		f := newFakeSharedStore()
		desired := testSharedSpec("a")

		id, err := ensureSharedObject(ctx, f.store(), io.Discard, desired, "a", f.createFunc(desired))
		assert.NilError(t, err)

		obj, ok := f.get(desired.Name)
		assert.Assert(t, ok)
		assert.Check(t, is.Equal(id, obj.ID))
		assert.Check(t, is.DeepEqual(sharedOwners(obj.Annotations.Labels), []string{"a"}))
	})

	t.Run("adds second owner without changing other labels", func(t *testing.T) {
		t.Parallel()

		f := newFakeSharedStore()
		existing := f.add("shared_password_00000000", sharedLabels("b"))
		desired := testSharedSpec("a")
		desired.Labels["team"] = "dev"

		id, err := ensureSharedObject(ctx, f.store(), io.Discard, desired, "a", f.createFunc(desired))
		assert.NilError(t, err)
		assert.Check(t, is.Equal(id, existing.ID))

		obj := f.objects[existing.ID]
		assert.Check(t, is.DeepEqual(sharedOwners(obj.Annotations.Labels), []string{"a", "b"}))
		assert.Check(t, is.Equal(obj.Annotations.Labels["team"], "ops"), "the labels of the first creator win")
		assert.Check(t, is.Len(f.objects, 1))
	})

	t.Run("existing owner verifies data", func(t *testing.T) {
		t.Parallel()

		f := newFakeSharedStore()
		f.add("shared_password_00000000", sharedLabels("a"))

		desired := testSharedSpec("a")

		id, err := ensureSharedObject(ctx, f.store(), io.Discard, desired, "a", f.createFunc(desired))
		assert.NilError(t, err)
		assert.Check(t, is.Equal(id, ""))
		assert.Check(t, is.Equal(f.updates, 1))

		desired.Data = []byte("different value")

		_, err = ensureSharedObject(ctx, f.store(), io.Discard, desired, "a", f.createFunc(desired))
		assert.ErrorContains(t, err, "with matching data")
		assert.Check(t, is.Equal(f.updates, 1))
	})

	t.Run("does not report converted object of the same stack", func(t *testing.T) {
		t.Parallel()

		f := newFakeSharedStore()
		existing := f.add("shared_password_00000000", map[string]string{memoryObjectLabel: "true", convert.LabelNamespace: "a"})
		desired := testSharedSpec("a")

		id, err := ensureSharedObject(ctx, f.store(), io.Discard, desired, "a", f.createFunc(desired))
		assert.NilError(t, err)
		assert.Check(t, is.Equal(id, ""))
		assert.Check(t, is.DeepEqual(sharedOwners(f.objects[existing.ID].Annotations.Labels), []string{"a"}))
	})

	t.Run("reports claim whose update returned an error", func(t *testing.T) {
		t.Parallel()

		f := newFakeSharedStore()
		existing := f.add("shared_password_00000000", sharedLabels("b"))
		f.beforeUpdate = func(f *fakeSharedStore) {
			f.setLabels(existing.ID, sharedLabels("a", "b"))
		}
		desired := testSharedSpec("a")

		id, err := ensureSharedObject(ctx, f.store(), io.Discard, desired, "a", f.createFunc(desired))
		assert.NilError(t, err)
		assert.Check(t, is.Equal(id, existing.ID))
	})

	t.Run("rejects mismatched template drivers before updating", func(t *testing.T) {
		t.Parallel()

		f := newFakeSharedStore()
		existing := f.add("shared_password_00000000", sharedLabels("b"))
		desired := testSharedSpec("a")
		desired.Templating = &swarmTypes.Driver{Name: "golang"}

		_, err := ensureSharedObject(ctx, f.store(), io.Discard, desired, "a", f.createFunc(desired))
		assert.ErrorContains(t, err, "template drivers differ")
		assert.Check(t, is.DeepEqual(sharedOwners(f.objects[existing.ID].Annotations.Labels), []string{"b"}))
	})

	t.Run("does not bypass data check with empty data", func(t *testing.T) {
		t.Parallel()

		f := newFakeSharedStore()
		f.add("shared_password_00000000", sharedLabels("b"))

		desired := testSharedSpec("a")
		desired.Data = nil

		_, err := ensureSharedObject(ctx, f.store(), io.Discard, desired, "a", f.createFunc(desired))
		assert.ErrorContains(t, err, "must have non-empty data")
		assert.Check(t, is.Equal(f.updates, 0))
	})

	t.Run("claims object that another stack created first", func(t *testing.T) {
		t.Parallel()

		f := newFakeSharedStore()
		desired := testSharedSpec("a")
		create := func(context.Context) (string, error) {
			f.add(desired.Name, sharedLabels("b"))

			return "", fmt.Errorf("secret %s already exists: %w", desired.Name, errdefs.ErrConflict)
		}

		id, err := ensureSharedObject(ctx, f.store(), io.Discard, desired, "a", create)
		assert.NilError(t, err)

		obj, ok := f.get(desired.Name)
		assert.Assert(t, ok)
		assert.Check(t, is.Equal(id, obj.ID))
		assert.Check(t, is.DeepEqual(sharedOwners(obj.Annotations.Labels), []string{"a", "b"}))
	})

	t.Run("keeps owner label of concurrent claim", func(t *testing.T) {
		t.Parallel()

		f := newFakeSharedStore()
		existing := f.add("shared_password_00000000", sharedLabels("b"))
		f.beforeUpdate = func(f *fakeSharedStore) {
			f.setLabels(existing.ID, sharedLabels("b", "c"))
		}
		desired := testSharedSpec("a")

		id, err := ensureSharedObject(ctx, f.store(), io.Discard, desired, "a", f.createFunc(desired))
		assert.NilError(t, err)
		assert.Check(t, is.Equal(id, existing.ID))
		assert.Check(t, is.DeepEqual(sharedOwners(f.objects[existing.ID].Annotations.Labels), []string{"a", "b", "c"}))
	})

	t.Run("recreates object removed during claim", func(t *testing.T) {
		t.Parallel()

		f := newFakeSharedStore()
		existing := f.add("shared_password_00000000", sharedLabels("b"))
		f.beforeUpdate = func(f *fakeSharedStore) {
			delete(f.objects, existing.ID)
		}
		desired := testSharedSpec("a")

		id, err := ensureSharedObject(ctx, f.store(), io.Discard, desired, "a", f.createFunc(desired))
		assert.NilError(t, err)

		obj, ok := f.get(desired.Name)
		assert.Assert(t, ok)
		assert.Check(t, is.Equal(id, obj.ID))
		assert.Check(t, obj.ID != existing.ID)
		assert.Check(t, is.DeepEqual(sharedOwners(obj.Annotations.Labels), []string{"a"}))
	})

	t.Run("rejects single-owner object of other stack", func(t *testing.T) {
		t.Parallel()

		f := newFakeSharedStore()
		f.add("shared_password_00000000", map[string]string{memoryObjectLabel: "true", convert.LabelNamespace: "b"})

		desired := testSharedSpec("a")

		_, err := ensureSharedObject(ctx, f.store(), io.Discard, desired, "a", f.createFunc(desired))
		assert.ErrorContains(t, err, "is not shared")
	})

	t.Run("returns create error", func(t *testing.T) {
		t.Parallel()

		f := newFakeSharedStore()
		desired := testSharedSpec("a")
		create := func(context.Context) (string, error) { return "", errors.New("boom") }

		_, err := ensureSharedObject(ctx, f.store(), io.Discard, desired, "a", create)
		assert.ErrorContains(t, err, "failed to create shared secret")
	})
}

func TestReleaseSharedObject(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("removes owner label", func(t *testing.T) {
		t.Parallel()

		f := newFakeSharedStore()
		obj := f.add("shared_password_00000000", sharedLabels("a", "b"))

		assert.NilError(t, releaseSharedObject(ctx, f.store(), obj, "a"))
		assert.Check(t, is.DeepEqual(sharedOwners(f.objects[obj.ID].Annotations.Labels), []string{"b"}))
	})

	t.Run("last owner removes object", func(t *testing.T) {
		t.Parallel()

		f := newFakeSharedStore()
		obj := f.add("shared_password_00000000", sharedLabels("a"))

		assert.NilError(t, releaseSharedObject(ctx, f.store(), obj, "a"))
		assert.Check(t, is.Len(f.objects, 0))
	})

	t.Run("not an owner", func(t *testing.T) {
		t.Parallel()

		f := newFakeSharedStore()
		obj := f.add("shared_password_00000000", sharedLabels("b"))

		assert.NilError(t, releaseSharedObject(ctx, f.store(), obj, "a"))
		assert.Check(t, is.Len(f.objects, 1))
		assert.Check(t, is.Equal(f.updates, 0))
	})

	t.Run("object already removed", func(t *testing.T) {
		t.Parallel()

		f := newFakeSharedStore()
		obj := f.add("shared_password_00000000", sharedLabels("a"))
		delete(f.objects, obj.ID)

		assert.NilError(t, releaseSharedObject(ctx, f.store(), obj, "a"))
	})

	t.Run("another owner claimed after listing", func(t *testing.T) {
		t.Parallel()

		f := newFakeSharedStore()
		obj := f.add("shared_password_00000000", sharedLabels("a"))
		f.setLabels(obj.ID, sharedLabels("a", "b"))

		assert.NilError(t, releaseSharedObject(ctx, f.store(), obj, "a"))
		assert.Check(t, is.DeepEqual(sharedOwners(f.objects[obj.ID].Annotations.Labels), []string{"b"}))
	})

	t.Run("object in use", func(t *testing.T) {
		t.Parallel()

		f := newFakeSharedStore()
		obj := f.add("shared_password_00000000", sharedLabels("a"))
		f.inUse[obj.ID] = true

		err := releaseSharedObject(ctx, f.store(), obj, "a")
		assert.Check(t, err != nil && isInUseError(err))
		assert.Check(t, is.Len(f.objects, 1))
	})

	t.Run("retries after concurrent change", func(t *testing.T) {
		t.Parallel()

		f := newFakeSharedStore()
		obj := f.add("shared_password_00000000", sharedLabels("a", "b"))
		f.beforeUpdate = func(f *fakeSharedStore) {
			f.setLabels(obj.ID, sharedLabels("a", "b", "c"))
		}

		assert.NilError(t, releaseSharedObject(ctx, f.store(), obj, "a"))
		assert.Check(t, is.DeepEqual(sharedOwners(f.objects[obj.ID].Annotations.Labels), []string{"b", "c"}))
	})

	t.Run("other owner left during release", func(t *testing.T) {
		t.Parallel()

		f := newFakeSharedStore()
		obj := f.add("shared_password_00000000", sharedLabels("a", "b"))
		f.beforeUpdate = func(f *fakeSharedStore) {
			f.setLabels(obj.ID, sharedLabels("a"))
		}

		assert.NilError(t, releaseSharedObject(ctx, f.store(), obj, "a"))
		assert.Check(t, is.Len(f.objects, 0))
	})
}

func TestSharedObjectClaimWaitsForLastOwnerRemoval(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		desired := testSharedSpec("b")
		f := newFakeSharedStore()
		obj := f.add(desired.Name, sharedLabels("a"))
		store := f.store()
		remove := store.remove
		removing, finishRemove := make(chan struct{}), make(chan struct{})
		store.remove = func(ctx context.Context, id string) error {
			close(removing)
			<-finishRemove

			return remove(ctx, id)
		}

		released := make(chan error, 1)

		go func() { released <- releaseSharedObject(ctx, store, obj, "a") }()

		<-removing

		claimed := make(chan error, 1)

		go func() {
			_, err := ensureSharedObject(ctx, store, io.Discard, desired, "b", f.createFunc(desired))
			claimed <- err
		}()

		synctest.Wait()
		assert.Check(t, len(claimed) == 0, "claim completed before delete")
		close(finishRemove)

		assert.NilError(t, <-released)
		assert.NilError(t, <-claimed)

		current, err := store.inspect(ctx, desired.Name)
		assert.NilError(t, err)
		assert.Check(t, current.ID != obj.ID)
		assert.Check(t, is.DeepEqual(sharedOwners(current.Annotations.Labels), []string{"b"}))
	})
}

func TestStackObjectsInUseIncludesPreviousSpec(t *testing.T) {
	t.Parallel()

	spec := func(id string) swarmTypes.ServiceSpec {
		return swarmTypes.ServiceSpec{
			TaskTemplate: swarmTypes.TaskSpec{
				ContainerSpec: &swarmTypes.ContainerSpec{
					Secrets: []*swarmTypes.SecretReference{nil, {SecretID: "secret-" + id}},
					Configs: []*swarmTypes.ConfigReference{nil, {ConfigID: "config-" + id}},
				},
			},
		}
	}

	apiClient := &serviceIdentityClient{
		services: []swarmTypes.Service{
			{Spec: spec("current"), PreviousSpec: new(spec("previous"))},
			{},
		},
	}

	for _, store := range []sharedObjectStore{secretStore(apiClient), configStore(apiClient)} {
		refs, err := stackObjectsInUse(t.Context(), apiClient, store, "stack")
		assert.NilError(t, err)
		assert.DeepEqual(t, refs, map[string]bool{store.kind + "-current": true, store.kind + "-previous": true})
	}
}

func TestPruneSharedObjectsKeepsObjectsInUse(t *testing.T) {
	t.Parallel()

	f := newFakeSharedStore()
	old := f.add("shared_old", sharedLabels("a"))
	f.add("shared_new", sharedLabels("a"))
	f.inUse[old.ID] = true

	apiClient := &serviceIdentityClient{}
	revisionGroup := func(string) string { return "shared" }
	assert.NilError(t, pruneSharedObjects(t.Context(), apiClient, f.store(), "a", 1, set.New("shared"), revisionGroup))

	retained, ok := f.get(old.ID)
	assert.Check(t, ok)
	assert.Check(t, hasSharedOwner(retained.Annotations.Labels, "a"))
}

func TestListAndReleaseSharedObjects(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	f := newFakeSharedStore()
	onlyA := f.add("only_a_00000000", sharedLabels("a"))
	both := f.add("both_00000000", sharedLabels("a", "b"))
	f.add("only_b_00000000", sharedLabels("b"))
	// A user label with the owner prefix on an object that is not shared is not a claim.
	f.add("foreign_00000000", map[string]string{sharedOwnerLabel("a"): "true"})

	objects, err := listSharedObjects(ctx, f.store(), "a")
	assert.NilError(t, err)

	ids := make([]string, 0, len(objects))
	for _, obj := range objects {
		ids = append(ids, obj.ID)
	}

	slices.Sort(ids)
	assert.Check(t, is.DeepEqual(ids, []string{onlyA.ID, both.ID}))

	assert.Check(t, !releaseSharedObjects(ctx, f.store(), io.Discard, io.Discard, "a", objects))
	assert.Check(t, is.Len(f.objects, 3))

	_, ok := f.objects[onlyA.ID]
	assert.Check(t, !ok)
	assert.Check(t, is.DeepEqual(sharedOwners(f.objects[both.ID].Annotations.Labels), []string{"b"}))
}

func TestSharedRevisionsToRelease(t *testing.T) {
	t.Parallel()

	revision := func(id, name string, created int64) sharedObject {
		return sharedObject{ID: id, CreatedAt: time.Unix(created, 0), Annotations: swarmTypes.Annotations{Name: name}}
	}
	group := func(name string) string { return name[:len(name)-2] }

	objects := []sharedObject{
		revision("p1", "pw_01", 1),
		revision("p2", "pw_02", 2),
		revision("p3", "pw_03", 3),
		revision("p4", "pw_04", 4),
		revision("c1", "cf_01", 1),
	}

	for _, tt := range []struct {
		name       string
		inUse      []string
		undeclared []string
		keepTotal  int
		want       []string
	}{
		{name: "keep newest", keepTotal: 1, want: []string{"p1", "p2", "p3"}},
		{name: "keep newest two", keepTotal: 2, want: []string{"p1", "p2"}},
		{name: "in use counts toward keep", inUse: []string{"p2"}, keepTotal: 2, want: []string{"p1", "p3"}},
		{name: "in use exceeds keep", inUse: []string{"p1", "p2"}, keepTotal: 1, want: []string{"p3", "p4"}},
		{name: "keep more than exist", keepTotal: 10},
		{name: "keep none", keepTotal: 0, want: []string{"c1", "p1", "p2", "p3", "p4"}},
		{name: "release final revision of removed definition", undeclared: []string{"cf_"}, keepTotal: 1, want: []string{"c1", "p1", "p2", "p3"}},
		{name: "protect rollback reference to removed definition", undeclared: []string{"pw_"}, inUse: []string{"p2"}, keepTotal: 3, want: []string{"p1", "p3", "p4"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			inUse := make(map[string]bool)
			for _, id := range tt.inUse {
				inUse[id] = true
			}

			declared := set.New("pw_", "cf_").Difference(set.New(tt.undeclared...))
			release := sharedRevisionsToRelease(slices.Clone(objects), inUse, tt.keepTotal, declared, group)

			ids := make([]string, 0, len(release))
			for _, obj := range release {
				ids = append(ids, obj.ID)
			}

			slices.Sort(ids)

			if len(tt.want) == 0 {
				assert.Check(t, is.Len(ids, 0))
				return
			}

			assert.Check(t, is.DeepEqual(ids, tt.want))
		})
	}
}
