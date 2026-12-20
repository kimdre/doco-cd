package swarm

import (
	"bytes"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	compose "github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/cli/cli/command"
	"github.com/docker/cli/cli/compose/convert"
	composetypes "github.com/docker/cli/cli/compose/types"
	"github.com/docker/cli/cli/streams"
	swarmTypes "github.com/moby/moby/api/types/swarm"
	"gotest.tools/v3/assert"
	is "gotest.tools/v3/assert/cmp"
)

type loaderTestCLI struct {
	command.Cli
	in  *streams.In
	err *streams.Out
}

func (c loaderTestCLI) In() *streams.In   { return c.in }
func (c loaderTestCLI) Err() *streams.Out { return c.err }

func newLoaderTestCLI(stderr io.Writer) command.Cli {
	return loaderTestCLI{
		in:  streams.NewIn(io.NopCloser(strings.NewReader(""))),
		err: streams.NewOut(stderr),
	}
}

func TestSplitMemorySecrets(t *testing.T) {
	t.Parallel()

	namespace := convert.NewNamespace("stack")
	labels := map[string]string{"team": "ops"}
	value := []byte("s3cret")

	secrets := map[string]composetypes.SecretConfig{
		"scoped":   {Labels: labels, TemplateDriver: "golang"},
		"named":    {Name: "stack_named_abcdef12"},
		"file":     {File: "/work/secret.txt"},
		"external": {External: composetypes.External{External: true}},
		"driver":   {Driver: "vault"},
	}
	values := map[string][]byte{
		"scoped":   value,
		"named":    []byte("other"),
		"external": []byte("ignored"),
	}

	fileSecrets, specs := splitMemorySecrets(namespace, secrets, values)

	assert.Check(t, is.Len(fileSecrets, 3))
	assert.Check(t, is.Contains(fileSecrets, "file"))
	assert.Check(t, is.Contains(fileSecrets, "external"))
	assert.Check(t, is.Contains(fileSecrets, "driver"))

	assert.Assert(t, is.Len(specs, 2))
	assert.Check(t, is.Equal(specs[0].Name, "stack_named_abcdef12"))
	assert.Check(t, is.Equal(string(specs[0].Data), "other"))
	assert.Check(t, specs[0].Templating == nil)

	assert.Check(t, is.Equal(specs[1].Name, "stack_scoped"))
	assert.DeepEqual(t, specs[1].Labels, map[string]string{"team": "ops", convert.LabelNamespace: "stack", memoryObjectLabel: "true"})
	assert.Assert(t, specs[1].Templating != nil)
	assert.Check(t, is.Equal(specs[1].Templating.Name, "golang"))

	// The spec has its own copy of the labels and the data.
	assert.DeepEqual(t, labels, map[string]string{"team": "ops"})

	specs[1].Data[0] = 'X'

	assert.Check(t, is.Equal(string(value), "s3cret"))
}

func TestSplitMemorySecretsWithoutValues(t *testing.T) {
	t.Parallel()

	secrets := map[string]composetypes.SecretConfig{"file": {File: "/work/secret.txt"}}

	fileSecrets, specs := splitMemorySecrets(convert.NewNamespace("stack"), secrets, nil)

	assert.Check(t, is.Len(specs, 0))
	assert.DeepEqual(t, fileSecrets, secrets)
}

func TestSplitMemoryConfigs(t *testing.T) {
	t.Parallel()

	namespace := convert.NewNamespace("stack")
	configs := map[string]composetypes.ConfigObjConfig{
		"memory":   {TemplateDriver: "golang"},
		"file":     {File: "/work/app.conf"},
		"external": {External: composetypes.External{External: true}},
	}
	values := map[string][]byte{
		"memory":   []byte("key=value"),
		"external": []byte("ignored"),
	}

	fileConfigs, specs := splitMemoryConfigs(namespace, configs, values)

	assert.Check(t, is.Len(fileConfigs, 2))
	assert.Check(t, is.Contains(fileConfigs, "file"))
	assert.Check(t, is.Contains(fileConfigs, "external"))

	assert.Assert(t, is.Len(specs, 1))
	assert.Check(t, is.Equal(specs[0].Name, "stack_memory"))
	assert.Check(t, is.Equal(string(specs[0].Data), "key=value"))
	assert.DeepEqual(t, specs[0].Labels, map[string]string{convert.LabelNamespace: "stack", memoryObjectLabel: "true"})
	assert.Assert(t, specs[0].Templating != nil)
	assert.Check(t, is.Equal(specs[0].Templating.Name, "golang"))
}

func TestLoadComposefileMemoryObjects(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	composeFile := filepath.Join(dir, "docker-compose.yml")
	content := `services:
  app:
    image: alpine:3.22
    secrets:
      - db_password
    configs:
      - app_config
secrets:
  db_password:
    environment: DB_PASSWORD
configs:
  app_config:
    content: |
      key=value
`

	err := os.WriteFile(composeFile, []byte(content), 0o600)
	assert.NilError(t, err)

	project := &compose.Project{
		ComposeFiles: []string{composeFile},
		Secrets:      compose.Secrets{"db_password": {Environment: "DB_PASSWORD", Name: "named_secret"}},
		Configs:      compose.Configs{"app_config": {Content: "key=value\n"}},
	}

	var stderr bytes.Buffer

	config, err := LoadComposefile(newLoaderTestCLI(&stderr), project, nil, dir, nil, slog.Default())
	assert.NilError(t, err)

	assert.Check(t, is.Equal(config.Secrets["db_password"].File, ""))
	assert.Check(t, is.Equal(config.Secrets["db_password"].Name, "named_secret"))
	assert.Check(t, is.Equal(config.Configs["app_config"].File, ""))
	assert.Check(t, is.Len(config.Services, 1))
	assert.Check(t, is.Len(config.Services[0].Secrets, 1))
	assert.Check(t, is.Len(config.Services[0].Configs, 1))
}

func TestCheckMemoryObjectOwner(t *testing.T) {
	t.Parallel()

	memorySpec := func(stack string) swarmTypes.Annotations {
		return memoryObjectAnnotations(convert.NewNamespace(stack), "settings", composetypes.FileObjectConfig{Name: "settings_00000000"})
	}
	fileSpec := func(stack string) swarmTypes.Annotations {
		return swarmTypes.Annotations{Name: "settings_00000000", Labels: map[string]string{convert.LabelNamespace: stack}}
	}

	for _, tt := range []struct {
		name    string
		desired swarmTypes.Annotations
		current swarmTypes.Annotations
		reject  bool
	}{
		{name: "same stack", desired: memorySpec("a"), current: memorySpec("a")},
		{name: "other memory owner", desired: memorySpec("b"), current: memorySpec("a"), reject: true},
		{name: "other file owner", desired: memorySpec("b"), current: fileSpec("a"), reject: true},
		{name: "unmanaged object", desired: memorySpec("b"), current: swarmTypes.Annotations{}, reject: true},
		{name: "file cannot take over memory", desired: fileSpec("b"), current: memorySpec("a"), reject: true},
		{name: "file to memory in same stack", desired: memorySpec("a"), current: fileSpec("a")},
		{name: "file only unchanged", desired: fileSpec("b"), current: fileSpec("a")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := checkMemoryObjectOwner("secret", tt.desired, tt.current)
			if tt.reject {
				assert.ErrorContains(t, err, "is not owned by stack")
			} else {
				assert.NilError(t, err)
			}
		})
	}
}
