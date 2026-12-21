package docker

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/diff"

	"github.com/kimdre/doco-cd/internal/common/types/set"
	"github.com/kimdre/doco-cd/internal/common/types/slice"
	"github.com/kimdre/doco-cd/internal/filesystem"
	gitInternal "github.com/kimdre/doco-cd/internal/git"
)

func pathsFromGitChanges(changedFiles []gitInternal.ChangedFile, repoPath string, includeSubmodules bool) (files, gitlinks []string) {
	for _, f := range changedFiles {
		for _, entry := range [2]diff.File{f.From, f.To} {
			if entry == nil {
				continue
			}

			p := filepath.Clean(entry.Path())
			if !filepath.IsAbs(p) {
				p = filepath.Join(repoPath, p)
			}

			if entry.Mode() != filemode.Submodule {
				files = append(files, p)
			} else if includeSubmodules {
				gitlinks = append(gitlinks, p)
			}
		}
	}

	return slice.Unique(files), slice.Unique(gitlinks)
}

func changedPathMatcher(repoPath string, files, gitlinks []string) func(string) bool {
	return func(ref string) bool {
		if ref == "" || !filesystem.InBasePath(repoPath, ref) {
			return false
		}

		for _, p := range files {
			if filesystem.InBasePath(ref, p) {
				return true
			}
		}

		// A gitlink covers the whole submodule, not just its root path.
		for _, p := range gitlinks {
			if filesystem.InBasePath(ref, p) || filesystem.InBasePath(p, ref) {
				return true
			}
		}

		return false
	}
}

func hasChangedConfigs(pathChanged func(string) bool, project *types.Project, ignoreCfg projectIgnoreCfg) ([]string, []string) {
	configToServicesMap := make(map[string][]string)

	for name, s := range project.Services {
		for _, cfg := range s.Configs {
			configToServicesMap[cfg.Source] = append(configToServicesMap[cfg.Source], name)
		}
	}

	var (
		changedServices []string
		ignoredServices []string
	)

	for cfgName, c := range project.Configs {
		// The content digest label handles changes in environment and content configs.
		// See ApplyContentDigestLabels.
		if !pathChanged(c.File) {
			continue
		}

		for _, svcName := range configToServicesMap[cfgName] {
			if !checkIsIgnoreByCfg(ignoreCfg, svcName, changeScopeConfigs, cfgName) {
				changedServices = append(changedServices, svcName)
			} else {
				ignoredServices = append(ignoredServices, svcName)
			}
		}
	}

	return getChangeAndIgnore(changedServices, ignoredServices)
}

func hasChangedSecrets(pathChanged func(string) bool, project *types.Project, ignoreCfg projectIgnoreCfg) ([]string, []string) {
	secretsToServicesMap := make(map[string][]string)

	for name, s := range project.Services {
		for _, secret := range s.Secrets {
			secretsToServicesMap[secret.Source] = append(secretsToServicesMap[secret.Source], name)
		}
	}

	var (
		changedServices []string
		ignoredServices []string
	)

	for secretName, s := range project.Secrets {
		// The content digest label handles changes in environment and content secrets.
		// See ApplyContentDigestLabels.
		if !pathChanged(s.File) {
			continue
		}

		for _, svcName := range secretsToServicesMap[secretName] {
			if !checkIsIgnoreByCfg(ignoreCfg, svcName, changeScopeSecrets, secretName) {
				changedServices = append(changedServices, svcName)
			} else {
				ignoredServices = append(ignoredServices, svcName)
			}
		}
	}

	return getChangeAndIgnore(changedServices, ignoredServices)
}

func hasChangedBindMounts(pathChanged func(string) bool, project *types.Project, ignoreCfg projectIgnoreCfg) ([]string, []string) {
	var (
		changedServices []string
		ignoredServices []string
	)

	for _, s := range project.Services {
		for _, v := range s.Volumes {
			if v.Type != types.VolumeTypeBind || !pathChanged(v.Source) {
				continue
			}

			if !checkIsIgnoreByCfg(ignoreCfg, s.Name, changeScopeBindMounts, v.Target) {
				changedServices = append(changedServices, s.Name)
			} else {
				ignoredServices = append(ignoredServices, s.Name)
			}

			break
		}
	}

	return getChangeAndIgnore(changedServices, ignoredServices)
}

func hasChangedEnvFiles(pathChanged func(string) bool, project *types.Project, _ projectIgnoreCfg) ([]string, []string) {
	var changedServices []string

	for _, s := range project.Services {
		for _, envFile := range s.EnvFiles {
			if pathChanged(envFile.Path) {
				changedServices = append(changedServices, s.Name)
				break
			}
		}
	}

	return slice.Unique(changedServices), nil
}

// hasChangedSecurityOptFiles finds the services whose seccomp profile file changed.
// Docker reads the profile when it creates the container or the Swarm service,
// so a changed profile needs a new deployment of the service.
func hasChangedSecurityOptFiles(pathChanged func(string) bool, project *types.Project, _ projectIgnoreCfg) ([]string, []string) {
	var changedServices []string

	for _, s := range project.Services {
		if slices.ContainsFunc(SeccompProfilePaths(project, s), pathChanged) {
			changedServices = append(changedServices, s.Name)
		}
	}

	return slice.Unique(changedServices), nil
}

func buildReferencedPaths(project *types.Project, build *types.BuildConfig) []string {
	if build == nil {
		return nil
	}

	var paths []string

	add := func(p string) {
		if p != "" {
			paths = append(paths, absProjectPath(project, p))
		}
	}

	add(build.Context)

	for _, p := range build.AdditionalContexts {
		add(p)
	}

	for _, secret := range build.Secrets {
		add(secret.Source)
	}

	add(buildDockerfilePath(build))

	return paths
}

func hasChangedBuildFiles(pathChanged func(string) bool, project *types.Project, _ projectIgnoreCfg) ([]string, []string) {
	var changedServices []string

	for _, s := range project.Services {
		if slices.ContainsFunc(buildReferencedPaths(project, s.Build), pathChanged) {
			changedServices = append(changedServices, s.Name)
		}
	}

	return slice.Unique(changedServices), nil
}

// ChangeTypeStaleArtifact marks services whose containers no longer see the artifact directory they were created
// from, because it was removed or published again since.
const ChangeTypeStaleArtifact = "stale_artifact"

const (
	ChangeTypeConfigs = string(changeScopeConfigs)
	ChangeTypeSecrets = string(changeScopeSecrets)
)

type Change struct {
	Type     string
	Services []string
}

// forcedRecreateServices returns the services to force-recreate for the
// detected changes. A change without service scope (e.g. a failed-deploy
// retry) widens the force to the whole project, expressed as an empty set:
// compose selects all services when the list is empty.
func forcedRecreateServices(detectedChanges []Change) set.Set[string] {
	forced := set.New[string]()

	for _, change := range detectedChanges {
		if len(change.Services) == 0 {
			return set.New[string]()
		}

		forced.Add(change.Services...)
	}

	return forced
}

// staleArtifactServices returns the services of the ChangeTypeStaleArtifact changes.
func staleArtifactServices(detectedChanges []Change) []string {
	var services []string

	for _, change := range detectedChanges {
		if change.Type == ChangeTypeStaleArtifact {
			services = append(services, change.Services...)
		}
	}

	return slice.Unique(services)
}

// sortChanges sorts the changes first by type and then by service name within each change.
func sortChanges(changes []Change) {
	slices.SortFunc(changes, func(a, b Change) int {
		return strings.Compare(a.Type, b.Type)
	})

	for i := range changes {
		slices.Sort(changes[i].Services)
	}
}

type IgnoredInfo struct {
	// Ignored services name
	Ignored []string `json:"ignored"`
	// Ignored services need to send signal
	NeedSendSignal []SignalService `json:"need_signal"`
}

func (i IgnoredInfo) IsEmpty() bool {
	return len(i.Ignored) == 0 && len(i.NeedSendSignal) == 0
}

func (i IgnoredInfo) IsNeedSignal() bool {
	return len(i.NeedSendSignal) > 0
}

type SignalService struct {
	ServiceName string `json:"service_name"`
	Signal      string `json:"signal"`
}

// ProjectFilesHaveChanges maps Git changes to the services that use the changed files.
// Ignore gitlinks when submodules are not cloned, because their contents are absent.
func ProjectFilesHaveChanges(repoPathExternal string, changedFiles []gitInternal.ChangedFile, project *types.Project, includeSubmodules bool) ([]Change, IgnoredInfo, error) {
	files, gitlinks := pathsFromGitChanges(changedFiles, repoPathExternal, includeSubmodules)

	return projectFilesHaveChanges(changedPathMatcher(repoPathExternal, files, gitlinks), project)
}

func projectFilesHaveChanges(pathChanged func(string) bool, project *types.Project) ([]Change, IgnoredInfo, error) {
	checks := []struct {
		name changeScope
		fn   func(func(string) bool, *types.Project, projectIgnoreCfg) ([]string, []string)
	}{
		{changeScopeConfigs, hasChangedConfigs},
		{changeScopeSecrets, hasChangedSecrets},
		{changeScopeBindMounts, hasChangedBindMounts},
		{changeScopeEnvFiles, hasChangedEnvFiles},
		{changeScopeBuildFiles, hasChangedBuildFiles},
		{changeScopeSecurityOptFiles, hasChangedSecurityOptFiles},
	}

	ignoreCfg, err := getIgnoreRecreateCfgFromProject(project)
	if err != nil {
		return nil, IgnoredInfo{}, err
	}

	var (
		changes                                []Change
		allChangedServices, allIgnoredServices []string
	)

	for _, check := range checks {
		changedServices, ignoredServices := check.fn(pathChanged, project, ignoreCfg)

		allChangedServices = append(allChangedServices, changedServices...)
		allIgnoredServices = append(allIgnoredServices, ignoredServices...)

		if len(changedServices) > 0 {
			slices.Sort(changedServices)

			changes = append(changes, Change{
				Type:     string(check.name),
				Services: changedServices,
			})
		}
	}

	sortChanges(changes)

	_, ignores := getChangeAndIgnore(allChangedServices, allIgnoredServices)
	slices.Sort(ignores)

	retIgnored := IgnoredInfo{}

	for _, svcName := range ignores {
		sig := ignoreCfg[svcName].signal
		if sig != "" {
			retIgnored.NeedSendSignal = append(retIgnored.NeedSendSignal, SignalService{
				ServiceName: svcName,
				Signal:      sig,
			})
		} else {
			retIgnored.Ignored = append(retIgnored.Ignored, svcName)
		}
	}

	return changes, retIgnored, nil
}
