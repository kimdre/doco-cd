package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"slices"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/containerd/errdefs"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/kimdre/doco-cd/internal/selfupdate"
	internaltest "github.com/kimdre/doco-cd/internal/test"
)

// ContainerDiff returns the configured filesystem changes.
func (c *stagingApplierClient) ContainerDiff(context.Context, string, client.ContainerDiffOptions) (client.ContainerDiffResult, error) {
	return client.ContainerDiffResult{Changes: c.changes}, c.diffErr
}

// ContainerStatPath reports a regular file unless the path is a configured directory.
func (c *stagingApplierClient) ContainerStatPath(
	_ context.Context, _ string, opts client.ContainerStatPathOptions,
) (client.ContainerStatPathResult, error) {
	stat := container.PathStat{Name: opts.Path}
	if slices.Contains(c.directories, opts.Path) {
		stat.Mode = fs.ModeDir | 0o755
	}

	return client.ContainerStatPathResult{Stat: stat}, nil
}

// CopyFromContainer returns an archive that holds one file.
func (c *stagingApplierClient) CopyFromContainer(
	context.Context, string, client.CopyFromContainerOptions,
) (client.CopyFromContainerResult, error) {
	var archive bytes.Buffer

	writer := tar.NewWriter(&archive)
	if err := writer.WriteHeader(&tar.Header{Name: "file", Typeflag: tar.TypeReg, Mode: 0o400}); err != nil {
		return client.CopyFromContainerResult{}, err
	}

	return client.CopyFromContainerResult{Content: io.NopCloser(&archive)}, writer.Close()
}

// CopyToContainer records the files that the clone receives before it starts.
func (c *stagingApplierClient) CopyToContainer(
	_ context.Context, id string, opts client.CopyToContainerOptions,
) (client.CopyToContainerResult, error) {
	if c.copyErr != nil {
		return client.CopyToContainerResult{}, c.copyErr
	}

	if id != "clone" {
		return client.CopyToContainerResult{}, errors.New("files copied to the wrong container")
	}

	reader := tar.NewReader(opts.Content)

	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return client.CopyToContainerResult{}, nil
		}

		if err != nil {
			return client.CopyToContainerResult{}, err
		}

		if c.startCalls == 0 {
			c.copiedBeforeStart = append(c.copiedBeforeStart, opts.DestinationPath+header.Name)
		}
	}
}

// TestFindInjectedFiles checks that only secrets and configs in the writable
// layer are selected, and never files on a mount.
func TestFindInjectedFiles(t *testing.T) {
	inspect := applierSourceInspect()
	inspect.Config.Env = []string{"TOKEN_FILE=/etc/app/token", "LOG_PATH=/tmp/cache", "OTHER_FILE=/root"}
	inspect.Mounts = []container.MountPoint{
		{Destination: "/run/secrets/bound"},
		{Destination: "/var/run/secrets/legacy"},
		{Destination: "/data"},
	}

	fake := &stagingApplierClient{
		directories: []string{"/root"},
		changes: []container.FilesystemChange{
			{Kind: container.ChangeAdd, Path: "/run/secrets"},
			{Kind: container.ChangeAdd, Path: "/run/secrets/token"},
			{Kind: container.ChangeAdd, Path: "/run/secrets/bound"},
			{Kind: container.ChangeAdd, Path: "/run/secrets/legacy"},
			{Kind: container.ChangeDelete, Path: "/run/secrets/deleted"},
			{Kind: container.ChangeModify, Path: "/etc/app/token"},
			{Kind: container.ChangeAdd, Path: "/app.yml"},
			{Kind: container.ChangeAdd, Path: "/etc/app/config"},
			{Kind: container.ChangeAdd, Path: "/data/config"},
			{Kind: container.ChangeModify, Path: "/root"},
			{Kind: container.ChangeAdd, Path: "/tmp/cache"},
		},
	}

	targets := injectedFileTargets(types.ServiceConfig{
		Secrets: []types.ServiceSecretConfig{{Source: "token"}, {Source: "other", Target: "other"}},
		Configs: []types.ServiceConfigObjConfig{{Source: "app.yml"}, {Source: "data", Target: "/data/config"}, {Source: "cfg", Target: "etc/app/config"}},
	})

	files, err := findInjectedFiles(t.Context(), fake, inspect, targets, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"/app.yml", "/etc/app/config", "/etc/app/token", "/run/secrets/token"}
	if !slices.Equal(files, want) {
		t.Errorf("findInjectedFiles() = %v, want %v", files, want)
	}

	inspect.Mounts = append(inspect.Mounts, container.MountPoint{Destination: "/var/run"})

	files, err = findInjectedFiles(t.Context(), fake, inspect, nil, slog.Default())
	if err != nil || !slices.Equal(files, []string{"/etc/app/token"}) {
		t.Fatalf("with /var/run mounted: got %v, %v; want only the unmounted token", files, err)
	}
}

// TestStageSelfApplierInjectedFiles checks that the clone receives the files
// before it starts, and that a failed copy prevents the start.
func TestStageSelfApplierInjectedFiles(t *testing.T) {
	const secret = "/run/secrets/token"

	for _, tc := range []struct {
		name      string
		diffErr   error
		digest    string
		copyErr   error
		wantErr   bool
		wantFiles []string
	}{
		{name: "copied before start", wantFiles: []string{secret}},
		{name: "copy failure aborts", copyErr: errors.New("copy failed"), wantErr: true},
		{name: "diff failure aborts", diffErr: errors.New("diff failed"), wantErr: true},
		{name: "denied diff continues", diffErr: errdefs.ErrPermissionDenied},
		{name: "denied diff with injected content aborts", diffErr: errdefs.ErrPermissionDenied, digest: "present", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := selfupdate.NewStore(t.TempDir())

			record := selfupdate.Record{
				ID: "files", State: selfupdate.StateStaged, Strategy: selfupdate.StrategyApplier,
				Stack: "self-stack", Predecessor: selfupdate.ContainerRef{ID: "old"},
			}
			if err := store.Create(&record); err != nil {
				t.Fatal(err)
			}

			source := applierSourceInspect()
			source.Config.Labels[DocoCDLabels.Deployment.ContentDigest] = tc.digest
			fake := &stagingApplierClient{
				source:  &source,
				changes: []container.FilesystemChange{{Kind: container.ChangeAdd, Path: secret}},
				diffErr: tc.diffErr,
				copyErr: tc.copyErr,
			}

			err := stageSelfApplier(t.Context(), fake, store, "old", "", nil, &record, slog.New(slog.DiscardHandler))
			if tc.wantErr {
				if err == nil || fake.startCalls != 0 {
					t.Fatalf("stage = %v with %d starts; want an error before the start", err, fake.startCalls)
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}

			if !slices.Equal(fake.copiedBeforeStart, tc.wantFiles) {
				t.Errorf("files copied before the start = %v, want %v", fake.copiedBeforeStart, tc.wantFiles)
			}

			// The applier reads the paths from the journal for a rollback.
			saved, err := store.Load(record.ID)
			if err != nil || !slices.Equal(saved.InjectedFiles, tc.wantFiles) {
				t.Errorf("journaled files = %v, %v; want %v", saved.InjectedFiles, err, tc.wantFiles)
			}
		})
	}
}

const selfInjectedFilesYAML = `
services:
  app:
    image: alpine:3.22
    command: ["sleep", "600"]
    environment:
      TOKEN_FILE: /etc/app/token
    depends_on: [sidecar]
    configs:
      - source: token
        target: /etc/app/token
        uid: "1234"
        gid: "2345"
        mode: 0440
      - source: token
        target: /run/secrets/token
  sidecar:
    image: alpine:3.22
    command: ["sleep", "600"]
configs:
  token:
    content: injected-value
`

// readContainerFile returns the header and content of one container file.
func readContainerFile(ctx context.Context, t *testing.T, cli client.APIClient, id, file string) (*tar.Header, string) {
	t.Helper()

	result, err := cli.CopyFromContainer(ctx, id, client.CopyFromContainerOptions{SourcePath: file})
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	defer result.Content.Close() // nolint:errcheck

	reader := tar.NewReader(result.Content)

	header, err := reader.Next()
	if err != nil {
		t.Fatal(err)
	}

	content, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}

	return header, string(content)
}

// TestSelfUpdateIntegration_InjectedFiles checks against a real daemon that the
// clone and the successor hold the injected files.
func TestSelfUpdateIntegration_InjectedFiles(t *testing.T) {
	requireSelfUpdateIntegrationGate(t)

	ctx := t.Context()
	stackName := internaltest.ConvertTestName(t.Name())
	stack := internaltest.ComposeUp(ctx, t, internaltest.WithName(stackName), internaltest.WithYAML(selfInjectedFilesYAML))

	inspectContainer := func(t *testing.T, id string) container.InspectResponse {
		t.Helper()

		result, err := stack.Client.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}

		return result.Container
	}

	assertFiles := func(t *testing.T, id, want string) {
		t.Helper()

		header, content := readContainerFile(ctx, t, stack.Client, id, "/etc/app/token")
		if content != want || header.Uid != 1234 || header.Gid != 2345 || header.Mode&0o777 != 0o440 {
			t.Errorf("token = %q with %d:%d %o; want %q with 1234:2345 440",
				content, header.Uid, header.Gid, header.Mode&0o777, want)
		}

		if _, content = readContainerFile(ctx, t, stack.Client, id, "/run/secrets/token"); content != want {
			t.Errorf("secret = %q, want %q", content, want)
		}
	}

	predecessorID := stack.ServiceContainerID(ctx, t, "app")
	predecessor := inspectContainer(t, predecessorID)

	t.Run("clone", func(t *testing.T) {
		files, err := findInjectedFiles(ctx, stack.Client, predecessor, nil, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}

		if want := []string{"/etc/app/token", "/run/secrets/token"}; !slices.Equal(files, want) {
			t.Fatalf("findInjectedFiles() = %v, want %v", files, want)
		}

		clone, err := stack.Client.ContainerCreate(ctx, BuildSelfApplierCreate(predecessor, "files", stackName, false))
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			_, _ = stack.Client.ContainerRemove(context.WithoutCancel(ctx), clone.ID, client.ContainerRemoveOptions{Force: true})
		})

		if err = copyInjectedFiles(ctx, stack.Client, predecessorID, clone.ID, files); err != nil {
			t.Fatal(err)
		}

		assertFiles(t, clone.ID, "injected-value")
	})

	t.Run("successor", func(t *testing.T) {
		project := loadSelfUpdateProject(ctx, t, stackName, selfInjectedFilesYAML)
		token := project.Configs["token"]
		token.Content = "rotated"
		project.Configs["token"] = token
		app := project.Services["app"]
		scale := 2
		app.Scale = &scale
		project.Services["app"] = app

		if err := stack.Service.Create(ctx, project, api.CreateOptions{
			Services:             []string{"app"},
			Recreate:             api.RecreateNever,
			RecreateDependencies: api.RecreateNever,
			IgnoreOrphans:        true,
			QuietPull:            true,
		}); err != nil {
			t.Fatal(err)
		}

		// A stopped dependency must neither block the start nor be started.
		sidecarID := stack.ServiceContainerID(ctx, t, "sidecar")
		if _, err := stack.Client.ContainerKill(ctx, sidecarID, client.ContainerKillOptions{Signal: "KILL"}); err != nil {
			t.Fatal(err)
		}

		if err := startSelfService(ctx, stack.Service, project, "app"); err != nil {
			t.Fatal(err)
		}

		containers := selfUpdateStackContainers(ctx, t, stack.Client, stackName, "app")
		if len(containers) != 2 {
			t.Fatalf("got %d app containers, want 2", len(containers))
		}

		for _, c := range containers {
			if c.State != container.StateRunning {
				t.Errorf("container %s is %s, want running", c.ID, c.State)
			}

			if c.ID == predecessorID {
				assertFiles(t, c.ID, "injected-value")
			} else {
				assertFiles(t, c.ID, "rotated")
			}
		}

		if inspectContainer(t, predecessorID).State.StartedAt != predecessor.State.StartedAt {
			t.Error("starting the successor restarted the predecessor")
		}

		if inspectContainer(t, sidecarID).State.Running {
			t.Error("starting the successor started its dependency")
		}
	})
}
