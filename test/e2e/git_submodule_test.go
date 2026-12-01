//go:build e2e

package e2e

import (
	"testing"
	"time"
)

// TestGitSubmoduleDeployment checks that a relative submodule URL works on the
// first deploy and that moving only the submodule pointer updates the stack.
func TestGitSubmoduleDeployment(t *testing.T) {
	t.Parallel()

	const (
		stack   = "e2e-git-submodule"
		service = "app"
	)

	h := NewHarness(t, "git-submodule")

	shared := h.NewSideRepo("git-submodule-shared")
	shared.Write(map[string]string{"shared.txt": "from the submodule\n"})
	h.SetSubmoduleGitlink("shared", shared.Commit("e2e: submodule fixture"))

	h.Start()

	var firstID string

	h.WaitFor(2*time.Minute, "app container from submodule-backed stack", func() bool {
		firstID = h.ContainerID(stack, service)
		return firstID != ""
	})

	const want = "from the updated submodule"

	shared.Write(map[string]string{"shared.txt": want + "\n"})
	h.SetSubmoduleGitlink("shared", shared.Commit("e2e: update submodule fixture"))
	h.RepoPush("e2e: move submodule pointer")

	h.WaitForContainerRecreate(stack, service, firstID, 2*time.Minute)

	if got := h.ExecOutput(h.ContainerID(stack, service), "cat", "/shared.txt"); got != want {
		t.Fatalf("mounted config = %q, want %q", got, want)
	}
}
