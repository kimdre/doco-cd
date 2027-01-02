package docker

import (
	"strings"
	"sync"
)

type deployStatus struct {
	ComposeHash string
	CommitSHA   string
	// SwarmMode is the mode the stack was deployed in.
	SwarmMode bool
}

// for case when some services(not all) are removed, the compose_hash, commit_sha will change,
// but docker compose will not recreate the remaining services(compose_hash, commit_sha),
// the next time when we compare the deployment status, we will get the old compose_hash and commit_sha.
//
// so we need to the cache the deployment status after successful deployment
// https://github.com/kimdre/doco-cd/issues/1262

// map[repoName:contextName:deployName]deployStatus
// repoName should use git.RepoName() function to get host/owner/repo, e.g., github.com/kimdre/doco-cd.
var deployStatusCache sync.Map

// getDeployStatusCacheKey keys the cache per Docker context as well, because
// stacks with the same name may be deployed to different contexts.
func getDeployStatusCacheKey(repoName, contextName, deployName string) string {
	return strings.Join([]string{repoName, NormalizeContextName(contextName), deployName}, ":")
}

func getDeployStatusFromCache(cacheMap *sync.Map, repoName, contextName, deployName string) (deployStatus, bool) {
	if value, ok := cacheMap.Load(getDeployStatusCacheKey(repoName, contextName, deployName)); ok {
		if status, valid := value.(deployStatus); valid {
			return status, true
		}
	}

	return deployStatus{}, false
}

// RecordDeployStatus lets a successor record the deploy status of a handover it
// finished on behalf of the process that started it.
func RecordDeployStatus(repoName, contextName, stack, commitSHA, composeHash string, swarmMode bool) {
	if repoName == "" || stack == "" {
		return
	}

	setDeployStatusToCache(repoName, contextName, stack, deployStatus{CommitSHA: commitSHA, ComposeHash: composeHash, SwarmMode: swarmMode})
}

// restoreDeployStatus sets the deploy status of a previous process unless this process already deployed the stack.
func restoreDeployStatus(repoName, contextName, stack string, status deployStatus) {
	deployStatusCache.LoadOrStore(getDeployStatusCacheKey(repoName, contextName, stack), status)
}

func setDeployStatusToCache(repoName, contextName, deployName string, status deployStatus) {
	deployStatusCache.Store(getDeployStatusCacheKey(repoName, contextName, deployName), status)
}
