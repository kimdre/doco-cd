package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dockerswarmtypes "github.com/moby/moby/api/types/swarm"

	"github.com/kimdre/doco-cd/internal/config/app"

	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/lock"
	"github.com/kimdre/doco-cd/internal/logger"
	restAPI "github.com/kimdre/doco-cd/internal/restapi"
	"github.com/kimdre/doco-cd/internal/test"
)

func TestStackActionApiHandlerValidationPrecedence(t *testing.T) {
	var actionRequests int

	h := newStackActionRESTTestHandler(t, []dockerswarmtypes.Service{{
		Spec: dockerswarmtypes.ServiceSpec{
			Annotations: dockerswarmtypes.Annotations{Name: "stack_web"},
			Mode:        dockerswarmtypes.ServiceMode{Replicated: &dockerswarmtypes.ReplicatedService{}},
		},
	}}, &actionRequests)

	for _, testCase := range []struct {
		name       string
		path       string
		method     string
		wantStatus int
		contains   string
	}{
		{name: "unknown action", path: "/stack/stack/invalid", method: http.MethodGet, wantStatus: http.StatusNotFound, contains: "404 page not found"},
		{name: "method before wait parsing", path: "/stack/stack/restart?wait=invalid", method: http.MethodGet, wantStatus: http.StatusMethodNotAllowed, contains: "invalid http method"},
		{name: "invalid replicas aborts action", path: "/stack/stack/scale?replicas=invalid", method: http.MethodPost, wantStatus: http.StatusBadRequest, contains: "replicas"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			rr := httptest.NewRecorder()

			mux := http.NewServeMux()
			if _, err := RegisterRoutes(mux, h, Mounts{}); err != nil {
				t.Fatal(err)
			}

			req := httptest.NewRequest(testCase.method, APIPath+testCase.path, nil)
			req.Header.Set(restAPI.KeyHeader, h.appConfig.APIKeys[0].Key)
			mux.ServeHTTP(rr, req)

			if rr.Code != testCase.wantStatus || !strings.Contains(rr.Body.String(), testCase.contains) {
				t.Fatalf("response = %d %s, want %d containing %q", rr.Code, rr.Body.String(), testCase.wantStatus, testCase.contains)
			}
		})
	}

	if actionRequests != 0 {
		t.Fatalf("validation failures dispatched %d stack actions", actionRequests)
	}
}

func TestStackActionApiHandlerIgnoresWaitForNonScaleActions(t *testing.T) {
	services := []dockerswarmtypes.Service{
		{ID: "web-id", Spec: dockerswarmtypes.ServiceSpec{
			Annotations: dockerswarmtypes.Annotations{Name: "stack_web"},
			Mode:        dockerswarmtypes.ServiceMode{Replicated: &dockerswarmtypes.ReplicatedService{}},
		}},
		{ID: "job-id", Spec: dockerswarmtypes.ServiceSpec{
			Annotations: dockerswarmtypes.Annotations{Name: "stack_job"},
			Mode:        dockerswarmtypes.ServiceMode{ReplicatedJob: &dockerswarmtypes.ReplicatedJob{}},
		}},
	}

	for _, action := range []string{"restart", "run"} {
		t.Run(action, func(t *testing.T) {
			h := newStackActionRESTSuccessTestHandler(t, services)
			rr := callStackActionREST(t, h, "/stack/stack/"+action+"?wait=invalid")

			if rr.Code != http.StatusOK {
				t.Fatalf("response = %d %s, want 200", rr.Code, rr.Body.String())
			}
		})
	}
}

func TestStackActionApiHandlerLooksUpStackBeforeValidation(t *testing.T) {
	h := newStackActionRESTTestHandler(t, nil, nil)
	stack := test.ConvertTestName(t.Name())

	mux := http.NewServeMux()
	if _, err := RegisterRoutes(mux, h, Mounts{}); err != nil {
		t.Fatal(err)
	}

	// An invalid request must not wait for a deployment.
	key := lock.StackKey("", stack)

	lock.LockStack(key)
	defer lock.UnlockStack(key)

	for _, testCase := range []struct {
		method string
		action string
	}{
		{method: http.MethodGet, action: "restart"},
		{method: http.MethodPost, action: "scale"},
		{method: http.MethodPost, action: "scale?replicas=-1"},
		{method: http.MethodPost, action: "scale?replicas=invalid"},
		{method: http.MethodPost, action: "scale?replicas=1&wait=invalid"},
	} {
		t.Run(testCase.method+" "+testCase.action, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			rr := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(ctx, testCase.method, APIPath+"/stack/"+stack+"/"+testCase.action, nil)
			req.Header.Set(restAPI.KeyHeader, h.appConfig.APIKeys[0].Key)
			mux.ServeHTTP(rr, req)

			if rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), "stack not found: "+stack) {
				t.Fatalf("response = %d %s, want stack lookup 404", rr.Code, rr.Body.String())
			}
		})
	}
}

// TestStackActionApiHandlerWaitsForDeployment calls an action while the first deployment of the stack
// has not created a service yet.
func TestStackActionApiHandlerWaitsForDeployment(t *testing.T) {
	stack := test.ConvertTestName(t.Name())
	service := dockerswarmtypes.Service{ID: "web-id", Spec: dockerswarmtypes.ServiceSpec{
		Annotations: dockerswarmtypes.Annotations{Name: stack + "_web"},
		Mode:        dockerswarmtypes.ServiceMode{Replicated: &dockerswarmtypes.ReplicatedService{}},
	}}

	for _, testCase := range []struct {
		name       string
		deployed   bool
		wantStatus int
		contains   string
	}{
		{name: "deployment creates the stack", deployed: true, wantStatus: http.StatusOK, contains: "stack restarted: " + stack},
		{name: "deployment fails", wantStatus: http.StatusNotFound, contains: "stack not found: " + stack},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var deployed atomic.Bool

			h := newChangingStackRESTTestHandler(t, func() []dockerswarmtypes.Service {
				if deployed.Load() {
					return []dockerswarmtypes.Service{service}
				}

				return []dockerswarmtypes.Service{}
			})
			key := lock.StackKey("", stack)

			lock.LockStack(key)

			response := make(chan *httptest.ResponseRecorder, 1)

			go func() { response <- callStackActionREST(t, h, "/stack/"+stack+"/restart") }()

			select {
			case rr := <-response:
				lock.UnlockStack(key)
				t.Fatalf("response during the deployment = %d %s, want the request to wait", rr.Code, rr.Body.String())
			case <-time.After(200 * time.Millisecond):
			}

			deployed.Store(testCase.deployed)
			lock.UnlockStack(key)

			if rr := <-response; rr.Code != testCase.wantStatus || !strings.Contains(rr.Body.String(), testCase.contains) {
				t.Fatalf("response = %d %s, want %d containing %q", rr.Code, rr.Body.String(), testCase.wantStatus, testCase.contains)
			}
		})
	}
}

func TestStackActionApiHandlerReturnsNotFoundForMissingService(t *testing.T) {
	services := []dockerswarmtypes.Service{{
		Spec: dockerswarmtypes.ServiceSpec{
			Annotations: dockerswarmtypes.Annotations{Name: "stack_web"},
			Mode:        dockerswarmtypes.ServiceMode{Replicated: &dockerswarmtypes.ReplicatedService{}},
		},
	}}
	h := newStackActionRESTTestHandler(t, services, nil)

	for _, testCase := range []struct {
		action string
		query  string
	}{
		{action: "scale", query: "service=missing&replicas=1"},
		{action: "restart", query: "service=missing"},
		{action: "run", query: "service=missing"},
	} {
		t.Run(testCase.action, func(t *testing.T) {
			rr := callStackActionREST(t, h, "/stack/stack/"+testCase.action+"?"+testCase.query)

			if rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), "service not found: stack_missing") {
				t.Fatalf("response = %d %s, want missing service 404", rr.Code, rr.Body.String())
			}
		})
	}
}

func TestStackActionApiHandlerReturnsNotFoundWhenAllServicesSkipped(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		action   string
		query    string
		service  dockerswarmtypes.Service
		contains string
	}{
		{
			name:   "scale global service",
			action: "scale",
			query:  "replicas=1",
			service: dockerswarmtypes.Service{Spec: dockerswarmtypes.ServiceSpec{
				Annotations: dockerswarmtypes.Annotations{Name: "stack_global"},
				Mode:        dockerswarmtypes.ServiceMode{Global: &dockerswarmtypes.GlobalService{}},
			}},
			contains: "no services found to scale in stack: stack",
		},
		{
			name:   "restart job service",
			action: "restart",
			service: dockerswarmtypes.Service{Spec: dockerswarmtypes.ServiceSpec{
				Annotations: dockerswarmtypes.Annotations{Name: "stack_job"},
				Mode:        dockerswarmtypes.ServiceMode{ReplicatedJob: &dockerswarmtypes.ReplicatedJob{}},
			}},
			contains: "no services found to restart in stack: stack",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			h := newStackActionRESTTestHandler(t, []dockerswarmtypes.Service{testCase.service}, nil)
			rr := callStackActionREST(t, h, "/stack/stack/"+testCase.action+"?"+testCase.query)

			if rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), testCase.contains) {
				t.Fatalf("response = %d %s, want all-skipped 404 containing %q", rr.Code, rr.Body.String(), testCase.contains)
			}
		})
	}
}

// TestStackActionApiHandlerSuccessResponses exercises the success block of
// StackActionApiHandler for every action, with and without a service filter,
// against a fake Docker daemon that accepts service updates.
func TestStackActionApiHandlerSuccessResponses(t *testing.T) {
	services := []dockerswarmtypes.Service{
		{ID: "web-id", Spec: dockerswarmtypes.ServiceSpec{
			Annotations: dockerswarmtypes.Annotations{Name: "stack_web"},
			Mode:        dockerswarmtypes.ServiceMode{Replicated: &dockerswarmtypes.ReplicatedService{}},
		}},
		{ID: "job-id", Spec: dockerswarmtypes.ServiceSpec{
			Annotations: dockerswarmtypes.Annotations{Name: "stack_job"},
			Mode:        dockerswarmtypes.ServiceMode{ReplicatedJob: &dockerswarmtypes.ReplicatedJob{}},
		}},
	}

	for _, testCase := range []struct {
		name     string
		path     string
		wantBody string
	}{
		{name: "scale stack", path: "/stack/stack/scale?replicas=2&wait=false", wantBody: "stack scaled: stack to 2 replicas"},
		{name: "scale service", path: "/stack/stack/scale?service=web&replicas=2&wait=false", wantBody: "service scaled: web to 2 replicas"},
		{name: "restart stack", path: "/stack/stack/restart", wantBody: "stack restarted: stack"},
		{name: "restart service", path: "/stack/stack/restart?service=web", wantBody: "service restarted: stack_web"},
		{name: "run stack jobs", path: "/stack/stack/run", wantBody: "1 job(s) retriggered in stack: stack"},
		{name: "run service", path: "/stack/stack/run?service=job", wantBody: "job retriggered: stack_job"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			h := newStackActionRESTSuccessTestHandler(t, services)
			rr := callStackActionREST(t, h, testCase.path)

			if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), testCase.wantBody) {
				t.Fatalf("response = %d %s, want 200 containing %q", rr.Code, rr.Body.String(), testCase.wantBody)
			}
		})
	}
}

func TestRegisteredStackActionRoutes(t *testing.T) {
	services := []dockerswarmtypes.Service{
		{ID: "web-id", Spec: dockerswarmtypes.ServiceSpec{
			Annotations: dockerswarmtypes.Annotations{Name: "stack_web"},
			Mode:        dockerswarmtypes.ServiceMode{Replicated: &dockerswarmtypes.ReplicatedService{}},
		}},
		{ID: "job-id", Spec: dockerswarmtypes.ServiceSpec{
			Annotations: dockerswarmtypes.Annotations{Name: "stack_job"},
			Mode:        dockerswarmtypes.ServiceMode{ReplicatedJob: &dockerswarmtypes.ReplicatedJob{}},
		}},
	}
	h := newStackActionRESTSuccessTestHandler(t, services)
	mux := http.NewServeMux()

	if _, err := RegisterRoutes(mux, h, Mounts{}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		method string
		path   string
		status int
		body   string
	}{
		{http.MethodPost, "/stack/stack/scale?replicas=2&wait=false", http.StatusOK, "stack scaled: stack to 2 replicas"},
		{http.MethodPost, "/stack/stack/restart", http.StatusOK, "stack restarted: stack"},
		{http.MethodPost, "/stack/stack/run", http.StatusOK, "1 job(s) retriggered in stack: stack"},
		{http.MethodPost, "/stack/stack/invalid", http.StatusNotFound, "404 page not found"},
		{http.MethodGet, "/stack/stack/restart", http.StatusMethodNotAllowed, "invalid http method"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			request := httptest.NewRequest(tc.method, APIPath+tc.path, nil)
			request.Header.Set(restAPI.KeyHeader, h.appConfig.APIKeys[0].Key)

			response := httptest.NewRecorder()
			mux.ServeHTTP(response, request)

			if response.Code != tc.status || !strings.Contains(response.Body.String(), tc.body) {
				t.Fatalf("response = %d %s, want %d containing %q", response.Code, response.Body.String(), tc.status, tc.body)
			}
		})
	}
}

// newStackActionRESTSuccessTestHandler backs stack action success tests with a
// fake Docker daemon that lists and inspects the given services and accepts
// every service update.
func newStackActionRESTSuccessTestHandler(t *testing.T, services []dockerswarmtypes.Service) *Handler {
	t.Helper()

	return newChangingStackRESTTestHandler(t, func() []dockerswarmtypes.Service { return services })
}

// newChangingStackRESTTestHandler is newStackActionRESTSuccessTestHandler for services that change during the test.
func newChangingStackRESTTestHandler(t *testing.T, services func() []dockerswarmtypes.Service) *Handler {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/services"):
			_ = json.NewEncoder(w).Encode(services())
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/services/"):
			serviceName := path.Base(r.URL.Path)
			for _, service := range services() {
				if service.Spec.Name == serviceName || service.ID == serviceName {
					_ = json.NewEncoder(w).Encode(service)

					return
				}
			}

			http.NotFound(w, r)
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/update"):
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(server.URL, "http://"))
	t.Setenv("DOCKER_API_VERSION", "1.52")

	dockerCli, err := docker.CreateDockerCli(true)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = dockerCli.Client().Close() })

	return &Handler{
		dockerCli: dockerCli,
		appConfig: &app.Config{APIKeys: testAPIKeys("stack-test-secret")}, // #nosec G101 -- test fixture, not a real credential.
		log:       logger.New(logger.LevelCritical),
	}
}

func callStackActionREST(t *testing.T, h *Handler, requestPath string) *httptest.ResponseRecorder {
	t.Helper()

	rr := httptest.NewRecorder()

	mux := http.NewServeMux()
	if _, err := RegisterRoutes(mux, h, Mounts{}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, APIPath+requestPath, nil)
	req.Header.Set(restAPI.KeyHeader, h.appConfig.APIKeys[0].Key)
	mux.ServeHTTP(rr, req)

	return rr
}

func newStackActionRESTTestHandler(t *testing.T, services []dockerswarmtypes.Service, actionRequests *int) *Handler {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/services"):
			_ = json.NewEncoder(w).Encode(services)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/services/"):
			if actionRequests != nil {
				(*actionRequests)++
			}

			serviceName := path.Base(r.URL.Path)
			for _, service := range services {
				if service.Spec.Name == serviceName {
					_ = json.NewEncoder(w).Encode(service)

					return
				}
			}

			http.NotFound(w, r)
		case strings.Contains(r.URL.Path, "/services/"):
			if actionRequests != nil {
				(*actionRequests)++
			}

			http.Error(w, "unexpected action request", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(server.URL, "http://"))
	t.Setenv("DOCKER_API_VERSION", "1.52")

	dockerCli, err := docker.CreateDockerCli(true)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = dockerCli.Client().Close() })

	return &Handler{
		dockerCli: dockerCli,
		appConfig: &app.Config{APIKeys: testAPIKeys("stack-test-secret")}, // #nosec G101 -- test fixture, not a real credential.
		log:       logger.New(logger.LevelCritical),
	}
}
