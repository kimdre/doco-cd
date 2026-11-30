//go:build e2e

package e2e

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

const (
	sharedObjectLabel      = "cd.doco.swarm.shared"
	sharedOwnerLabelPrefix = "cd.doco.swarm.owner."
)

// TestSwarmSharedObjects deploys two Swarm stacks that share a secret and a
// config with the label cd.doco.swarm.shared (#2260). It checks that both
// stacks use the same objects, that a value change in one stack does not touch
// the objects of the other stack, and that only the last owner removes them.
func TestSwarmSharedObjects(t *testing.T) {
	t.Parallel()

	const (
		stackA       = "e2e-swarm-shared-objects-a"
		stackB       = "e2e-swarm-shared-objects-b"
		service      = "app"
		secretPrefix = "e2e-swarm-shared-objects_value_" // #nosec G101: name prefix of a test secret, not a credential.
		configPrefix = "e2e-swarm-shared-objects_settings_"
		secretPath   = "/run/secrets/shared_value" // #nosec G101: path of the secret mount, not a credential.
		configPath   = "/shared_settings"
		deadline     = 2 * time.Minute
	)

	h := NewHarness(t, "swarm-shared-objects")
	if !h.isSwarmMode() {
		t.Skip("requires a Swarm manager")
	}

	// Shared objects have no stack namespace label, so "docker stack rm" in the
	// harness teardown does not remove them.
	h.OnTeardown(func() {
		h.removeSharedObjects(secretPrefix, configPrefix)
	})

	h.Start()

	containerID := func(stack string) func() string {
		return func() string { return h.SwarmContainerID(stack, service) }
	}

	h.WaitFor(deadline, "both stacks deployed", func() bool {
		return containerID(stackA)() != "" && containerID(stackB)() != ""
	})

	secrets := func() map[string][]string { return h.sharedSecretOwners(secretPrefix) }
	configs := func() map[string][]string { return h.sharedConfigOwners(configPrefix) }
	both := []string{stackA, stackB}

	h.WaitFor(deadline, "one shared secret and config owned by both stacks", func() bool {
		return hasOwners(secrets(), both) && hasOwners(configs(), both)
	})

	firstSecret := slices.Collect(maps.Keys(secrets()))[0]
	firstConfig := slices.Collect(maps.Keys(configs()))[0]

	idA, idB := containerID(stackA)(), containerID(stackB)()
	for _, id := range []string{idA, idB} {
		if got := h.ExecOutput(id, "cat", secretPath); got != "e2e-shared-v1" {
			t.Fatalf("secret = %q, want %q", got, "e2e-shared-v1")
		}

		if got := h.ExecOutput(id, "cat", configPath); got != "setting=e2e-shared-v1" {
			t.Fatalf("config = %q, want %q", got, "setting=e2e-shared-v1")
		}
	}

	mark := h.LogMark()
	h.ReplaceInWorktree("a/.env", "e2e-shared-v1", "e2e-shared-v2")
	h.RepoPush("change the shared value of one stack")

	h.WaitForLogAfter(deployCompletedLog, mark, deadline)
	h.WaitForContainerRecreate(stackA, service, idA, deadline)

	idA = containerID(stackA)()
	if got := h.ExecOutput(idA, "cat", secretPath); got != "e2e-shared-v2" {
		t.Fatalf("changed secret = %q, want %q", got, "e2e-shared-v2")
	}

	h.AssertStays(5*time.Second, "stack with the old value keeps its container", idB, containerID(stackB))

	if got := h.ExecOutput(idB, "cat", secretPath); got != "e2e-shared-v1" {
		t.Fatalf("secret of the other stack = %q, want %q", got, "e2e-shared-v1")
	}

	// Stack A keeps its owner label on the old revision while its previous service
	// spec uses it.
	h.WaitFor(deadline, "old revision kept for both stacks, new revision owned by stack A", func() bool {
		s, c := secrets(), configs()

		return len(s) == 2 && slices.Equal(s[firstSecret], both) &&
			len(c) == 2 && slices.Equal(c[firstConfig], both)
	})

	h.ReplaceInWorktree(".doco-cd.yml", "working_dir: a", "working_dir: a\ndestroy:\n  enabled: true")
	h.RepoPush("destroy one stack")

	h.WaitForContainerRemoval(stackA, service, deadline)

	h.WaitFor(deadline, "only the revision of stack B is left", func() bool {
		s, c := secrets(), configs()

		return len(s) == 1 && slices.Equal(s[firstSecret], []string{stackB}) &&
			len(c) == 1 && slices.Equal(c[firstConfig], []string{stackB})
	})

	if got := h.ExecOutput(containerID(stackB)(), "cat", secretPath); got != "e2e-shared-v1" {
		t.Fatalf("secret after destroying the other stack = %q, want %q", got, "e2e-shared-v1")
	}

	h.ReplaceInWorktree(".doco-cd.yml", "working_dir: b", "working_dir: b\ndestroy:\n  enabled: true")
	h.RepoPush("destroy the last stack")

	h.WaitForContainerRemoval(stackB, service, deadline)

	h.WaitFor(deadline, "shared objects removed with the last owner", func() bool {
		return len(secrets()) == 0 && len(configs()) == 0
	})
}

// hasOwners reports whether objects contains exactly one object with the given owners.
func hasOwners(objects map[string][]string, owners []string) bool {
	if len(objects) != 1 {
		return false
	}

	for _, got := range objects {
		return slices.Equal(got, owners)
	}

	return false
}

// sharedSecretOwners returns the sorted owner stacks of each shared secret that starts with prefix.
func (h *Harness) sharedSecretOwners(prefix string) map[string][]string {
	h.t.Helper()

	owners, err := h.listSharedSecrets(prefix)
	if err != nil {
		h.t.Fatal(err)
	}

	return owners
}

// sharedConfigOwners returns the sorted owner stacks of each shared config that starts with prefix.
func (h *Harness) sharedConfigOwners(prefix string) map[string][]string {
	h.t.Helper()

	owners, err := h.listSharedConfigs(prefix)
	if err != nil {
		h.t.Fatal(err)
	}

	return owners
}

func (h *Harness) listSharedSecrets(prefix string) (map[string][]string, error) {
	result, err := h.docker.SecretList(h.ctx, client.SecretListOptions{
		Filters: client.Filters{}.Add("label", sharedObjectLabel+"=true"),
	})
	if err != nil {
		return nil, fmt.Errorf("list shared secrets: %w", err)
	}

	owners := make(map[string][]string)

	for _, secret := range result.Items {
		if strings.HasPrefix(secret.Spec.Name, prefix) {
			owners[secret.Spec.Name] = sharedOwners(secret.Spec.Labels)
		}
	}

	return owners, nil
}

func (h *Harness) listSharedConfigs(prefix string) (map[string][]string, error) {
	result, err := h.docker.ConfigList(h.ctx, client.ConfigListOptions{
		Filters: client.Filters{}.Add("label", sharedObjectLabel+"=true"),
	})
	if err != nil {
		return nil, fmt.Errorf("list shared configs: %w", err)
	}

	owners := make(map[string][]string)

	for _, config := range result.Items {
		if strings.HasPrefix(config.Spec.Name, prefix) {
			owners[config.Spec.Name] = sharedOwners(config.Spec.Labels)
		}
	}

	return owners, nil
}

// removeSharedObjects removes the shared secrets and configs that start with the
// given prefixes. It runs at teardown, which can be after the test has ended, so
// it writes errors to stderr and not to the test log.
func (h *Harness) removeSharedObjects(secretPrefix, configPrefix string) {
	secrets, err := h.listSharedSecrets(secretPrefix)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "[e2e] %v\n", err)
	}

	for name := range secrets {
		if _, err := h.docker.SecretRemove(h.ctx, name, client.SecretRemoveOptions{}); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "[e2e] remove shared secret %s: %v\n", name, err)
		}
	}

	configs, err := h.listSharedConfigs(configPrefix)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "[e2e] %v\n", err)
	}

	for name := range configs {
		if _, err := h.docker.ConfigRemove(h.ctx, name, client.ConfigRemoveOptions{}); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "[e2e] remove shared config %s: %v\n", name, err)
		}
	}
}

// sharedOwners returns the sorted owner stacks in the labels of a shared object.
func sharedOwners(labels map[string]string) []string {
	var owners []string

	for key := range labels {
		if stack, ok := strings.CutPrefix(key, sharedOwnerLabelPrefix); ok {
			owners = append(owners, stack)
		}
	}

	slices.Sort(owners)

	return owners
}
