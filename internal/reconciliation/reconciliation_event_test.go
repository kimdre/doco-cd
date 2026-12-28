package reconciliation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/docker/cli/cli/command"
	"github.com/moby/moby/api/types/events"
	swarmTypes "github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/common/types/duration"

	"github.com/kimdre/doco-cd/internal/common/types/set"
	deployConfig "github.com/kimdre/doco-cd/internal/config/deploy"

	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/docker/swarm"
	"github.com/kimdre/doco-cd/internal/notification"
)

type swarmEventNameClient struct {
	client.APIClient
	name string
	err  error
}

func (c swarmEventNameClient) ServiceInspect(context.Context, string, client.ServiceInspectOptions) (client.ServiceInspectResult, error) {
	return client.ServiceInspectResult{Service: swarmTypes.Service{Spec: swarmTypes.ServiceSpec{Name: c.name}}}, c.err
}

type swarmEventNameCLI struct {
	command.Cli
	client client.APIClient
}

func (c swarmEventNameCLI) Client() client.APIClient { return c.client }

func TestSwarmEventServiceName(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		attributes map[string]string
		inspect    swarmEventNameClient
		want       string
		wantErr    bool
	}{
		{name: "name attribute", attributes: map[string]string{"name": "stack_api"}, want: "stack_api"},
		{name: "swarm service attribute", attributes: map[string]string{"com.docker.swarm.service.name": "stack_api"}, want: "stack_api"},
		{name: "service attribute", attributes: map[string]string{"service": "stack_api"}, want: "stack_api"},
		{name: "inspect fallback", inspect: swarmEventNameClient{name: "stack_api"}, want: "stack_api"},
		{name: "deleted service", inspect: swarmEventNameClient{err: errors.New("not found")}, want: "unavailable", wantErr: true},
		{name: "empty inspected name", want: "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			event := events.Message{Actor: events.Actor{ID: "full-service-id", Attributes: tc.attributes}}

			name, err := swarmEventServiceName(t.Context(), swarmEventNameCLI{client: tc.inspect}, event)
			if name != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("swarmEventServiceName() = %q, %v; want %q, error=%v", name, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestSwarmEventServiceLogIdentity(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		want string
	}{
		{name: "stack_api", want: "stack_api"},
		{name: "", want: "unavailable"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			t.Parallel()

			var output bytes.Buffer

			log := slog.New(slog.NewJSONHandler(&output, nil))
			withSwarmServiceIdentity(log, tc.name, "full-service-id").Info("reconciliation started")

			var record map[string]any
			if err := json.Unmarshal(output.Bytes(), &record); err != nil {
				t.Fatalf("decode log: %v", err)
			}

			if record["service"] != tc.want || record["service_id"] != "full-service-id" {
				t.Fatalf("reconciliation service identity = %v/%v", record["service"], record["service_id"])
			}
		})
	}
}

func TestGetDeployConfigGroupByEvent(t *testing.T) {
	t.Parallel()

	dc1 := deployConfig.New("stack-1", "main")
	dc1.Reconciliation.Enabled = true
	dc1.Reconciliation.Events = []string{"die", "destroy"}

	dc2 := deployConfig.New("stack-2", "main")
	dc2.Reconciliation.Enabled = true
	dc2.Reconciliation.Events = []string{"unhealthy"}

	dc3 := deployConfig.New("stack-3", "main")
	dc3.Reconciliation.Enabled = false
	dc3.Reconciliation.Events = []string{"die"}

	grouped := getDeployConfigGroupByEvent([]*deployConfig.Config{dc1, dc2, dc3})

	if len(grouped["die"]) != 1 || grouped["die"][0].Name != "stack-1" {
		t.Fatalf("expected die event to include only stack-1, got %#v", grouped["die"])
	}

	if len(grouped["destroy"]) != 1 || grouped["destroy"][0].Name != "stack-1" {
		t.Fatalf("expected destroy event to include only stack-1, got %#v", grouped["destroy"])
	}

	if len(grouped["unhealthy"]) != 1 || grouped["unhealthy"][0].Name != "stack-2" {
		t.Fatalf("expected unhealthy event to include only stack-2, got %#v", grouped["unhealthy"])
	}

	if _, ok := grouped["stop"]; ok {
		t.Fatalf("did not expect stop event group, got %#v", grouped["stop"])
	}
}

func TestNormalizeReconciliationEventAction(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		" DIE ":                    "die",
		"remove":                   "destroy",
		" delete ":                 "destroy",
		" UPDATE ":                 "update",
		"health_status: unhealthy": "unhealthy",
		"health_status: healthy":   "health_status: healthy",
	}

	for input, want := range tests {
		got := normalizeReconciliationEventAction(input)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("expected normalized action %q for input %q, got %q", want, input, got)
		}
	}
}

func TestDockerEventFiltersForActions(t *testing.T) {
	t.Parallel()

	got := dockerEventFiltersForActions([]string{" die ", "destroy", "unhealthy", "health_status: unhealthy", "die", "delete"}, false)
	slices.Sort(got)

	want := []string{"destroy", "die", "health_status: unhealthy"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expected docker event filters %v, got %v", want, got)
	}
}

func TestDockerEventFiltersForActions_Swarm(t *testing.T) {
	t.Parallel()

	got := dockerEventFiltersForActions([]string{"destroy", "delete"}, true)
	slices.Sort(got)

	want := []string{"remove"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expected docker event filters %v, got %v", want, got)
	}
}

func TestDockerEventFiltersForActions_SwarmUpdate(t *testing.T) {
	t.Parallel()

	got := dockerEventFiltersForActions([]string{"update"}, true)
	slices.Sort(got)

	want := []string{"update"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expected docker event filters %v, got %v", want, got)
	}
}

func TestDockerEventsSinceValue(t *testing.T) {
	t.Parallel()

	if got := dockerEventsSinceValue(time.Time{}); got != "" {
		t.Fatalf("expected empty since value for zero cursor, got %q", got)
	}

	cursor := time.Unix(1735689600, 500).UTC()
	if got := dockerEventsSinceValue(cursor); got != "1735689600" {
		t.Fatalf("expected unix-seconds since value, got %q", got)
	}
}

func TestDockerEventTime(t *testing.T) {
	t.Parallel()

	t.Run("prefers time nano", func(t *testing.T) {
		t.Parallel()

		event := events.Message{Time: 100, TimeNano: 200_000_000_300}
		want := time.Unix(0, 200_000_000_300).UTC()

		if got := dockerEventTime(event); !got.Equal(want) {
			t.Fatalf("expected %s, got %s", want, got)
		}
	})

	t.Run("falls back to seconds", func(t *testing.T) {
		t.Parallel()

		event := events.Message{Time: 1710000000}
		want := time.Unix(1710000000, 0).UTC()

		if got := dockerEventTime(event); !got.Equal(want) {
			t.Fatalf("expected %s, got %s", want, got)
		}
	})

	t.Run("zero when event has no time", func(t *testing.T) {
		t.Parallel()

		if got := dockerEventTime(events.Message{}); !got.IsZero() {
			t.Fatalf("expected zero time, got %s", got)
		}
	})
}

func TestShouldFallbackToDeployOnRestartError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
		{
			name: "container marked for removal",
			err:  errors.New("Error response from daemon: Cannot restart container abc: container is marked for removal and cannot be started"),
			want: true,
		},
		{
			name: "missing container",
			err:  errors.New("Error response from daemon: No such container: abc"),
			want: true,
		},
		{
			name: "other restart error",
			err:  errors.New("Error response from daemon: cannot stop container"),
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := shouldFallbackToDeployOnRestartError(tc.err); got != tc.want {
				t.Fatalf("expected fallback=%t, got %t", tc.want, got)
			}
		})
	}
}

func TestIsRestartReconciliationAction(t *testing.T) {
	t.Parallel()

	tests := map[string]bool{
		"unhealthy": true,
		"oom":       true,
		"kill":      true,
		"stop":      true,
		"die":       false,
		"destroy":   false,
		"update":    false,
	}

	for action, want := range tests {
		t.Run(action, func(t *testing.T) {
			t.Parallel()

			got := isRestartReconciliationAction(action)
			if got != want {
				t.Fatalf("expected restart routing %t for action %q, got %t", want, action, got)
			}
		})
	}
}

func TestShouldIgnoreRestartReconciliationForScheduledJob(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		action string
		labels map[string]string
		want   bool
	}{
		{
			name:   "stop event for scheduled restart-mode job",
			action: "stop",
			labels: map[string]string{
				docker.DocoCDJobLabels.JobEnabled:  "true",
				docker.DocoCDJobLabels.JobSchedule: "@every 5m",
			},
			want: true,
		},
		{
			name:   "stop event for one-off job",
			action: "stop",
			labels: map[string]string{
				docker.DocoCDJobLabels.JobEnabled:       "true",
				docker.DocoCDJobLabels.JobSchedule:      "@every 5m",
				docker.DocoCDJobLabels.JobExecutionMode: string(docker.JobExecutionModeOneOff),
			},
			want: true,
		},
		{
			name:   "non-stop event for scheduled restart-mode job",
			action: "unhealthy",
			labels: map[string]string{
				docker.DocoCDJobLabels.JobEnabled:  "true",
				docker.DocoCDJobLabels.JobSchedule: "@every 5m",
			},
			want: false,
		},
		{
			name:   "invalid job labels",
			action: "stop",
			labels: map[string]string{
				docker.DocoCDJobLabels.JobEnabled:  "true",
				docker.DocoCDJobLabels.JobSchedule: "not-a-schedule",
			},
			want: false,
		},
		{
			name:   "non-job container",
			action: "stop",
			labels: map[string]string{},
			want:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := shouldIgnoreRestartReconciliationForScheduledJob(tt.action, tt.labels)
			if got != tt.want {
				t.Fatalf("shouldIgnoreRestartReconciliationForScheduledJob() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestShouldIgnoreOneShotCompletionReconciliation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		action   string
		labels   map[string]string
		expected bool
	}{
		{
			name:   "successful one-shot exit",
			action: "die",
			labels: map[string]string{
				docker.DocoCDLabels.Deployment.OneShot: "true",
				"exitCode":                             "0",
			},
			expected: true,
		},
		{
			name:   "failed one-shot exit",
			action: "die",
			labels: map[string]string{
				docker.DocoCDLabels.Deployment.OneShot: "true",
				"exitCode":                             "1",
			},
			expected: false,
		},
		{
			name:   "ordinary successful exit",
			action: "die",
			labels: map[string]string{
				"exitCode": "0",
			},
			expected: false,
		},
		{
			name:   "unrelated one-shot event",
			action: "unhealthy",
			labels: map[string]string{
				docker.DocoCDLabels.Deployment.OneShot: "true",
				"exitCode":                             "0",
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			actual := shouldIgnoreOneShotCompletionReconciliation(tt.action, tt.labels)
			if actual != tt.expected {
				t.Fatalf("shouldIgnoreOneShotCompletionReconciliation() = %v, want %v", actual, tt.expected)
			}
		})
	}
}

func TestIsRestartFollowupAction(t *testing.T) {
	t.Parallel()

	tests := map[string]bool{
		"die":       true,
		"stop":      true,
		"kill":      true,
		"unhealthy": false,
		"oom":       false,
		"destroy":   false,
	}

	for action, want := range tests {
		t.Run(action, func(t *testing.T) {
			t.Parallel()

			got := isRestartFollowupAction(action)
			if got != want {
				t.Fatalf("expected follow-up suppression %t for action %q, got %t", want, action, got)
			}
		})
	}
}

func TestRestartFollowupSuppressionWindow(t *testing.T) {
	t.Parallel()

	if got := restartFollowupSuppressionWindow(30); got != 40*time.Second {
		t.Fatalf("expected suppression window 40s, got %s", got)
	}

	if got := restartFollowupSuppressionWindow(0); got != 10*time.Second {
		t.Fatalf("expected suppression window 10s, got %s", got)
	}
}

func TestEvaluateUnhealthyRestartLimit(t *testing.T) {
	t.Parallel()

	now := time.Now()
	window := 10 * time.Second

	t.Run("allow when below limit", func(t *testing.T) {
		t.Parallel()

		history := []time.Time{now.Add(-9 * time.Second), now.Add(-3 * time.Second)}

		suppressed, updated := evaluateUnhealthyRestartLimit(history, now, 3, window)
		if suppressed {
			t.Fatal("expected restart to be allowed")
		}

		if len(updated) != 3 {
			t.Fatalf("expected history size 3, got %d", len(updated))
		}
	})

	t.Run("suppress when limit reached in window", func(t *testing.T) {
		t.Parallel()

		history := []time.Time{now.Add(-9 * time.Second), now.Add(-3 * time.Second), now.Add(-1 * time.Second)}

		suppressed, updated := evaluateUnhealthyRestartLimit(history, now, 3, window)
		if !suppressed {
			t.Fatal("expected restart to be suppressed")
		}

		if len(updated) != 3 {
			t.Fatalf("expected history size 3, got %d", len(updated))
		}
	})

	t.Run("prunes entries outside window", func(t *testing.T) {
		t.Parallel()

		history := []time.Time{now.Add(-25 * time.Second), now.Add(-15 * time.Second), now.Add(-1 * time.Second)}

		suppressed, updated := evaluateUnhealthyRestartLimit(history, now, 3, window)
		if suppressed {
			t.Fatal("expected restart to be allowed after old entries are pruned")
		}

		if len(updated) != 2 {
			t.Fatalf("expected history size 2 after prune+append, got %d", len(updated))
		}
	})
}

func TestCloneDeployConfigsWithForcedRecreate(t *testing.T) {
	t.Parallel()

	dc1 := deployConfig.New("stack-a", "main")
	dc1.ForceRecreate = false
	dc1.Internal.Environment = map[string]string{"VALUE": "before"}
	dc1.Reconciliation.Events = []string{"die"}
	dc2 := deployConfig.New("stack-b", "main")
	dc2.ForceRecreate = false
	explicit := deployConfig.New("stack-c", "main")
	explicit.ForceRecreate = true

	cloned := cloneDeployConfigsWithForcedRecreate([]*deployConfig.Config{dc1, dc2, explicit})

	if len(cloned) != 3 {
		t.Fatalf("expected 3 cloned deploy configs, got %d", len(cloned))
	}

	wantExplicit := []bool{false, false, true}

	for i, dc := range cloned {
		if dc == nil {
			t.Fatalf("expected cloned deploy config at index %d to be non-nil", i)
		}

		if !dc.ForceRecreate {
			t.Fatalf("expected ForceRecreate to be true for cloned config at index %d", i)
		}

		if got := dc.ExplicitForceRecreate(); got != wantExplicit[i] {
			t.Fatalf("ExplicitForceRecreate() for cloned config at index %d = %v, want %v", i, got, wantExplicit[i])
		}
	}

	if dc1.ForceRecreate || dc2.ForceRecreate || dc1.Internal.ForceRecreateByReconciliation || dc2.Internal.ForceRecreateByReconciliation {
		t.Fatal("expected source deploy configs to remain unmodified")
	}

	if !explicit.ExplicitForceRecreate() {
		t.Fatal("expected explicit force_recreate of the source deploy config to remain set")
	}

	recloned := cloneDeployConfigsWithForcedRecreate(cloned)
	for i, dc := range recloned {
		if got := dc.ExplicitForceRecreate(); got != wantExplicit[i] {
			t.Fatalf("ExplicitForceRecreate() for re-cloned config at index %d = %v, want %v", i, got, wantExplicit[i])
		}
	}

	cloned[0].Internal.Environment["VALUE"] = "after"

	cloned[0].Reconciliation.Events[0] = "stop"
	if dc1.Internal.Environment["VALUE"] != "before" || dc1.Reconciliation.Events[0] != "die" {
		t.Fatal("reconciliation mutated the retained deployed snapshot")
	}
}

func TestStackDeploymentInProgressTracking(t *testing.T) {
	t.Parallel()

	r := newTestManager(t)
	repo := "github.com/example/repo"
	stack := "stack-a"
	context := ""

	if r.deployments.isInProgress(repo, context, stack) {
		t.Fatal("expected stack deployment to be initially not in progress")
	}

	r.deployments.start(repo, context, stack)

	if !r.deployments.isInProgress(repo, context, stack) {
		t.Fatal("expected stack deployment to be marked in progress")
	}

	// A same-named stack in a different context must be tracked independently.
	if r.deployments.isInProgress(repo, "other-context", stack) {
		t.Fatal("expected same-named stack in a different context to be unaffected")
	}

	// Reference counting should keep stack marked as in-progress until all marks are cleared.
	r.deployments.start(repo, context, stack)
	r.deployments.finish(repo, context, stack)

	if !r.deployments.isInProgress(repo, context, stack) {
		t.Fatal("expected stack deployment to remain in progress after one of two marks is cleared")
	}

	r.deployments.finish(repo, context, stack)

	if r.deployments.isInProgress(repo, context, stack) {
		t.Fatal("expected stack deployment to be cleared after all marks are removed")
	}
}

func TestRestartOptionsFromDeployConfig(t *testing.T) {
	t.Parallel()

	t.Run("from deploy config takes priority", func(t *testing.T) {
		t.Parallel()

		dc := deployConfig.New("stack-a", "main")
		dc.Reconciliation.RestartTimeout = duration.Duration(30 * time.Second)
		dc.Reconciliation.RestartSignal = "SIGQUIT"

		opts := restartOptionsFromDeployConfig(dc)
		if opts.Timeout == nil || *opts.Timeout != 30 {
			t.Fatalf("expected restart timeout 30, got %+v", opts.Timeout)
		}

		if opts.Signal != "SIGQUIT" {
			t.Fatalf("expected restart signal SIGQUIT from deploy config, got %q", opts.Signal)
		}
	})
}

func TestRestartNotificationMetadata(t *testing.T) {
	t.Parallel()

	dc := &deployConfig.Config{Context: "remote-vm"}
	dc.Internal.ConfigTarget = "prod-vm"

	metadata := restartNotificationMetadata(notification.Metadata{
		Repository: "owner/repo",
		Stack:      "stack-a",
		JobID:      "job-1",
	}, dc, "unhealthy", "container", "1234567890abcdef", "stack-a-web-1", "trace-1")

	if metadata.Repository != "owner/repo" || metadata.Stack != "stack-a" || metadata.JobID != "job-1" {
		t.Fatalf("expected base metadata to be preserved, got %#v", metadata)
	}

	if metadata.Context != "remote-vm" {
		t.Fatalf("expected context remote-vm from deploy config, got %q", metadata.Context)
	}

	if metadata.Target != "prod-vm" {
		t.Fatalf("expected target prod-vm from deploy config, got %q", metadata.Target)
	}

	if metadata.ReconciliationEvent != "unhealthy" {
		t.Fatalf("expected reconciliation event unhealthy, got %q", metadata.ReconciliationEvent)
	}

	if metadata.TraceID != "trace-1" {
		t.Fatalf("expected trace id trace-1, got %q", metadata.TraceID)
	}

	if metadata.AffectedActorKind != "container" {
		t.Fatalf("expected actor kind container, got %q", metadata.AffectedActorKind)
	}

	if metadata.AffectedActorID != "1234567890ab" {
		t.Fatalf("expected short actor id 1234567890ab, got %q", metadata.AffectedActorID)
	}

	if metadata.AffectedActorName != "stack-a-web-1" {
		t.Fatalf("expected actor name stack-a-web-1, got %q", metadata.AffectedActorName)
	}
}

func TestRestartNotificationActorKindTitle(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"container": "Container",
		"service":   "Service",
		"":          "",
	}

	for input, want := range tests {
		if got := restartNotificationActorKindTitle(input); got != want {
			t.Fatalf("expected title %q for %q, got %q", want, input, got)
		}
	}
}

func TestSelectRestartDeployConfig(t *testing.T) {
	t.Parallel()

	if got := selectRestartDeployConfig(nil, nil); got != nil {
		t.Fatalf("expected nil for empty deploy config list, got %#v", got)
	}

	dc1 := deployConfig.New("stack-a", "main")
	dc1.Internal.Hash = "hash-a"
	dc2 := deployConfig.New("stack-b", "main")
	dc2.Internal.Hash = "hash-b"

	got := selectRestartDeployConfig([]*deployConfig.Config{nil, dc1, dc2}, nil)
	if got != dc1 {
		t.Fatalf("expected first non-nil deploy config to be selected")
	}

	got = selectRestartDeployConfig([]*deployConfig.Config{dc1, dc2}, map[string]string{
		docker.DocoCDLabels.Deployment.ConfigHash: "hash-b",
	})
	if got != dc2 {
		t.Fatalf("expected config hash match to be selected")
	}
}

func TestShouldSuppressRestartFollowupEvent(t *testing.T) {
	t.Parallel()

	containerID := "container-1"
	j := &job{
		restartSuppressUntil: map[string]time.Time{
			containerID: time.Now().Add(5 * time.Second),
		},
	}

	event := events.Message{Actor: events.Actor{ID: containerID}}

	if suppress, remaining := j.shouldSuppressRestartFollowupEvent("die", event); !suppress {
		t.Fatal("expected die follow-up event to be suppressed")
	} else if remaining <= 0 {
		t.Fatalf("expected positive remaining suppression duration, got %s", remaining)
	}

	if _, ok := j.restartSuppressUntil[containerID]; !ok {
		t.Fatal("expected suppression marker to remain active during suppression window")
	}
}

func TestShouldSuppressRestartFollowupEvent_MultipleFollowupEvents(t *testing.T) {
	t.Parallel()

	containerID := "container-1"
	j := &job{
		restartSuppressUntil: map[string]time.Time{
			containerID: time.Now().Add(5 * time.Second),
		},
	}

	event := events.Message{Actor: events.Actor{ID: containerID}}

	for _, action := range []string{"stop", "die", "kill"} {
		if suppress, remaining := j.shouldSuppressRestartFollowupEvent(action, event); !suppress {
			t.Fatalf("expected %q follow-up event to be suppressed", action)
		} else if remaining <= 0 {
			t.Fatalf("expected positive remaining suppression duration for %q, got %s", action, remaining)
		}
	}

	if _, ok := j.restartSuppressUntil[containerID]; !ok {
		t.Fatal("expected suppression marker to remain until the suppression window expires")
	}
}

func TestShouldSuppressRestartFollowupEvent_Expired(t *testing.T) {
	t.Parallel()

	containerID := "container-1"
	j := &job{
		restartSuppressUntil: map[string]time.Time{
			containerID: time.Now().Add(-1 * time.Second),
		},
	}

	event := events.Message{Actor: events.Actor{ID: containerID}}

	if suppress, remaining := j.shouldSuppressRestartFollowupEvent("die", event); suppress {
		t.Fatal("expected expired suppression marker to be ignored")
	} else if remaining != 0 {
		t.Fatalf("expected zero remaining duration for expired marker, got %s", remaining)
	}

	if _, ok := j.restartSuppressUntil[containerID]; ok {
		t.Fatal("expected expired suppression marker to be cleaned up")
	}
}

func TestShouldSuppressRestartFollowupEvent_NonFollowupAction(t *testing.T) {
	t.Parallel()

	containerID := "container-1"
	j := &job{
		restartSuppressUntil: map[string]time.Time{
			containerID: time.Now().Add(5 * time.Second),
		},
	}

	event := events.Message{Actor: events.Actor{ID: containerID}}

	if suppress, remaining := j.shouldSuppressRestartFollowupEvent("destroy", event); suppress {
		t.Fatal("expected non-follow-up action not to be suppressed")
	} else if remaining != 0 {
		t.Fatalf("expected zero remaining duration for non-follow-up action, got %s", remaining)
	}

	if _, ok := j.restartSuppressUntil[containerID]; !ok {
		t.Fatal("expected suppression marker to remain for unrelated actions")
	}
}

func TestStackNameFromEvent(t *testing.T) {
	t.Parallel()

	candidates := []*deployConfig.Config{
		deployConfig.New("stack-a", "main"),
		deployConfig.New("stack-b", "main"),
		deployConfig.New("stack-a-db", "main"),
	}

	tests := []struct {
		name  string
		event events.Message
		want  string
	}{
		{
			name: "deployment label with the prefix of another stack",
			event: events.Message{Actor: events.Actor{
				Attributes: map[string]string{docker.DocoCDLabels.Deployment.Name: "stack-a-db", "name": "stack-a-db-web-1"},
			}},
			want: "stack-a-db",
		},
		{
			name: "deployment label of an unknown stack with a known prefix",
			event: events.Message{Actor: events.Actor{
				Attributes: map[string]string{docker.DocoCDLabels.Deployment.Name: "stack-a-cache", "name": "stack-a-cache-web-1"},
			}},
			want: "",
		},
		{
			name: "swarm service of an unknown stack with a known prefix",
			event: events.Message{Type: events.ServiceEventType, Actor: events.Actor{
				Attributes: map[string]string{"name": "stack-a-cache_web"},
			}},
			want: "",
		},
		{
			name: "service name with the prefix of another stack",
			event: events.Message{Actor: events.Actor{
				Attributes: map[string]string{"name": "stack-a-db_web"},
			}},
			want: "stack-a-db",
		},
		{
			name: "deployment label",
			event: events.Message{Actor: events.Actor{
				Attributes: map[string]string{docker.DocoCDLabels.Deployment.Name: "stack-a"},
			}},
			want: "stack-a",
		},
		{
			name: "stack namespace label",
			event: events.Message{Actor: events.Actor{
				Attributes: map[string]string{swarm.StackNamespaceLabel: "stack-b"},
			}},
			want: "stack-b",
		},
		{
			name: "stack namespace label not in candidates",
			event: events.Message{Actor: events.Actor{
				Attributes: map[string]string{swarm.StackNamespaceLabel: "other-stack"},
			}},
			want: "",
		},
		{
			name: "service name fallback",
			event: events.Message{Actor: events.Actor{
				Attributes: map[string]string{"name": "stack-a_web"},
			}},
			want: "stack-a",
		},
		{
			name: "swarm service name attribute",
			event: events.Message{Actor: events.Actor{
				Attributes: map[string]string{"com.docker.swarm.service.name": "stack-b_api"},
			}},
			want: "stack-b",
		},
		{
			name: "swarm task name attribute",
			event: events.Message{Actor: events.Actor{
				Attributes: map[string]string{"com.docker.swarm.task.name": "stack-a_web.1.abc123"},
			}},
			want: "stack-a",
		},
		{
			name: "service attr fallback",
			event: events.Message{Actor: events.Actor{
				Attributes: map[string]string{"service": "stack-b_api"},
			}},
			want: "stack-b",
		},
		{
			name: "unknown service",
			event: events.Message{Actor: events.Actor{
				Attributes: map[string]string{"name": "other_web"},
			}},
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := stackNameFromEvent(tc.event, candidates)
			if got != tc.want {
				t.Fatalf("expected stack name %q, got %q", tc.want, got)
			}
		})
	}
}

func TestDeployConfigsByName(t *testing.T) {
	t.Parallel()

	dc1 := deployConfig.New("stack-a", "main")
	dc2 := deployConfig.New("stack-b", "main")
	dc3 := deployConfig.New("stack-a", "main")

	got := deployConfigsByName([]*deployConfig.Config{dc1, dc2, dc3}, "stack-a")

	if len(got) != 2 {
		t.Fatalf("expected 2 deploy configs, got %d", len(got))
	}

	if got[0].Name != "stack-a" || got[1].Name != "stack-a" {
		t.Fatalf("expected only stack-a deploy configs, got %#v", got)
	}
}

// TestFilterConfigsByContext_SameNameDifferentContexts ensures that stacks sharing a name across
// different Docker contexts are only matched within their own context, since duplicate stack names
// are now permitted as long as they target different Docker contexts.
func TestFilterConfigsByContext_SameNameDifferentContexts(t *testing.T) {
	t.Parallel()

	dcDefault := deployConfig.New("telegraf", "main")
	dcDocker01 := deployConfig.New("telegraf", "main")
	dcDocker01.Context = "docker01"
	dcDocker02 := deployConfig.New("telegraf", "main")
	dcDocker02.Context = "docker02"

	all := []*deployConfig.Config{dcDefault, dcDocker01, dcDocker02}

	got := filterConfigsByContext(all, "docker01")
	if len(got) != 1 || got[0] != dcDocker01 {
		t.Fatalf("expected only the docker01 config, got %#v", got)
	}

	got = filterConfigsByContext(all, "")
	if len(got) != 1 || got[0] != dcDefault {
		t.Fatalf("expected only the default context config, got %#v", got)
	}
}

func TestUniqueRedeployDCsFromGroupByEvent(t *testing.T) {
	t.Parallel()

	dcDie := deployConfig.New("stack-die", "main")
	dcDestroy := deployConfig.New("stack-destroy", "main")
	dcBoth := deployConfig.New("stack-both", "main")       // registered under two redeploy events
	dcRestart := deployConfig.New("stack-restart", "main") // only restart events → must be excluded
	dcDifferentContext := deployConfig.New("stack-die", "main")
	dcDifferentContext.Context = "remote"

	grouped := map[string][]*deployConfig.Config{
		"die":       {dcDie, dcBoth, dcDifferentContext},
		"destroy":   {dcDestroy, dcBoth}, // dcBoth appears again and must be deduplicated
		"unhealthy": {dcRestart},         // restart-oriented and must be excluded
		"stop":      {dcRestart},         // restart-oriented and must be excluded
	}

	got := uniqueRedeployDCsFromGroupByEvent(grouped)

	// Build a name set for order-independent assertion.
	names := set.New[string]()
	for _, dc := range got {
		names.Add(dc.Name)
	}

	if len(got) != 4 {
		t.Fatalf("expected 4 unique redeploy configs, got %d: %v", len(got), names)
	}

	for _, wantName := range []string{"stack-die", "stack-destroy", "stack-both"} {
		if !names.Contains(wantName) {
			t.Errorf("expected %q to be included, got %v", wantName, names)
		}
	}

	if names.Contains("stack-restart") {
		t.Error("expected stack-restart to be excluded (only restart-oriented events)")
	}

	var stackDieContexts []string

	for _, dc := range got {
		if dc.Name == "stack-die" {
			stackDieContexts = append(stackDieContexts, dc.Context)
		}
	}

	if !slices.Contains(stackDieContexts, "") || !slices.Contains(stackDieContexts, "remote") {
		t.Fatalf("expected stack-die in default and remote contexts, got %v", stackDieContexts)
	}
}

func TestUniqueRedeployDCsFromGroupByEvent_EmptyWhenOnlyRestartEvents(t *testing.T) {
	t.Parallel()

	dc := deployConfig.New("stack-a", "main")

	grouped := map[string][]*deployConfig.Config{
		"unhealthy": {dc},
		"oom":       {dc},
		"kill":      {dc},
		"stop":      {dc},
	}

	got := uniqueRedeployDCsFromGroupByEvent(grouped)
	if len(got) != 0 {
		t.Fatalf("expected empty result for all-restart events, got %d configs", len(got))
	}
}

func TestUniqueRedeployDCsFromGroupByEvent_EmptyInput(t *testing.T) {
	t.Parallel()

	got := uniqueRedeployDCsFromGroupByEvent(map[string][]*deployConfig.Config{})
	if len(got) != 0 {
		t.Fatalf("expected empty result for empty input, got %d", len(got))
	}
}
