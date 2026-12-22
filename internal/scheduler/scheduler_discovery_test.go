package scheduler

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	swarmTypes "github.com/moby/moby/api/types/swarm"

	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/docker/swarm"
)

func TestSchedulerInstanceDiscovery(t *testing.T) {
	t.Parallel()

	for _, mode := range []scheduledJobMode{scheduledJobModeContainer, scheduledJobModeSwarm} {
		for _, tc := range []struct {
			instance, owner string
			want            bool
		}{
			{"", "", true},
			{"", "production", false},
			{"production", "", false},
			{"production", " production ", true},
			{"production", "Production", false},
		} {
			t.Run(string(mode)+"/"+tc.instance+"/"+tc.owner, func(t *testing.T) {
				t.Parallel()

				labels := map[string]string{
					docker.DocoCDJobLabels.JobEnabled:  "true",
					docker.DocoCDJobLabels.JobSchedule: "@every 2h",
				}
				if tc.owner != "" {
					labels[docker.DocoCDJobLabels.JobInstance] = tc.owner
				}

				worker, _ := newRunTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")

					var result any

					switch {
					case strings.HasSuffix(r.URL.Path, "/containers/json"):
						result = []container.Summary{{ID: "source", Names: []string{"/backup"}, Labels: labels}}
					case strings.HasSuffix(r.URL.Path, "/services"):
						service := swarmTypes.Service{ID: "source"}
						service.Spec.Name = "backup"
						service.Spec.TaskTemplate.ContainerSpec = &swarmTypes.ContainerSpec{Labels: labels}
						result = []swarmTypes.Service{service}
					default:
						t.Errorf("unexpected Docker request: %s %s", r.Method, r.URL)
						w.WriteHeader(http.StatusNotFound)

						return
					}

					if err := json.NewEncoder(w).Encode(result); err != nil {
						t.Error(err)
					}
				})
				worker.mode = mode
				worker.composeOptions.ComposeLoad.SchedulerInstanceID = tc.instance

				var logs bytes.Buffer

				worker.log = slog.New(slog.NewTextHandler(&logs, nil))

				_, scheduled := worker.refreshJobs(t.Context(), time.Now())
				if scheduled != tc.want {
					t.Fatalf("scheduled = %v, want %v", scheduled, tc.want)
				}

				jobs, err := worker.listJobs(t.Context(), "")
				if err != nil || (len(jobs) == 1) != tc.want {
					t.Fatalf("listed jobs = %v, err = %v", jobs, err)
				}

				if !tc.want {
					_, err := worker.triggerNow(t.Context(), "", "backup", "")
					if !errors.Is(err, ErrScheduledJobNotFound) {
						t.Fatalf("manual trigger: got %v, want job not found", err)
					}

					worker.refreshJobs(t.Context(), time.Now())

					wantWarnings := 0
					if tc.instance != "" && tc.owner == "" {
						wantWarnings = 1
					}

					if strings.Count(logs.String(), "level=WARN") != wantWarnings {
						t.Fatalf("want %d startup warnings, got logs: %s", wantWarnings, logs.String())
					}
				}
			})
		}
	}
}

func TestSwarmInstanceMigrationKeepsActiveRun(t *testing.T) {
	t.Parallel()

	source := func(id, owner string) swarmTypes.Service {
		svc := swarmTypes.Service{ID: id}
		svc.Spec.Name = id
		svc.Spec.TaskTemplate.ContainerSpec = &swarmTypes.ContainerSpec{Labels: map[string]string{
			docker.DocoCDJobLabels.JobEnabled:  "true",
			docker.DocoCDJobLabels.JobSchedule: "@hourly",
			docker.DocoCDJobLabels.JobInstance: owner,
		}}

		return svc
	}
	run := func(id string) swarmTypes.Service {
		svc := source(id+"-doco-job-run", "")
		labels := svc.Spec.TaskTemplate.ContainerSpec.Labels
		delete(labels, docker.DocoCDJobLabels.JobInstance)
		labels[docker.DocoCDJobLabels.JobEphemeral] = "true"
		labels[docker.DocoCDJobLabels.JobSourceServiceID] = id

		return svc
	}

	worker, _ := newRunTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.HasSuffix(r.URL.Path, "/services"):
			if err := json.NewEncoder(w).Encode([]swarmTypes.Service{
				run("backup"), source("backup", "primary"), source("other", "secondary"), run("other"),
			}); err != nil {
				t.Error(err)
			}
		case strings.HasSuffix(r.URL.Path, "/tasks") && strings.Contains(r.URL.Query().Get("filters"), "backup-doco-job-run"):
			_, _ = w.Write([]byte(`[{"Status":{"State":"running"}}]`))
		default:
			t.Errorf("unexpected Docker request: %s", r.URL)
			w.WriteHeader(http.StatusForbidden)
		}
	})
	worker.mode = scheduledJobModeSwarm
	worker.composeOptions.ComposeLoad.SchedulerInstanceID = "primary"

	jobs, err := worker.discoverJobs(t.Context(), false)
	if err != nil || len(jobs) != 1 || jobs[0].name != "backup" || !jobs[0].running {
		t.Fatalf("expected only the active backup job, got %#v, err = %v", jobs, err)
	}
}

func TestDiscoverJobs_IgnoresHookContainers(t *testing.T) {
	t.Parallel()

	sourceLabels := map[string]string{
		api.ProjectLabel:                        "stack",
		api.ServiceLabel:                        "backup",
		api.HookLabel:                           "",
		docker.DocoCDJobLabels.JobEnabled:       "true",
		docker.DocoCDJobLabels.JobSchedule:      "@every 24h",
		docker.DocoCDJobLabels.JobExecutionMode: "one_off",
	}
	source := container.Summary{
		ID:     "source",
		Names:  []string{"/stack-backup-1"},
		State:  container.StateCreated,
		Labels: sourceLabels,
	}

	for _, state := range []container.ContainerState{container.StateCreated, container.StateRunning, container.StateExited} {
		for _, ephemeral := range []bool{false, true} {
			hookLabels := maps.Clone(sourceLabels)

			hookLabels[api.HookLabel] = "pre_start"
			if ephemeral {
				hookLabels[docker.DocoCDJobLabels.JobEphemeral] = "true"
			}

			hook := container.Summary{
				ID:     "hook",
				Names:  []string{"/stack-backup-pre_start-0"},
				State:  state,
				Labels: hookLabels,
			}

			for _, tt := range []struct {
				name       string
				containers []container.Summary
				wantCount  int
			}{
				{name: "hook first", containers: []container.Summary{hook, source}, wantCount: 1},
				{name: "source first", containers: []container.Summary{source, hook}, wantCount: 1},
				{name: "hook only", containers: []container.Summary{hook}},
			} {
				t.Run(string(state)+"/ephemeral="+strconv.FormatBool(ephemeral)+"/"+tt.name, func(t *testing.T) {
					t.Parallel()

					worker, _ := newRunTestWorker(t, func(w http.ResponseWriter, r *http.Request) {
						if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/containers/json") {
							t.Errorf("unexpected Docker request: %s %s", r.Method, r.URL)
							w.WriteHeader(http.StatusNotFound)

							return
						}

						w.Header().Set("Content-Type", "application/json")

						if err := json.NewEncoder(w).Encode(tt.containers); err != nil {
							t.Errorf("encode containers: %v", err)
						}
					})

					jobs, err := worker.discoverJobs(t.Context(), false)
					if err != nil {
						t.Fatalf("discover scheduled jobs: %v", err)
					}

					if len(jobs) != tt.wantCount {
						t.Fatalf("discovered jobs = %#v, want %d real jobs", jobs, tt.wantCount)
					}

					if tt.wantCount == 1 {
						job := jobs[0]
						if job.id != source.ID || job.name != "stack-backup-1" ||
							job.containerState != "created" || job.running ||
							!maps.Equal(job.labels, sourceLabels) {
							t.Fatalf("hook changed the discovered source job: %#v", job)
						}
					}
				})
			}
		}
	}
}

func TestGetJobStackName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		labels map[string]string
		want   string
	}{
		{
			name: "deployment label has priority",
			labels: map[string]string{
				docker.DocoCDLabels.Deployment.Name: "doco-stack",
				api.ProjectLabel:                    "compose-project",
				swarm.StackNamespaceLabel:           "swarm-stack",
			},
			want: "doco-stack",
		},
		{
			name: "swarm namespace fallback",
			labels: map[string]string{
				swarm.StackNamespaceLabel: "swarm-stack",
			},
			want: "swarm-stack",
		},
		{
			name: "compose project fallback",
			labels: map[string]string{
				api.ProjectLabel: "compose-project",
			},
			want: "compose-project",
		},
		{
			name:   "missing labels",
			labels: map[string]string{},
			want:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := getJobStackName(scheduledJob{labels: tt.labels})
			if got != tt.want {
				t.Fatalf("getJobStackName() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGetJobDeploymentIdentity(t *testing.T) {
	t.Parallel()

	timestamp := "2026-05-12T12:30:00Z"
	id, at := getJobDeploymentIdentity(map[string]string{
		docker.DocoCDLabels.Deployment.Timestamp:   timestamp,
		docker.DocoCDLabels.Deployment.ComposeHash: "compose-sha",
		docker.DocoCDLabels.Deployment.CommitSHA:   "commit-sha",
	})

	if id != timestamp {
		t.Fatalf("getJobDeploymentIdentity() id=%q want=%q", id, timestamp)
	}

	wantAt := time.Date(2026, time.May, 12, 12, 30, 0, 0, time.UTC)
	if !at.Equal(wantAt) {
		t.Fatalf("getJobDeploymentIdentity() at=%s want=%s", at.Format(time.RFC3339), wantAt.Format(time.RFC3339))
	}
}

func TestShouldStopContainerForOneOffDeployRun(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		job  scheduledJob
		cfg  docker.JobScheduleConfig
		want bool
	}{
		{
			name: "container one_off",
			job:  scheduledJob{mode: scheduledJobModeContainer},
			cfg:  docker.JobScheduleConfig{ExecutionMode: docker.JobExecutionModeOneOff},
			want: true,
		},
		{
			name: "container restart",
			job:  scheduledJob{mode: scheduledJobModeContainer},
			cfg:  docker.JobScheduleConfig{ExecutionMode: docker.JobExecutionModeRestart},
			want: false,
		},
		{
			name: "swarm one_off",
			job:  scheduledJob{mode: scheduledJobModeSwarm},
			cfg:  docker.JobScheduleConfig{ExecutionMode: docker.JobExecutionModeOneOff},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := shouldStopContainerForOneOffDeployRun(tt.job, tt.cfg)
			if got != tt.want {
				t.Fatalf("shouldStopContainerForOneOffDeployRun()=%v want=%v", got, tt.want)
			}
		})
	}
}

func TestIsEphemeralScheduledContainer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		labels map[string]string
		want   bool
	}{
		{
			name: "missing label",
			labels: map[string]string{
				docker.DocoCDJobLabels.JobEnabled: "true",
			},
			want: false,
		},
		{
			name: "ephemeral true",
			labels: map[string]string{
				docker.DocoCDJobLabels.JobEphemeral: "true",
			},
			want: true,
		},
		{
			name: "ephemeral false",
			labels: map[string]string{
				docker.DocoCDJobLabels.JobEphemeral: "false",
			},
			want: false,
		},
		{
			name: "invalid boolean",
			labels: map[string]string{
				docker.DocoCDJobLabels.JobEphemeral: "not-bool",
			},
			want: false,
		},
		{
			name: "compose one-off label true",
			labels: map[string]string{
				api.OneoffLabel: "True",
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := isEphemeralScheduledContainer(tt.labels)
			if got != tt.want {
				t.Fatalf("isEphemeralScheduledContainer()=%v want=%v", got, tt.want)
			}
		})
	}
}

func TestIsActiveSwarmTask(t *testing.T) {
	t.Parallel()

	tests := []struct {
		state swarmTypes.TaskState
		want  bool
	}{
		{state: swarmTypes.TaskStateNew, want: true},
		{state: swarmTypes.TaskStatePending, want: true},
		{state: swarmTypes.TaskStateRunning, want: true},
		{state: swarmTypes.TaskStateComplete, want: false},
		{state: swarmTypes.TaskStateShutdown, want: false},
		{state: swarmTypes.TaskStateFailed, want: false},
		{state: swarmTypes.TaskStateRejected, want: false},
		{state: swarmTypes.TaskStateOrphaned, want: false},
		{state: swarmTypes.TaskStateRemove, want: false},
	}

	for _, tt := range tests {
		t.Run(string(tt.state), func(t *testing.T) {
			t.Parallel()

			if got := isActiveSwarmTask(swarmTypes.Task{Status: swarmTypes.TaskStatus{State: tt.state}}); got != tt.want {
				t.Fatalf("isActiveSwarmTask(%q) = %v, want %v", tt.state, got, tt.want)
			}
		})
	}
}

func TestContainerJobKey_EphemeralMatchesSource(t *testing.T) {
	t.Parallel()

	sourceLabels := map[string]string{
		api.ProjectLabel: "my-stack",
		api.ServiceLabel: "nas-backup",
	}

	// The ephemeral one_off clone copies the source labels and adds the ephemeral
	// marker, so it must resolve to the same key to be attributed to the source job.
	ephemeralLabels := map[string]string{
		api.ProjectLabel:                    "my-stack",
		api.ServiceLabel:                    "nas-backup",
		docker.DocoCDJobLabels.JobEphemeral: "true",
	}

	sourceKey := containerJobKey("source-id", sourceLabels)
	ephemeralKey := containerJobKey("ephemeral-id", ephemeralLabels)

	if sourceKey != ephemeralKey {
		t.Fatalf("containerJobKey() ephemeral=%q source=%q, want equal", ephemeralKey, sourceKey)
	}

	if want := "container:my-stack/nas-backup"; sourceKey != want {
		t.Fatalf("containerJobKey()=%q want=%q", sourceKey, want)
	}
}

func TestContainerJobKey_FallsBackToContainerID(t *testing.T) {
	t.Parallel()

	got := containerJobKey("abc123", map[string]string{api.ProjectLabel: "only-project"})
	if want := "container:abc123"; got != want {
		t.Fatalf("containerJobKey()=%q want=%q", got, want)
	}
}

func TestJobOwnIdentity(t *testing.T) {
	t.Parallel()

	t.Run("compose job uses compose project/service labels", func(t *testing.T) {
		t.Parallel()

		job := scheduledJob{
			mode: scheduledJobModeContainer,
			name: "irrelevant-container-name",
			labels: map[string]string{
				api.ProjectLabel: "myproject",
				api.ServiceLabel: "backup",
			},
		}

		project, service := jobOwnIdentity(job)
		if project != "myproject" || service != "backup" {
			t.Fatalf("jobOwnIdentity() = (%q, %q), want (\"myproject\", \"backup\")", project, service)
		}
	})

	t.Run("swarm job derives service from full service name", func(t *testing.T) {
		t.Parallel()

		job := scheduledJob{
			mode: scheduledJobModeSwarm,
			name: "mystack_backup",
			labels: map[string]string{
				swarm.StackNamespaceLabel: "mystack",
			},
		}

		project, service := jobOwnIdentity(job)
		if project != "mystack" || service != "backup" {
			t.Fatalf("jobOwnIdentity() = (%q, %q), want (\"mystack\", \"backup\")", project, service)
		}
	})
}

func TestValidateStopServicesSelfReference_SwarmIdentity(t *testing.T) {
	t.Parallel()

	// Regression test: swarm task labels never carry com.docker.compose.project
	// or com.docker.compose.service, so self-reference detection must use the
	// resolved stack name and the service name derived from the full swarm
	// service name (see jobOwnIdentity), not raw compose labels.
	job := scheduledJob{
		mode: scheduledJobModeSwarm,
		name: "mystack_backup",
		labels: map[string]string{
			swarm.StackNamespaceLabel:               "mystack",
			docker.DocoCDJobLabels.JobEnabled:       "true",
			docker.DocoCDJobLabels.JobSchedule:      "0 2 * * *",
			docker.DocoCDJobLabels.JobExecutionMode: "one_off",
			docker.DocoCDJobLabels.JobStopServices:  "backup",
		},
	}

	cfg, enabled, err := parseJobConfig(job)
	if err == nil {
		t.Fatalf("expected self-reference error for swarm job, got nil (enabled=%v cfg=%+v)", enabled, cfg)
	}

	if !strings.Contains(err.Error(), "cannot stop itself") {
		t.Fatalf("expected self-reference error, got: %v", err)
	}
}

func TestParseJobConfig_Timeout(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		mode          scheduledJobMode
		executionMode string
		wantErr       bool
		wantTimeout   time.Duration
	}{
		{name: "container restart mode", mode: scheduledJobModeContainer, executionMode: "restart", wantTimeout: 30 * time.Minute},
		{name: "container one_off mode", mode: scheduledJobModeContainer, executionMode: "one_off", wantTimeout: 30 * time.Minute},
		{name: "swarm one_off mode", mode: scheduledJobModeSwarm, executionMode: "one_off", wantTimeout: 30 * time.Minute},
		{name: "swarm restart mode", mode: scheduledJobModeSwarm, executionMode: "restart", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			job := scheduledJob{
				mode: tc.mode,
				name: "mystack_backup",
				labels: map[string]string{
					swarm.StackNamespaceLabel:               "mystack",
					docker.DocoCDJobLabels.JobEnabled:       "true",
					docker.DocoCDJobLabels.JobSchedule:      "0 2 * * *",
					docker.DocoCDJobLabels.JobExecutionMode: tc.executionMode,
					docker.DocoCDJobLabels.JobTimeout:       "30m",
				},
			}

			cfg, enabled, err := parseJobConfig(job)
			if tc.wantErr {
				if err == nil || enabled {
					t.Fatalf("parseJobConfig() = enabled %v, error %v; want a disabled job with an error", enabled, err)
				}

				if !strings.Contains(err.Error(), docker.DocoCDJobLabels.JobTimeout) {
					t.Fatalf("parseJobConfig() error = %v, want a message about %s", err, docker.DocoCDJobLabels.JobTimeout)
				}

				return
			}

			if err != nil || !enabled {
				t.Fatalf("parseJobConfig() = enabled %v, error %v", enabled, err)
			}

			if cfg.Timeout != tc.wantTimeout {
				t.Fatalf("parseJobConfig() timeout = %s, want %s", cfg.Timeout, tc.wantTimeout)
			}
		})
	}
}

func TestGetScheduleFingerprint_Timeout(t *testing.T) {
	t.Parallel()

	base := docker.JobScheduleConfig{Schedule: "0 2 * * *", ExecutionMode: docker.JobExecutionModeOneOff}
	withTimeout := base
	withTimeout.Timeout = 30 * time.Minute

	if getScheduleFingerprint(base) == getScheduleFingerprint(withTimeout) {
		t.Fatal("getScheduleFingerprint() ignores the timeout, so a timeout change does not reload the job")
	}
}
