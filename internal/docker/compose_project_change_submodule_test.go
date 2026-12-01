package docker

import (
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"

	gitInternal "github.com/kimdre/doco-cd/internal/git"
)

// stubDiffFile is a minimal diff.File for tests that do not need a real Git repository.
type stubDiffFile struct {
	path string
	mode filemode.FileMode
}

func (f stubDiffFile) Hash() plumbing.Hash     { return plumbing.ZeroHash }
func (f stubDiffFile) Mode() filemode.FileMode { return f.mode }
func (f stubDiffFile) Path() string            { return f.path }

// fileChange returns a modified regular file.
func fileChange(p string) gitInternal.ChangedFile {
	return gitInternal.ChangedFile{
		From: stubDiffFile{path: p, mode: filemode.Regular},
		To:   stubDiffFile{path: p, mode: filemode.Regular},
	}
}

// gitlinkChange returns a moved gitlink (submodule pointer).
func gitlinkChange(p string) gitInternal.ChangedFile {
	return gitInternal.ChangedFile{
		From: stubDiffFile{path: p, mode: filemode.Submodule},
		To:   stubDiffFile{path: p, mode: filemode.Submodule},
	}
}

// submoduleTestProject returns a project with references inside, equal to, above, and outside of the
// submodule at <repoRoot>/vendor/lib.
func submoduleTestProject(repoRoot string) *types.Project {
	return &types.Project{
		WorkingDir: filepath.Join(repoRoot, "app"),
		Configs: types.Configs{
			"inside": {File: filepath.Join(repoRoot, "vendor/lib/conf/app.conf")},
		},
		Secrets: types.Secrets{
			"other": {File: filepath.Join(repoRoot, "secrets/token")},
		},
		Services: types.Services{
			"config": {
				Name:    "config",
				Configs: []types.ServiceConfigObjConfig{{Source: "inside"}},
			},
			"equal": {
				Name: "equal",
				Volumes: []types.ServiceVolumeConfig{
					{Type: "bind", Source: filepath.Join(repoRoot, "vendor/lib"), Target: "/lib"},
				},
			},
			"above": {
				Name:  "above",
				Build: &types.BuildConfig{Context: filepath.Join(repoRoot, "vendor")},
			},
			"dockerfile": {
				Name: "dockerfile",
				Build: &types.BuildConfig{
					Context:    filepath.Join(repoRoot, "app/src"),
					Dockerfile: "../../vendor/lib/Dockerfile",
				},
			},
			"unrelated": {
				Name:    "unrelated",
				Secrets: []types.ServiceSecretConfig{{Source: "other"}},
				EnvFiles: []types.EnvFile{
					{Path: filepath.Join(repoRoot, "env/app.env")},
				},
			},
			"outside": {
				Name: "outside",
				Volumes: []types.ServiceVolumeConfig{
					{Type: "bind", Source: "/srv/vendor/lib", Target: "/lib"},
				},
			},
		},
	}
}

func TestChangedFilePathsSplitsGitlinks(t *testing.T) {
	t.Parallel()

	const repoRoot = "/data/repo"

	changed := []gitInternal.ChangedFile{
		fileChange("app/compose.yaml"),
		gitlinkChange("vendor/lib"),
		// A path that changes from a regular file to a gitlink belongs to both lists.
		{
			From: stubDiffFile{path: "vendor/other", mode: filemode.Regular},
			To:   stubDiffFile{path: "vendor/other", mode: filemode.Submodule},
		},
		// An added gitlink has no From side.
		{To: stubDiffFile{path: "vendor/new", mode: filemode.Submodule}},
	}

	files, gitlinks := pathsFromGitChanges(changed, repoRoot, true)
	slices.Sort(files)

	wantFiles := []string{
		filepath.Join(repoRoot, "app/compose.yaml"),
		filepath.Join(repoRoot, "vendor/other"),
	}
	if !reflect.DeepEqual(files, wantFiles) {
		t.Errorf("file paths = %v, want %v", files, wantFiles)
	}

	slices.Sort(gitlinks)

	wantGitlinks := []string{
		filepath.Join(repoRoot, "vendor/lib"),
		filepath.Join(repoRoot, "vendor/new"),
		filepath.Join(repoRoot, "vendor/other"),
	}
	if !reflect.DeepEqual(gitlinks, wantGitlinks) {
		t.Errorf("gitlink paths = %v, want %v", gitlinks, wantGitlinks)
	}

	files, gitlinks = pathsFromGitChanges(changed, repoRoot, false)
	slices.Sort(files)

	if !slices.Equal(files, wantFiles) || len(gitlinks) != 0 {
		t.Errorf("paths with cloning disabled = (%v, %v), want (%v, [])", files, gitlinks, wantFiles)
	}
}

func TestProjectFilesHaveChangesSubmoduleMove(t *testing.T) {
	t.Parallel()

	const repoRoot = "/data/repo"

	testCases := []struct {
		name              string
		changed           []gitInternal.ChangedFile
		includeSubmodules bool
		want              []Change
	}{
		{
			name:              "moved gitlink without submodule cloning",
			changed:           []gitInternal.ChangedFile{gitlinkChange("vendor/lib")},
			includeSubmodules: false,
			want:              nil,
		},
		{
			name:              "moved gitlink with submodule cloning",
			changed:           []gitInternal.ChangedFile{gitlinkChange("vendor/lib")},
			includeSubmodules: true,
			want: []Change{
				{Type: string(changeScopeBindMounts), Services: []string{"equal"}},
				{Type: string(changeScopeBuildFiles), Services: []string{"above", "dockerfile"}},
				{Type: string(changeScopeConfigs), Services: []string{"config"}},
			},
		},
		{
			name:              "moved gitlink outside of the project references",
			changed:           []gitInternal.ChangedFile{gitlinkChange("tools/linter")},
			includeSubmodules: true,
			want:              nil,
		},
		{
			name:              "moved gitlink shares only a name prefix with nested references",
			changed:           []gitInternal.ChangedFile{gitlinkChange("vendor/li")},
			includeSubmodules: true,
			want:              []Change{{Type: string(changeScopeBuildFiles), Services: []string{"above"}}},
		},
		{
			name:              "regular file does not match nested references",
			changed:           []gitInternal.ChangedFile{fileChange("vendor/lib")},
			includeSubmodules: true,
			want: []Change{
				{Type: string(changeScopeBindMounts), Services: []string{"equal"}},
				{Type: string(changeScopeBuildFiles), Services: []string{"above"}},
			},
		},
		{
			name: "regular file change is not affected by the flag",
			changed: []gitInternal.ChangedFile{
				fileChange("env/app.env"),
				gitlinkChange("vendor/lib"),
			},
			includeSubmodules: false,
			want: []Change{
				{Type: string(changeScopeEnvFiles), Services: []string{"unrelated"}},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			project := submoduleTestProject(repoRoot)

			got, _, err := ProjectFilesHaveChanges(repoRoot, tc.changed, project, tc.includeSubmodules)
			if err != nil {
				t.Fatalf("ProjectFilesHaveChanges() error = %v", err)
			}

			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ProjectFilesHaveChanges() = %+v, want %+v", got, tc.want)
			}
		})
	}
}
