package stages

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kimdre/doco-cd/internal/config/app"
	"github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/notification"
)

type recordingNotificationSender struct {
	metadata chan notification.Metadata
}

func (s recordingNotificationSender) Send(_ notification.Level, _, _ string, metadata notification.Metadata, _ ...notification.SendOption) error {
	s.metadata <- metadata

	return nil
}

func newTestStageManager(t *testing.T) *StageManager {
	t.Helper()

	notifier, err := notification.New(notification.Config{})
	if err != nil {
		t.Fatal(err)
	}

	sm, err := NewStageManager(
		Dependencies{
			AppConfig: &app.Config{},
			Notifier:  notifier,
		},
		RunInput{
			Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
			JobID:        "job-1",
			JobTrigger:   JobTriggerWebhook,
			Repository:   &RepositoryData{Name: "owner/repo"},
			Docker:       &Docker{},
			DeployConfig: &deploy.Config{},
			Metadata:     notification.Metadata{},
		},
	)
	if err != nil {
		t.Fatalf("NewStageManager() error = %v", err)
	}

	return sm
}

func TestNewMetaData(t *testing.T) {
	t.Parallel()

	meta := NewMetaData(StageDeploy)
	if meta.Name != StageDeploy {
		t.Fatalf("NewMetaData() name = %q, want %q", meta.Name, StageDeploy)
	}

	if !meta.StartedAt.IsZero() || !meta.FinishedAt.IsZero() {
		t.Fatal("NewMetaData() should zero timestamps")
	}
}

func TestNewStageManager(t *testing.T) {
	t.Parallel()

	sm := newTestStageManager(t)

	if sm.JobID != "job-1" || sm.JobTrigger != JobTriggerWebhook {
		t.Fatalf("NewStageManager() stored job metadata incorrectly: %#v", sm)
	}

	if sm.Stages == nil || sm.DeployState == nil {
		t.Fatal("NewStageManager() should initialize stages and deploy state")
	}

	if sm.Stages.Init.Name != StageInit || sm.Stages.Cleanup.Name != StageCleanup {
		t.Fatalf("NewStageManager() stage metadata names = %#v", sm.Stages)
	}
}

func TestNewStageManagerValidatesInputs(t *testing.T) {
	t.Parallel()

	if _, err := NewStageManager(Dependencies{}, RunInput{}); err == nil {
		t.Fatal("NewStageManager() error = nil, want dependency validation error")
	}

	notifier, err := notification.New(notification.Config{})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := NewStageManager(Dependencies{AppConfig: &app.Config{}, Notifier: notifier}, RunInput{}); err == nil {
		t.Fatal("NewStageManager() error = nil, want run input validation error")
	}
}

func TestStageManagerGetStageMetaData(t *testing.T) {
	t.Parallel()

	sm := newTestStageManager(t)

	tests := []StageName{StageInit, StagePreDeploy, StageDeploy, StageDestroy, StagePostDeploy, StagePostDestroy, StageCleanup}
	for _, stageName := range tests {
		t.Run(string(stageName), func(t *testing.T) {
			t.Parallel()

			meta, err := sm.GetStageMetaData(stageName)
			if err != nil {
				t.Fatalf("GetStageMetaData(%q) = %v", stageName, err)
			}

			if meta == nil || meta.Name != stageName {
				t.Fatalf("GetStageMetaData(%q) = %#v", stageName, meta)
			}
		})
	}

	if _, err := sm.GetStageMetaData(StageName("unknown")); err == nil {
		t.Fatal("GetStageMetaData(unknown) = nil, want error")
	}
}

func TestStageManagerContainerDiagnostics(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer

	sm := newTestStageManager(t)
	sm.Log = slog.New(slog.NewJSONHandler(&logs, nil))
	sm.DeployConfig.Name = "app"
	sm.DeployConfig.Context = "remote"
	sent := make(chan notification.Metadata, 1)
	sm.Notifier = recordingNotificationSender{metadata: sent}
	failure := &docker.ContainerStartError{
		Cause: errors.New("database exited"),
		Diagnostics: []docker.ContainerDiagnostic{{
			Service: "database", Container: "app-db-1", State: "exited", ExitCode: new(137),
			OOMKilled: new(true), RestartCount: new(0), MemoryLimitBytes: 512 << 20,
		}},
	}
	observed := false
	sm.Metadata.DeploymentFailureObserver = func(stack, contextName string, err error) {
		observed = stack == "app" && contextName == "remote" && errors.Is(err, failure)
	}

	err := sm.NotifyFailure(fmt.Errorf("deploy: %w", failure))
	if !observed || !errors.Is(err, failure.Cause) || !notification.WasNotified(err) {
		t.Fatalf("failure not tracked or wrapped: %v", err)
	}

	var record struct {
		Diagnostics []docker.ContainerDiagnostic `json:"container_diagnostics"`
	}
	if err := json.Unmarshal(logs.Bytes(), &record); err != nil || len(record.Diagnostics) != 1 ||
		record.Diagnostics[0].OOMKilled == nil || !*record.Diagnostics[0].OOMKilled {
		t.Fatalf("missing structured diagnostics: %s", logs.String())
	}

	select {
	case metadata := <-sent:
		message := metadata.FailureDetails
		for _, field := range []string{"Container: app-db-1", "Exit code: 137", "insufficient memory", "Restart count: 0", "Memory limit: 512 MiB"} {
			if !strings.Contains(message, field) {
				t.Fatalf("missing %q in %q", field, message)
			}
		}
	case <-time.After(time.Second):
		t.Fatal("missing failure notification")
	}
}

func TestStageManagerNotifyFailureIncludesTarget(t *testing.T) {
	t.Parallel()

	sm := newTestStageManager(t)
	sm.Repository.Revision = "abc123"
	sm.DeployConfig.Name = "app"
	sm.DeployConfig.Context = "remote-vm"
	sm.DeployConfig.Reference = "main"
	sm.DeployConfig.Internal.ConfigTarget = "prod-vm"

	sent := make(chan notification.Metadata, 1)
	sm.Notifier = recordingNotificationSender{metadata: sent}

	boom := errors.New("boom")

	returned := sm.NotifyFailure(boom)

	var got notification.Metadata
	select {
	case got = <-sent:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for failure notification")
	}

	if got.Target != "prod-vm" {
		t.Fatalf("expected target prod-vm, got %q", got.Target)
	}

	if !notification.WasNotified(returned) {
		t.Error("a sent notification must mark the error as reported")
	}

	if !errors.Is(returned, boom) {
		t.Error("marking must keep the original error unwrappable")
	}
}

func TestStageOrders(t *testing.T) {
	t.Parallel()

	sm := newTestStageManager(t)

	deployOrder := sm.GetDeployStageOrder(nil)
	if want := []StageName{StageInit, StagePreDeploy, StageDeploy, StagePostDeploy, StageCleanup}; !slices.Equal(deployOrder.Order, want) {
		t.Fatalf("GetDeployStageOrder() order = %v, want %v", deployOrder.Order, want)
	}

	for _, stageName := range deployOrder.Order {
		if deployOrder.Funcs[stageName] == nil {
			t.Fatalf("GetDeployStageOrder() missing function for %q", stageName)
		}
	}

	destroyOrder := sm.GetDestroyStageOrder()
	if want := []StageName{StageInit, StageDestroy, StagePostDestroy, StageCleanup}; !slices.Equal(destroyOrder.Order, want) {
		t.Fatalf("GetDestroyStageOrder() order = %v, want %v", destroyOrder.Order, want)
	}

	for _, stageName := range destroyOrder.Order {
		if destroyOrder.Funcs[stageName] == nil {
			t.Fatalf("GetDestroyStageOrder() missing function for %q", stageName)
		}
	}
}
