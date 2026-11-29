package swarm

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker/cli/cli/command"
	"github.com/docker/cli/cli/compose/convert"
	composetypes "github.com/docker/cli/cli/compose/types"
	"github.com/docker/cli/cli/streams"
	"gotest.tools/v3/assert"
	is "gotest.tools/v3/assert/cmp"

	"github.com/kimdre/doco-cd/internal/docker/options"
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

func TestStripMemoryObjectSources(t *testing.T) {
	t.Parallel()

	configFiles := []composetypes.ConfigFile{
		{Config: map[string]any{
			"secrets": map[string]any{
				"from_env":     map[string]any{"environment": "DB_PASSWORD", "name": "db"},
				"from_file":    map[string]any{"file": "./secret.txt"},
				"from_content": map[string]any{"content": "inline"},
				"invalid":      "not-a-map",
			},
		}},
		{Config: map[string]any{"services": map[string]any{}}},
	}

	stripped := stripMemoryObjectSources(configFiles, "secrets")

	assert.DeepEqual(t, stripped, map[string]struct{}{"from_env": {}, "from_content": {}})

	secrets := configFiles[0].Config["secrets"].(map[string]any)
	assert.DeepEqual(t, secrets["from_env"], map[string]any{"name": "db"})
	assert.DeepEqual(t, secrets["from_content"], map[string]any{})
	assert.DeepEqual(t, secrets["from_file"], map[string]any{"file": "./secret.txt"})
	assert.Check(t, is.Len(stripMemoryObjectSources(configFiles, "configs"), 0))
}

func TestApplyMemorySecrets(t *testing.T) {
	t.Parallel()

	config := &composetypes.Config{Secrets: map[string]composetypes.SecretConfig{
		"memory":   {File: "/work"},
		"external": {External: composetypes.External{External: true}},
		"file":     {File: "/work/secret.txt"},
	}}

	stripped := map[string]struct{}{"memory": {}, "external": {}, "missing": {}}

	err := applyMemorySecrets(config, stripped, map[string][]byte{"memory": []byte("value")})
	assert.NilError(t, err)
	assert.Check(t, is.Equal(config.Secrets["memory"].File, ""))
	assert.Check(t, is.Equal(config.Secrets["file"].File, "/work/secret.txt"))

	err = applyMemorySecrets(config, stripped, nil)
	assert.ErrorContains(t, err, `secret "memory" uses an environment or content source`)
}

func TestApplyMemoryConfigs(t *testing.T) {
	t.Parallel()

	config := &composetypes.Config{Configs: map[string]composetypes.ConfigObjConfig{
		"memory": {File: "/work"},
		"file":   {File: "/work/app.conf"},
	}}

	stripped := map[string]struct{}{"memory": {}}

	err := applyMemoryConfigs(config, stripped, map[string][]byte{"memory": []byte("value")})
	assert.NilError(t, err)
	assert.Check(t, is.Equal(config.Configs["memory"].File, ""))
	assert.Check(t, is.Equal(config.Configs["file"].File, "/work/app.conf"))

	err = applyMemoryConfigs(config, stripped, map[string][]byte{})
	assert.ErrorContains(t, err, `config "memory" uses an environment or content source`)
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
		"driver":   []byte("ignored"),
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
	assert.DeepEqual(t, specs[1].Labels, map[string]string{"team": "ops", convert.LabelNamespace: "stack"})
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
	assert.DeepEqual(t, specs[0].Labels, map[string]string{convert.LabelNamespace: "stack"})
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

	opts := options.Deploy{
		Composefiles: []string{composeFile},
		Namespace:    "stack",
		SecretValues: map[string][]byte{"db_password": []byte("s3cret")},
		ConfigValues: map[string][]byte{"app_config": []byte("key=value\n")},
	}

	var stderr bytes.Buffer

	config, err := LoadComposefile(newLoaderTestCLI(&stderr), opts, nil, dir)
	assert.NilError(t, err)

	assert.Check(t, is.Equal(config.Secrets["db_password"].File, ""))
	assert.Check(t, is.Equal(config.Configs["app_config"].File, ""))
	assert.Check(t, is.Len(config.Services, 1))
	assert.Check(t, is.Len(config.Services[0].Secrets, 1))
	assert.Check(t, is.Len(config.Services[0].Configs, 1))

	opts.SecretValues = nil

	_, err = LoadComposefile(newLoaderTestCLI(&stderr), opts, nil, dir)
	assert.ErrorContains(t, err, `secret "db_password" uses an environment or content source`)
}
