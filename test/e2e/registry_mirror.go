//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	registryMirrorAlias = "registry-mirror"
	registryMirrorURL   = "http://" + registryMirrorAlias + ":" + ociRegistryPort
	dockerHubURL        = "https://registry-1.docker.io"

	// registryMirrorStartTimeout limits the whole start of the cache, including
	// the image pull, which Testcontainers can otherwise retry for up to 15 minutes.
	// All remote scenarios wait for the start before they can run without the cache.
	registryMirrorStartTimeout = 2 * time.Minute
)

// registryMirror is a pull-through cache for Docker Hub that all remote Docker
// daemons of the suite share. Each remote daemon starts with an empty image
// store and pulls the Swarm helper image. Each Swarm deployment also requests
// the manifest of its image tags. Without the cache, all these requests count
// toward the anonymous pull limit of Docker Hub. When Docker Hub rejects a
// request, the cache serves the tags it already knows.
type registryMirror struct {
	container testcontainers.Container
	// net connects the cache to the remote daemons. The cache does not join the
	// scenario networks, because network changes can break its open connections.
	net *testcontainers.DockerNetwork
}

var (
	registryMirrorOnce      sync.Once
	sharedRegistryMirror    *registryMirror
	errSharedRegistryMirror error
)

// ensureRegistryMirror starts the shared cache on first use and returns it.
func ensureRegistryMirror(ctx context.Context) (*registryMirror, error) {
	registryMirrorOnce.Do(func() {
		sharedRegistryMirror, errSharedRegistryMirror = startRegistryMirror(ctx)
	})

	return sharedRegistryMirror, errSharedRegistryMirror
}

func startRegistryMirror(ctx context.Context) (*registryMirror, error) {
	// Cleanup uses ctx, so it also works after the start timed out.
	startCtx, cancel := context.WithTimeout(ctx, registryMirrorStartTimeout)
	defer cancel()

	net, err := tcnetwork.New(startCtx)
	if err != nil {
		return nil, fmt.Errorf("create registry mirror network: %w", err)
	}

	c, err := testcontainers.GenericContainer(startCtx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:          ociRegistryImage,
			Name:           fmt.Sprintf("doco-cd-e2e-registry-mirror-%d", os.Getpid()),
			Networks:       []string{net.Name},
			NetworkAliases: map[string][]string{net.Name: {registryMirrorAlias}},
			Env:            map[string]string{"REGISTRY_PROXY_REMOTEURL": dockerHubURL},
			ExposedPorts:   []string{ociRegistryPort + "/tcp"},
			WaitingFor:     wait.ForHTTP("/v2/").WithPort(ociRegistryPort + "/tcp").WithStartupTimeout(30 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		if c != nil {
			_ = c.Terminate(ctx)
		}

		_ = net.Remove(ctx)

		return nil, fmt.Errorf("start registry mirror: %w", err)
	}

	return &registryMirror{container: c, net: net}, nil
}

// terminateSharedRegistryMirror removes the cache if a scenario started it.
// Call from TestMain after all harnesses have stopped.
func terminateSharedRegistryMirror() {
	if sharedRegistryMirror == nil {
		return
	}

	ctx := context.Background()

	_ = sharedRegistryMirror.container.Terminate(ctx, testcontainers.StopTimeout(e2eStopTimeout))
	_ = sharedRegistryMirror.net.Remove(ctx)
}
