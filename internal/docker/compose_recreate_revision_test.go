package docker

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/config"
	"github.com/kimdre/doco-cd/internal/filesystem"
	"github.com/kimdre/doco-cd/internal/git"
	"github.com/kimdre/doco-cd/internal/test"
)

const (
	revisionTestApp = `services:
  app:
    image: alpine:3.22
    init: true
    command: ["tail", "-f", "/dev/null"]
    environment:
      CERT: ${CERT:-}
`
	revisionTestOther = `  other:
    image: alpine:3.22
    init: true
    command: ["tail", "-f", "/dev/null"]
`
)

// revisionTestStack is a Compose stack with the published artifacts of its revisions in the data mount.
type revisionTestStack struct {
	t             *testing.T
	name          string
	dataMountPath string
	stack         *test.ComposeStack
	labels        map[string]string // labels of the last deployment
}

// deploy publishes a revision and applies it. As in a real deployment, unchanged containers keep their old labels.
func (s *revisionTestStack) deploy(revision, timestamp, compose string) {
	s.t.Helper()

	const repositoryURL = "https://example.com/owner/repo"

	artifact := filepath.Join(s.dataMountPath, git.GetRepoName(repositoryURL), "artifacts", revision)
	if err := os.MkdirAll(artifact, filesystem.PermDir); err != nil {
		s.t.Fatal(err)
	}

	composePath := filepath.Join(artifact, "compose.yaml")
	createComposeFile(s.t, composePath, compose)
	createComposeFile(s.t, filepath.Join(artifact, ".doco-cd.yml"), fmt.Sprintf(`name: %s
reference: refs/heads/main
external_secrets:
  CERT: "pki-role:pki:my-role:app.example.com"
`, s.name))

	s.labels = map[string]string{
		DocoCDLabels.Deployment.Name:       s.name,
		DocoCDLabels.Deployment.Timestamp:  timestamp,
		DocoCDLabels.Deployment.TargetRef:  "refs/heads/main",
		DocoCDLabels.Deployment.CommitSHA:  revision,
		DocoCDLabels.Deployment.WorkingDir: artifact,
		DocoCDLabels.Source.Type:           string(config.SourceTypeGit),
		DocoCDLabels.Source.Name:           "owner/repo",
		DocoCDLabels.Source.URL:            repositoryURL,
	}
	s.stack = test.ComposeUp(s.t.Context(), s.t, test.WithFile(composePath), test.WithName(s.name), test.WithCustomLabel(s.labels))
}

// services returns the commit label of each container by service name.
func (s *revisionTestStack) services() map[string]string {
	s.t.Helper()

	containers, err := GetProjectContainers(s.t.Context(), s.stack.DockerCli, s.name)
	if err != nil {
		s.t.Fatal(err)
	}

	services := make(map[string]string, len(containers))
	for _, c := range containers {
		services[c.Service] = c.Labels[DocoCDLabels.Deployment.CommitSHA]
	}

	return services
}

// containerLabels returns the labels of the container of a service.
func (s *revisionTestStack) containerLabels(service string) map[string]string {
	s.t.Helper()

	result, err := s.stack.DockerCli.Client().ContainerInspect(s.t.Context(),
		s.stack.ServiceContainerID(s.t.Context(), s.t, service), client.ContainerInspectOptions{})
	if err != nil {
		s.t.Fatal(err)
	}

	return result.Container.Config.Labels
}

// TestRecreateUsesLastDeployedRevision verifies that recreating containers does not apply the older revision in the
// labels of the containers that the last deployment did not change.
func TestRecreateUsesLastDeployedRevision(t *testing.T) {
	const (
		oldRevision = "1111111111111111111111111111111111111111"
		newRevision = "2222222222222222222222222222222222222222"
	)

	provider := newStubProvider(map[string]string{"CERT": generateTestCertPEM(t, time.Now().Add(48*time.Hour))}, nil)

	recreate := func(s *revisionTestStack, opts ScheduledComposeOptions) error {
		return RecreateProject(t.Context(), "", s.stack.DockerCli, s.name, "", 30*time.Second, provider, opts)
	}
	// The watcher passes the labels of the container whose certificate expires.
	rotate := func(s *revisionTestStack, opts ScheduledComposeOptions) error {
		return RotateProjectCertificates(t.Context(), "", s.stack.DockerCli, s.containerLabels("app"), provider, false,
			CertificateRotationOptions{Scheduled: opts})
	}

	for _, tc := range []struct {
		name     string
		old, new string
		record   bool
		run      func(*revisionTestStack, ScheduledComposeOptions) error
		want     map[string]string
	}{
		{
			name: "recreate after a service was removed", old: revisionTestApp + revisionTestOther, new: revisionTestApp,
			record: true, run: recreate, want: map[string]string{"app": newRevision},
		},
		{
			name: "rotation after a service was removed", old: revisionTestApp + revisionTestOther, new: revisionTestApp,
			record: true, run: rotate, want: map[string]string{"app": newRevision},
		},
		{
			name: "rotation after a service was added", old: revisionTestApp, new: revisionTestApp + revisionTestOther,
			record: true, run: rotate, want: map[string]string{"app": newRevision, "other": newRevision},
		},
		{
			name: "rotation after a service was added without a record", old: revisionTestApp, new: revisionTestApp + revisionTestOther,
			run: rotate, want: map[string]string{"app": newRevision, "other": newRevision},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &revisionTestStack{t: t, name: test.ConvertTestName(t.Name()), dataMountPath: t.TempDir()}
			s.deploy(oldRevision, "2026-01-01T00:00:00Z", tc.old)
			s.deploy(newRevision, "2026-01-02T00:00:00Z", tc.new)

			if got := s.services()["app"]; got != oldRevision {
				t.Fatalf("app has the labels of %s, want the older revision", got)
			}

			records := NewDeploymentRecords(s.dataMountPath)
			if tc.record {
				// A deployment also records its Compose labels.
				recorded := maps.Clone(s.labels)
				recorded[api.ProjectLabel] = s.name
				recorded[api.ServiceLabel] = "app"
				recorded[api.WorkingDirLabel] = s.labels[DocoCDLabels.Deployment.WorkingDir]
				recorded[api.ConfigFilesLabel] = filepath.Join(s.labels[DocoCDLabels.Deployment.WorkingDir], "compose.yaml")

				if err := records.save("example.com/owner/repo", "", s.name, recorded); err != nil {
					t.Fatal(err)
				}
			}

			before := s.stack.ServiceContainerID(t.Context(), t, "app")

			if err := tc.run(s, ScheduledComposeOptions{
				ComposeLoad: ComposeLoadOptions{DataMountPath: s.dataMountPath}, DeployConfigBaseDir: "/",
			}); err != nil {
				t.Fatal(err)
			}

			if got := s.services(); !maps.Equal(got, tc.want) {
				t.Errorf("services = %v, want %v", got, tc.want)
			}

			if after := s.stack.ServiceContainerID(t.Context(), t, "app"); after == before {
				t.Error("app was not recreated")
			}
		})
	}
}
