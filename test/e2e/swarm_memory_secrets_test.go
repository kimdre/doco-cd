//go:build e2e

package e2e

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

// TestSwarmMemorySecrets deploys a Swarm stack with a secret from a variable in a
// SOPS-encrypted dotenv file and a config with inline content (#2257). It checks
// that a changed value rotates both objects, updates the task, and prunes the old
// objects.
func TestSwarmMemorySecrets(t *testing.T) {
	t.Parallel()

	const (
		stack         = "e2e-swarm-memory-secrets"
		service       = "app"
		secretPrefix  = stack + "_db_password_"
		configPrefix  = stack + "_app_config_"
		secretPath    = "/run/secrets/db_password" // #nosec G101: path of the secret mount, not a credential.
		configPath    = "/app_config"
		pruneDeadline = 30 * time.Second
	)

	h := NewHarness(t, "swarm-memory-secrets")
	if !h.isSwarmMode() {
		t.Skip("requires a Swarm manager")
	}

	h.SetEnv("SOPS_AGE_KEY", sopsAgeKey)
	h.Start()
	h.WaitForLog(deployCompletedLog, 2*time.Minute)

	secretNames := func() []string { return h.stackSecretNames(stack, secretPrefix) }
	configNames := func() []string { return h.stackConfigNames(stack, configPrefix) }

	firstSecrets := secretNames()
	firstConfigs := configNames()

	if len(firstSecrets) != 1 || len(firstConfigs) != 1 {
		t.Fatalf("initial objects: secrets %v, configs %v, want one of each", firstSecrets, firstConfigs)
	}

	id := h.SwarmContainerID(stack, service)
	if got := h.ExecOutput(id, "cat", secretPath); got != "e2e-secret-v1" {
		t.Fatalf("secret = %q, want %q", got, "e2e-secret-v1")
	}

	if got := h.ExecOutput(id, "cat", configPath); got != "config-v1" {
		t.Fatalf("config = %q, want %q", got, "config-v1")
	}

	mark := h.LogMark()
	h.CopyScenarioDir("update")
	h.ReplaceInWorktree("deploy/compose.yaml", `"config-v1"`, `"config-v2"`)
	h.RepoPush("rotate secret and config values")

	h.WaitForLogAfter(deployCompletedLog, mark, 2*time.Minute)
	h.WaitForContainerRecreate(stack, service, id, 2*time.Minute)

	id = h.SwarmContainerID(stack, service)
	if got := h.ExecOutput(id, "cat", secretPath); got != "e2e-secret-v2" {
		t.Fatalf("rotated secret = %q, want %q", got, "e2e-secret-v2")
	}

	if got := h.ExecOutput(id, "cat", configPath); got != "config-v2" {
		t.Fatalf("rotated config = %q, want %q", got, "config-v2")
	}

	h.WaitFor(pruneDeadline, "old secret and config revisions pruned", func() bool {
		secrets, configs := secretNames(), configNames()

		return len(secrets) == 1 && !slices.Contains(secrets, firstSecrets[0]) &&
			len(configs) == 1 && !slices.Contains(configs, firstConfigs[0])
	})
}

// stackSecretNames returns the sorted names of the stack's Swarm secrets that start with prefix.
func (h *Harness) stackSecretNames(stack, prefix string) []string {
	h.t.Helper()

	result, err := h.docker.SecretList(h.ctx, client.SecretListOptions{
		Filters: client.Filters{}.Add("label", "com.docker.stack.namespace="+stack),
	})
	if err != nil {
		h.t.Fatalf("list secrets for %s: %v", stack, err)
	}

	var names []string

	for _, secret := range result.Items {
		if strings.HasPrefix(secret.Spec.Name, prefix) {
			names = append(names, secret.Spec.Name)
		}
	}

	slices.Sort(names)

	return names
}

// stackConfigNames returns the sorted names of the stack's Swarm configs that start with prefix.
func (h *Harness) stackConfigNames(stack, prefix string) []string {
	h.t.Helper()

	result, err := h.docker.ConfigList(h.ctx, client.ConfigListOptions{
		Filters: client.Filters{}.Add("label", "com.docker.stack.namespace="+stack),
	})
	if err != nil {
		h.t.Fatalf("list configs for %s: %v", stack, err)
	}

	var names []string

	for _, config := range result.Items {
		if strings.HasPrefix(config.Spec.Name, prefix) {
			names = append(names, config.Spec.Name)
		}
	}

	slices.Sort(names)

	return names
}
