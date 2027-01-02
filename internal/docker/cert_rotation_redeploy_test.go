package docker

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	swarmTypes "github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/config"
	"github.com/kimdre/doco-cd/internal/config/deploy"
	"github.com/kimdre/doco-cd/internal/docker/swarm"
	"github.com/kimdre/doco-cd/internal/filesystem"
	"github.com/kimdre/doco-cd/internal/git"
	"github.com/kimdre/doco-cd/internal/lock"
	"github.com/kimdre/doco-cd/internal/secretprovider"
	secrettypes "github.com/kimdre/doco-cd/internal/secretprovider/types"
	"github.com/kimdre/doco-cd/internal/source/oci"
	"github.com/kimdre/doco-cd/internal/test"
	"github.com/kimdre/doco-cd/internal/webhook"
)

func rotationService(name string, labels map[string]string) swarmTypes.Service {
	return swarmTypes.Service{Spec: swarmTypes.ServiceSpec{Annotations: swarmTypes.Annotations{Name: name, Labels: labels}}}
}

func TestRotateProjectCertificates_PauseAdmission(t *testing.T) {
	for _, swarmMode := range []bool{false, true} {
		for _, admission := range []string{"nil", "allowed", "paused"} {
			t.Run(fmt.Sprintf("swarm=%t/%s", swarmMode, admission), func(t *testing.T) {
				t.Parallel()

				const contextName = "docker01"

				stackName := test.ConvertTestName(t.Name())
				labels := map[string]string{
					api.ProjectLabel:             stackName,
					api.ServiceLabel:             "web",
					DocoCDLabels.Deployment.Name: stackName,
					DocoCDLabels.Source.URL:      "https://example.com/owner/repo.git",
				}
				opts := CertificateRotationOptions{}
				admitted := make(chan struct{}, 1)

				if admission != "nil" {
					opts.Admission = func(gotContext string, gotLabels map[string]string) bool {
						admitted <- struct{}{}

						if gotContext != contextName || !maps.Equal(gotLabels, labels) {
							t.Errorf("admission received context %q, labels %#v", gotContext, gotLabels)
						}

						return admission == "allowed"
					}
				}

				key := lock.StackKey(contextName, stackName)
				lock.LockStack(key)

				var releaseOnce sync.Once

				releaseStack := func() { releaseOnce.Do(func() { lock.UnlockStack(key) }) }
				defer releaseStack()

				dockerCli := newDeployedStacksTestCli(t, []container.Summary{{Labels: labels}},
					[]swarmTypes.Service{rotationService(stackName+"_web", labels)})

				// Missing source metadata distinguishes admitted rotations from paused ones.
				provider := struct{ secretprovider.SecretProvider }{}
				done := make(chan error, 1)

				go func() {
					done <- RotateProjectCertificates(t.Context(), contextName, dockerCli, labels, provider, swarmMode, opts)
				}()

				select {
				case <-admitted:
					t.Fatal("rotation admission ran before acquiring the stack lock")
				case err := <-done:
					t.Fatalf("rotation finished before acquiring the stack lock: %v", err)
				case <-time.After(50 * time.Millisecond):
				}

				releaseStack()

				wantErr := ErrComposeSourceRevisionConflict
				if admission == "paused" {
					wantErr = ErrCertificateRotationPaused
				}

				select {
				case err := <-done:
					if !errors.Is(err, wantErr) {
						t.Fatalf("rotation error = %v, want %v", err, wantErr)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("rotation did not finish after the stack lock was released")
				}

				wantCalls := 1
				if admission == "nil" {
					wantCalls = 0
				}

				if len(admitted) != wantCalls {
					t.Fatalf("admission calls = %d, want %d", len(admitted), wantCalls)
				}
			})
		}
	}
}

// The container with the certificate can still have the labels of the previous source.
func TestRotateProjectCertificates_PauseAdmissionUsesLastDeployment(t *testing.T) {
	t.Parallel()

	const newURL = "https://example.com/owner/new.git"

	stackName := test.ConvertTestName(t.Name())
	previous := deployedStackLabels(stackName, "web", recordTestOlder, "old")
	latest := deployedStackLabels(stackName, "api", recordTestNewer, "new", DocoCDLabels.Source.URL, newURL)

	for _, recorded := range []bool{false, true} {
		t.Run(fmt.Sprintf("recorded=%t", recorded), func(t *testing.T) {
			dataMountPath := t.TempDir()
			containers := []container.Summary{{Labels: previous}}

			if recorded {
				if err := NewDeploymentRecords(dataMountPath).save(recordTestRepository, "", stackName, latest); err != nil {
					t.Fatal(err)
				}
			} else {
				containers = append(containers, container.Summary{Labels: latest})
			}

			// Any secret access panics through the nil interface.
			provider := struct{ secretprovider.SecretProvider }{}
			opts := CertificateRotationOptions{
				Scheduled: ScheduledComposeOptions{ComposeLoad: ComposeLoadOptions{DataMountPath: dataMountPath}},
				Admission: func(_ string, labels map[string]string) bool { return labels[DocoCDLabels.Source.URL] != newURL },
			}

			err := RotateProjectCertificates(t.Context(), "", newDeployedStacksTestCli(t, containers, nil), previous, provider, false, opts)
			if !errors.Is(err, ErrCertificateRotationPaused) {
				t.Errorf("rotation error = %v, want %v", err, ErrCertificateRotationPaused)
			}
		})
	}
}

func TestRotateProjectCertificates_StaleScan(t *testing.T) {
	t.Parallel()

	stack := test.ConvertTestName(t.Name())
	original := deployedStackLabels(stack, "web", recordTestOlder, "old")
	opts := CertificateRotationOptions{Scheduled: ScheduledComposeOptions{ComposeLoad: ComposeLoadOptions{DataMountPath: t.TempDir()}}}
	saveTestRecord(t, NewDeploymentRecords(opts.Scheduled.ComposeLoad.DataMountPath), "", stack, recordTestOlder, "old")

	for name, containers := range map[string][]container.Summary{
		"removed project":     nil,
		"removed service":     {{Labels: deployedStackLabels(stack, "api", recordTestNewer, "new")}},
		"replaced service":    {{Labels: deployedStackLabels(stack, "web", recordTestNewer, "new")}},
		"only a one-off left": {{Labels: deployedStackLabels(stack, "web", recordTestOlder, "old", api.OneoffLabel, "True")}},
	} {
		t.Run(name, func(t *testing.T) {
			cli := newDeployedStacksTestCli(t, containers, nil)

			err := RotateProjectCertificates(t.Context(), "", cli, original, nil, false, opts)
			if !errors.Is(err, ErrCertificateRotationStale) {
				t.Fatalf("rotation error = %v, want a stale scan", err)
			}
		})
	}
}

func TestRotateProjectCertificates_StaleSwarmScan(t *testing.T) {
	t.Parallel()

	stack := test.ConvertTestName(t.Name())
	original := deployedStackLabels(stack, "", recordTestOlder, "old", DocoCDLabels.Deployment.CertRotatable, "true")
	updated := deployedStackLabels(stack, "", recordTestNewer, "new", DocoCDLabels.Deployment.CertRotatable, "true")
	opts := CertificateRotationOptions{Admission: func(string, map[string]string) bool { return false }}

	for name, services := range map[string][]swarmTypes.Service{
		"removed stack":    nil,
		"new deployment":   {rotationService(stack+"_web", updated)},
		"newer sibling":    {rotationService(stack+"_web", original), rotationService(stack+"_api", updated)},
		"removed consumer": {rotationService(stack+"_api", deployedStackLabels(stack, "", recordTestOlder, "old"))},
	} {
		t.Run(name, func(t *testing.T) {
			cli := newDeployedStacksTestCli(t, nil, services)

			err := RotateProjectCertificates(t.Context(), "", cli, original, nil, true, opts)
			if !errors.Is(err, ErrCertificateRotationStale) {
				t.Fatalf("rotation error = %v, want a stale scan", err)
			}
		})
	}
}

func TestGetRotatableSwarmServices(t *testing.T) {
	t.Parallel()

	rotatable := DocoCDLabels.Deployment.CertRotatable
	older := deployedStackLabels("app", "", recordTestOlder, "old", rotatable, "true")
	newer := deployedStackLabels("app", "", recordTestNewer, "new", rotatable, "true")
	newerPlain := deployedStackLabels("app", "", recordTestNewer, "new")
	newerJobRun := deployedStackLabels("app", "", recordTestNewer, "new", rotatable, "true", DocoCDJobLabels.JobEphemeral, "true")
	otherStack := deployedStackLabels("other", "", recordTestNewer, "new", rotatable, "true")
	noTimestamp := deployedStackLabels("app", "", "", "old", rotatable, "true")

	for name, tc := range map[string]struct {
		services          map[string]map[string]string
		current, outdated []Service
	}{
		"same deployment":                 {services: map[string]map[string]string{"web": newer, "api": newer}, current: []Service{"api", "web"}},
		"older service":                   {services: map[string]map[string]string{"web": older, "api": newer}, current: []Service{"api"}, outdated: []Service{"web"}},
		"newer service has no cert":       {services: map[string]map[string]string{"web": older, "api": newerPlain}, outdated: []Service{"web"}},
		"newer service in another stack":  {services: map[string]map[string]string{"web": older, "api": otherStack}, current: []Service{"api", "web"}},
		"job runs are ignored":            {services: map[string]map[string]string{"web": older, "run": newerJobRun}, current: []Service{"web"}},
		"no service has a timestamp":      {services: map[string]map[string]string{"web": noTimestamp}, current: []Service{"web"}},
		"only one service lacks the time": {services: map[string]map[string]string{"web": noTimestamp, "api": older}, current: []Service{"api"}, outdated: []Service{"web"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			services := make([]swarmTypes.Service, 0, len(tc.services))
			for service, labels := range tc.services {
				services = append(services, rotationService(service, labels))
			}

			current, outdated, err := GetRotatableSwarmServices(t.Context(), newDeployedStacksTestCli(t, nil, services).Client())
			if err != nil {
				t.Fatal(err)
			}

			if got := slices.Sorted(maps.Keys(current)); !slices.Equal(got, tc.current) {
				t.Errorf("current services = %v, want %v", got, tc.current)
			}

			if got := slices.Sorted(maps.Keys(outdated)); !slices.Equal(got, tc.outdated) {
				t.Errorf("outdated services = %v, want %v", got, tc.outdated)
			}
		})
	}
}

func TestSameSwarmDeployment(t *testing.T) {
	t.Parallel()

	older := deployedStackLabels("app", "", recordTestOlder, "old")
	newer := deployedStackLabels("app", "", recordTestNewer, "new")
	scheduled := deployedStackLabels("app", "", recordTestNewer, "new", DocoCDJobLabels.JobLastRun, recordTestNewer)
	jobRun := deployedStackLabels("app", "", recordTestNewer, "new", DocoCDJobLabels.JobEphemeral, "true")
	scanned := map[Service]map[string]string{"web": newer, "api": newer}

	for name, tc := range map[string]struct {
		current map[string]map[string]string
		want    bool
	}{
		"unchanged":               {current: map[string]map[string]string{"web": newer, "api": newer}, want: true},
		"scheduler changed label": {current: map[string]map[string]string{"web": newer, "api": scheduled}, want: true},
		"job run started":         {current: map[string]map[string]string{"web": newer, "api": newer, "run": jobRun}, want: true},
		"unmanaged service":       {current: map[string]map[string]string{"web": newer, "api": newer, "other": nil}, want: true},
		"rolled back":             {current: map[string]map[string]string{"web": newer, "api": older}},
		"removed service":         {current: map[string]map[string]string{"web": newer}},
		"replaced service":        {current: map[string]map[string]string{"web": newer, "db": newer}},
		"added service":           {current: map[string]map[string]string{"web": newer, "api": newer, "db": newer}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			services := make([]swarmTypes.Service, 0, len(tc.current))
			for service, labels := range tc.current {
				services = append(services, rotationService(service, labels))
			}

			if got := sameSwarmDeployment(scanned, services); got != tc.want {
				t.Errorf("sameSwarmDeployment() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestRotateProjectCertificates_MissingLabels(t *testing.T) {
	err := RotateProjectCertificates(context.Background(), "", nil, map[string]string{}, nil, false, CertificateRotationOptions{})
	if err == nil {
		t.Fatal("expected an error for missing deployment labels")
	}
}

// TestPruneSwarmStackRevisions_RetentionHonoredIndependentOfEnvVar proves that Swarm
// config/secret revision retention is controlled solely by
// CertificateRotationOptions.SwarmRetention, not by
// reading the DOCKER_SWARM_CONFIG_RETENTION/DOCKER_SWARM_SECRET_RETENTION environment variables
// directly. A stale environment value that would enable pruning must have no effect: when the
// options explicitly disable pruning (-1) and the deploy config has no override, no attempt is
// made to reach the Docker daemon at all. dockerCli is passed as nil here; if the retention
// resolution incorrectly fell back to reading the environment variables (which are set to a
// pruning-enabled value below), calling dockerCli.Client() on the nil interface would panic and
// fail the test.
func TestPruneSwarmStackRevisions_RetentionHonoredIndependentOfEnvVar(t *testing.T) {
	t.Setenv("DOCKER_SWARM_CONFIG_RETENTION", "5")
	t.Setenv("DOCKER_SWARM_SECRET_RETENTION", "5")

	opts := CertificateRotationOptions{
		SwarmRetention: SwarmRetentionOptions{
			Config: -1,
			Secret: -1,
		},
	}
	deployConfig := &deploy.Config{}

	pruneSwarmStackRevisions(context.Background(), nil, "stack", deployConfig, opts, nil)
}

func TestRotateProjectCertificates_SwarmMissingLabels(t *testing.T) {
	err := RotateProjectCertificates(context.Background(), "", nil, map[string]string{}, nil, true, CertificateRotationOptions{})
	if err == nil {
		t.Fatal("expected an error for missing deployment labels in swarm mode")
	}
}

// TestRotateProjectCertificates_ContextNamespacesLock verifies that RotateProjectCertificates
// locks using lock.StackKey(contextName, stack), so a rotation on a named Docker context does not
// serialize behind a same-named stack rotation on a different context (or the default context).
// It uses the Swarm-labels path (composeScheduledServiceRefFromSwarmLabels) since it only requires
// the doco-cd deployment name label to reach the lock acquisition, unlike the Compose path which
// also requires the Compose service label.
func TestRotateProjectCertificates_ContextNamespacesLock(t *testing.T) {
	stackName := test.ConvertTestName(t.Name())

	labels := map[string]string{
		DocoCDLabels.Deployment.Name: stackName,
	}

	keyDefault := lock.StackKey("", stackName)
	keyRemote := lock.StackKey("docker01", stackName)

	if keyDefault == keyRemote {
		t.Fatalf("expected different lock keys for default and remote contexts, both got %q", keyDefault)
	}

	lock.LockStack(keyDefault)
	defer lock.UnlockStack(keyDefault)

	// With the default-context lock held, RotateProjectCertificates for the same stack name on a
	// different (remote) context must still be able to acquire its own (different) lock key. It
	// will fail quickly afterwards because the deployment labels carry no working directory, but
	// that failure must happen right after acquiring the lock, not be blocked by it.
	done := make(chan error, 1)
	cli := newDeployedStacksTestCli(t, nil, []swarmTypes.Service{rotationService(stackName+"_web", labels)})

	go func() {
		done <- RotateProjectCertificates(t.Context(), "docker01", cli, labels, nil, true, CertificateRotationOptions{})
	}()

	select {
	case err := <-done:
		if !errors.Is(err, ErrComposeSourceRevisionConflict) {
			t.Fatalf("rotation error = %v, want a missing source", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out: rotation for a different context blocked on the default context's lock")
	}
}

// TestRotateProjectCertificates_SwarmReloadFallsBackToConfiguredComposeFiles verifies that
// reloading a rotatable Swarm deployment works from doco-cd's own labels alone: Swarm services
// carry no com.docker.compose.config_files label (docker stack deploy never sets Compose's own
// tracking labels), so composeScheduledServiceRefFromSwarmLabels leaves ConfigFiles empty and
// loadComposeScheduledProjectAll must fall back to the freshly reloaded deploy config's compose
// file list to find the project at all.
func TestRotateProjectCertificates_SwarmReloadFallsBackToConfiguredComposeFiles(t *testing.T) {
	dataMountPath := t.TempDir()
	scheduledOpts := ScheduledComposeOptions{
		ComposeLoad:         ComposeLoadOptions{DataMountPath: dataMountPath},
		DeployConfigBaseDir: "/",
	}

	repoRoot := filepath.Join(dataMountPath, "example.com", "owner", "repo")

	workingDir := filepath.Join(repoRoot, "stacks", "nas", "mtls-app")
	if err := os.MkdirAll(filepath.Join(repoRoot, ".git"), filesystem.PermDir); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(workingDir, filesystem.PermDir); err != nil {
		t.Fatal(err)
	}

	createComposeFile(t, filepath.Join(workingDir, "compose.yml"), `services:
  app:
    image: busybox:latest
    environment:
      CERT: ${CERT}
`)

	createComposeFile(t, filepath.Join(repoRoot, ".doco-cd.yml"), `name: mtls-app
reference: refs/heads/main
working_dir: stacks/nas/mtls-app
compose_files:
  - compose.yml
external_secrets:
  CERT: "pki-role:pki:my-role:app.example.com"
`)

	labels := map[string]string{
		DocoCDLabels.Deployment.Name:       "mtls-app",
		DocoCDLabels.Deployment.WorkingDir: workingDir,
		DocoCDLabels.Source.URL:            "https://example.com/owner/repo",
		DocoCDLabels.Deployment.TargetRef:  "refs/heads/main",
	}

	ref, err := composeScheduledServiceRefFromSwarmLabels(labels)
	if err != nil {
		t.Fatalf("unexpected error building swarm ref: %v", err)
	}

	if len(ref.ConfigFiles) != 0 {
		t.Fatalf("expected swarm ref to have no config files, got %v", ref.ConfigFiles)
	}

	expiry := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	certPEM := generateTestCertPEM(t, expiry)

	provider := newStubProvider(map[string]string{"CERT": certPEM}, nil)

	project, _, err := loadComposeScheduledProjectAll(context.Background(), nil, ref, provider, scheduledOpts)
	if err != nil {
		t.Fatalf("unexpected error reloading project: %v", err)
	}

	svc, err := project.GetService("app")
	if err != nil {
		t.Fatalf("failed to get app service: %v", err)
	}

	if svc.Environment == nil || svc.Environment["CERT"] == nil || *svc.Environment["CERT"] != certPEM {
		t.Fatalf("expected CERT to be re-resolved to the fresh certificate, got %v", svc.Environment["CERT"])
	}
}

// TestRotateProjectCertificates_ReloadReissuesCertAndRelabels verifies that reloading a rotatable
// deployment's compose project re-resolves its external secrets (reissuing the pki-role
// certificate through the secret provider) and that relabeling the reloaded project stamps fresh
// cert expiry/rotatable labels. These are the two steps RotateProjectCertificates performs before handing
// off to deployCompose (which requires a live Docker daemon and is out of scope for this unit test).
func TestRotateProjectCertificates_ReloadReissuesCertAndRelabels(t *testing.T) {
	dataMountPath := t.TempDir()
	scheduledOpts := ScheduledComposeOptions{
		ComposeLoad:         ComposeLoadOptions{DataMountPath: dataMountPath},
		DeployConfigBaseDir: "/",
	}

	repoRoot := filepath.Join(dataMountPath, "example.com", "owner", "repo")

	workingDir := filepath.Join(repoRoot, "stacks", "nas", "mtls-app")
	if err := os.MkdirAll(filepath.Join(repoRoot, ".git"), filesystem.PermDir); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(workingDir, filesystem.PermDir); err != nil {
		t.Fatal(err)
	}

	composePath := filepath.Join(workingDir, "compose.yml")
	createComposeFile(t, composePath, `services:
  app:
    image: busybox:latest
    environment:
      CERT: ${CERT}
`)

	createComposeFile(t, filepath.Join(repoRoot, ".doco-cd.yml"), `name: mtls-app
reference: refs/heads/main
working_dir: stacks/nas/mtls-app
compose_files:
  - compose.yml
external_secrets:
  CERT: "pki-role:pki:my-role:app.example.com"
`)

	ref := composeScheduledServiceRef{
		Project:        "mtls-app",
		Service:        "app",
		WorkingDir:     workingDir,
		ConfigFiles:    []string{composePath},
		RepositoryURL:  "https://example.com/owner/repo",
		DeploymentName: "mtls-app",
		Reference:      "refs/heads/main",
	}

	expiry := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	certPEM := generateTestCertPEM(t, expiry)

	provider := newStubProvider(map[string]string{"CERT": certPEM}, nil)

	project, deployConfig, err := loadComposeScheduledProjectAll(context.Background(), nil, ref, provider, scheduledOpts)
	if err != nil {
		t.Fatalf("unexpected error reloading project: %v", err)
	}

	svc, err := project.GetService("app")
	if err != nil {
		t.Fatalf("failed to get app service: %v", err)
	}

	if svc.Environment == nil || svc.Environment["CERT"] == nil || *svc.Environment["CERT"] != certPEM {
		t.Fatalf("expected CERT to be re-resolved to the fresh certificate, got %v", svc.Environment["CERT"])
	}

	payload := &webhook.ParsedPayload{Trigger: certRotationTrigger}

	addComposeServiceLabels(project, deployConfig, payload, "", ref.WorkingDir, "test", time.Now().UTC().Format(time.RFC3339), ComposeVersion, "", "")

	svc, err = project.GetService("app")
	if err != nil {
		t.Fatalf("failed to get app service after relabeling: %v", err)
	}

	if svc.CustomLabels[DocoCDLabels.Deployment.CertRotatable] != "true" {
		t.Fatalf("expected CertRotatable=true label, got %q", svc.CustomLabels[DocoCDLabels.Deployment.CertRotatable])
	}

	if svc.CustomLabels[DocoCDLabels.Deployment.CertExpiry] == "" {
		t.Fatal("expected a non-empty CertExpiry label")
	}

	if svc.CustomLabels[DocoCDLabels.Deployment.CertState] == "" {
		t.Fatal("expected a non-empty CertState label")
	}
}

// TestRotateProjectCertificates_ReloadPreservesConfigTargetLabel verifies that reloading a
// rotatable deployment via a custom config target keeps the resulting deploy config's
// Internal.ConfigTarget (and therefore the cd.doco.deployment.config.target label applied to the
// recreated service) consistent with the target that was used to select the config file. Without
// this, deploy.GetConfigs never sets Internal.ConfigTarget itself, so a rotation redeploy would
// blank out the config target label on the affected service, breaking any subsequent reload that
// relies on that label to find the correct .doco-cd.<target>.yml file.
func TestRotateProjectCertificates_ReloadPreservesConfigTargetLabel(t *testing.T) {
	dataMountPath := t.TempDir()
	scheduledOpts := ScheduledComposeOptions{
		ComposeLoad:         ComposeLoadOptions{DataMountPath: dataMountPath},
		DeployConfigBaseDir: "/",
	}

	repoRoot := filepath.Join(dataMountPath, "example.com", "owner", "repo")

	workingDir := filepath.Join(repoRoot, "stacks", "nas", "mtls-app")
	if err := os.MkdirAll(filepath.Join(repoRoot, ".git"), filesystem.PermDir); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(workingDir, filesystem.PermDir); err != nil {
		t.Fatal(err)
	}

	composePath := filepath.Join(workingDir, "compose.yml")
	createComposeFile(t, composePath, `services:
  app:
    image: busybox:latest
    environment:
      CERT: ${CERT}
`)

	createComposeFile(t, filepath.Join(repoRoot, ".doco-cd.nas.yml"), `name: mtls-app
reference: refs/heads/main
working_dir: stacks/nas/mtls-app
compose_files:
  - compose.yml
external_secrets:
  CERT: "pki-role:pki:my-role:app.example.com"
`)

	ref := composeScheduledServiceRef{
		Project:        "mtls-app",
		Service:        "app",
		WorkingDir:     workingDir,
		ConfigFiles:    []string{composePath},
		RepositoryURL:  "https://example.com/owner/repo",
		DeploymentName: "mtls-app",
		ConfigTarget:   "nas",
		Reference:      "refs/heads/main",
	}

	expiry := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	certPEM := generateTestCertPEM(t, expiry)

	provider := newStubProvider(map[string]string{"CERT": certPEM}, nil)

	project, deployConfig, err := loadComposeScheduledProjectAll(context.Background(), nil, ref, provider, scheduledOpts)
	if err != nil {
		t.Fatalf("unexpected error reloading project: %v", err)
	}

	if deployConfig.Internal.ConfigTarget != "nas" {
		t.Fatalf("expected reloaded deploy config to keep ConfigTarget %q, got %q", "nas", deployConfig.Internal.ConfigTarget)
	}

	payload := &webhook.ParsedPayload{Trigger: certRotationTrigger}

	addComposeServiceLabels(project, deployConfig, payload, "", ref.WorkingDir, "test", time.Now().UTC().Format(time.RFC3339), ComposeVersion, "", "")

	svc, err := project.GetService("app")
	if err != nil {
		t.Fatalf("failed to get app service after relabeling: %v", err)
	}

	if svc.CustomLabels[DocoCDLabels.Deployment.ConfigTarget] != "nas" {
		t.Fatalf("expected config target label %q, got %q", "nas", svc.CustomLabels[DocoCDLabels.Deployment.ConfigTarget])
	}
}

// TestServicesUsingRotatableCerts verifies that only services actually consuming a pki-role-backed
// certificate or private key are selected for redeploy, whether the value reaches them via a
// direct environment variable, a config using "content: $VAR", or a config using the native
// "environment: VAR" form (see resolveConfigsEnvironment in compose-go's loader), and that
// services with no relation to the rotated certificate are excluded.
func TestServicesUsingRotatableCerts(t *testing.T) {
	dataMountPath := t.TempDir()
	scheduledOpts := ScheduledComposeOptions{
		ComposeLoad:         ComposeLoadOptions{DataMountPath: dataMountPath},
		DeployConfigBaseDir: "/",
	}

	repoRoot := filepath.Join(dataMountPath, "example.com", "owner", "repo")

	workingDir := filepath.Join(repoRoot, "stacks", "nas", "mtls-app")
	if err := os.MkdirAll(filepath.Join(repoRoot, ".git"), filesystem.PermDir); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(workingDir, filesystem.PermDir); err != nil {
		t.Fatal(err)
	}

	composePath := filepath.Join(workingDir, "compose.yml")
	createComposeFile(t, composePath, `services:
  direct-env:
    image: busybox:latest
    environment:
      CERT: ${CERT}
  config-content:
    image: busybox:latest
    configs:
      - source: cert-via-content
  config-environment:
    image: busybox:latest
    configs:
      - source: cert-via-environment
  unrelated:
    image: busybox:latest
    environment:
      FOO: bar
configs:
  cert-via-content:
    content: ${CERT}
  cert-via-environment:
    environment: CERT
`)

	createComposeFile(t, filepath.Join(repoRoot, ".doco-cd.yml"), `name: mtls-app
reference: refs/heads/main
working_dir: stacks/nas/mtls-app
compose_files:
  - compose.yml
external_secrets:
  CERT: "pki-role:pki:my-role:app.example.com"
`)

	ref := composeScheduledServiceRef{
		Project:        "mtls-app",
		Service:        "direct-env",
		WorkingDir:     workingDir,
		ConfigFiles:    []string{composePath},
		RepositoryURL:  "https://example.com/owner/repo",
		DeploymentName: "mtls-app",
		Reference:      "refs/heads/main",
	}

	expiry := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	certPEM := generateTestCertPEM(t, expiry)

	provider := newStubProvider(map[string]string{"CERT": certPEM}, nil)

	project, deployConfig, err := loadComposeScheduledProjectAll(context.Background(), nil, ref, provider, scheduledOpts)
	if err != nil {
		t.Fatalf("unexpected error reloading project: %v", err)
	}

	got := servicesUsingRotatableCerts(project, deployConfig)

	want := map[string]bool{"direct-env": true, "config-content": true, "config-environment": true}
	gotSet := make(map[string]bool, len(got))

	for _, name := range got {
		gotSet[name] = true
	}

	if len(gotSet) != len(want) {
		t.Fatalf("expected services %v, got %v", want, got)
	}

	for name := range want {
		if !gotSet[name] {
			t.Errorf("expected service %q to be selected for rotation redeploy, got %v", name, got)
		}
	}

	if gotSet["unrelated"] {
		t.Errorf("did not expect unrelated service to be selected for rotation redeploy, got %v", got)
	}
}

// Rotation must update an existing Swarm stack but never create a missing one.
func TestRotateSwarmProjectCertificatesIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping swarm cert rotation integration test in short mode")
	}

	dockerCli, err := CreateDockerCli(false)
	if err != nil {
		t.Fatalf("failed to create Docker CLI: %v", err)
	}

	if !resolveTestSwarmMode(t.Context(), t, dockerCli.Client()) {
		t.Skip("swarm mode is not enabled, skipping cert rotation integration test")
	}

	stackName := test.ConvertTestName(t.Name())

	dataMountPath := t.TempDir()
	certOpts := CertificateRotationOptions{
		Scheduled: ScheduledComposeOptions{
			ComposeLoad:         ComposeLoadOptions{DataMountPath: dataMountPath},
			DeployConfigBaseDir: "/",
		},
	}

	repoRoot := filepath.Join(dataMountPath, "example.com", "owner", "repo")
	workingDir := filepath.Join(repoRoot, "stacks", stackName)

	if err := os.MkdirAll(filepath.Join(repoRoot, ".git"), filesystem.PermDir); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(workingDir, filesystem.PermDir); err != nil {
		t.Fatal(err)
	}

	createComposeFile(t, filepath.Join(workingDir, "compose.yml"), `services:
  app:
    image: busybox:latest
    command: ["sh", "-c", "sleep 600"]
    environment:
      CERT: ${CERT}
`)

	createComposeFile(t, filepath.Join(repoRoot, ".doco-cd.yml"), fmt.Sprintf(`name: %s
reference: refs/heads/main
working_dir: stacks/%s
compose_files:
  - compose.yml
external_secrets:
  CERT: "pki-role:pki:my-role:app.example.com"
`, stackName, stackName))

	labels := map[string]string{
		DocoCDLabels.Deployment.Name:       stackName,
		DocoCDLabels.Deployment.WorkingDir: workingDir,
		DocoCDLabels.Source.URL:            "https://example.com/owner/repo",
		DocoCDLabels.Deployment.TargetRef:  "refs/heads/main",
	}

	expiry := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	certPEM := generateTestCertPEM(t, expiry)
	provider := newStubProvider(map[string]string{"CERT": certPEM}, nil)

	t.Cleanup(func() {
		if err := RemoveSwarmStack(context.Background(), dockerCli, stackName); err != nil {
			t.Logf("failed to remove swarm stack %s during cleanup: %v", stackName, err)
		}
	})

	if err := RotateProjectCertificates(t.Context(), "", dockerCli, labels, provider, true, certOpts); !errors.Is(err, ErrCertificateRotationStale) {
		t.Fatalf("rotation of missing stack = %v, want a stale scan", err)
	}

	services, err := swarm.GetStackServices(t.Context(), dockerCli.Client(), stackName)
	if err != nil || len(services) != 0 {
		t.Fatalf("expected no services after stale rotation, got %d, err = %v", len(services), err)
	}

	ref, err := composeScheduledServiceRefFromSwarmLabels(labels)
	if err != nil {
		t.Fatal(err)
	}

	initial := newStubProvider(map[string]string{"CERT": generateTestCertPEM(t, expiry.Add(-time.Hour))}, nil)

	project, dc, err := loadScheduledProjectAll(t.Context(), dockerCli, ref, initial, certOpts.Scheduled)
	if err != nil {
		t.Fatal(err)
	}

	cfg, opts, err := LoadSwarmStack(dockerCli, project, dc, workingDir)
	if err != nil {
		t.Fatal(err)
	}

	addSwarmServiceLabels(cfg, project, dc, &webhook.ParsedPayload{FullName: "owner/repo"}, ref.RepositoryURL,
		workingDir, "dev", recordTestOlder, "old", "hash")

	if err := DeploySwarmStack(t.Context(), dockerCli, cfg, opts); err != nil {
		t.Fatal(err)
	}

	services, err = swarm.GetStackServices(t.Context(), dockerCli.Client(), stackName)
	if err != nil || len(services) != 1 {
		t.Fatalf("expected one service before rotation, got %d, err = %v", len(services), err)
	}

	if err := RotateProjectCertificates(t.Context(), "", dockerCli, SwarmServiceLabels(services[0]), provider, true, certOpts); err != nil {
		t.Fatalf("unexpected error rotating swarm project certificates: %v", err)
	}

	services, err = swarm.GetServicesByLabel(t.Context(), dockerCli.Client(), DocoCDLabels.Deployment.Name, stackName)
	if err != nil {
		t.Fatalf("failed to list swarm services for stack %s: %v", stackName, err)
	}

	if len(services) != 1 {
		t.Fatalf("expected exactly 1 swarm service for stack %s, got %d", stackName, len(services))
	}

	svc := services[0]
	if svc.Spec.Labels[DocoCDLabels.Deployment.CertRotatable] != "true" {
		t.Errorf("expected CertRotatable=true label, got %q", svc.Spec.Labels[DocoCDLabels.Deployment.CertRotatable])
	}

	if svc.Spec.TaskTemplate.ContainerSpec == nil {
		t.Fatal("expected task template to have a container spec")
	}

	var gotCert string

	for _, env := range svc.Spec.TaskTemplate.ContainerSpec.Env {
		if after, ok := strings.CutPrefix(env, "CERT="); ok {
			gotCert = after
		}
	}

	if gotCert != certPEM {
		t.Errorf("expected service environment to carry the freshly issued certificate, got %q", gotCert)
	}
}

// swarmRotationStack is a real Swarm stack with an app and a worker that use the same certificate.
type swarmRotationStack struct {
	name       string
	workingDir string
	cli        command.Cli
	opts       CertificateRotationOptions
	expiry     time.Time
	// monitor is the time in which Swarm rolls back a failed worker.
	monitor time.Duration
	// timeout overrides the deployment timeout.
	timeout time.Duration
}

func newSwarmRotationStack(t *testing.T) *swarmRotationStack {
	t.Helper()

	if testing.Short() {
		t.Skip("skipping swarm cert rotation integration test in short mode")
	}

	dockerCli, err := CreateDockerCli(false)
	if err != nil {
		t.Fatalf("failed to create Docker CLI: %v", err)
	}

	if !resolveTestSwarmMode(t.Context(), t, dockerCli.Client()) {
		t.Skip("swarm mode is not enabled, skipping cert rotation integration test")
	}

	name := test.ConvertTestName(t.Name())
	dataMountPath := t.TempDir()
	repoRoot := filepath.Join(dataMountPath, "example.com", "owner", "repo")
	stack := &swarmRotationStack{
		name:       name,
		workingDir: filepath.Join(repoRoot, "stacks", name),
		cli:        dockerCli,
		opts: CertificateRotationOptions{
			Scheduled: ScheduledComposeOptions{
				ComposeLoad:         ComposeLoadOptions{DataMountPath: dataMountPath},
				DeployConfigBaseDir: "/",
			},
		},
		expiry:  time.Now().Add(48 * time.Hour).Truncate(time.Second),
		monitor: 2 * time.Second,
	}

	for _, dir := range []string{filepath.Join(repoRoot, ".git"), stack.workingDir} {
		if err := os.MkdirAll(dir, filesystem.PermDir); err != nil {
			t.Fatal(err)
		}
	}

	createComposeFile(t, filepath.Join(repoRoot, ".doco-cd.yml"), fmt.Sprintf(`name: %s
reference: refs/heads/main
working_dir: stacks/%s
compose_files:
  - compose.yml
external_secrets:
  CERT: "pki-role:pki:my-role:app.example.com"
`, name, name))

	t.Cleanup(func() {
		if err := RemoveSwarmStack(context.Background(), dockerCli, name); err != nil {
			t.Logf("failed to remove swarm stack %s during cleanup: %v", name, err)
		}
	})

	return stack
}

func (s *swarmRotationStack) deploy(t *testing.T, timestamp, commit, workerCommand string) error {
	t.Helper()

	createComposeFile(t, filepath.Join(s.workingDir, "compose.yml"), fmt.Sprintf(`services:
  app:
    image: busybox:latest
    command: ["sleep", "600"]
    stop_grace_period: 1s
    environment:
      CERT: ${CERT}
    secrets: &secrets [cert, shared-cert]
    configs: &configs [cert, shared-cert]
  worker:
    image: busybox:latest
    command: %s
    stop_grace_period: 1s
    environment:
      CERT: ${CERT}
    secrets: *secrets
    configs: *configs
    deploy:
      # Docker can reject the first task while it still removes the network of an earlier stack.
      restart_policy:
        condition: on-failure
      update_config:
        failure_action: rollback
        monitor: %s
secrets: &objects
  cert:
    environment: CERT
  shared-cert:
    name: %s_shared
    environment: CERT
    labels:
      cd.doco.swarm.shared: "true"
configs: *objects
`, workerCommand, s.monitor, s.name))

	ref, err := composeScheduledServiceRefFromSwarmLabels(map[string]string{
		DocoCDLabels.Deployment.Name:       s.name,
		DocoCDLabels.Deployment.WorkingDir: s.workingDir,
		DocoCDLabels.Source.URL:            "https://example.com/owner/repo",
		DocoCDLabels.Deployment.TargetRef:  "refs/heads/main",
	})
	if err != nil {
		t.Fatal(err)
	}

	provider := newStubProvider(map[string]string{"CERT": generateTestCertPEM(t, s.expiry.Add(-time.Hour))}, nil)

	project, dc, err := loadScheduledProjectAll(t.Context(), s.cli, ref, provider, s.opts.Scheduled)
	if err != nil {
		t.Fatal(err)
	}

	cfg, opts, err := LoadSwarmStack(s.cli, project, dc, s.workingDir)
	if err != nil {
		t.Fatal(err)
	}

	addSwarmServiceLabels(cfg, project, dc, &webhook.ParsedPayload{FullName: "owner/repo"}, ref.RepositoryURL,
		s.workingDir, "dev", timestamp, commit, "hash")

	if s.timeout > 0 {
		opts.Timeout = s.timeout
	}

	return DeploySwarmStack(t.Context(), s.cli, cfg, opts)
}

func (s *swarmRotationStack) services(t *testing.T) map[string]swarmTypes.Service {
	t.Helper()

	services, err := swarm.GetStackServices(t.Context(), s.cli.Client(), s.name)
	if err != nil {
		t.Fatal(err)
	}

	result := make(map[string]swarmTypes.Service, len(services))
	for _, service := range services {
		result[strings.TrimPrefix(service.Spec.Name, s.name+"_")] = service
	}

	return result
}

// waitForWorkerRollback waits until Swarm has rolled back the worker. Until then, Swarm still updates the status of the
// service, which changes its version.
func (s *swarmRotationStack) waitForWorkerRollback(t *testing.T) {
	t.Helper()

	deadline := time.Now().Add(time.Minute)

	for {
		status := s.services(t)["worker"].UpdateStatus
		if status != nil && status.State == swarmTypes.UpdateStateRollbackCompleted {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for the rollback of the worker, got %+v", status)
		}

		time.Sleep(200 * time.Millisecond)
	}
}

// objects returns the sorted names of the secrets and configs of the stack.
func (s *swarmRotationStack) objects(t *testing.T) []string {
	t.Helper()

	secrets, err := s.cli.Client().SecretList(t.Context(), client.SecretListOptions{})
	if err != nil {
		t.Fatal(err)
	}

	configs, err := s.cli.Client().ConfigList(t.Context(), client.ConfigListOptions{})
	if err != nil {
		t.Fatal(err)
	}

	var names []string

	for _, secret := range secrets.Items {
		if strings.HasPrefix(secret.Spec.Name, s.name+"_") {
			names = append(names, "secret "+secret.Spec.Name)
		}
	}

	for _, config := range configs.Items {
		if strings.HasPrefix(config.Spec.Name, s.name+"_") {
			names = append(names, "config "+config.Spec.Name)
		}
	}

	slices.Sort(names)

	return names
}

func assertSwarmServiceUnchanged(t *testing.T, got, want swarmTypes.Service) {
	t.Helper()

	if got.ID != want.ID || got.Version.Index != want.Version.Index || !reflect.DeepEqual(got.Spec, want.Spec) {
		t.Errorf("expected service %s not to be updated, got version %d and spec %+v, want version %d and spec %+v",
			want.Spec.Name, got.Version.Index, got.Spec, want.Version.Index, want.Spec)
	}
}

// TestSwarmRotationKeepsRollback verifies that a rotation does not deploy
// the configuration again that made Swarm roll back a service.
func TestSwarmRotationKeepsRollback(t *testing.T) {
	stack := newSwarmRotationStack(t)

	if err := stack.deploy(t, recordTestOlder, "old", `["sleep", "600"]`); err != nil {
		t.Fatal(err)
	}

	if err := stack.deploy(t, recordTestNewer, "new", `["false"]`); err == nil {
		t.Fatal("expected the update of the worker to fail")
	}

	stack.waitForWorkerRollback(t)

	before := stack.services(t)

	commit := DocoCDLabels.Deployment.CommitSHA
	if app, worker := before["app"].Spec.Labels[commit], before["worker"].Spec.Labels[commit]; app != "new" || worker != "old" {
		t.Fatalf("expected only the worker to be rolled back, got app = %q, worker = %q", app, worker)
	}

	certPEM := generateTestCertPEM(t, stack.expiry)
	provider := newStubProvider(map[string]string{"CERT": certPEM}, nil)

	if err := RotateProjectCertificates(t.Context(), "", stack.cli, SwarmServiceLabels(before["app"]), provider, true, stack.opts); err != nil {
		t.Errorf("unexpected error rotating swarm project certificates: %v", err)
	}

	after := stack.services(t)

	if env := after["app"].Spec.TaskTemplate.ContainerSpec.Env; !slices.Contains(env, "CERT="+certPEM) {
		t.Errorf("expected app to get the new certificate, got %v", env)
	}

	assertSwarmServiceUnchanged(t, after["worker"], before["worker"])
}

// TestSwarmRotationDuringRunningUpdate verifies that Swarm still restores the last good version
// if a rotation starts while a failing update of the service runs.
func TestSwarmRotationDuringRunningUpdate(t *testing.T) {
	t.Parallel()

	stack := newSwarmRotationStack(t)
	stack.monitor = 10 * time.Second

	if err := stack.deploy(t, recordTestOlder, "old", `["sleep", "600"]`); err != nil {
		t.Fatal(err)
	}

	stack.timeout = 2 * time.Second
	if err := stack.deploy(t, recordTestNewer, "new", `["sh", "-c", "sleep 6; exit 1"]`); err == nil {
		t.Fatal("expected the deployment to time out")
	}

	before := stack.services(t)
	if status := before["worker"].UpdateStatus; status == nil || status.State != swarmTypes.UpdateStateUpdating {
		t.Fatalf("expected a running update of the worker, got %+v", status)
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	provider := newStubProvider(map[string]string{"CERT": generateTestCertPEM(t, stack.expiry)}, nil)

	err := RotateProjectCertificates(ctx, "", stack.cli, SwarmServiceLabels(before["app"]), provider, true, stack.opts)
	if err == nil || !strings.Contains(err.Error(), "rollback state") {
		t.Errorf("rotation error = %v, want a rollback of the worker", err)
	}

	worker := stack.services(t)["worker"].Spec
	if got := worker.Labels[DocoCDLabels.Deployment.CommitSHA]; got != "old" {
		t.Errorf("worker commit = %q, want the last good version", got)
	}

	if got := worker.TaskTemplate.ContainerSpec.Args; !slices.Equal(got, []string{"sleep", "600"}) {
		t.Errorf("worker command = %v, want the one of the last good version", got)
	}
}

// updateRecorder records the service updates instead of sending them, and rejects those of one service.
type updateRecorder struct {
	client.APIClient
	rejected string
	updates  []client.ServiceUpdateOptions
}

func (c *updateRecorder) ServiceUpdate(_ context.Context, _ string, opts client.ServiceUpdateOptions) (client.ServiceUpdateResult, error) {
	c.updates = append(c.updates, opts)
	if opts.Spec.Name == c.rejected {
		return client.ServiceUpdateResult{}, errUpdateRejected
	}

	return client.ServiceUpdateResult{}, nil
}

var errUpdateRejected = errors.New("update rejected")

type recordedCli struct {
	command.Cli
	client *updateRecorder
}

func (c recordedCli) Client() client.APIClient { return c.client }

// TestSwarmRotationDoesNotRollBackOwnStack verifies that a rotation of doco-cd's own stack does not roll back
// a running update. The rollback could stop this process before it submits the new update.
func TestSwarmRotationDoesNotRollBackOwnStack(t *testing.T) {
	stack := newSwarmRotationStack(t)
	stack.monitor = 10 * time.Second

	if err := stack.deploy(t, recordTestOlder, "old", `["sleep", "600"]`); err != nil {
		t.Fatal(err)
	}

	stack.timeout = 2 * time.Second
	if err := stack.deploy(t, recordTestNewer, "new", `["sh", "-c", "sleep 8; exit 1"]`); err == nil {
		t.Fatal("expected the deployment to time out")
	}

	before := stack.services(t)
	if status := before["worker"].UpdateStatus; status == nil || status.State != swarmTypes.UpdateStateUpdating {
		t.Fatalf("expected a running update of the worker, got %+v", status)
	}

	// The own service is updated last, so the worker comes first.
	withSwarmSelfIdentity(t, stack.name, "app")

	cli := recordedCli{Cli: stack.cli, client: &updateRecorder{APIClient: stack.cli.Client(), rejected: stack.name + "_worker"}}
	provider := newStubProvider(map[string]string{"CERT": generateTestCertPEM(t, stack.expiry)}, nil)

	err := RotateProjectCertificates(t.Context(), "", cli, SwarmServiceLabels(before["app"]), provider, true, stack.opts)
	if !errors.Is(err, errUpdateRejected) {
		t.Fatalf("rotation error = %v, want %v", err, errUpdateRejected)
	}

	updates := cli.client.updates
	for _, update := range updates {
		if update.Rollback != "" {
			t.Errorf("expected the rotation not to roll back the running update of %s", update.Spec.Name)
		}
	}

	if len(updates) != 1 || updates[0].Spec.Name != stack.name+"_worker" {
		t.Errorf("expected only an update of the worker before it was rejected, got %d updates", len(updates))
	}
}

// hookedProvider calls onResolve while a rotation resolves its external secrets.
type hookedProvider struct {
	secretprovider.SecretProvider
	onResolve func()
}

func (p hookedProvider) ResolveSecretReferences(ctx context.Context, refs map[string]string) (secrettypes.ResolvedSecrets, error) {
	p.onResolve()

	return p.SecretProvider.ResolveSecretReferences(ctx, refs)
}

// hookedCli calls onNetworkList while a deployment creates the resources of its services.
type hookedCli struct {
	command.Cli
	client hookedClient
}

func (c hookedCli) Client() client.APIClient { return c.client }

type hookedClient struct {
	client.APIClient
	onNetworkList func()
}

func (c hookedClient) NetworkList(ctx context.Context, opts client.NetworkListOptions) (client.NetworkListResult, error) {
	c.onNetworkList()

	return c.APIClient.NetworkList(ctx, opts)
}

// TestSwarmRotationStopsOnRollback verifies that a rotation stops if Swarm
// rolls back a service after the rotation has checked the stack. The stack lock does not prevent this.
func TestSwarmRotationStopsOnRollback(t *testing.T) {
	stack := newSwarmRotationStack(t)

	if err := stack.deploy(t, recordTestOlder, "old", `["sleep", "600"]`); err != nil {
		t.Fatal(err)
	}

	for _, step := range []string{"resolve secrets", "create resources"} {
		t.Run(step, func(t *testing.T) {
			if err := stack.deploy(t, recordTestNewer, "new", `["sleep", "601"]`); err != nil {
				t.Fatal(err)
			}

			before := stack.services(t)

			objectsBefore := stack.objects(t)
			if len(objectsBefore) < 4 {
				t.Fatalf("expected the stack to have secrets and configs, got %v", objectsBefore)
			}

			var rolledBack swarmTypes.Service

			rollback := func(current string) func() {
				return func() {
					if current != step || rolledBack.ID != "" {
						return
					}

					worker := before["worker"]
					if _, err := stack.cli.Client().ServiceUpdate(t.Context(), worker.ID, client.ServiceUpdateOptions{
						Version: worker.Version, Spec: worker.Spec, Rollback: "previous",
					}); err != nil {
						t.Errorf("failed to roll back the worker: %v", err)
					}

					rolledBack = stack.services(t)["worker"]
				}
			}

			cli := hookedCli{Cli: stack.cli, client: hookedClient{APIClient: stack.cli.Client(), onNetworkList: rollback("create resources")}}
			provider := hookedProvider{
				SecretProvider: newStubProvider(map[string]string{"CERT": generateTestCertPEM(t, stack.expiry)}, nil),
				onResolve:      rollback("resolve secrets"),
			}

			err := RotateProjectCertificates(t.Context(), "", cli, SwarmServiceLabels(before["app"]), provider, true, stack.opts)
			if !errors.Is(err, ErrCertificateRotationStale) {
				t.Errorf("rotation error = %v, want a stale scan", err)
			}

			if got := rolledBack.Spec.Labels[DocoCDLabels.Deployment.CommitSHA]; got != "old" {
				t.Fatalf("expected the worker to be rolled back during the rotation, got commit %q", got)
			}

			after := stack.services(t)
			assertSwarmServiceUnchanged(t, after["app"], before["app"])

			// Swarm still updates the status of the rollback, which changes the version.
			if got := after["worker"].Spec; !reflect.DeepEqual(got, rolledBack.Spec) {
				t.Errorf("expected the rotation not to update the worker, got spec %+v, want %+v", got, rolledBack.Spec)
			}

			if got := stack.objects(t); !slices.Equal(got, objectsBefore) {
				t.Errorf("secrets and configs after the rotation = %v, want %v", got, objectsBefore)
			}
		})
	}
}

// TestResolvedSourceType covers the source type a rotation writes back into the redeployed
// services' labels. The labeled type is only a hint: it is wrong for every deployment created
// before the source type label existed, so the on-disk layout decides and the label is used only
// when neither directory is there to look at.
func TestResolvedSourceType(t *testing.T) {
	t.Parallel()

	const (
		artifactRef   = "ghcr.io/kimdre/doco-cd_tests:compose-oci"
		repositoryURL = "https://example.com/owner/repo"
	)

	testCases := []struct {
		name        string
		sourceType  string
		repoURL     string
		existingDir func(dataMountPath string) string
		want        config.SourceType
	}{
		{
			name:       "oci label with the extracted artifact directory present",
			sourceType: "oci",
			repoURL:    artifactRef,
			existingDir: func(dataMountPath string) string {
				return filepath.Join(dataMountPath, oci.RepositoryNameFromArtifact(artifactRef))
			},
			want: config.SourceTypeOCI,
		},
		{
			name:       "stale git label on an oci artifact resolves to oci",
			sourceType: "git",
			repoURL:    artifactRef,
			existingDir: func(dataMountPath string) string {
				return filepath.Join(dataMountPath, oci.RepositoryNameFromArtifact(artifactRef))
			},
			want: config.SourceTypeOCI,
		},
		{
			name:       "git label with the checkout present stays git",
			sourceType: "git",
			repoURL:    repositoryURL,
			existingDir: func(dataMountPath string) string {
				return filepath.Join(dataMountPath, git.GetRepoName(repositoryURL))
			},
			want: config.SourceTypeGit,
		},
		{
			name:       "no directory on disk keeps the labeled type",
			sourceType: "oci",
			repoURL:    artifactRef,
			want:       config.SourceTypeOCI,
		},
		{
			name:       "missing label defaults to git",
			sourceType: "",
			repoURL:    repositoryURL,
			want:       config.SourceTypeGit,
		},
		{
			// A repository URL that escapes the data mount makes both candidate paths
			// unusable, so there is nothing on disk left to check and the labeled type
			// (normalized) is all that remains.
			name:       "unresolvable path falls back to the normalized label",
			sourceType: "OCI",
			repoURL:    "../../escape",
			want:       config.SourceTypeOCI,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dataMountPath := t.TempDir()

			if tc.existingDir != nil {
				if err := os.MkdirAll(tc.existingDir(dataMountPath), 0o755); err != nil {
					t.Fatalf("mkdir repo dir: %v", err)
				}
			}

			ref := composeScheduledServiceRef{
				Project:        "compose-oci",
				RepositoryURL:  tc.repoURL,
				SourceType:     tc.sourceType,
				DeploymentName: "compose-oci",
			}

			opts := ScheduledComposeOptions{ComposeLoad: ComposeLoadOptions{DataMountPath: dataMountPath}}

			if got := resolvedSourceType(ref, opts); got != tc.want {
				t.Fatalf("expected source type %q, got %q", tc.want, got)
			}
		})
	}
}

// TestCertRotationPayload proves that a rotation stamps the resolved source type into the
// payload instead of the hardcoded "git" it used to write. Rotation redeploys relabel the
// certificate-consuming services, so a wrong value here is what leaves a project whose services
// disagree about their own source in the first place.
func TestCertRotationPayload(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		sourceType  config.SourceType
		labeledType string
		want        webhook.PayloadSource
	}{
		{
			name:        "resolved oci type overrides a stale git label",
			sourceType:  config.SourceTypeOCI,
			labeledType: "git",
			want:        webhook.PayloadSourceOCI,
		},
		{
			name:        "resolved git type is preserved",
			sourceType:  config.SourceTypeGit,
			labeledType: "git",
			want:        webhook.PayloadSourceGit,
		},
		{
			name:        "empty resolved type falls back to the existing label",
			sourceType:  "",
			labeledType: "oci",
			want:        webhook.PayloadSourceOCI,
		},
		{
			name:        "neither known defaults to git",
			sourceType:  "",
			labeledType: "",
			want:        webhook.PayloadSourceGit,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			labels := map[string]string{
				DocoCDLabels.Source.Type: tc.labeledType,
				DocoCDLabels.Source.Name: "  owner/repo  ",
				DocoCDLabels.Source.URL:  "  https://example.com/owner/repo  ",
			}

			payload := certRotationPayload(labels, tc.sourceType)

			if payload.Source != tc.want {
				t.Errorf("expected payload source %q, got %q", tc.want, payload.Source)
			}

			if payload.Trigger != certRotationTrigger {
				t.Errorf("expected trigger %q, got %q", certRotationTrigger, payload.Trigger)
			}

			if payload.FullName != "owner/repo" {
				t.Errorf("expected trimmed full name, got %q", payload.FullName)
			}

			if payload.WebURL != "https://example.com/owner/repo" {
				t.Errorf("expected trimmed web url, got %q", payload.WebURL)
			}
		})
	}
}
