package swarm

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	compose "github.com/compose-spec/compose-go/v2/types"
	"gotest.tools/v3/assert"
	is "gotest.tools/v3/assert/cmp"
	"gotest.tools/v3/fs"
)

func TestLoadComposefileIgnoredOptions(t *testing.T) {
	t.Parallel()

	var logs, stderr bytes.Buffer

	log := slog.New(slog.NewJSONHandler(&logs, nil)).With("stack", "example")
	load := func(option string) error {
		data := []byte("services:\n  app:\n    image: alpine\n    " + option + "\n")
		_, err := LoadComposefile(newLoaderTestCLI(&stderr), &compose.Project{}, nil, t.TempDir(), data, log)

		return err
	}

	assert.NilError(t, load("security_opt: [no-new-privileges:true]"))
	assert.Equal(t, logs.Len(), 0)
	assert.NilError(t, load("build: private-path"))
	assert.Assert(t, is.Contains(logs.String(), `"options":["build"]`))
	assert.Assert(t, is.Contains(logs.String(), `"stack":"example"`))
	assert.Check(t, !bytes.Contains(logs.Bytes(), []byte("private-path")))
	assert.Equal(t, stderr.Len(), 0)
	assert.Assert(t, load("unknown_field: true") != nil)
}

func TestGetConfigDetails(t *testing.T) {
	content := `
version: "3.0"
services:
  foo:
    image: alpine:3.5
`

	file := fs.NewFile(t, "test-get-config-details", fs.WithContent(content))
	defer file.Remove()

	details, err := GetConfigDetails([]string{file.Path()}, nil)
	assert.NilError(t, err)
	assert.Check(t, is.Equal(filepath.Dir(file.Path()), details.WorkingDir))
	assert.Assert(t, is.Len(details.ConfigFiles, 1))
	assert.Check(t, is.Equal("3.0", details.ConfigFiles[0].Config["version"]))
	assert.Check(t, is.Len(details.Environment, len(os.Environ())))
}

func TestBuildEnvironment(t *testing.T) {
	inputEnv := []string{
		"LEGIT_VAR=LEGIT_VALUE",
		"EMPTY_VARIABLE=",
	}

	if runtime.GOOS == "windows" {
		inputEnv = []string{
			"LEGIT_VAR=LEGIT_VALUE",

			// cmd.exe has some special environment variables which start with "=".
			// These should be ignored as they're only there for MS-DOS compatibility.
			"=ExitCode=00000041",
			"=ExitCodeAscii=A",
			`=C:=C:\some\dir`,
			`=D:=D:\some\different\dir`,
			`=X:=X:\`,
			`=::=::\`,

			"EMPTY_VARIABLE=",
		}
	}

	env, err := buildEnvironment(inputEnv)
	assert.NilError(t, err)

	assert.Check(t, is.Len(env, 2))
	assert.Check(t, is.Equal("LEGIT_VALUE", env["LEGIT_VAR"]))
	assert.Check(t, is.Equal("", env["EMPTY_VARIABLE"]))
}
