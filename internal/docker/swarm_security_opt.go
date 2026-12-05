package docker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/moby/moby/api/types/swarm"
)

const (
	securityOptSeccomp         = "seccomp"
	securityOptAppArmor        = "apparmor"
	securityOptNoNewPrivileges = "no-new-privileges"
	securityOptLabel           = "label"

	seccompProfileUnconfined  = "unconfined"
	seccompProfileBuiltin     = "builtin"
	appArmorProfileUnconfined = "unconfined"

	selinuxLabelDisable = "disable"
	selinuxLabelUser    = "user"
	selinuxLabelRole    = "role"
	selinuxLabelType    = "type"
	selinuxLabelLevel   = "level"
)

var errUnsupportedSecurityOpt = errors.New("unsupported security_opt entry in swarm mode")

// securityOpt is one parsed entry of the security_opt list of a service.
type securityOpt struct {
	key   string
	value string
}

// parseSecurityOpt splits a security_opt entry into key and value.
// It uses the same rules as Docker Compose: split on "=" first, then on ":".
// Only "no-new-privileges" is valid without a value.
func parseSecurityOpt(opt string) (securityOpt, error) {
	key, value, found := strings.Cut(opt, "=")
	if !found {
		key, value, found = strings.Cut(opt, ":")
	}

	if !found {
		if opt != securityOptNoNewPrivileges {
			return securityOpt{}, fmt.Errorf("invalid security_opt: %q", opt)
		}

		value = "true"
	}

	return securityOpt{key: key, value: value}, nil
}

// swarmServicePrivileges converts the security_opt entries of all services to
// Swarm privileges. The Docker CLI stack converter ignores security_opt, so doco-cd
// applies these privileges to the service specs after the conversion.
//
// The map is keyed by the service name without the stack namespace.
// The function returns an error for entries that Swarm does not support, so a
// deployment never runs with weaker isolation than the compose file requests.
func swarmServicePrivileges(project *types.Project) (map[string]swarm.Privileges, error) {
	if project == nil {
		return nil, nil
	}

	var result map[string]swarm.Privileges

	for _, name := range slices.Sorted(maps.Keys(project.Services)) {
		service := project.Services[name]
		if len(service.SecurityOpt) == 0 {
			continue
		}

		privileges, err := serviceSwarmPrivileges(project, service.SecurityOpt)
		if err != nil {
			return nil, fmt.Errorf("service %q: %w", name, err)
		}

		if result == nil {
			result = make(map[string]swarm.Privileges)
		}

		result[name] = privileges
	}

	return result, nil
}

// serviceSwarmPrivileges converts the security_opt entries of one service.
// If a key occurs more than once, the last entry wins, like in Docker Compose.
func serviceSwarmPrivileges(project *types.Project, opts []string) (swarm.Privileges, error) {
	var privileges swarm.Privileges

	for _, opt := range opts {
		parsed, err := parseSecurityOpt(opt)
		if err != nil {
			return swarm.Privileges{}, err
		}

		switch parsed.key {
		case securityOptSeccomp:
			seccomp, seccompErr := swarmSeccompOpts(project, parsed.value)
			if seccompErr != nil {
				return swarm.Privileges{}, seccompErr
			}

			privileges.Seccomp = seccomp
		case securityOptNoNewPrivileges:
			enabled, boolErr := strconv.ParseBool(parsed.value)
			if boolErr != nil {
				return swarm.Privileges{}, fmt.Errorf("invalid value for %s: %q", securityOptNoNewPrivileges, parsed.value)
			}

			privileges.NoNewPrivileges = enabled
		case securityOptAppArmor:
			// Swarm can only disable AppArmor. It cannot select a named profile.
			if parsed.value != appArmorProfileUnconfined {
				return swarm.Privileges{}, fmt.Errorf("%w: %q (only %s=%s is supported)",
					errUnsupportedSecurityOpt, opt, securityOptAppArmor, appArmorProfileUnconfined)
			}

			privileges.AppArmor = &swarm.AppArmorOpts{Mode: swarm.AppArmorModeDisabled}
		case securityOptLabel:
			if privileges.SELinuxContext == nil {
				privileges.SELinuxContext = &swarm.SELinuxContext{}
			}

			if labelErr := applySELinuxLabel(privileges.SELinuxContext, opt, parsed.value); labelErr != nil {
				return swarm.Privileges{}, labelErr
			}
		default:
			return swarm.Privileges{}, fmt.Errorf("%w: %q", errUnsupportedSecurityOpt, opt)
		}
	}

	return privileges, nil
}

// applySELinuxLabel sets one label entry on the SELinux context.
// Swarm supports the same label options as "docker run", except "filetype".
// Several label entries add to the same context. If a field occurs more than
// once, the last entry wins.
func applySELinuxLabel(selinux *swarm.SELinuxContext, opt, value string) error {
	if value == selinuxLabelDisable {
		selinux.Disable = true

		return nil
	}

	// Only cut on the first ":", because an MLS level like "s0:c100,c200" contains ":".
	field, fieldValue, found := strings.Cut(value, ":")
	if !found {
		return unsupportedLabelError(opt)
	}

	var target *string

	switch field {
	case selinuxLabelUser:
		target = &selinux.User
	case selinuxLabelRole:
		target = &selinux.Role
	case selinuxLabelType:
		target = &selinux.Type
	case selinuxLabelLevel:
		target = &selinux.Level
	default:
		return unsupportedLabelError(opt)
	}

	if fieldValue == "" {
		return fmt.Errorf("invalid security_opt: %q requires a value", opt)
	}

	*target = fieldValue

	return nil
}

// unsupportedLabelError returns the error for a label entry that Swarm cannot apply.
func unsupportedLabelError(opt string) error {
	return fmt.Errorf("%w: %q (only %s=%s and the %s, %s, %s and %s fields are supported)",
		errUnsupportedSecurityOpt, opt, securityOptLabel, selinuxLabelDisable,
		selinuxLabelUser, selinuxLabelRole, selinuxLabelType, selinuxLabelLevel)
}

// swarmSeccompOpts converts the value of a seccomp entry to Swarm seccomp options.
// A path value loads the profile file, because Swarm needs the profile content in
// the service spec.
func swarmSeccompOpts(project *types.Project, value string) (*swarm.SeccompOpts, error) {
	switch value {
	case "":
		return nil, fmt.Errorf("invalid security_opt: %s requires a value", securityOptSeccomp)
	case seccompProfileUnconfined:
		return &swarm.SeccompOpts{Mode: swarm.SeccompModeUnconfined}, nil
	case seccompProfileBuiltin:
		return &swarm.SeccompOpts{Mode: swarm.SeccompModeDefault}, nil
	}

	path := seccompProfilePath(project, value)

	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("opening seccomp profile (%s) failed: %w", value, err)
	}

	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("seccomp profile (%s) must be a regular file", value)
	}

	// #nosec G304: the path comes from the compose file of the deployment, like a bind mount source.
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("opening seccomp profile (%s) failed: %w", value, err)
	}

	var config struct {
		DefaultAction string `json:"defaultAction"`
	}

	if err = json.Unmarshal(content, &config); err != nil {
		return nil, fmt.Errorf("invalid seccomp profile (%s): %w", value, err)
	}

	// Docker can interpret a profile with no default action or rules as disabled.
	if strings.TrimSpace(config.DefaultAction) == "" {
		return nil, fmt.Errorf("seccomp profile (%s) requires a defaultAction", value)
	}

	var profile bytes.Buffer
	if err = json.Compact(&profile, content); err != nil {
		return nil, fmt.Errorf("compacting json for seccomp profile (%s) failed: %w", value, err)
	}

	return &swarm.SeccompOpts{Mode: swarm.SeccompModeCustom, Profile: profile.Bytes()}, nil
}

func seccompProfilePath(project *types.Project, path string) string {
	return filepath.Clean(project.RelativePath(path))
}

// SeccompProfilePaths returns the resolved paths of the seccomp profile files of a service.
// It skips invalid entries and does not return errors, because the deployment validates
// the entries itself.
func SeccompProfilePaths(project *types.Project, service types.ServiceConfig) []string {
	var paths []string

	for _, opt := range service.SecurityOpt {
		parsed, err := parseSecurityOpt(opt)
		if err != nil || parsed.key != securityOptSeccomp {
			continue
		}

		switch parsed.value {
		case "", seccompProfileUnconfined, seccompProfileBuiltin:
			continue
		}

		paths = append(paths, seccompProfilePath(project, parsed.value))
	}

	return paths
}
