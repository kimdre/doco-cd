package docker

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func writeTestDockerContext(t *testing.T, configDir, name, host string) {
	t.Helper()

	sum := sha256.Sum256([]byte(name))
	dir := filepath.Join(configDir, "contexts", "meta", hex.EncodeToString(sum[:]))

	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	meta := `{"Name":"` + name + `","Metadata":{},"Endpoints":{"docker":{"Host":"` + host + `","SkipTLSVerify":false}}}`
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(meta), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCreateDockerCliWithContextIgnoresDockerHostForNamedContext(t *testing.T) {
	configDir := t.TempDir()
	writeTestDockerContext(t, configDir, "remote", "tcp://remote.example:2375")

	t.Setenv("DOCKER_CONFIG", configDir)
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "tcp://local-proxy.example:2375")

	tests := []struct {
		context string
		want    string
	}{
		{"remote", "tcp://remote.example:2375"},
		{"", "tcp://local-proxy.example:2375"},
	}

	for _, tt := range tests {
		cli, err := CreateDockerCliWithContext(true, tt.context)
		if err != nil {
			t.Fatalf("CreateDockerCliWithContext(%q): %v", tt.context, err)
		}

		if got := cli.Client().DaemonHost(); got != tt.want {
			t.Errorf("context %q: daemon host = %q, want %q", tt.context, got, tt.want)
		}
	}
}
