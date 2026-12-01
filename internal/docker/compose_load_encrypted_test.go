package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	agekey "filippo.io/age"
	"github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/loader"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/getsops/sops/v3/age"
	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/kimdre/doco-cd/internal/encryption"
	"github.com/kimdre/doco-cd/internal/filesystem"
	"github.com/kimdre/doco-cd/internal/source/store"
)

func useUnrelatedAgeKey(t *testing.T) {
	t.Helper()

	identity, err := agekey.GenerateX25519Identity()
	if err != nil {
		t.Fatalf("generate unrelated age key: %v", err)
	}

	t.Setenv(age.SopsAgeKeyEnv, identity.String())
}

func TestComposeValidationFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "included.yaml")
	colonPath := filepath.Join(dir, "a: b", "included.yaml")
	cause := errors.New(" additional properties 'sops' not allowed")

	validation := fmt.Errorf("validating %s: %w", path, cause)

	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "validation error", err: validation, want: path},
		{name: "wrapped error", err: fmt.Errorf("failed to load: %w", validation), want: path},
		{name: "path contains separator", err: fmt.Errorf("validating %s: %w", colonPath, cause), want: colonPath},
		{name: "validation text only", err: errors.New(validation.Error())},
		{name: "path in unrelated error", err: fmt.Errorf("cannot open validating %s: %w", path, cause)},
		{name: "relative path", err: fmt.Errorf("validating included.yaml: %w", cause)},
		{name: "nil error"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := composeValidationFile(tt.err); got != tt.want {
				t.Fatalf("composeValidationFile() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestExplainEncryptedComposeFile_Plaintext(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "included.yaml")
	if err := os.WriteFile(path, []byte("services: {}\nsops: {}\n"), filesystem.PermOwner); err != nil {
		t.Fatal(err)
	}

	orig := fmt.Errorf("validating %s: %w", path, errors.New(" additional properties 'sops' not allowed"))
	if got := explainEncryptedComposeFile(orig); got != orig { //nolint:errorlint // The identical error must be returned.
		t.Fatalf("explainEncryptedComposeFile() = %v, want the original error", got)
	}
}

func TestExplainEncryptedComposeFile_NoValidationFile(t *testing.T) {
	t.Parallel()

	orig := errors.New("failed to read compose file")
	if got := explainEncryptedComposeFile(orig); got != orig { //nolint:errorlint // The identical error must be returned.
		t.Fatalf("explainEncryptedComposeFile() = %v, want the original error", got)
	}
}

// TestExplainEncryptedComposeFile_EncryptedFile does not check the reason, which depends on the SOPS key of the test process.
func TestExplainEncryptedComposeFile_EncryptedFile(t *testing.T) {
	t.Parallel()

	fixture, err := os.ReadFile("../encryption/testdata/encrypted.yaml")
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "included.yaml")
	writeTestFiles(t, dir, map[string]string{"included.yaml": string(fixture)})

	orig := fmt.Errorf("validating %s: %w", path, errors.New(" additional properties 'sops' not allowed"))

	got := explainEncryptedComposeFile(orig)
	if !errors.Is(got, ErrComposeFileEncrypted) {
		t.Fatalf("explainEncryptedComposeFile() = %v, want ErrComposeFileEncrypted", got)
	}

	if !errors.Is(got, orig) {
		t.Fatalf("explainEncryptedComposeFile() = %v, want it to wrap the original error", got)
	}

	if !strings.Contains(got.Error(), path) {
		t.Fatalf("explainEncryptedComposeFile() = %q, want it to contain %q", got, path)
	}
}

const encryptedIncludeTestChild = "DOCO_CD_TEST_ENCRYPTED_INCLUDE_CHILD"

func runEncryptedIncludeTest(t *testing.T) {
	t.Helper()

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	// Key detection is cached per process. Isolate each case from other tests and the host's SOPS config.
	filter := "^" + strings.ReplaceAll(t.Name(), "/", "$/^") + "$"
	cmd := exec.CommandContext(t.Context(), executable, "-test.run="+filter) // #nosec G204: run a subtest of this test binary.
	home := t.TempDir()
	cmd.Env = []string{encryptedIncludeTestChild + "=1", "HOME=" + home, "XDG_CONFIG_HOME=" + home}

	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("isolated test failed: %v\n%s", err, output)
	}
}

func TestLoadCompose_IncludedEncryptedFile(t *testing.T) {
	child := os.Getenv(encryptedIncludeTestChild) == "1"
	if !child {
		t.Parallel()
	}

	fixture, err := os.ReadFile("../encryption/testdata/encrypted.yaml")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name       string
		content    []byte
		setupKey   func(t *testing.T)
		wantReason string
	}{
		{
			name:       "no key configured",
			content:    fixture,
			wantReason: "no SOPS key is configured",
		},
		{
			name:       "decryptable file",
			content:    fixture,
			setupKey:   encryption.SetupAgeKeyEnvVar,
			wantReason: "it was not decrypted when doco-cd fetched the source",
		},
		{
			name:       "no matching key",
			content:    fixture,
			setupKey:   useUnrelatedAgeKey,
			wantReason: "SOPS could not retrieve the data key",
		},
		{
			name:       "integrity failure",
			content:    append([]byte("unexpected_unencrypted: tampered\n"), fixture...),
			setupKey:   encryption.SetupAgeKeyEnvVar,
			wantReason: "decryption failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !child {
				runEncryptedIncludeTest(t)

				return
			}

			if tt.setupKey != nil {
				tt.setupKey(t)
			}

			dir := t.TempDir()
			includedPath := filepath.Join(dir, "included.yaml")

			if err := os.WriteFile(includedPath, tt.content, filesystem.PermOwner); err != nil {
				t.Fatal(err)
			}

			composePath := filepath.Join(dir, "compose.yaml")
			compose := "include:\n  - included.yaml\nservices:\n  app:\n    image: alpine\n"

			if err := os.WriteFile(composePath, []byte(compose), filesystem.PermOwner); err != nil {
				t.Fatal(err)
			}

			_, err := LoadCompose(t.Context(), nil, dir, dir, "encrypted-include", []string{composePath},
				nil, nil, map[string]string{}, ComposeLoadOptions{})
			if err == nil {
				t.Fatal("LoadCompose() error = nil, want an error")
			}

			if !errors.Is(err, ErrComposeFileEncrypted) {
				t.Fatalf("LoadCompose() error = %v, want ErrComposeFileEncrypted", err)
			}

			msg := err.Error()
			for _, want := range []string{includedPath, tt.wantReason, "additional properties", "'sops'"} {
				if !strings.Contains(msg, want) {
					t.Errorf("LoadCompose() error = %q, want it to contain %q", msg, want)
				}
			}

			got, readErr := os.ReadFile(includedPath) // #nosec G304: path is in the test temp directory.
			if readErr != nil {
				t.Fatal(readErr)
			}

			if !bytes.Equal(got, tt.content) {
				t.Error("LoadCompose() changed the included encrypted file")
			}
		})
	}
}

const extendsComposeFile = "services:\n  app:\n    extends:\n      file: %s\n      service: base\n"

func writeTestFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()

	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(content), filesystem.PermOwner); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLoadCompose_EncryptedExtendsFile(t *testing.T) {
	child := os.Getenv(encryptedIncludeTestChild) == "1"
	if !child {
		t.Parallel()
	}

	fixture, err := os.ReadFile("testdata/encrypted-extends-base.yaml")
	if err != nil {
		t.Fatal(err)
	}

	// The typed fixture sets int, bool, and port values, which compose-go cannot load while they are encrypted.
	typedFixture, err := os.ReadFile("testdata/encrypted-extends-typed.yaml")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name       string
		content    []byte
		setupKey   func(t *testing.T)
		wantReason string
		// wantLoadError is the part of the compose-go load error that the error must keep.
		wantLoadError string
	}{
		{
			name:       "no key configured",
			content:    fixture,
			wantReason: "no SOPS key is configured",
		},
		{
			name:       "decryptable file",
			content:    fixture,
			setupKey:   encryption.SetupAgeKeyEnvVar,
			wantReason: "it was not decrypted when doco-cd fetched the source",
		},
		{
			name:       "no matching key",
			content:    fixture,
			setupKey:   useUnrelatedAgeKey,
			wantReason: "SOPS could not retrieve the data key",
		},
		{
			name:       "integrity failure",
			content:    append([]byte("unexpected_unencrypted: tampered\n"), fixture...),
			setupKey:   encryption.SetupAgeKeyEnvVar,
			wantReason: "decryption failed",
		},
		{
			name:          "typed values without key",
			content:       typedFixture,
			wantReason:    "no SOPS key is configured",
			wantLoadError: "original error: ",
		},
		{
			name:          "typed values decryptable file",
			content:       typedFixture,
			setupKey:      encryption.SetupAgeKeyEnvVar,
			wantReason:    "it was not decrypted when doco-cd fetched the source",
			wantLoadError: "original error: ",
		},
		{
			name:          "typed values with unrelated key",
			content:       typedFixture,
			setupKey:      useUnrelatedAgeKey,
			wantReason:    "SOPS could not retrieve the data key",
			wantLoadError: "original error: ",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !child {
				runEncryptedIncludeTest(t)

				return
			}

			if tt.setupKey != nil {
				tt.setupKey(t)
			}

			dir := t.TempDir()
			basePath := filepath.Join(dir, "base.yaml")
			writeTestFiles(t, dir, map[string]string{
				"base.yaml":    string(tt.content),
				"compose.yaml": fmt.Sprintf(extendsComposeFile, "base.yaml"),
			})

			_, err := LoadCompose(t.Context(), nil, dir, dir, "encrypted-extends", []string{filepath.Join(dir, "compose.yaml")},
				nil, nil, map[string]string{}, ComposeLoadOptions{})
			if !errors.Is(err, ErrComposeFileEncrypted) {
				t.Fatalf("LoadCompose() error = %v, want ErrComposeFileEncrypted", err)
			}

			msg := err.Error()
			for _, want := range []string{basePath, tt.wantReason, "extends of service app", tt.wantLoadError} {
				if !strings.Contains(msg, want) {
					t.Errorf("LoadCompose() error = %q, want it to contain %q", msg, want)
				}
			}

			got, readErr := os.ReadFile(basePath) // #nosec G304: path is in the test temp directory.
			if readErr != nil {
				t.Fatal(readErr)
			}

			if !bytes.Equal(got, tt.content) {
				t.Error("LoadCompose() changed the encrypted extends file")
			}
		})
	}
}

func TestLoadCompose_EncryptedExtendsFileLayouts(t *testing.T) {
	child := os.Getenv(encryptedIncludeTestChild) == "1"
	if !child {
		t.Parallel()
	}

	fixture, err := os.ReadFile("testdata/encrypted-extends-base.yaml")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name      string
		files     map[string]string
		encrypted string
		service   string
	}{
		{
			name: "extends chain",
			files: map[string]string{
				"compose.yaml":       fmt.Sprintf(extendsComposeFile, "middle/middle.yaml"),
				"middle/middle.yaml": "services:\n  base:\n    extends:\n      file: ../secret/base.yaml\n      service: base\n",
				"secret/base.yaml":   string(fixture),
			},
			encrypted: "secret/base.yaml",
			service:   "app",
		},
		{
			name: "extends in included file",
			files: map[string]string{
				"compose.yaml":          "include:\n  - included/compose.yaml\n",
				"included/compose.yaml": fmt.Sprintf(extendsComposeFile, "base.yaml"),
				"included/base.yaml":    string(fixture),
			},
			encrypted: "included/base.yaml",
			service:   "app",
		},
		{
			name: "extends in same file",
			files: map[string]string{
				"compose.yaml": "services:\n  app:\n    extends: middle\n" +
					"  middle:\n    extends:\n      file: base.yaml\n      service: base\n",
				"base.yaml": string(fixture),
			},
			encrypted: "base.yaml",
			service:   "middle",
		},
		{
			name: "include with project directory",
			files: map[string]string{
				"compose.yaml":     "include:\n  - path: sub/compose.yaml\n    project_directory: other\n",
				"sub/compose.yaml": fmt.Sprintf(extendsComposeFile, "base.yaml"),
				"other/base.yaml":  string(fixture),
			},
			encrypted: "other/base.yaml",
			service:   "app",
		},
		{
			// The service other in middle.yaml extends the encrypted file, but app extends only base.
			// The literal SOPS value in app starts the check, which must not report the file.
			name: "encrypted file extended by another service",
			files: map[string]string{
				"compose.yaml": "services:\n  app:\n    extends:\n      file: middle.yaml\n      service: base\n" +
					"    environment:\n      FOO: \"ENC[AES256_GCM,data:abc]\"\n",
				"middle.yaml": "services:\n  base:\n    image: alpine\n" +
					"  other:\n    extends:\n      file: base.yaml\n      service: base\n",
				"base.yaml": string(fixture),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !child {
				runEncryptedIncludeTest(t)

				return
			}

			dir := t.TempDir()
			writeTestFiles(t, dir, tt.files)

			_, err := LoadCompose(t.Context(), nil, dir, dir, "encrypted-extends", []string{filepath.Join(dir, "compose.yaml")},
				nil, nil, map[string]string{}, ComposeLoadOptions{})
			if tt.encrypted == "" {
				if err != nil {
					t.Fatalf("LoadCompose() error = %v, want nil", err)
				}

				return
			}

			if !errors.Is(err, ErrComposeFileEncrypted) {
				t.Fatalf("LoadCompose() error = %v, want ErrComposeFileEncrypted", err)
			}

			msg := err.Error()
			for _, want := range []string{filepath.Join(dir, tt.encrypted), "no SOPS key is configured", "extends of service " + tt.service} {
				if !strings.Contains(msg, want) {
					t.Errorf("LoadCompose() error = %q, want it to contain %q", msg, want)
				}
			}
		})
	}
}

// fakeResourceLoader loads a reference with prefix from the directory dir.
type fakeResourceLoader struct {
	prefix, dir string
}

func (l fakeResourceLoader) Accept(resource string) bool {
	return strings.HasPrefix(resource, l.prefix)
}

func (l fakeResourceLoader) Load(_ context.Context, resource string) (string, error) {
	name := strings.TrimPrefix(resource, l.prefix)
	if name == "fail" {
		return "", errors.New("load failed")
	}

	return filepath.Join(l.dir, name), nil
}

func (l fakeResourceLoader) Dir(resource string) string {
	return filepath.Dir(filepath.Join(l.dir, strings.TrimPrefix(resource, l.prefix)))
}

func TestFindEncryptedExtendsFile(t *testing.T) {
	t.Parallel()

	fixture, err := os.ReadFile("testdata/encrypted-extends-base.yaml")
	if err != nil {
		t.Fatal(err)
	}

	const extendsBaseFile = "services:\n  base:\n    extends:\n      file: %s\n      service: base\n"

	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		"plain.yaml":   "services:\n  base:\n    image: alpine\n",
		"cycle-a.yaml": fmt.Sprintf(extendsBaseFile, "cycle-b.yaml"),
		"cycle-b.yaml": fmt.Sprintf(extendsBaseFile, "cycle-a.yaml"),
		"remote.yaml":  fmt.Sprintf(extendsComposeFile, "oci://example.com/compose:latest"),
		"chain.yaml":   fmt.Sprintf(extendsComposeFile, "sub/encrypted.yaml"),
		"same.yaml": "services:\n  app:\n    extends: middle\n" +
			"  middle:\n    extends:\n      service: base\n" +
			"  base:\n    extends:\n      file: sub/encrypted.yaml\n      service: base\n",
		"unrelated.yaml": "services:\n  base:\n    image: alpine\n" +
			"  other:\n    extends:\n      file: sub/encrypted.yaml\n      service: base\n",
		"sub/encrypted.yaml": string(fixture),
		"invalid.yaml":       "services: [\n",
		"no-service.yaml":    "services:\n  app:\n    extends:\n      file: sub/encrypted.yaml\n",
		"absolute.yaml":      fmt.Sprintf(extendsComposeFile, filepath.Join(dir, "sub", "encrypted.yaml")),
		"remote-chain.yaml":  fmt.Sprintf(extendsComposeFile, "fake://sub/encrypted.yaml"),
		"remote-fail.yaml":   fmt.Sprintf(extendsComposeFile, "fake://fail"),
		"remote-nested.yaml": fmt.Sprintf(extendsComposeFile, "fake://sub/relative.yaml"),
		"sub/relative.yaml":  fmt.Sprintf(extendsBaseFile, "encrypted.yaml"),
	})

	tests := []struct {
		file       string
		service    string
		want       string
		wantRemote string
	}{
		{file: "plain.yaml", service: "base"},
		{file: "cycle-a.yaml", service: "base"},
		{file: "remote.yaml", service: "app"},
		{file: "missing.yaml", service: "base"},
		{file: "chain.yaml", service: "app", want: "sub/encrypted.yaml"},
		{file: "chain.yaml", service: "missing"},
		{file: "same.yaml", service: "app", want: "sub/encrypted.yaml"},
		{file: "unrelated.yaml", service: "base"},
		{file: "unrelated.yaml", service: "other", want: "sub/encrypted.yaml"},
		{file: "sub/encrypted.yaml", service: "base", want: "sub/encrypted.yaml"},
		{file: "invalid.yaml", service: "base"},
		{file: "no-service.yaml", service: "app"},
		{file: "absolute.yaml", service: "app", want: "sub/encrypted.yaml"},
		{file: "remote-chain.yaml", service: "app", want: "sub/encrypted.yaml", wantRemote: "fake://sub/encrypted.yaml"},
		{file: "remote-fail.yaml", service: "app"},
		{file: "remote-nested.yaml", service: "app", want: "sub/encrypted.yaml", wantRemote: "fake://sub/relative.yaml"},
	}

	loaders := []loader.ResourceLoader{fakeResourceLoader{prefix: "fake://", dir: dir}}

	for _, tt := range tests {
		t.Run(tt.file+"/"+tt.service, func(t *testing.T) {
			t.Parallel()

			want := ""
			if tt.want != "" {
				want = filepath.Join(dir, tt.want)
			}

			walk := extendsWalk{ctx: t.Context(), loaders: loaders, visited: map[string]bool{}}

			got, remote := walk.find(filepath.Join(dir, tt.file), "", tt.service)
			if got != want || remote != tt.wantRemote {
				t.Fatalf("find() = %q, %q, want %q, %q", got, remote, want, tt.wantRemote)
			}
		})
	}
}

func TestExtendsWalkResolve(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	walk := extendsWalk{ctx: t.Context(), loaders: []loader.ResourceLoader{fakeResourceLoader{prefix: "fake://", dir: dir}}}

	tests := []struct {
		ref, dir, parentRemote string
		want, wantRemote       string
	}{
		{ref: filepath.Join(dir, "a.yaml"), parentRemote: "fake://p.yaml", want: filepath.Join(dir, "a.yaml")},
		{ref: "fake://a.yaml", want: filepath.Join(dir, "a.yaml"), wantRemote: "fake://a.yaml"},
		{ref: "fake://fail", dir: dir},
		{ref: "oci://example.com/compose:latest"},
		{ref: "a.yaml", dir: dir, parentRemote: "fake://p.yaml", want: filepath.Join(dir, "a.yaml"), wantRemote: "fake://p.yaml"},
	}

	for _, tt := range tests {
		t.Run(tt.ref, func(t *testing.T) {
			t.Parallel()

			got, remote := walk.resolve(tt.ref, tt.dir, tt.parentRemote)
			if got != tt.want || remote != tt.wantRemote {
				t.Fatalf("resolve() = %q, %q, want %q, %q", got, remote, tt.want, tt.wantRemote)
			}
		})
	}
}

// TestEncryptedFileReason does not set a SOPS key. The reason for an encrypted file depends on
// the SOPS key of the test process, so the test checks only that a reason is returned.
func TestEncryptedFileReason(t *testing.T) {
	t.Parallel()

	fixture, err := os.ReadFile("testdata/encrypted-extends-base.yaml")
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	writeTestFiles(t, dir, map[string]string{
		"plain.yaml":     "services:\n  base:\n    image: alpine\n",
		"encrypted.yaml": string(fixture),
		"sub/file.yaml":  "services: {}\n",
	})

	tests := []struct {
		name          string
		file          string
		remote        bool
		wantEncrypted bool
	}{
		{name: "missing file", file: "missing.yaml"},
		{name: "directory", file: "sub"},
		{name: "plaintext file", file: "plain.yaml"},
		{name: "encrypted file", file: "encrypted.yaml", wantEncrypted: true},
		{name: "encrypted remote file", file: "encrypted.yaml", remote: true, wantEncrypted: true},
	}

	reasons := []string{
		"no SOPS key is configured",
		"it was not decrypted when doco-cd fetched the source",
		"it was not decrypted when doco-cd loaded the remote reference",
		"SOPS could not retrieve the data key",
		"decryption failed",
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reason, encrypted := encryptedFileReason(filepath.Join(dir, tt.file), tt.remote)
			if encrypted != tt.wantEncrypted {
				t.Fatalf("encryptedFileReason() encrypted = %t, want %t", encrypted, tt.wantEncrypted)
			}

			if !tt.wantEncrypted {
				if reason != "" {
					t.Fatalf("encryptedFileReason() reason = %q, want an empty reason", reason)
				}

				return
			}

			if !slices.ContainsFunc(reasons, func(want string) bool { return strings.HasPrefix(reason, want) }) {
				t.Fatalf("encryptedFileReason() reason = %q, want it to start with one of %q", reason, reasons)
			}
		})
	}
}

// loadTestProject loads compose.yaml in dir with resolved paths, as LoadCompose does.
func loadTestProject(t *testing.T, dir string) (*cli.ProjectOptions, *types.Project) {
	t.Helper()

	options := newTestProjectOptions(t, dir)

	project, err := options.LoadProject(t.Context())
	if err != nil {
		t.Fatalf("LoadProject() error = %v", err)
	}

	return options, project
}

// newTestProjectOptions returns the options to load compose.yaml in dir with resolved paths, as LoadCompose does.
func newTestProjectOptions(t *testing.T, dir string) *cli.ProjectOptions {
	t.Helper()

	options, err := cli.NewProjectOptions([]string{filepath.Join(dir, "compose.yaml")},
		cli.WithName("extends-check"),
		cli.WithWorkingDirectory(dir),
		cli.WithInterpolation(true),
		cli.WithResolvedPaths(true),
	)
	if err != nil {
		t.Fatal(err)
	}

	return options
}

// TestExplainEncryptedLoadError does not check the reason, which depends on the SOPS key of the test process.
func TestExplainEncryptedLoadError(t *testing.T) {
	t.Parallel()

	typedFixture, err := os.ReadFile("testdata/encrypted-extends-typed.yaml")
	if err != nil {
		t.Fatal(err)
	}

	includeFixture, err := os.ReadFile("../encryption/testdata/encrypted.yaml")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name  string
		files map[string]string
		// err replaces the error of loading compose.yaml.
		err           error
		wantEncrypted string
	}{
		{
			name: "no SOPS value in error",
			files: map[string]string{
				"compose.yaml": "services:\n  app:\n    image: alpine\n",
			},
			err: errors.New("failed to read compose file"),
		},
		{
			name: "typed values in encrypted extends file",
			files: map[string]string{
				"compose.yaml": fmt.Sprintf(extendsComposeFile, "base.yaml"),
				"base.yaml":    string(typedFixture),
			},
			wantEncrypted: "base.yaml",
		},
		{
			name: "SOPS value without extends",
			files: map[string]string{
				"compose.yaml": "services:\n  app:\n    image: alpine\n    deploy:\n      replicas: \"ENC[AES256_GCM,data:abc]\"\n",
			},
		},
		{
			name: "encrypted included file",
			files: map[string]string{
				"compose.yaml":  "include:\n  - included.yaml\nservices:\n  app:\n    image: alpine\n",
				"included.yaml": string(includeFixture),
			},
			wantEncrypted: "included.yaml",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			writeTestFiles(t, dir, tt.files)

			options := newTestProjectOptions(t, dir)

			loadErr := tt.err
			if loadErr == nil {
				if _, loadErr = options.LoadProject(t.Context()); loadErr == nil {
					t.Fatal("LoadProject() error = nil, want an error")
				}
			}

			got := explainEncryptedLoadError(t.Context(), options, loadErr)

			if tt.wantEncrypted == "" {
				if got != loadErr { //nolint:errorlint // The identical error must be returned.
					t.Fatalf("explainEncryptedLoadError() = %v, want the original error", got)
				}

				return
			}

			if !errors.Is(got, ErrComposeFileEncrypted) {
				t.Fatalf("explainEncryptedLoadError() = %v, want ErrComposeFileEncrypted", got)
			}

			if !errors.Is(got, loadErr) {
				t.Fatalf("explainEncryptedLoadError() = %v, want it to wrap the original error", got)
			}

			if msg := got.Error(); !strings.Contains(msg, filepath.Join(dir, tt.wantEncrypted)) {
				t.Fatalf("explainEncryptedLoadError() = %q, want it to contain %q", msg, filepath.Join(dir, tt.wantEncrypted))
			}
		})
	}
}

func TestCheckEncryptedExtendsFiles(t *testing.T) {
	t.Parallel()

	fixture, err := os.ReadFile("testdata/encrypted-extends-base.yaml")
	if err != nil {
		t.Fatal(err)
	}

	const sopsEnvironment = "    environment:\n      FOO: \"ENC[AES256_GCM,data:abc]\"\n"

	tests := []struct {
		name  string
		files map[string]string
		// removeCompose deletes compose.yaml after the first load, so that a second load fails.
		removeCompose bool
		wantErr       string
		wantEncrypted string
	}{
		{
			// Without SOPS values the check returns before it loads the project again.
			name: "no SOPS values",
			files: map[string]string{
				"compose.yaml": fmt.Sprintf(extendsComposeFile, "base.yaml"),
				"base.yaml":    "services:\n  base:\n    image: alpine\n",
			},
			removeCompose: true,
		},
		{
			name: "SOPS value and extends in same file",
			files: map[string]string{
				"compose.yaml": "services:\n  app:\n    extends: base\n" + sopsEnvironment +
					"  base:\n    image: alpine\n",
			},
		},
		{
			name: "SOPS value and plaintext extends file",
			files: map[string]string{
				"compose.yaml": fmt.Sprintf(extendsComposeFile, "base.yaml") + sopsEnvironment,
				"base.yaml":    "services:\n  base:\n    image: alpine\n",
			},
		},
		{
			name: "SOPS value and failed second load",
			files: map[string]string{
				"compose.yaml": fmt.Sprintf(extendsComposeFile, "base.yaml") + sopsEnvironment,
				"base.yaml":    "services:\n  base:\n    image: alpine\n",
			},
			removeCompose: true,
			wantErr:       "failed to load compose project to check extends files",
		},
		{
			name: "encrypted extends file",
			files: map[string]string{
				"compose.yaml": fmt.Sprintf(extendsComposeFile, "base.yaml"),
				"base.yaml":    string(fixture),
			},
			wantEncrypted: "base.yaml",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			writeTestFiles(t, dir, tt.files)

			options, project := loadTestProject(t, dir)

			if tt.removeCompose {
				if err := os.Remove(filepath.Join(dir, "compose.yaml")); err != nil {
					t.Fatal(err)
				}
			}

			err := checkEncryptedExtendsFiles(t.Context(), options, project)

			switch {
			case tt.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("checkEncryptedExtendsFiles() error = %v, want it to contain %q", err, tt.wantErr)
				}

				if errors.Is(err, ErrComposeFileEncrypted) {
					t.Fatalf("checkEncryptedExtendsFiles() error = %v, want an error other than ErrComposeFileEncrypted", err)
				}
			case tt.wantEncrypted != "":
				if !errors.Is(err, ErrComposeFileEncrypted) {
					t.Fatalf("checkEncryptedExtendsFiles() error = %v, want ErrComposeFileEncrypted", err)
				}

				msg := err.Error()
				for _, want := range []string{filepath.Join(dir, tt.wantEncrypted), "extends of service app"} {
					if !strings.Contains(msg, want) {
						t.Errorf("checkEncryptedExtendsFiles() error = %q, want it to contain %q", msg, want)
					}
				}
			case err != nil:
				t.Fatalf("checkEncryptedExtendsFiles() error = %v, want nil", err)
			}
		})
	}
}

// TestLoadCompose_EncryptedExtendsFile runs each case in a subprocess. This test runs LoadCompose
// in the test process and does not check the reason, which depends on the SOPS key of the process.
func TestLoadCompose_EncryptedExtendsFileInProcess(t *testing.T) {
	t.Parallel()

	for _, fixturePath := range []string{"testdata/encrypted-extends-base.yaml", "testdata/encrypted-extends-typed.yaml"} {
		t.Run(filepath.Base(fixturePath), func(t *testing.T) {
			t.Parallel()

			fixture, err := os.ReadFile(fixturePath) // #nosec G304: path is a test fixture.
			if err != nil {
				t.Fatal(err)
			}

			dir := t.TempDir()
			writeTestFiles(t, dir, map[string]string{
				"base.yaml":    string(fixture),
				"compose.yaml": fmt.Sprintf(extendsComposeFile, "base.yaml"),
			})

			_, err = LoadCompose(t.Context(), nil, dir, dir, "encrypted-extends", []string{filepath.Join(dir, "compose.yaml")},
				nil, nil, map[string]string{}, ComposeLoadOptions{})
			if !errors.Is(err, ErrComposeFileEncrypted) {
				t.Fatalf("LoadCompose() error = %v, want ErrComposeFileEncrypted", err)
			}

			if msg := err.Error(); !strings.Contains(msg, filepath.Join(dir, "base.yaml")) {
				t.Fatalf("LoadCompose() error = %q, want it to contain %q", msg, filepath.Join(dir, "base.yaml"))
			}
		})
	}
}

// TestLoadCompose_EncryptedExtendsFileAfterPublish publishes a repository and loads the
// published project, as a deployment does. Publish decrypts the extends file in the
// repository root, and skips the ones in an excluded directory and matching .gitignore.
func TestLoadCompose_EncryptedExtendsFileAfterPublish(t *testing.T) {
	child := os.Getenv(encryptedIncludeTestChild) == "1"
	if !child {
		t.Parallel()
	}

	fixture, err := os.ReadFile("testdata/encrypted-extends-base.yaml")
	if err != nil {
		t.Fatal(err)
	}

	typedFixture, err := os.ReadFile("testdata/encrypted-extends-typed.yaml")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name      string
		base      string
		content   []byte
		gitignore string
		wantErr   bool
	}{
		{name: "decrypted by publish", base: "base.yaml", content: fixture},
		{name: "excluded directory", base: ".github/base.yaml", content: fixture, wantErr: true},
		{name: "matches gitignore", base: "secret/base.yaml", content: fixture, gitignore: "secret/\n", wantErr: true},
		{name: "typed values decrypted by publish", base: "base.yaml", content: typedFixture},
		{name: "typed values in excluded directory", base: ".github/base.yaml", content: typedFixture, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !child {
				runEncryptedIncludeTest(t)

				return
			}

			encryption.SetupAgeKeyEnvVar(t)

			source := t.TempDir()
			files := map[string]string{
				"compose.yaml": fmt.Sprintf(extendsComposeFile, tt.base),
				tt.base:        string(tt.content),
			}

			if tt.gitignore != "" {
				files[".gitignore"] = tt.gitignore
			}

			commitTestRepository(t, source, files)

			s, err := store.NewGitStore(store.GitStoreOptions{CloneURL: "file://" + source, BaseDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}

			rev, err := s.Resolve(t.Context(), "main")
			if err != nil {
				t.Fatal(err)
			}

			artifact, err := s.Publish(t.Context(), rev)
			if err != nil {
				t.Fatal(err)
			}

			project, err := LoadCompose(t.Context(), nil, artifact.Path, artifact.Path, "encrypted-extends",
				[]string{filepath.Join(artifact.Path, "compose.yaml")}, nil, nil, map[string]string{}, ComposeLoadOptions{})

			if !tt.wantErr {
				if err != nil {
					t.Fatalf("LoadCompose() error = %v", err)
				}

				if image := project.Services["app"].Image; image != "alpine" {
					t.Fatalf("service app image = %q, want %q", image, "alpine")
				}

				return
			}

			if !errors.Is(err, ErrComposeFileEncrypted) {
				t.Fatalf("LoadCompose() error = %v, want ErrComposeFileEncrypted", err)
			}

			msg := err.Error()
			for _, want := range []string{filepath.Join(artifact.Path, tt.base), "it was not decrypted when doco-cd fetched the source"} {
				if !strings.Contains(msg, want) {
					t.Errorf("LoadCompose() error = %q, want it to contain %q", msg, want)
				}
			}
		})
	}
}

// commitTestRepository creates a Git repository in dir with one commit on main that contains files.
func commitTestRepository(t *testing.T, dir string, files map[string]string) {
	t.Helper()

	repo, err := gogit.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}

	err = repo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.NewBranchReferenceName("main")))
	if err != nil {
		t.Fatal(err)
	}

	writeTestFiles(t, dir, files)

	wt, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}

	for name := range files {
		if _, err = wt.Add(name); err != nil {
			t.Fatalf("add %s: %v", name, err)
		}
	}

	_, err = wt.Commit("add files", &gogit.CommitOptions{
		Author: &object.Signature{Name: "test", Email: "test@example.com", When: time.Now()},
	})
	if err != nil {
		t.Fatal(err)
	}
}

const remoteExtendsReference = "git://example.test/repo.git#main:base.yaml"

// TestLoadCompose_EncryptedRemoteExtendsFile loads extends files from a Git repository that an
// in-process Git server provides. Publish decrypts the remote files only when a SOPS key is configured.
func TestLoadCompose_EncryptedRemoteExtendsFile(t *testing.T) {
	child := os.Getenv(encryptedIncludeTestChild) == "1"
	if !child {
		t.Parallel()
	}

	fixture, err := os.ReadFile("testdata/encrypted-extends-base.yaml")
	if err != nil {
		t.Fatal(err)
	}

	typedFixture, err := os.ReadFile("testdata/encrypted-extends-typed.yaml")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		// remote are the files of the remote repository, local the files next to compose.yaml.
		remote, local map[string]string
		setupKey      func(t *testing.T)
		// wantEncrypted is the encrypted file in the remote repository, or empty when the load succeeds.
		wantEncrypted string
		wantReference string
		wantReason    string
	}{
		{
			name:          "remote extends file without key",
			remote:        map[string]string{"base.yaml": string(fixture)},
			local:         map[string]string{"compose.yaml": fmt.Sprintf(extendsComposeFile, remoteExtendsReference)},
			wantEncrypted: "base.yaml",
			wantReference: remoteExtendsReference,
			wantReason:    "no SOPS key is configured",
		},
		{
			name:          "typed values in remote extends file without key",
			remote:        map[string]string{"base.yaml": string(typedFixture)},
			local:         map[string]string{"compose.yaml": fmt.Sprintf(extendsComposeFile, remoteExtendsReference)},
			wantEncrypted: "base.yaml",
			wantReference: remoteExtendsReference,
			wantReason:    "no SOPS key is configured",
		},
		{
			name:     "remote extends file decrypted by publish",
			remote:   map[string]string{"base.yaml": string(fixture)},
			local:    map[string]string{"compose.yaml": fmt.Sprintf(extendsComposeFile, remoteExtendsReference)},
			setupKey: encryption.SetupAgeKeyEnvVar,
		},
		{
			name:   "local extends file extends remote reference",
			remote: map[string]string{"base.yaml": string(fixture)},
			local: map[string]string{
				"compose.yaml": fmt.Sprintf(extendsComposeFile, "middle.yaml"),
				"middle.yaml":  "services:\n  base:\n    extends:\n      file: " + remoteExtendsReference + "\n      service: base\n",
			},
			wantEncrypted: "base.yaml",
			wantReference: remoteExtendsReference,
			wantReason:    "no SOPS key is configured",
		},
		{
			name: "remote extends file extends file in same repository",
			remote: map[string]string{
				"middle.yaml":     "services:\n  base:\n    extends:\n      file: sub/base.yaml\n      service: base\n",
				"sub/base.yaml":   string(fixture),
				"sub/unused.yaml": "services: {}\n",
			},
			local: map[string]string{
				"compose.yaml": fmt.Sprintf(extendsComposeFile, "git://example.test/repo.git#main:middle.yaml"),
			},
			wantEncrypted: "sub/base.yaml",
			wantReference: "git://example.test/repo.git#main:middle.yaml",
			wantReason:    "no SOPS key is configured",
		},
		{
			// Publish does not decrypt files in excluded directories.
			name:   "remote extends file in excluded directory",
			remote: map[string]string{".github/base.yaml": string(fixture)},
			local: map[string]string{
				"compose.yaml": fmt.Sprintf(extendsComposeFile, "git://example.test/repo.git#main:.github/base.yaml"),
			},
			setupKey:      encryption.SetupAgeKeyEnvVar,
			wantEncrypted: ".github/base.yaml",
			wantReference: "git://example.test/repo.git#main:.github/base.yaml",
			wantReason:    "it was not decrypted when doco-cd loaded the remote reference",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !child {
				runEncryptedIncludeTest(t)

				return
			}

			if tt.setupKey != nil {
				tt.setupKey(t)
			}

			restoreTransport := installLocalGitTransport(t, createGitRepoWithCompose(t, tt.remote))
			defer restoreTransport()

			dir := t.TempDir()
			writeTestFiles(t, dir, tt.local)

			project, err := LoadCompose(t.Context(), nil, dir, dir, "encrypted-remote-extends",
				[]string{filepath.Join(dir, "compose.yaml")}, nil, nil, map[string]string{}, ComposeLoadOptions{})

			if tt.wantEncrypted == "" {
				if err != nil {
					t.Fatalf("LoadCompose() error = %v", err)
				}

				if image := project.Services["app"].Image; image != "alpine" {
					t.Fatalf("service app image = %q, want %q", image, "alpine")
				}

				return
			}

			if !errors.Is(err, ErrComposeFileEncrypted) {
				t.Fatalf("LoadCompose() error = %v, want ErrComposeFileEncrypted", err)
			}

			msg := err.Error()
			for _, want := range []string{
				filepath.Join(filepath.Dir(dir), gitIncludeCacheDirectory),
				string(filepath.Separator) + filepath.FromSlash(tt.wantEncrypted) + ": " + tt.wantReason,
				"extends of service app",
				"loaded from remote reference " + tt.wantReference,
			} {
				if !strings.Contains(msg, want) {
					t.Errorf("LoadCompose() error = %q, want it to contain %q", msg, want)
				}
			}
		})
	}
}
