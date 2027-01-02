package docker

import (
	"strconv"
	"sync"
	"testing"
)

// Stacks may share a name when they target different Docker contexts (#1729).
// Their deploy status must not share one cache entry (#2349).
func TestDeployStatusCacheSeparatesDockerContexts(t *testing.T) {
	const repo = "github.com/owner/context-cache"

	t.Cleanup(func() {
		for _, contextName := range []string{"", "host-a", "host-b"} {
			deployStatusCache.Delete(getDeployStatusCacheKey(repo, contextName, "app"))
		}
	})

	setDeployStatusToCache(repo, "host-a", "app", deployStatus{CommitSHA: "aaa", ComposeHash: "hash-a"})
	setDeployStatusToCache(repo, "host-b", "app", deployStatus{CommitSHA: "bbb", ComposeHash: "hash-b"})

	for _, tc := range []struct {
		contextName string
		want        deployStatus
	}{
		{"host-a", deployStatus{CommitSHA: "aaa", ComposeHash: "hash-a"}},
		{"host-b", deployStatus{CommitSHA: "bbb", ComposeHash: "hash-b"}},
	} {
		got, ok := getDeployStatusFromCache(&deployStatusCache, repo, tc.contextName, "app")
		if !ok || got != tc.want {
			t.Errorf("context %s: got %+v, %v; want %+v", tc.contextName, got, ok, tc.want)
		}
	}

	if _, ok := getDeployStatusFromCache(&deployStatusCache, repo, "", "app"); ok {
		t.Error("default context must not see status recorded for another context")
	}
}

func TestGetLatestServiceStatusUsesContextCache(t *testing.T) {
	cache := &sync.Map{}

	cache.Store(getDeployStatusCacheKey("github.com/owner/repo", "host-a", "app"), deployStatus{
		CommitSHA: "aaa", ComposeHash: "hash-a",
	})

	services := map[Service]ServiceStatus{
		"web": {Labels: Labels{
			DocoCDLabels.Source.Name:            "owner/repo",
			DocoCDLabels.Deployment.CommitSHA:   "bbb",
			DocoCDLabels.Deployment.ComposeHash: "hash-b",
		}},
	}

	// host-b has no cache entry, so its own container labels apply.
	status := getLatestServiceStatus(cache, services, "github.com/owner/repo", "host-b", "app")
	if got := status.GetDeploymentComposeHash(); got != "hash-b" {
		t.Errorf("host-b compose hash = %q, want %q from its own labels", got, "hash-b")
	}

	status = getLatestServiceStatus(cache, services, "github.com/owner/repo", "host-a", "app")
	if got := status.GetDeploymentComposeHash(); got != "hash-a" {
		t.Errorf("host-a compose hash = %q, want cached %q", got, "hash-a")
	}
}

// A stack without containers leaves nothing that shows the previous deployment mode. The status must not make the stack
// look unchanged in the other mode, but the commit is still needed to detect stale runs.
func TestGetLatestDeployStatusChecksDeploymentMode(t *testing.T) {
	t.Parallel()

	const repo = "example.com/owner/deployment-mode"

	dockerClient := newDeployedStacksTestCli(t, nil, nil).Client()

	for _, deployedInSwarmMode := range []bool{false, true} {
		stack := "app-" + strconv.FormatBool(deployedInSwarmMode)

		setDeployStatusToCache(repo, "", stack, deployStatus{CommitSHA: "commit", ComposeHash: "hash", SwarmMode: deployedInSwarmMode})
		t.Cleanup(func() { deployStatusCache.Delete(getDeployStatusCacheKey(repo, "", stack)) })

		for _, swarmMode := range []bool{false, true} {
			status, err := GetLatestDeployStatus(t.Context(), dockerClient, swarmMode, repo, "", stack)
			if err != nil {
				t.Fatal(err)
			}

			want := ""
			if swarmMode == deployedInSwarmMode {
				want = "hash"
			}

			if got := status.GetDeploymentComposeHash(); got != want || status.GetDeploymentCommitSHA() != "commit" {
				t.Errorf("deployed in Swarm mode = %t, run in Swarm mode = %t: commit %q with hash %q, want commit with hash %q",
					deployedInSwarmMode, swarmMode, status.GetDeploymentCommitSHA(), got, want)
			}
		}
	}
}
