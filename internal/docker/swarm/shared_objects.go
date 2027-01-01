package swarm

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/cli/cli/compose/convert"
	swarmTypes "github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
	"golang.org/x/sync/semaphore"

	"github.com/kimdre/doco-cd/internal/common/types/set"
)

const (
	// SharedObjectLabel marks a memory secret or config that several stacks can use.
	SharedObjectLabel = "cd.doco.swarm.shared"
	// sharedOwnerLabelPrefix starts the label that records one stack as a user of a shared object.
	sharedOwnerLabelPrefix = "cd.doco.swarm.owner."
	// sharedObjectAttempts limits the retries after a concurrent change of a shared object.
	sharedObjectAttempts = 5
)

// Swarm does not check the object version on delete. Serialize claims and
// releases for the same object name within this doco-cd instance.
var (
	sharedObjectLockSeed = maphash.MakeSeed()
	sharedObjectLocks    = func() [64]*semaphore.Weighted {
		var locks [64]*semaphore.Weighted
		for i := range locks {
			locks[i] = semaphore.NewWeighted(1)
		}

		return locks
	}()
)

func sharedObjectLock(kind, name string) *semaphore.Weighted {
	return sharedObjectLocks[maphash.String(sharedObjectLockSeed, kind+"\x00"+name)%uint64(len(sharedObjectLocks))]
}

// SharedObjectEnabled reports whether labels mark a secret or config as shared.
// It returns an error for a label value that is not a boolean.
func SharedObjectEnabled(labels map[string]string) (bool, error) {
	raw, ok := labels[SharedObjectLabel]
	if !ok {
		return false, nil
	}

	enabled, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return false, fmt.Errorf("invalid %s label value %q: must be true or false", SharedObjectLabel, raw)
	}

	return enabled, nil
}

// isSharedObject reports whether a live object is a shared memory object.
func isSharedObject(labels map[string]string) bool {
	return labels[SharedObjectLabel] == "true" && labels[memoryObjectLabel] == "true"
}

func sharedOwnerLabel(stack string) string {
	return sharedOwnerLabelPrefix + stack
}

// sharedOwners returns the sorted names of the stacks that use a shared object.
func sharedOwners(labels map[string]string) []string {
	var owners []string

	for key := range labels {
		if stack, ok := strings.CutPrefix(key, sharedOwnerLabelPrefix); ok && stack != "" {
			owners = append(owners, stack)
		}
	}

	slices.Sort(owners)

	return owners
}

func hasSharedOwner(labels map[string]string, stack string) bool {
	_, ok := labels[sharedOwnerLabel(stack)]
	return ok
}

func quoteNames(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = strconv.Quote(name)
	}

	return strings.Join(quoted, ", ")
}

// sharedObject holds the fields of a secret or config that the shared object logic needs.
type sharedObject struct {
	ID          string
	Version     swarmTypes.Version
	CreatedAt   time.Time
	Annotations swarmTypes.Annotations
	Templating  *swarmTypes.Driver
}

type sharedObjectSpec struct {
	swarmTypes.Annotations

	Data       []byte
	Templating *swarmTypes.Driver
}

func sameTemplateDriver(a, b *swarmTypes.Driver) bool {
	if a == nil || b == nil {
		return a == b
	}

	return a.Name == b.Name && maps.Equal(a.Options, b.Options)
}

// sharedObjectStore gives secrets and configs one interface for the shared object logic.
type sharedObjectStore struct {
	kind string
	// inspect finds an object by name or ID.
	inspect func(ctx context.Context, ref string) (sharedObject, error)
	// Swarm rejects stale versions and checks the stored data if data is not nil.
	updateLabels func(ctx context.Context, obj sharedObject, labels map[string]string, data []byte) error
	remove       func(ctx context.Context, id string) error
	// listByLabel lists the objects that have the label key.
	listByLabel func(ctx context.Context, key string) ([]sharedObject, error)
	// references returns the IDs of the objects of this kind that a container spec uses.
	references func(spec *swarmTypes.ContainerSpec) []string
}

func secretObject(s swarmTypes.Secret) sharedObject {
	return sharedObject{ID: s.ID, Version: s.Version, CreatedAt: s.CreatedAt, Annotations: s.Spec.Annotations, Templating: s.Spec.Templating}
}

func configObject(c swarmTypes.Config) sharedObject {
	return sharedObject{ID: c.ID, Version: c.Version, CreatedAt: c.CreatedAt, Annotations: c.Spec.Annotations, Templating: c.Spec.Templating}
}

func secretStore(apiClient client.APIClient) sharedObjectStore {
	return sharedObjectStore{
		kind: "secret",
		inspect: func(ctx context.Context, ref string) (sharedObject, error) {
			result, err := apiClient.SecretInspect(ctx, ref, client.SecretInspectOptions{})
			if err != nil {
				return sharedObject{}, err
			}

			return secretObject(result.Secret), nil
		},
		updateLabels: func(ctx context.Context, obj sharedObject, labels map[string]string, data []byte) error {
			_, err := apiClient.SecretUpdate(ctx, obj.ID, client.SecretUpdateOptions{
				Version: obj.Version,
				Spec:    swarmTypes.SecretSpec{Annotations: swarmTypes.Annotations{Name: obj.Annotations.Name, Labels: labels}, Data: data},
			})

			return err
		},
		remove: func(ctx context.Context, id string) error {
			_, err := apiClient.SecretRemove(ctx, id, client.SecretRemoveOptions{})
			return err
		},
		listByLabel: func(ctx context.Context, key string) ([]sharedObject, error) {
			result, err := apiClient.SecretList(ctx, client.SecretListOptions{Filters: make(client.Filters).Add("label", key)})
			if err != nil {
				return nil, err
			}

			objects := make([]sharedObject, 0, len(result.Items))
			for _, s := range result.Items {
				objects = append(objects, secretObject(s))
			}

			return objects, nil
		},
		references: func(spec *swarmTypes.ContainerSpec) []string {
			ids := make([]string, 0, len(spec.Secrets))
			for _, ref := range spec.Secrets {
				if ref != nil {
					ids = append(ids, ref.SecretID)
				}
			}

			return ids
		},
	}
}

func configStore(apiClient client.APIClient) sharedObjectStore {
	return sharedObjectStore{
		kind: "config",
		inspect: func(ctx context.Context, ref string) (sharedObject, error) {
			result, err := apiClient.ConfigInspect(ctx, ref, client.ConfigInspectOptions{})
			if err != nil {
				return sharedObject{}, err
			}

			return configObject(result.Config), nil
		},
		updateLabels: func(ctx context.Context, obj sharedObject, labels map[string]string, data []byte) error {
			_, err := apiClient.ConfigUpdate(ctx, obj.ID, client.ConfigUpdateOptions{
				Version: obj.Version,
				Spec:    swarmTypes.ConfigSpec{Annotations: swarmTypes.Annotations{Name: obj.Annotations.Name, Labels: labels}, Data: data},
			})

			return err
		},
		remove: func(ctx context.Context, id string) error {
			_, err := apiClient.ConfigRemove(ctx, id, client.ConfigRemoveOptions{})
			return err
		},
		listByLabel: func(ctx context.Context, key string) ([]sharedObject, error) {
			result, err := apiClient.ConfigList(ctx, client.ConfigListOptions{Filters: make(client.Filters).Add("label", key)})
			if err != nil {
				return nil, err
			}

			objects := make([]sharedObject, 0, len(result.Items))
			for _, c := range result.Items {
				objects = append(objects, configObject(c))
			}

			return objects, nil
		},
		references: func(spec *swarmTypes.ContainerSpec) []string {
			ids := make([]string, 0, len(spec.Configs))
			for _, ref := range spec.Configs {
				if ref != nil {
					ids = append(ids, ref.ConfigID)
				}
			}

			return ids
		},
	}
}

// claimSharedLabels returns the labels that add stack as a user of the current object.
// It returns nil labels when stack already uses the object.
// A single-owner memory or file object of the same stack becomes shared with the desired labels.
func claimSharedLabels(kind string, desired, current swarmTypes.Annotations, stack string) (map[string]string, error) {
	if isSharedObject(current.Labels) {
		if hasSharedOwner(current.Labels, stack) {
			return nil, nil
		}

		labels := maps.Clone(current.Labels)
		labels[sharedOwnerLabel(stack)] = "true"

		return labels, nil
	}

	if currentStack := current.Labels[convert.LabelNamespace]; currentStack != "" {
		if currentStack == stack {
			return maps.Clone(desired.Labels), nil
		}

		return nil, fmt.Errorf("%s %q already exists in stack %q and is not shared; set the label %s: \"true\" in stack %q too, or choose a different name",
			kind, desired.Name, currentStack, SharedObjectLabel, currentStack)
	}

	return nil, fmt.Errorf("%s %q already exists and doco-cd does not manage it; choose a different name", kind, desired.Name)
}

// ensureSharedObject creates a shared object or adds stack as a user of the existing object.
// Several stacks can deploy at the same time. A version-checked label update
// and a retry after a conflict make sure that no owner label gets lost.
//
// It returns the ID of the object if stack did not use the object before, and an empty ID otherwise.
func ensureSharedObject(ctx context.Context, store sharedObjectStore, out io.Writer, desired sharedObjectSpec, stack string, create func(context.Context) (string, error)) (string, error) {
	// Swarm rejects empty objects on create but treats empty data as absent on update.
	if len(desired.Data) == 0 {
		return "", fmt.Errorf("shared %s %q must have non-empty data", store.kind, desired.Name)
	}

	lock := sharedObjectLock(store.kind, desired.Name)
	if err := lock.Acquire(ctx, 1); err != nil {
		return "", err
	}
	defer lock.Release(1)

	var acquired bool

	for attempt := range sharedObjectAttempts {
		current, err := store.inspect(ctx, desired.Name)

		switch {
		case errdefs.IsNotFound(err):
			_, _ = fmt.Fprintln(out, "Creating shared", store.kind, desired.Name)

			acquired = true

			id, err := create(ctx)
			if err == nil {
				return id, nil
			}

			// Another stack created the object first. Claim it in the next attempt.
			if errdefs.IsConflict(err) || errdefs.IsAlreadyExists(err) {
				continue
			}

			return "", fmt.Errorf("failed to create shared %s %s: %w", store.kind, desired.Name, err)
		case err != nil:
			return "", fmt.Errorf("failed to inspect shared %s %s: %w", store.kind, desired.Name, err)
		}

		labels, err := claimSharedLabels(store.kind, desired.Annotations, current.Annotations, stack)
		if err != nil {
			return "", err
		}

		if !sameTemplateDriver(desired.Templating, current.Templating) {
			return "", fmt.Errorf("cannot reuse shared %s %q: template drivers differ; use the same template driver or choose a different name", store.kind, desired.Name)
		}

		// Only the first attempt shows the state before this call. A failed update can still add the owner label.
		if attempt == 0 {
			acquired = isSharedObject(current.Annotations.Labels) && labels != nil
		}

		// Check the full value even if the stack already owns this short hash.
		if labels == nil {
			labels = current.Annotations.Labels
		}

		err = store.updateLabels(ctx, current, labels, desired.Data)
		if err == nil {
			if !acquired {
				return "", nil
			}

			return current.ID, nil
		}

		changed, inspectErr := sharedObjectChanged(ctx, store, current)
		if inspectErr != nil {
			return "", fmt.Errorf("failed to update shared %s %s: %w", store.kind, desired.Name, errors.Join(err, inspectErr))
		}

		if !changed {
			return "", fmt.Errorf("failed to claim shared %s %q with matching data: %w", store.kind, desired.Name, err)
		}
	}

	return "", fmt.Errorf("failed to claim shared %s %s: the object changed in each of %d attempts", store.kind, desired.Name, sharedObjectAttempts)
}

// sharedObjectChanged reports whether the object was removed or got a new version after obj was read.
func sharedObjectChanged(ctx context.Context, store sharedObjectStore, obj sharedObject) (bool, error) {
	next, err := store.inspect(ctx, obj.ID)
	if errdefs.IsNotFound(err) {
		return true, nil
	}

	if err != nil {
		return false, err
	}

	return next.Version.Index != obj.Version.Index, nil
}

// releaseSharedObject removes stack as a user of a shared object.
// The last user removes the object. Swarm refuses to remove an object while a
// service uses it, and the error is returned to the caller.
//
// Reload the object under the lock because the list can have stale owners.
func releaseSharedObject(ctx context.Context, store sharedObjectStore, listed sharedObject, stack string) error {
	lock := sharedObjectLock(store.kind, listed.Annotations.Name)
	if err := lock.Acquire(ctx, 1); err != nil {
		return err
	}
	defer lock.Release(1)

	obj, err := store.inspect(ctx, listed.ID)
	if errdefs.IsNotFound(err) {
		return nil
	}

	if err != nil {
		return err
	}

	for range sharedObjectAttempts {
		if !isSharedObject(obj.Annotations.Labels) || !hasSharedOwner(obj.Annotations.Labels, stack) {
			return nil
		}

		if len(sharedOwners(obj.Annotations.Labels)) <= 1 {
			err := store.remove(ctx, obj.ID)
			if err == nil || errdefs.IsNotFound(err) {
				return nil
			}

			return err
		}

		labels := maps.Clone(obj.Annotations.Labels)
		delete(labels, sharedOwnerLabel(stack))

		err := store.updateLabels(ctx, obj, labels, nil)
		if err == nil {
			return nil
		}

		next, inspectErr := store.inspect(ctx, obj.ID)
		if errdefs.IsNotFound(inspectErr) {
			return nil
		}

		if inspectErr != nil {
			return errors.Join(err, inspectErr)
		}

		if next.Version.Index == obj.Version.Index {
			return err
		}

		obj = next
	}

	return fmt.Errorf("failed to release shared %s %s: the object changed in each of %d attempts", store.kind, obj.Annotations.Name, sharedObjectAttempts)
}

// listSharedObjects returns the shared objects that stack uses.
func listSharedObjects(ctx context.Context, store sharedObjectStore, stack string) ([]sharedObject, error) {
	objects, err := store.listByLabel(ctx, sharedOwnerLabel(stack))
	if err != nil {
		return nil, fmt.Errorf("failed to list shared %ss of stack %s: %w", store.kind, stack, err)
	}

	return slices.DeleteFunc(objects, func(obj sharedObject) bool {
		return !isSharedObject(obj.Annotations.Labels)
	}), nil
}

// releaseSharedObjects releases every shared object of a stack for stack removal.
func releaseSharedObjects(ctx context.Context, store sharedObjectStore, out, errOut io.Writer, stack string, objects []sharedObject) bool {
	var hasError bool

	for _, obj := range objects {
		_, _ = fmt.Fprintln(out, "Releasing shared", store.kind, obj.Annotations.Name)

		if err := releaseSharedObject(ctx, store, obj, stack); err != nil {
			hasError = true
			_, _ = fmt.Fprintf(errOut, "Failed to release shared %s %s: %s\n", store.kind, obj.Annotations.Name, err)
		}
	}

	return hasError
}

// sharedRevisionsToRelease selects the shared revisions that a stack no longer keeps.
// It keeps revisions in use. For groups still declared as shared, it also
// keeps the newest revisions up to keepTotal.
// Label updates change the version index, so the creation time sets the order.
func sharedRevisionsToRelease(objects []sharedObject, inUse map[string]bool, keepTotal int, declaredGroups set.Set[string], revisionGroup func(string) string) []sharedObject {
	groups := make(map[string][]sharedObject)

	for _, obj := range objects {
		key := revisionGroup(obj.Annotations.Name)
		groups[key] = append(groups[key], obj)
	}

	var release []sharedObject

	for _, key := range slices.Sorted(maps.Keys(groups)) {
		group := groups[key]
		slices.SortFunc(group, func(a, b sharedObject) int {
			if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
				return c
			}

			return strings.Compare(a.ID, b.ID)
		})

		remaining := 0
		if declaredGroups.Contains(key) {
			remaining = keepTotal

			for _, obj := range group {
				if inUse[obj.ID] {
					remaining--
				}
			}
		}

		for _, obj := range group {
			if inUse[obj.ID] {
				continue
			}

			if remaining > 0 {
				remaining--
				continue
			}

			release = append(release, obj)
		}
	}

	return release
}

// stackObjectsInUse returns the IDs of the objects of the store kind that the services of a stack use.
// The previous spec counts too, so a rollback still finds its objects.
func stackObjectsInUse(ctx context.Context, apiClient client.APIClient, store sharedObjectStore, stack string) (map[string]bool, error) {
	services, err := GetStackServices(ctx, apiClient, stack)
	if err != nil {
		return nil, fmt.Errorf("failed to list services of stack %s: %w", stack, err)
	}

	inUse := make(map[string]bool)

	for _, svc := range services {
		for _, spec := range []*swarmTypes.ServiceSpec{&svc.Spec, svc.PreviousSpec} {
			if spec == nil || spec.TaskTemplate.ContainerSpec == nil {
				continue
			}

			for _, id := range store.references(spec.TaskTemplate.ContainerSpec) {
				inUse[id] = true
			}
		}
	}

	return inUse, nil
}

// PruneSharedSecrets releases the old revisions of the shared secrets of a stack.
// It keeps the revisions that the services of the stack use, then the newest
// revisions up to keepTotal for groups still declared as shared.
// revisionGroup returns the name without the content hash.
func PruneSharedSecrets(ctx context.Context, apiClient client.APIClient, stack string, keepTotal int, declaredGroups set.Set[string], revisionGroup func(string) string) error {
	return pruneSharedObjects(ctx, apiClient, secretStore(apiClient), stack, keepTotal, declaredGroups, revisionGroup)
}

// PruneSharedConfigs releases the old revisions of the shared configs of a stack.
// It keeps the revisions that the services of the stack use, then the newest
// revisions up to keepTotal for groups still declared as shared.
// revisionGroup returns the name without the content hash.
func PruneSharedConfigs(ctx context.Context, apiClient client.APIClient, stack string, keepTotal int, declaredGroups set.Set[string], revisionGroup func(string) string) error {
	return pruneSharedObjects(ctx, apiClient, configStore(apiClient), stack, keepTotal, declaredGroups, revisionGroup)
}

func pruneSharedObjects(ctx context.Context, apiClient client.APIClient, store sharedObjectStore, stack string, keepTotal int, declaredGroups set.Set[string], revisionGroup func(string) string) error {
	objects, err := listSharedObjects(ctx, store, stack)
	if err != nil || len(objects) == 0 {
		return err
	}

	inUse, err := stackObjectsInUse(ctx, apiClient, store, stack)
	if err != nil {
		return err
	}

	for _, obj := range sharedRevisionsToRelease(objects, inUse, keepTotal, declaredGroups, revisionGroup) {
		if err = releaseSharedObject(ctx, store, obj, stack); err != nil {
			// A service of another stack can still use the revision. Keep it for now.
			if isInUseError(err) {
				continue
			}

			return fmt.Errorf("failed to release shared %s %s: %w", store.kind, obj.Annotations.Name, err)
		}
	}

	return nil
}

func isInUseError(err error) bool {
	return strings.Contains(err.Error(), "is in use")
}
