package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/docker/cli/cli/command"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/config/app"
	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/logger"
)

type healthCLI struct {
	command.Cli
	api client.APIClient
}

func (c healthCLI) Client() client.APIClient { return c.api }

type healthClient struct {
	client.APIClient
	calls atomic.Int32
}

func (c *healthClient) Ping(ctx context.Context, _ client.PingOptions) (client.PingResult, error) {
	if c.calls.Add(1) == 1 {
		<-ctx.Done()

		return client.PingResult{}, ctx.Err()
	}

	return client.PingResult{}, nil
}

func TestHealthCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := &healthClient{}

		var reports atomic.Int32

		h := Handler{
			dockerCli: healthCLI{api: api},
			log:       logger.New(logger.LevelCritical),
			healthFailureReporter: func(w http.ResponseWriter, _ *slog.Logger, _ string, _, cause error) {
				if !errors.Is(cause, context.DeadlineExceeded) {
					t.Errorf("unexpected failure: %v", cause)
				}

				reports.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
			},
		}

		check := func(want int) {
			w := httptest.NewRecorder()
			h.HealthCheckHandler(w, httptest.NewRequest(http.MethodGet, HealthPath, nil))

			if w.Code != want {
				t.Errorf("status = %d, want %d", w.Code, want)
			}
		}

		check(http.StatusServiceUnavailable)
		time.Sleep(999 * time.Millisecond)
		check(http.StatusServiceUnavailable)

		if api.calls.Load() != 1 || reports.Load() != 1 {
			t.Fatalf("got %d pings and %d reports, want one each", api.calls.Load(), reports.Load())
		}

		time.Sleep(time.Millisecond)

		var wg sync.WaitGroup

		for range 20 {
			wg.Go(func() { check(http.StatusOK) })
		}

		wg.Wait()

		if api.calls.Load() != 2 {
			t.Fatalf("got %d pings, want two", api.calls.Load())
		}
	})
}

// Make http call to HealthCheckHandler.
func TestHandler_HealthCheckHandler(t *testing.T) {
	t.Parallel()

	expectedResponse := `{"content":"healthy","job_id":"[a-f0-9-]{36}"}`
	expectedStatusCode := http.StatusOK

	appConfig, err := app.GetConfig()
	if err != nil {
		t.Fatal(err)
	}

	appConfig.GitCommitStatus = false

	log := logger.New(logger.LevelCritical)

	dockerCli, err := docker.CreateDockerCli(appConfig.DockerQuietDeploy)
	if err != nil {
		t.Fatalf("Failed to create docker client: %v", err)
	}

	t.Cleanup(func() {
		err = dockerCli.Client().Close()
		if err != nil {
			return
		}
	})

	h := Handler{
		dockerCli: dockerCli,
		appConfig: appConfig,
		log:       log,
	}

	req, err := http.NewRequest("GET", HealthPath, nil)
	if err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(h.HealthCheckHandler)
	handler.ServeHTTP(rr, req)

	if status := rr.Code; status != expectedStatusCode {
		t.Errorf("handler returned wrong status code: got %v want %v", status, expectedStatusCode)
	}

	regex, err := regexp.Compile(expectedResponse)
	if err != nil {
		t.Fatal(err)
	}

	if !regex.MatchString(rr.Body.String()) {
		t.Errorf("handler returned unexpected body: got %v want %v", rr.Body.String(), expectedResponse)
	}
}
