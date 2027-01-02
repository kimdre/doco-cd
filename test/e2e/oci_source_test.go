//go:build e2e

package e2e

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/webhook"
)

// registryHost strips the repository:tag portion off an OCI reference,
// leaving the host[:port] PushOCIArtifact pushed it under.
func registryHost(ref string) string {
	host, _, _ := strings.Cut(ref, "/")

	return host
}

// ociComposeIncludePlaceholder marks where the oci-compose-include scenario's
// fixture compose file expects the freshly pushed registry reference, since
// that reference is only known once the scenario's Docker network exists.
const ociComposeIncludePlaceholder = "__OCI_COMPOSE_INCLUDE_REF__"

// ociSourceArtifactFiles is the doco-cd v1 OCI artifact TestOCISourceDeployment
// builds and pushes to the suite's own test registry, replacing what used to
// be an externally published ghcr.io fixture. It deploys project
// "test-deploy" with two services: "test", which pulls in "included" via a
// local compose include, and ships a SOPS-encrypted env file encrypted to the
// same throwaway age key as the rest of the suite (sopsAgeKey).
var ociSourceArtifactFiles = map[string]string{
	".doco-cd.yaml": "name: test-deploy\nworking_dir: .\n",
	"compose.yaml": `include:
  - ./included.compose.yaml

services:
  test:
    image: alpine:3.22
    command: ["sleep", "600"]
    env_file:
      - .env
`,
	"included.compose.yaml": `services:
  included:
    image: alpine:3.22
    command: ["sleep", "600"]
`,
	// Same content as internal/encryption/testdata/encrypted.env, encrypted
	// to sopsAgeKey; decrypts to THIS_IS_ENCRYPTED=yes.
	".env": `THIS_IS_ENCRYPTED=ENC[AES256_GCM,data:bBwL,iv:qJtIth7EjmkNbvhlx2M8sngavde04qO9FR2OEVm+EgU=,tag:XFgb/SmNo2jH5ocqu0YgRQ==,type:str]
sops_age__list_0__map_enc=-----BEGIN AGE ENCRYPTED FILE-----\nYWdlLWVuY3J5cHRpb24ub3JnL3YxCi0+IFgyNTUxOSBCQ21OcUxoc3R2TWgvd3Ew\nWWNmZjFKeERrUDNkVksxK3luV29hZVRIR0NvCm4vb3VMKzNHL0gxNVk1VE1tMG5s\nZ0NFVWNFcUcrTjBrOGdsenIxSFoxM3MKLS0tIGNVd3d2amxwS2ZOTDJ0eWVEZnVM\nZy9rdUtaeXRsNmpVSGI0SHdjTTVwbVUKuBn450SIpc294UGstHSLh5VY/660M9CT\nlO6ChZb+vAdUuAW5hssymLY4qCNmP7W8cgui3ClDolx55b/aWpJmTw==\n-----END AGE ENCRYPTED FILE-----\n
sops_age__list_0__map_recipient=age1g3lclrkw2j0fkvq8a9jgvhglu408378tmwj84uv05qkhvax2cdrqcwqvmx
sops_lastmodified=2025-06-28T18:23:43Z
sops_mac=ENC[AES256_GCM,data:3nsfA/0G1AM9i0o7kmQHec4PKbUaV+5KVx4bcLCiHjoPVG6QHIXihhunSr0dUeywOVJ/K+jDS72zHfTw7TAyLzYd5OCH99vP8c6ksKrT3M6NQuEyhQEtJEHDQBqbLaOJghbJ9oP0NYnBcQIv1VXNhL8pnA+Dh+o0eSwPkEapKlE=,iv:2g8pa73ztA0hnTpV1gdEsmnr1L3e85RxryMsH9hHwdM=,tag:47KlQgzwq8EAK0ekl9T8KQ==,type:str]
sops_unencrypted_suffix=_unencrypted
sops_version=3.9.0
`,
}

// ociComposeIncludeArtifactFiles is the compose fragment TestOCIComposeInclude
// pulls in via "include: oci://...", replacing what used to be an externally
// published ghcr.io fixture.
var ociComposeIncludeArtifactFiles = map[string]string{
	"compose.yaml": `services:
  oci-test:
    image: alpine:3.22
    command: ["sleep", "600"]
`,
}

// TestOCISourceDeployment deploys straight from an OCI artifact rather than a
// git repository: the poll configuration names an OCI source, so the daemon
// resolves the artifact digest, pulls it, decrypts its SOPS-encrypted env file
// and deploys the stack it describes. Republishing the artifact with destroy
// enabled must remove the same stack using its OCI ownership labels.
func TestOCISourceDeployment(t *testing.T) {
	t.Parallel()

	const (
		stack   = "test-deploy"
		service = "test"
	)

	h := NewHarness(t, "oci-source")
	h.TrackStack(stack)

	ref := h.PushOCIArtifact("test", ociSourceArtifactFiles)
	h.SetPollDocument("- source: oci\n  url: " + ref + "\n  interval: 10s\n")
	// The artifact ships a SOPS-encrypted env file, encrypted to the same age
	// key the other scenarios use.
	h.SetEnv("SOPS_AGE_KEY", sopsAgeKey)
	h.Start()

	h.WaitFor(3*time.Minute, "container deployed from the OCI artifact", func() bool {
		return h.ContainerID(stack, service) != ""
	})

	// The artifact's compose file uses a local include, so the included
	// service has to come up as well.
	h.WaitFor(time.Minute, "included service from the OCI artifact", func() bool {
		return h.ContainerID(stack, "included") != ""
	})

	if got := h.ExecOutput(h.ContainerID(stack, service), "printenv", "THIS_IS_ENCRYPTED"); got != "yes" {
		t.Fatalf("decrypted environment value = %q, want yes", got)
	}

	mark := h.LogMark()
	destroyFiles := maps.Clone(ociSourceArtifactFiles)
	destroyFiles[".doco-cd.yaml"] += "destroy: true\n"
	h.PushOCIArtifact("test", destroyFiles)

	h.WaitForLogAfter(`"msg":"destroying stack"`, mark, 2*time.Minute)
	h.WaitForContainerRemoval(stack, service, 2*time.Minute)
	h.WaitForContainerRemoval(stack, "included", 2*time.Minute)
}

// TestOCIUnchangedArtifactRestoresService removes a service of a stack whose artifact does not change.
// Reconciliation is off, so only the poll can restore the service.
func TestOCIUnchangedArtifactRestoresService(t *testing.T) {
	t.Parallel()

	const stack = "e2e-oci-unchanged"

	h := NewHarness(t, "oci-source")
	h.TrackStack(stack)

	ref := h.PushOCIArtifact("unchanged", map[string]string{
		".doco-cd.yaml": "name: " + stack + "\nworking_dir: .\nreconciliation: false\n",
		"compose.yaml": `services:
  app:
    image: alpine:3.22
    command: ["sleep", "600"]
    restart: always
  sibling:
    image: alpine:3.22
    command: ["sleep", "600"]
    restart: always
`,
	})
	h.SetPollDocument("- source: oci\n  url: " + ref + "\n  interval: 10s\n")
	h.Start()

	var appID, siblingID string

	h.WaitFor(3*time.Minute, "stack deployed from the OCI artifact", func() bool {
		appID = h.ContainerID(stack, "app")
		siblingID = h.ContainerID(stack, "sibling")

		return appID != "" && siblingID != ""
	})

	// A service that is removed during the first deployment fails that deployment instead.
	h.WaitForLog(deployCompletedLog, 2*time.Minute)

	var err error
	if h.isSwarmMode() {
		_, err = h.docker.ServiceRemove(h.ctx, stack+"_app", client.ServiceRemoveOptions{})
	} else {
		_, err = h.docker.ContainerRemove(h.ctx, appID, client.ContainerRemoveOptions{Force: true})
	}

	if err != nil {
		t.Fatalf("remove service app: %v", err)
	}

	h.WaitForContainerRecreate(stack, "app", appID, 2*time.Minute)

	if got := h.ContainerID(stack, "sibling"); got != siblingID {
		t.Errorf("container of the unchanged service = %q, want %q", got, siblingID)
	}
}

func TestOCISourceDeploymentConfigBaseDir(t *testing.T) {
	t.Parallel()

	for _, trigger := range []string{"poll", "webhook"} {
		t.Run(trigger, func(t *testing.T) {
			t.Parallel()

			const service = "app"

			stack := "e2e-oci-config-base-" + trigger
			h := NewHarness(t, "oci-source")
			h.TrackStack(stack)
			h.SetEnv("DEPLOY_CONFIG_BASE_DIR", "deploy/")

			ref := h.PushOCIArtifact("config-base-"+trigger, map[string]string{
				"deploy/.doco-cd.yaml": "name: " + stack + "\nworking_dir: .\n",
				"compose.yaml":         "services:\n  app:\n    image: alpine:3.22\n    command: [\"sleep\", \"600\"]\n",
			})

			webhookSecret := t.Name()

			if trigger == "poll" {
				h.SetPollDocument("- source: oci\n  url: " + ref + "\n  interval: 10s\n")
			} else {
				h.SetPollDocument("[]\n")
				// EnableAPI publishes the HTTP port that the webhook request uses.
				h.EnableAPI("e2e-oci-api-secret")
				h.SetEnv("WEBHOOK_SECRET", webhookSecret)
			}

			h.Start()

			if trigger == "webhook" {
				endpoint := h.DaemonEndpoint()

				payload := fmt.Appendf(nil, `{"source":"oci","artifact":%q}`, ref)

				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint+"/v1/webhook", bytes.NewReader(payload))
				if err != nil {
					t.Fatalf("create webhook request: %v", err)
				}

				req.Header.Set("Content-Type", "application/json")
				req.Header.Set(webhook.ScmProviderSecurityHeaders[webhook.OCIRegistry], webhook.GenerateHMAC(payload, webhookSecret))

				httpClient := &http.Client{Timeout: 15 * time.Second}

				response, err := httpClient.Do(req)
				if err != nil {
					t.Fatalf("send OCI webhook: %v", err)
				}
				defer response.Body.Close()

				body, err := io.ReadAll(response.Body)
				if err != nil {
					t.Fatalf("read webhook response: %v", err)
				}

				if response.StatusCode != http.StatusAccepted {
					t.Fatalf("webhook status = %d, want %d; body = %s", response.StatusCode, http.StatusAccepted, body)
				}
			}

			h.WaitFor(3*time.Minute, "OCI deployment with a nested config and root Compose file", func() bool {
				return h.ContainerID(stack, service) != ""
			})
		})
	}
}

// TestOCIComposeInclude checks a git-sourced stack whose compose file pulls in
// a second compose file published as an OCI artifact via "include: oci://...".
func TestOCIComposeInclude(t *testing.T) {
	t.Parallel()

	const (
		stack         = "e2e-oci-compose-include"
		localService  = "app"
		remoteService = "oci-test"
	)

	h := NewHarness(t, "oci-compose-include")
	h.SetPreCommitHook(func() {
		ref := h.PushComposeOCIArtifact("compose-oci", ociComposeIncludeArtifactFiles)
		h.ReplaceInWorktree("deploy/compose.yaml", ociComposeIncludePlaceholder, ref)
		// Unlike doco-cd's own OCI client, the compose "include: oci://..."
		// loader doesn't auto-detect plain HTTP for RFC1918/loopback hosts,
		// so the test registry has to be listed explicitly.
		h.SetEnv("OCI_INSECURE_REGISTRIES", registryHost(ref))
	})
	h.Start()

	h.WaitFor(3*time.Minute, "local service of the including stack", func() bool {
		return h.ContainerID(stack, localService) != ""
	})

	h.WaitFor(time.Minute, "service included from the OCI artifact", func() bool {
		return h.ContainerID(stack, remoteService) != ""
	})
}
