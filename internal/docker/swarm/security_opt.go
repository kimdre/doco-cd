package swarm

import (
	"fmt"

	swarmTypes "github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client/pkg/versions"
)

// minServicePrivilegesAPIVersion is the first API version (Docker Engine 25.0)
// that supports the seccomp, AppArmor and no-new-privileges service settings.
// SELinux labels are older, but doco-cd uses one minimum for all security_opt entries.
const minServicePrivilegesAPIVersion = "1.44"

// checkServicePrivilegesSupported returns an error if a service requests privileges
// and the API version is older than 1.44. Older daemons ignore the unknown fields,
// so the services would run without the requested restrictions.
//
// The apiVersion is the version that the client uses for requests. Normally the
// client negotiates it down to the daemon version. If DOCKER_API_VERSION pins a
// version, the client does not negotiate. A pinned version that is too old fails
// this check. A pinned version that is newer than the daemon supports fails
// earlier, because the daemon rejects the request.
func checkServicePrivilegesSupported(apiVersion string, privileges map[string]swarmTypes.Privileges) error {
	if len(privileges) == 0 || !versions.LessThan(apiVersion, minServicePrivilegesAPIVersion) {
		return nil
	}

	return fmt.Errorf("security_opt requires Docker API version %s (Docker Engine 25.0) or newer, but the API version is %s",
		minServicePrivilegesAPIVersion, apiVersion)
}

// applyServicePrivileges sets the seccomp, AppArmor, no-new-privileges and SELinux
// label settings on the converted service specs. The Docker CLI converter ignores
// security_opt, so the specs do not contain these settings yet. Other privileges,
// like the credential spec that the converter sets, stay unchanged.
//
// The privileges map is keyed by the service name without the stack namespace,
// like the map that convert.Services returns.
func applyServicePrivileges(services map[string]swarmTypes.ServiceSpec, privileges map[string]swarmTypes.Privileges) {
	for name, desired := range privileges {
		spec, ok := services[name]
		if !ok || spec.TaskTemplate.ContainerSpec == nil {
			continue
		}

		containerSpec := *spec.TaskTemplate.ContainerSpec

		merged := swarmTypes.Privileges{}
		if containerSpec.Privileges != nil {
			merged = *containerSpec.Privileges
		}

		merged.Seccomp = desired.Seccomp
		merged.AppArmor = desired.AppArmor
		merged.NoNewPrivileges = desired.NoNewPrivileges

		if desired.SELinuxContext != nil {
			merged.SELinuxContext = desired.SELinuxContext
		}

		containerSpec.Privileges = &merged
		spec.TaskTemplate.ContainerSpec = &containerSpec
		services[name] = spec
	}
}
