package stages

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/index"

	"github.com/kimdre/doco-cd/internal/docker"
	"github.com/kimdre/doco-cd/internal/git"
)

// setGitlink writes the submodule pointer at path into the index, so the next commit records it.
func setGitlink(t *testing.T, repo *gogit.Repository, path string, hash plumbing.Hash) {
	t.Helper()

	idx, err := repo.Storer.Index()
	if err != nil {
		t.Fatal(err)
	}

	if entry, err := idx.Entry(path); err == nil {
		entry.Hash = hash
	} else {
		idx.Entries = append(idx.Entries, &index.Entry{Name: path, Hash: hash, Mode: filemode.Submodule})
	}

	if err := repo.Storer.SetIndex(idx); err != nil {
		t.Fatal(err)
	}
}

func TestProjectFilesHaveChangesSubmodulePointerMove(t *testing.T) {
	t.Parallel()

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	workingDir := filepath.Join(root, "app")
	if err := os.MkdirAll(filepath.Join(workingDir, "src", "conf"), 0o750); err != nil {
		t.Fatal(err)
	}

	const compose = `services:
  app:
    build:
      context: src
  web:
    image: nginx
    volumes:
      - ./src/conf:/etc/web
`
	if err := os.WriteFile(filepath.Join(workingDir, "compose.yaml"), []byte(compose), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(root, ".gitmodules"),
		[]byte("[submodule \"src\"]\n\tpath = app/src\n\turl = https://example.com/src.git\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	repo, err := gogit.PlainInit(root, false)
	if err != nil {
		t.Fatal(err)
	}

	wt, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}

	for _, file := range []string{".gitmodules", "app/compose.yaml"} {
		if _, err := wt.Add(file); err != nil {
			t.Fatal(err)
		}
	}

	setGitlink(t, repo, "app/src", plumbing.NewHash("1111111111111111111111111111111111111111"))
	before := commitN(t, wt, 1, 0)[0]

	setGitlink(t, repo, "app/src", plumbing.NewHash("2222222222222222222222222222222222222222"))
	after := commitN(t, wt, 1, 1)[0]

	changed, err := git.GetChangedFilesBetweenCommits(repo, before, after)
	if err != nil {
		t.Fatal(err)
	}

	project, err := docker.LoadCompose(t.Context(), nil, root, workingDir, "app",
		[]string{"compose.yaml"}, nil, nil, nil, docker.ComposeLoadOptions{})
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name       string
		submodules bool
		want       []docker.Change
	}{
		{
			name:       "submodules cloned",
			submodules: true,
			want: []docker.Change{
				{Type: "bindMounts", Services: []string{"web"}},
				{Type: "buildFiles", Services: []string{"app"}},
			},
		},
		{
			name:       "submodules not cloned",
			submodules: false,
			want:       nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, _, err := docker.ProjectFilesHaveChanges(root, changed, project, tt.submodules)
			if err != nil {
				t.Fatal(err)
			}

			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("ProjectFilesHaveChanges() = %+v, want %+v", got, tt.want)
			}
		})
	}
}
