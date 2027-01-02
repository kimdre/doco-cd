package docker

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/config"
	"github.com/kimdre/doco-cd/internal/filesystem"
	"github.com/kimdre/doco-cd/internal/git"
	"github.com/kimdre/doco-cd/internal/selfupdate"
	"github.com/kimdre/doco-cd/internal/source/store"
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

				if err := records.save("example.com/owner/repo", "", s.name, recorded, false); err != nil {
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

// TestRecreateWithDeploymentRepository verifies that the deployed revision is looked up in the repository that
// repository_url deploys and not in the source of the deploy config.
func TestRecreateWithDeploymentRepository(t *testing.T) {
	const (
		configRevision = "1111111111111111111111111111111111111111"
		oldRevision    = "2222222222222222222222222222222222222222"
		newRevision    = "3333333333333333333333333333333333333333"
		deploymentURL  = "https://example.com/owner/app"
	)

	for _, tc := range []struct {
		name       string
		sourceType config.SourceType
		sourceURL  string
		revision   string // revision of the deploy config
		unrecorded bool
		// missing removes the artifact of the deployed revision.
		missing bool
	}{
		{name: "git config", sourceType: config.SourceTypeGit, sourceURL: "https://example.com/owner/config", revision: configRevision},
		{name: "git config without a record", sourceType: config.SourceTypeGit, sourceURL: "https://example.com/owner/config", revision: configRevision, unrecorded: true},
		{name: "oci config", sourceType: config.SourceTypeOCI, sourceURL: "registry.example.com/owner/config:latest", revision: "sha256:" + strings.Repeat("a", 64)},
		{name: "missing artifact", sourceType: config.SourceTypeGit, sourceURL: "https://example.com/owner/config", revision: configRevision, missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stackName := test.ConvertTestName(t.Name())
			dataMountPath := t.TempDir()

			publish := func(repository, revision string, files map[string]string) string {
				artifact := filepath.Join(dataMountPath, repository, store.ArtifactsSubdir, store.ArtifactDirName(store.Revision(revision)))
				if err := os.MkdirAll(artifact, filesystem.PermDir); err != nil {
					t.Fatal(err)
				}

				for name, content := range files {
					createComposeFile(t, filepath.Join(artifact, name), content)
				}

				return artifact
			}

			configArtifact := publish(scheduledSourceRepoName(tc.sourceURL, tc.sourceType), tc.revision, map[string]string{
				".doco-cd.yml": fmt.Sprintf("name: %s\nrepository_url: %s\nreference: main\n", stackName, deploymentURL),
			})

			// The last deployment removed a service, so only its record has the new revision.
			var labels map[string]string

			deployRevision := func(revision, timestamp, compose string) *test.ComposeStack {
				artifact := publish(git.GetRepoName(deploymentURL), revision, map[string]string{"compose.yaml": compose})
				labels = map[string]string{
					DocoCDLabels.Deployment.Name:         stackName,
					DocoCDLabels.Deployment.Timestamp:    timestamp,
					DocoCDLabels.Deployment.TargetRef:    "main",
					DocoCDLabels.Deployment.CommitSHA:    revision,
					DocoCDLabels.Deployment.WorkingDir:   artifact,
					DocoCDLabels.Source.Type:             string(tc.sourceType),
					DocoCDLabels.Source.Name:             "owner/config",
					DocoCDLabels.Source.URL:              tc.sourceURL,
					DocoCDLabels.Source.ConfigRevision:   tc.revision,
					DocoCDLabels.Source.ConfigWorkingDir: configArtifact,
				}

				return test.ComposeUp(t.Context(), t, test.WithFile(filepath.Join(artifact, "compose.yaml")),
					test.WithName(stackName), test.WithCustomLabel(labels))
			}

			want := map[string]string{"app": oldRevision, "other": oldRevision}
			stack := deployRevision(oldRevision, "2026-01-01T00:00:00Z", revisionTestApp+revisionTestOther)

			if !tc.unrecorded {
				want = map[string]string{"app": newRevision}
				stack = deployRevision(newRevision, "2026-01-02T00:00:00Z", revisionTestApp)

				recorded := maps.Clone(labels)
				recorded[api.ProjectLabel] = stackName
				recorded[api.ServiceLabel] = "app"
				recorded[api.WorkingDirLabel] = labels[DocoCDLabels.Deployment.WorkingDir]
				recorded[api.ConfigFilesLabel] = filepath.Join(labels[DocoCDLabels.Deployment.WorkingDir], "compose.yaml")

				if err := NewDeploymentRecords(dataMountPath).save(git.GetRepoName(deploymentURL), "", stackName, recorded, false); err != nil {
					t.Fatal(err)
				}
			}

			if tc.missing {
				if err := os.RemoveAll(labels[DocoCDLabels.Deployment.WorkingDir]); err != nil {
					t.Fatal(err)
				}
			}

			err := RecreateProject(t.Context(), "", stack.DockerCli, stackName, "", 30*time.Second, nil, ScheduledComposeOptions{
				ComposeLoad: ComposeLoadOptions{DataMountPath: dataMountPath}, DeployConfigBaseDir: "/",
			})
			if tc.missing {
				if !errors.Is(err, ErrComposeSourceRevisionConflict) {
					t.Fatalf("RecreateProject() error = %v, want ErrComposeSourceRevisionConflict", err)
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}

			containers, err := GetProjectContainers(t.Context(), stack.DockerCli, stackName)
			if err != nil {
				t.Fatal(err)
			}

			got := make(map[string]string, len(containers))
			for _, c := range containers {
				got[c.Service] = c.Labels[DocoCDLabels.Deployment.CommitSHA]

				// The next reload needs the source of the deploy config.
				if c.Labels[DocoCDLabels.Source.URL] != tc.sourceURL || c.Labels[DocoCDLabels.Source.Type] != string(tc.sourceType) ||
					c.Labels[DocoCDLabels.Source.ConfigRevision] != tc.revision {
					t.Errorf("source labels of %s = %v", c.Service, c.Labels)
				}

				if c.Labels[DocoCDLabels.Deployment.Trigger] != "api.recreate" {
					t.Errorf("%s was not recreated", c.Service)
				}
			}

			if !maps.Equal(got, want) {
				t.Errorf("services = %v, want %v", got, want)
			}
		})
	}
}

// TestSelfUpdateByRecreationUsesDeploymentRepository verifies that doco-cd restores the deploy status of its own stack
// under the repository that repository_url deploys, also if no record from a previous deployment names it.
func TestSelfUpdateByRecreationUsesDeploymentRepository(t *testing.T) {
	const (
		revision         = "1111111111111111111111111111111111111111"
		configRepository = "example.com/owner/config"
		deployRepository = "example.com/owner/app"
	)

	provider := newStubProvider(map[string]string{"CERT": generateTestCertPEM(t, time.Now().Add(48*time.Hour))}, nil)

	for _, tc := range []struct {
		name string
		run  func(*testing.T, *test.ComposeStack, map[string]string, ScheduledComposeOptions) error
	}{
		{name: "recreate", run: func(t *testing.T, stack *test.ComposeStack, _ map[string]string, opts ScheduledComposeOptions) error {
			return RecreateProject(t.Context(), "", stack.DockerCli, stack.Name, "", 30*time.Second, provider, opts)
		}},
		{name: "certificate rotation", run: func(t *testing.T, stack *test.ComposeStack, labels map[string]string, opts ScheduledComposeOptions) error {
			return RotateProjectCertificates(t.Context(), "", stack.DockerCli, labels, provider, false, CertificateRotationOptions{Scheduled: opts})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stackName := test.ConvertTestName(t.Name())
			dataMountPath := t.TempDir()

			artifacts := make(map[string]string)

			for repository, file := range map[string][2]string{
				configRepository: {".doco-cd.yml", fmt.Sprintf(`name: %s
repository_url: https://%s
reference: main
external_secrets:
  CERT: "pki-role:pki:my-role:app.example.com"
`, stackName, deployRepository)},
				deployRepository: {"compose.yaml", revisionTestApp + `    restart: unless-stopped
    healthcheck:
      test: ["CMD", "true"]
      interval: 1s
`},
			} {
				artifacts[repository] = filepath.Join(dataMountPath, repository, store.ArtifactsSubdir, revision)
				if err := os.MkdirAll(artifacts[repository], filesystem.PermDir); err != nil {
					t.Fatal(err)
				}

				createComposeFile(t, filepath.Join(artifacts[repository], file[0]), file[1])
			}

			stack := test.ComposeUp(t.Context(), t, test.WithFile(filepath.Join(artifacts[deployRepository], "compose.yaml")),
				test.WithName(stackName), test.WithCustomLabel(map[string]string{
					DocoCDLabels.Deployment.Name:         stackName,
					DocoCDLabels.Deployment.Timestamp:    recordTestOlder,
					DocoCDLabels.Deployment.TargetRef:    "main",
					DocoCDLabels.Deployment.CommitSHA:    revision,
					DocoCDLabels.Deployment.ComposeHash:  "hash",
					DocoCDLabels.Deployment.WorkingDir:   artifacts[deployRepository],
					DocoCDLabels.Source.Type:             string(config.SourceTypeGit),
					DocoCDLabels.Source.Name:             "owner/config",
					DocoCDLabels.Source.URL:              "https://" + configRepository,
					DocoCDLabels.Source.ConfigRevision:   revision,
					DocoCDLabels.Source.ConfigWorkingDir: artifacts[configRepository],
				}))

			withSelfIdentity(t, stackName, "app")

			opts := SelfUpdateConfig()
			opts.Identity.ContainerID = stack.ServiceContainerID(t.Context(), t, "app")
			opts.Store = selfupdate.NewStore(dataMountPath)
			ConfigureSelfUpdate(opts)

			own, err := stack.DockerCli.Client().ContainerInspect(t.Context(), opts.Identity.ContainerID, client.ContainerInspectOptions{})
			if err != nil {
				t.Fatal(err)
			}

			err = tc.run(t, stack, own.Container.Config.Labels, ScheduledComposeOptions{
				ComposeLoad: ComposeLoadOptions{DataMountPath: dataMountPath}, DeployConfigBaseDir: "/",
			})
			if !errors.Is(err, selfupdate.ErrHandover) {
				t.Fatalf("error = %v, want ErrHandover", err)
			}

			update, err := opts.Store.Active()
			if err != nil || update == nil {
				t.Fatalf("active handover = %v, %v", update, err)
			}

			// The successor stores the record, and the next start restores the status from it.
			records := NewDeploymentRecords(dataMountPath)
			if err = records.SaveSelfUpdate(*update); err != nil {
				t.Fatal(err)
			}

			record, ok := records.load("", stackName)
			if !ok {
				t.Fatal("record is missing")
			}

			t.Cleanup(func() { deployStatusCache.Delete(getDeployStatusCacheKey(record.Repository, "", stackName)) })
			(&DeployedStack{Name: stackName, CommitSHA: revision, record: &record}).RestoreDeployStatus()

			got, ok := getDeployStatusFromCache(&deployStatusCache, deployRepository, "", stackName)
			if want := (deployStatus{CommitSHA: revision, ComposeHash: "hash"}); !ok || got != want {
				t.Errorf("status of %s = %+v, %t, want %+v; the record names %s", deployRepository, got, ok, want, record.Repository)
			}
		})
	}
}
