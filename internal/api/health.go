package api

import (
	"context"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/common/id"
	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/logger"
	"github.com/kimdre/doco-cd/internal/restapi"
)

type healthCache struct {
	mu      sync.Mutex
	expires time.Time
	err     error
}

func (h *Handler) dockerHealth(ctx context.Context) (cached bool, err error) {
	c := &h.health
	c.mu.Lock()
	defer c.mu.Unlock()

	if time.Now().Before(c.expires) {
		return true, c.err
	}

	// A disconnected caller must not cancel the probe shared by other requests.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()

	_, c.err = h.dockerCli.Client().Ping(ctx, client.PingOptions{})
	c.expires = time.Now().Add(time.Second)

	return false, c.err
}

// HealthCheckHandler handles health check requests and reports Docker API availability.
func (h *Handler) HealthCheckHandler(w http.ResponseWriter, r *http.Request) {
	jobID := id.New()

	cached, err := h.dockerHealth(r.Context())
	if err != nil {
		errType := docker.ErrDockerSocketConnectionFailed
		if os.Getenv("DOCKER_HOST") != "" {
			errType = docker.ErrDockerHostConnectionFailed
		}

		if cached {
			restapi.JSONError(w, errType.Error(), err.Error(), jobID, http.StatusServiceUnavailable)

			return
		}

		h.healthFailureReporter(w, h.log.With(logger.ErrAttr(err)), jobID, errType, err)

		return
	}

	restapi.JSONResponse(w, "healthy", jobID, http.StatusOK)
}
