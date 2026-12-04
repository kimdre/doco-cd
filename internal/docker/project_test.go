package docker

import (
	"maps"
	"reflect"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"

	"github.com/kimdre/doco-cd/internal/common/types/clone"
)

func TestProjectHash_ChangesWhenJobLabelsChange(t *testing.T) {
	t.Parallel()

	base := &types.Project{
		Services: types.Services{
			"worker": {
				Name: "worker",
				Labels: types.Labels{
					DocoCDJobLabels.JobEnabled:  "true",
					DocoCDJobLabels.JobSchedule: "@every 30m",
				},
			},
		},
	}

	changed := &types.Project{
		Services: types.Services{
			"worker": {
				Name: "worker",
				Labels: types.Labels{
					DocoCDJobLabels.JobEnabled:  "true",
					DocoCDJobLabels.JobSchedule: "@every 30s",
				},
			},
		},
	}

	baseHash, err := ProjectHash(base, "")
	if err != nil {
		t.Fatalf("ProjectHash(base) error: %v", err)
	}

	changedHash, err := ProjectHash(changed, "")
	if err != nil {
		t.Fatalf("ProjectHash(changed) error: %v", err)
	}

	if baseHash == changedHash {
		t.Fatalf("expected hash change for job schedule label update, got %q", baseHash)
	}
}

func TestProjectHash_ChangesWhenRecreateLabelsChange(t *testing.T) {
	t.Parallel()

	base := &types.Project{
		Services: types.Services{
			"api": {
				Name: "api",
				Labels: types.Labels{
					DocoCDLabels.Deployment.RecreateIgnore: "{configs: [nginx]}",
				},
			},
		},
	}

	changed := &types.Project{
		Services: types.Services{
			"api": {
				Name: "api",
				Labels: types.Labels{
					DocoCDLabels.Deployment.RecreateIgnore: "{configs: [app]}",
				},
			},
		},
	}

	baseHash, err := ProjectHash(base, "")
	if err != nil {
		t.Fatalf("ProjectHash(base) error: %v", err)
	}

	changedHash, err := ProjectHash(changed, "")
	if err != nil {
		t.Fatalf("ProjectHash(changed) error: %v", err)
	}

	if baseHash == changedHash {
		t.Fatalf("expected hash change for recreate label update, got %q", baseHash)
	}
}

func TestProjectHash_IgnoresDocoMetadataLabels(t *testing.T) {
	t.Parallel()

	base := &types.Project{
		Services: types.Services{
			"api": {
				Name: "api",
				Labels: types.Labels{
					DocoCDJobLabels.JobEnabled: "true",
				},
			},
		},
	}

	withMetadataChange := &types.Project{
		Services: types.Services{
			"api": {
				Name: "api",
				Labels: types.Labels{
					DocoCDJobLabels.JobEnabled:    "true",
					DocoCDLabels.Metadata.Version: "v-next",
				},
			},
		},
	}

	baseHash, err := ProjectHash(base, "")
	if err != nil {
		t.Fatalf("ProjectHash(base) error: %v", err)
	}

	withMetadataChangeHash, err := ProjectHash(withMetadataChange, "")
	if err != nil {
		t.Fatalf("ProjectHash(withMetadataChange) error: %v", err)
	}

	if baseHash != withMetadataChangeHash {
		t.Fatalf("expected metadata label changes to be ignored, got %q and %q", baseHash, withMetadataChangeHash)
	}
}

func TestProjectHash_IgnoresComposeGeneratedLabels(t *testing.T) {
	t.Parallel()

	base := &types.Project{
		Services: types.Services{
			"api": {
				Name: "api",
				Labels: types.Labels{
					DocoCDJobLabels.JobEnabled: "true",
				},
			},
		},
	}

	withComposeRuntimeLabel := &types.Project{
		Services: types.Services{
			"api": {
				Name: "api",
				Labels: types.Labels{
					DocoCDJobLabels.JobEnabled:   "true",
					"com.docker.compose.project": "another",
				},
			},
		},
	}

	baseHash, err := ProjectHash(base, "")
	if err != nil {
		t.Fatalf("ProjectHash(base) error: %v", err)
	}

	withComposeRuntimeLabelHash, err := ProjectHash(withComposeRuntimeLabel, "")
	if err != nil {
		t.Fatalf("ProjectHash(withComposeRuntimeLabel) error: %v", err)
	}

	if baseHash != withComposeRuntimeLabelHash {
		t.Fatalf("expected compose-generated label to be ignored, got %q and %q", baseHash, withComposeRuntimeLabelHash)
	}
}

func TestProjectHash_IgnoresScaleZeroServices(t *testing.T) {
	t.Parallel()

	base := &types.Project{
		Services: types.Services{
			"api": {
				Name:  "api",
				Image: "nginx:latest",
			},
		},
	}

	withScaledToZeroService := &types.Project{
		Services: types.Services{
			"api": {
				Name:  "api",
				Image: "nginx:latest",
			},
			"extra-tool": {
				Name:  "extra-tool",
				Image: "busybox:latest",
				Scale: new(0),
			},
		},
	}

	baseHash, err := ProjectHash(base, "")
	if err != nil {
		t.Fatalf("ProjectHash(base) error: %v", err)
	}

	withScaledToZeroServiceHash, err := ProjectHash(withScaledToZeroService, "")
	if err != nil {
		t.Fatalf("ProjectHash(withScaledToZeroService) error: %v", err)
	}

	if baseHash != withScaledToZeroServiceHash {
		t.Fatalf("expected scaled to zero services to be ignored, got %q and %q", baseHash, withScaledToZeroServiceHash)
	}
}

func TestDeploymentProjectHash_IncludesScaleZeroSwarmPreserveReplicas(t *testing.T) {
	t.Parallel()

	project := func(image string, labels types.Labels) *types.Project {
		return &types.Project{Services: types.Services{"web": {
			Name: "web", Image: image, Labels: labels,
			Deploy: &types.DeployConfig{Replicas: new(0)},
		}}}
	}

	labels := types.Labels{DocoCDLabels.Deployment.PreserveReplicas: "true"}
	for _, tt := range []struct {
		name      string
		labels    types.Labels
		swarmMode bool
		wantDiff  bool
	}{
		{name: "Swarm opts in", labels: labels, swarmMode: true, wantDiff: true},
		{name: "Swarm does not opt in", swarmMode: true},
		{name: "standalone ignores label", labels: labels},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			previous, err := DeploymentProjectHash(project("nginx:1", tt.labels), "", tt.swarmMode)
			if err != nil {
				t.Fatal(err)
			}

			current, err := DeploymentProjectHash(project("nginx:2", tt.labels), "", tt.swarmMode)
			if err != nil {
				t.Fatal(err)
			}

			if (previous != current) != tt.wantDiff {
				t.Fatalf("hash changed = %t, want %t", previous != current, tt.wantDiff)
			}
		})
	}
}

func TestDeploymentProjectHash_SwarmSecurityOpt(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name        string
		replicas    int
		securityOpt []string
		wantDiff    bool
	}{
		{name: "no security options", replicas: 1},
		{name: "options on an active service", replicas: 1, securityOpt: []string{"no-new-privileges"}, wantDiff: true},
		{name: "options on a scaled-to-zero service", securityOpt: []string{"no-new-privileges"}, wantDiff: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			project := &types.Project{Services: types.Services{"web": {
				Name: "web", Image: "nginx:1", SecurityOpt: tt.securityOpt,
				Deploy: &types.DeployConfig{Replicas: &tt.replicas},
			}}}

			// For this project, the standalone hash also matches the old Swarm hash.
			previous, err := ProjectHash(project, "")
			if err != nil {
				t.Fatal(err)
			}

			current, err := DeploymentProjectHash(project, "", true)
			if err != nil {
				t.Fatal(err)
			}

			if (previous != current) != tt.wantDiff {
				t.Fatalf("hash changed = %t, want %t", previous != current, tt.wantDiff)
			}

			if tt.replicas == 0 && len(tt.securityOpt) > 0 {
				svc := project.Services["web"]
				svc.SecurityOpt = []string{"no-new-privileges=false"}
				project.Services["web"] = svc

				changed, err := DeploymentProjectHash(project, "", true)
				if err != nil {
					t.Fatal(err)
				}

				if current == changed {
					t.Fatal("editing security options on a scaled-to-zero Swarm service must change the hash")
				}
			}
		})
	}
}

func TestProjectHash_IncludesScaleZeroJobServices(t *testing.T) {
	t.Parallel()

	jobLabels := func(extra types.Labels) types.Labels {
		labels := types.Labels{
			DocoCDJobLabels.JobEnabled:       "true",
			DocoCDJobLabels.JobSchedule:      "@every 10m",
			DocoCDJobLabels.JobExecutionMode: "one_off",
			DocoCDJobLabels.JobSkipRunning:   "true",
		}

		maps.Copy(labels, extra)

		return labels
	}

	hash := func(t *testing.T, p *types.Project) string {
		t.Helper()

		original := clone.New(p)

		h, err := ProjectHash(p, "")
		if err != nil {
			t.Fatalf("ProjectHash() error: %v", err)
		}

		if !reflect.DeepEqual(p, original) {
			t.Fatal("ProjectHash() modified the original project")
		}

		return h
	}

	tests := []struct {
		name   string
		scale  *int
		deploy *types.DeployConfig
	}{
		{
			name:  "scale",
			scale: new(0),
		},
		{
			name: "deploy replicas",
			deploy: &types.DeployConfig{
				Mode:     "replicated",
				Replicas: new(0),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			makeProject := func(withJob bool, labels types.Labels) *types.Project {
				services := types.Services{
					"api": {
						Name:  "api",
						Image: "nginx:latest",
					},
				}

				if withJob {
					services["backup"] = types.ServiceConfig{
						Name:    "backup",
						Image:   "alpine:3.22",
						Command: types.ShellCommand{"sleep", "infinity"},
						Labels:  labels,
						Scale:   tt.scale,
						Deploy:  tt.deploy,
					}
				}

				return &types.Project{Services: services}
			}

			baseHash := hash(t, makeProject(false, nil))
			jobProject := makeProject(true, jobLabels(nil))
			jobHash := hash(t, jobProject)

			if jobHash == baseHash {
				t.Fatal("expected a scaled to zero job service to affect the project hash")
			}

			if again := hash(t, jobProject); again != jobHash {
				t.Fatalf("expected a deterministic hash, got %q and %q", jobHash, again)
			}

			withTimeoutHash := hash(t, makeProject(true, jobLabels(types.Labels{DocoCDJobLabels.JobTimeout: "30m"})))
			if withTimeoutHash == jobHash {
				t.Fatal("expected a new job label on a scaled to zero job service to change the project hash")
			}

			changedTimeoutHash := hash(t, makeProject(true, jobLabels(types.Labels{DocoCDJobLabels.JobTimeout: "1h"})))
			if changedTimeoutHash == withTimeoutHash {
				t.Fatal("expected a changed job label on a scaled to zero job service to change the project hash")
			}

			disabledHash := hash(t, makeProject(true, jobLabels(types.Labels{DocoCDJobLabels.JobEnabled: "false"})))
			if disabledHash == jobHash || disabledHash == baseHash {
				t.Fatal("expected disabled job labels to remain in the project hash")
			}

			withoutLabelsHash := hash(t, makeProject(true, nil))
			if withoutLabelsHash != baseHash {
				t.Fatal("expected removing all job labels to exclude the scaled to zero service")
			}

			withMetadataHash := hash(t, makeProject(true, jobLabels(types.Labels{
				DocoCDLabels.Deployment.Timestamp: "2026-01-01T00:00:00Z",
				"com.docker.compose.project":      "another",
			})))
			if withMetadataHash != jobHash {
				t.Fatalf("expected runtime metadata labels to be ignored, got %q and %q", jobHash, withMetadataHash)
			}
		})
	}
}

func TestWithNormalizedEnvValues_ReplacesServiceEnvValue(t *testing.T) {
	t.Parallel()

	certPEM := "-----BEGIN CERTIFICATE-----\nMIIFake...\n-----END CERTIFICATE-----\n"         // #nosec G101
	keyPEM := "-----BEGIN EC PRIVATE KEY-----\nMIIFakeKey...\n-----END EC PRIVATE KEY-----\n" // #nosec G101
	refString := "pki-role:pki:my-role:app.example.com"

	p := &types.Project{
		Services: types.Services{
			"app": {
				Name: "app",
				Environment: types.MappingWithEquals{
					"CERT":     new(certPEM),
					"CERT_KEY": new(keyPEM),
					"OTHER":    new("unchanged"),
				},
			},
		},
	}

	normMap := map[string]string{
		certPEM: refString,
		keyPEM:  refString + "_KEY",
	}

	got := WithNormalizedEnvValues(p, normMap)

	svc := got.Services["app"]

	if *svc.Environment["CERT"] != refString {
		t.Errorf("CERT: want %q, got %q", refString, *svc.Environment["CERT"])
	}

	if *svc.Environment["CERT_KEY"] != refString+"_KEY" {
		t.Errorf("CERT_KEY: want %q, got %q", refString+"_KEY", *svc.Environment["CERT_KEY"])
	}

	if *svc.Environment["OTHER"] != "unchanged" {
		t.Errorf("OTHER: want %q, got %q", "unchanged", *svc.Environment["OTHER"])
	}

	// Original project must not be modified.
	if *p.Services["app"].Environment["CERT"] != certPEM {
		t.Errorf("original project modified: CERT should still be cert PEM")
	}
}

func TestWithNormalizedEnvValues_ReplacesConfigContent(t *testing.T) {
	t.Parallel()

	certPEM := "-----BEGIN CERTIFICATE-----\nMIIFake...\n-----END CERTIFICATE-----\n"
	refString := "pki-role:pki:my-role:app.example.com"

	p := &types.Project{
		Configs: map[string]types.ConfigObjConfig{
			"app-cert": {Content: certPEM},
			"static":   {Content: "static content"},
		},
	}

	got := WithNormalizedEnvValues(p, map[string]string{certPEM: refString})

	if got.Configs["app-cert"].Content != refString {
		t.Errorf("config content: want %q, got %q", refString, got.Configs["app-cert"].Content)
	}

	if got.Configs["static"].Content != "static content" {
		t.Errorf("static config modified unexpectedly: %q", got.Configs["static"].Content)
	}
}

// Secrets must be normalized even when the project has no top-level configs.
func TestWithNormalizedEnvValues_ReplacesSecretContentWithoutConfigs(t *testing.T) {
	t.Parallel()

	certPEM := "-----BEGIN CERTIFICATE-----\nMIIFake...\n-----END CERTIFICATE-----\n"
	refString := "pki-role:pki:my-role:app.example.com"

	p := &types.Project{
		Secrets: map[string]types.SecretConfig{
			"app-cert": {Content: certPEM},
			"static":   {Content: "static content"},
		},
	}

	got := WithNormalizedEnvValues(p, map[string]string{certPEM: refString})

	if got.Secrets["app-cert"].Content != refString {
		t.Errorf("secret content: want %q, got %q", refString, got.Secrets["app-cert"].Content)
	}

	if got.Secrets["static"].Content != "static content" {
		t.Errorf("static secret modified unexpectedly: %q", got.Secrets["static"].Content)
	}

	if p.Secrets["app-cert"].Content != certPEM {
		t.Error("original project secret modified")
	}
}

func TestWithNormalizedEnvValues_EmptyNormMap_ReturnsOriginal(t *testing.T) {
	t.Parallel()

	p := &types.Project{Services: types.Services{"a": {Name: "a"}}}

	if got := WithNormalizedEnvValues(p, nil); got != p {
		t.Error("expected original project pointer for nil normMap")
	}

	if got := WithNormalizedEnvValues(p, map[string]string{}); got != p {
		t.Error("expected original project pointer for empty normMap")
	}
}

// TestWithNormalizedEnvValues_StabilizesProjectHash verifies that two projects
// that differ only in the cert PEM value (simulating consecutive resolutions
// of the same pki-role ref) produce the same hash after normalization.
func TestWithNormalizedEnvValues_StabilizesProjectHash(t *testing.T) {
	t.Parallel()

	ref := "pki-role:pki:my-role:app.example.com"
	cert1 := "-----BEGIN CERTIFICATE-----\ncert-serial-1\n-----END CERTIFICATE-----\n"
	cert2 := "-----BEGIN CERTIFICATE-----\ncert-serial-2\n-----END CERTIFICATE-----\n"

	makeProject := func(certPEM string) *types.Project {
		return &types.Project{
			Services: types.Services{
				"app": {
					Name:        "app",
					Image:       "myapp:latest",
					Environment: types.MappingWithEquals{"CERT": new(certPEM)},
				},
			},
		}
	}

	norm1 := WithNormalizedEnvValues(makeProject(cert1), map[string]string{cert1: ref})
	norm2 := WithNormalizedEnvValues(makeProject(cert2), map[string]string{cert2: ref})

	h1, err := ProjectHash(norm1, "")
	if err != nil {
		t.Fatalf("ProjectHash error: %v", err)
	}

	h2, err := ProjectHash(norm2, "")
	if err != nil {
		t.Fatalf("ProjectHash error: %v", err)
	}

	if h1 != h2 {
		t.Errorf("hashes differ after normalization (cert re-issue caused spurious hash change): %q vs %q", h1, h2)
	}

	// Sanity check: without normalization the hashes DO differ.
	rawH1, _ := ProjectHash(makeProject(cert1), "")
	rawH2, _ := ProjectHash(makeProject(cert2), "")

	if rawH1 == rawH2 {
		t.Error("expected raw hashes to differ when cert PEM changes (test setup incorrect)")
	}
}

// Compose resolves every relative path in a project file against the directory the
// project was loaded from. Artifacts are published per revision, so that directory
// differs for every commit and would otherwise change the hash of a stack whose
// content was never touched, redeploying every project on every commit.
func TestProjectHash_IgnoresSourceRootInResolvedPaths(t *testing.T) {
	t.Parallel()

	makeProject := func(root string) *types.Project {
		return &types.Project{
			WorkingDir: root + "/stacks/app",
			Services: types.Services{
				"app": {
					Name: "app",
					Volumes: []types.ServiceVolumeConfig{
						{Type: "bind", Source: root + "/stacks/app/data", Target: "/data"},
					},
					EnvFiles: []types.EnvFile{
						{Path: root + "/stacks/app/app.env"},
					},
					Build: &types.BuildConfig{Context: root + "/stacks/app"},
				},
			},
			Configs: types.Configs{
				"cfg": {File: root + "/shared/cfg.txt"},
			},
			Secrets: types.Secrets{
				"sec": {File: root + "/shared/sec.txt"},
			},
		}
	}

	rootA := "/data/github.com/kimdre/homelab/artifacts/aaaaaaaa"
	rootB := "/data/github.com/kimdre/homelab/artifacts/bbbbbbbb"

	hashA, err := ProjectHash(makeProject(rootA), rootA)
	if err != nil {
		t.Fatalf("ProjectHash(rootA) error: %v", err)
	}

	hashB, err := ProjectHash(makeProject(rootB), rootB)
	if err != nil {
		t.Fatalf("ProjectHash(rootB) error: %v", err)
	}

	if hashA != hashB {
		t.Fatalf("expected identical hashes for identical content published under different revisions, got %q and %q", hashA, hashB)
	}

	// A real path change inside the source tree must still be detected.
	changed := makeProject(rootB)
	changed.Configs["cfg"] = types.ConfigObjConfig{File: rootB + "/shared/other.txt"}

	changedHash, err := ProjectHash(changed, rootB)
	if err != nil {
		t.Fatalf("ProjectHash(changed) error: %v", err)
	}

	if changedHash == hashB {
		t.Fatal("expected hash to change when a referenced file path changes")
	}
}
