package swarm

import (
	"context"
	"errors"
	"testing"

	"github.com/docker/cli/cli/command"
	composetypes "github.com/docker/cli/cli/compose/types"
	swarmTypes "github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
	"gotest.tools/v3/assert"
	is "gotest.tools/v3/assert/cmp"

	"github.com/kimdre/doco-cd/internal/docker/options"
)

type privilegesTestCLI struct {
	command.Cli
	api client.APIClient
}

func (c privilegesTestCLI) Client() client.APIClient { return c.api }

type privilegesTestClient struct {
	client.APIClient
	version string
}

func (c privilegesTestClient) ClientVersion() string { return c.version }

func (c privilegesTestClient) Info(context.Context, client.InfoOptions) (client.SystemInfoResult, error) {
	var result client.SystemInfoResult

	result.Info.Swarm.ControlAvailable = true

	return result, nil
}

func TestDeployComposeChecksPrivilegesBeforePreparingVolumes(t *testing.T) {
	t.Parallel()

	prepareErr := errors.New("stop after volume preparation")
	called := false
	opts := &options.Deploy{
		ServicePrivileges: map[string]swarmTypes.Privileges{"app": {NoNewPrivileges: true}},
		PrepareVolumes: func(context.Context) error {
			called = true
			return prepareErr
		},
	}

	err := deployCompose(t.Context(), privilegesTestCLI{api: privilegesTestClient{version: "1.43"}}, opts, nil)
	assert.ErrorContains(t, err, "security_opt requires Docker API version 1.44")
	assert.Check(t, !called, "must not prepare volumes on an unsupported API version")

	err = deployCompose(t.Context(), privilegesTestCLI{api: privilegesTestClient{version: "1.44"}}, opts, &composetypes.Config{})
	assert.ErrorIs(t, err, prepareErr)
	assert.Check(t, called, "must prepare volumes on a supported API version")
}

func TestCheckServicePrivilegesSupported(t *testing.T) {
	t.Parallel()

	privileges := map[string]swarmTypes.Privileges{"app": {NoNewPrivileges: true}}

	testCases := []struct {
		name       string
		apiVersion string
		privileges map[string]swarmTypes.Privileges
		wantErr    bool
	}{
		{name: "no privileges on old API", apiVersion: "1.40", privileges: nil},
		{name: "empty privileges on old API", apiVersion: "1.43", privileges: map[string]swarmTypes.Privileges{}},
		{name: "privileges on API 1.43", apiVersion: "1.43", privileges: privileges, wantErr: true},
		{name: "privileges on API 1.40", apiVersion: "1.40", privileges: privileges, wantErr: true},
		{name: "privileges on API 1.44", apiVersion: "1.44", privileges: privileges},
		{name: "privileges on API 1.51", apiVersion: "1.51", privileges: privileges},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := checkServicePrivilegesSupported(tc.apiVersion, tc.privileges)
			if !tc.wantErr {
				assert.NilError(t, err)

				return
			}

			assert.ErrorContains(t, err, "security_opt requires Docker API version 1.44")
			assert.ErrorContains(t, err, "the API version is "+tc.apiVersion)
		})
	}
}

func TestApplyServicePrivileges(t *testing.T) {
	t.Parallel()

	seccomp := &swarmTypes.SeccompOpts{Mode: swarmTypes.SeccompModeCustom, Profile: []byte(`{"defaultAction":"SCMP_ACT_ERRNO"}`)}
	appArmor := &swarmTypes.AppArmorOpts{Mode: swarmTypes.AppArmorModeDisabled}
	credentialSpec := &swarmTypes.CredentialSpec{Config: "cred"}
	seLinuxContext := &swarmTypes.SELinuxContext{Disable: true}

	originalPrivileges := &swarmTypes.Privileges{
		CredentialSpec:  credentialSpec,
		SELinuxContext:  seLinuxContext,
		NoNewPrivileges: true,
	}
	originalSpec := &swarmTypes.ContainerSpec{Image: "nginx", Privileges: originalPrivileges}
	untouchedSpec := &swarmTypes.ContainerSpec{Image: "redis"}
	desiredSELinux := &swarmTypes.SELinuxContext{Type: "svirt_apache_t", Level: "s0:c100,c200"}
	seLinuxSpec := &swarmTypes.ContainerSpec{
		Image:      "httpd",
		Privileges: &swarmTypes.Privileges{CredentialSpec: credentialSpec, SELinuxContext: seLinuxContext},
	}

	services := map[string]swarmTypes.ServiceSpec{
		"existing": {TaskTemplate: swarmTypes.TaskSpec{ContainerSpec: originalSpec}},
		"empty":    {TaskTemplate: swarmTypes.TaskSpec{ContainerSpec: &swarmTypes.ContainerSpec{Image: "alpine"}}},
		"no-spec":  {TaskTemplate: swarmTypes.TaskSpec{}},
		"other":    {TaskTemplate: swarmTypes.TaskSpec{ContainerSpec: untouchedSpec}},
		"selinux":  {TaskTemplate: swarmTypes.TaskSpec{ContainerSpec: seLinuxSpec}},
	}

	applyServicePrivileges(services, map[string]swarmTypes.Privileges{
		"existing": {Seccomp: seccomp, AppArmor: appArmor},
		"empty":    {NoNewPrivileges: true},
		"no-spec":  {NoNewPrivileges: true},
		"missing":  {NoNewPrivileges: true},
		"selinux":  {SELinuxContext: desiredSELinux},
	})

	existing := services["existing"].TaskTemplate.ContainerSpec
	assert.Check(t, is.Equal(existing.Image, "nginx"))
	assert.Check(t, is.Equal(existing.Privileges.Seccomp, seccomp))
	assert.Check(t, is.Equal(existing.Privileges.AppArmor, appArmor))
	assert.Check(t, !existing.Privileges.NoNewPrivileges, "the desired privileges must replace no-new-privileges")
	assert.Check(t, is.Equal(existing.Privileges.CredentialSpec, credentialSpec))
	assert.Check(t, is.Equal(existing.Privileges.SELinuxContext, seLinuxContext))

	// The input specs must not change, because the converter may share them.
	assert.Check(t, existing != originalSpec)
	assert.Check(t, existing.Privileges != originalPrivileges)
	assert.Check(t, originalSpec.Privileges == originalPrivileges)
	assert.Check(t, originalPrivileges.NoNewPrivileges)
	assert.Check(t, originalPrivileges.Seccomp == nil)

	empty := services["empty"].TaskTemplate.ContainerSpec
	assert.Assert(t, empty.Privileges != nil)
	assert.Check(t, empty.Privileges.NoNewPrivileges)
	assert.Check(t, empty.Privileges.Seccomp == nil)

	assert.Check(t, services["no-spec"].TaskTemplate.ContainerSpec == nil)
	assert.Check(t, services["other"].TaskTemplate.ContainerSpec == untouchedSpec)
	assert.Check(t, untouchedSpec.Privileges == nil)

	selinux := services["selinux"].TaskTemplate.ContainerSpec
	assert.Check(t, is.Equal(selinux.Privileges.SELinuxContext, desiredSELinux))
	assert.Check(t, is.Equal(selinux.Privileges.CredentialSpec, credentialSpec))
	assert.Check(t, seLinuxSpec.Privileges.SELinuxContext == seLinuxContext)

	_, ok := services["missing"]
	assert.Check(t, !ok, "a missing service must not be added")
	assert.Check(t, is.Len(services, 5))
}

func TestApplyServicePrivileges_NoPrivileges(t *testing.T) {
	t.Parallel()

	spec := &swarmTypes.ContainerSpec{Image: "nginx"}
	services := map[string]swarmTypes.ServiceSpec{
		"app": {TaskTemplate: swarmTypes.TaskSpec{ContainerSpec: spec}},
	}

	applyServicePrivileges(services, nil)
	applyServicePrivileges(services, map[string]swarmTypes.Privileges{})
	applyServicePrivileges(nil, map[string]swarmTypes.Privileges{"app": {NoNewPrivileges: true}})

	assert.Check(t, services["app"].TaskTemplate.ContainerSpec == spec)
	assert.Check(t, spec.Privileges == nil)
}
