package docker

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/moby/moby/api/types/swarm"

	"github.com/kimdre/doco-cd/internal/filesystem"
)

const testSeccompProfile = `{
  "defaultAction": "SCMP_ACT_ERRNO",
  "syscalls": [
    {"names": ["read", "write"], "action": "SCMP_ACT_ALLOW"}
  ]
}
`

const testSeccompProfileCompact = `{"defaultAction":"SCMP_ACT_ERRNO","syscalls":[{"names":["read","write"],"action":"SCMP_ACT_ALLOW"}]}`

func writeSeccompProfile(t *testing.T, path, content string) string {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), filesystem.PermDir); err != nil {
		t.Fatalf("failed to create %s: %v", filepath.Dir(path), err)
	}

	if err := os.WriteFile(path, []byte(content), filesystem.PermOwner); err != nil {
		t.Fatalf("failed to write %s: %v", path, err)
	}

	return path
}

func securityOptProject(workingDir string, opts ...string) *types.Project {
	return &types.Project{
		WorkingDir: workingDir,
		Services: types.Services{
			"app": {Name: "app", SecurityOpt: opts},
		},
	}
}

func TestParseSecurityOpt(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		opt     string
		want    securityOpt
		wantErr bool
	}{
		{opt: "no-new-privileges", want: securityOpt{key: "no-new-privileges", value: "true"}},
		{opt: "no-new-privileges:false", want: securityOpt{key: "no-new-privileges", value: "false"}},
		{opt: "no-new-privileges=true", want: securityOpt{key: "no-new-privileges", value: "true"}},
		{opt: "seccomp=unconfined", want: securityOpt{key: "seccomp", value: "unconfined"}},
		{opt: "seccomp:profile.json", want: securityOpt{key: "seccomp", value: "profile.json"}},
		{opt: "seccomp=C:/profiles/a.json", want: securityOpt{key: "seccomp", value: "C:/profiles/a.json"}},
		{opt: "label=type:svirt_apache_t", want: securityOpt{key: "label", value: "type:svirt_apache_t"}},
		{opt: "apparmor", wantErr: true},
		{opt: "seccomp", wantErr: true},
	}

	for _, tc := range testCases {
		t.Run(tc.opt, func(t *testing.T) {
			t.Parallel()

			got, err := parseSecurityOpt(tc.opt)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %+v", got)
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if got != tc.want {
				t.Errorf("expected %+v, got %+v", tc.want, got)
			}
		})
	}
}

func TestSwarmServicePrivileges(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	writeSeccompProfile(t, filepath.Join(workingDir, "profiles", "seccomp.json"), testSeccompProfile)
	absProfile := writeSeccompProfile(t, filepath.Join(t.TempDir(), "abs.json"), testSeccompProfile)

	customSeccomp := &swarm.SeccompOpts{Mode: swarm.SeccompModeCustom, Profile: []byte(testSeccompProfileCompact)}

	testCases := []struct {
		name string
		opts []string
		want swarm.Privileges
	}{
		{
			name: "bare no-new-privileges",
			opts: []string{"no-new-privileges"},
			want: swarm.Privileges{NoNewPrivileges: true},
		},
		{
			name: "no-new-privileges with colon",
			opts: []string{"no-new-privileges:true"},
			want: swarm.Privileges{NoNewPrivileges: true},
		},
		{
			name: "no-new-privileges disabled",
			opts: []string{"no-new-privileges=false"},
			want: swarm.Privileges{},
		},
		{
			name: "seccomp unconfined",
			opts: []string{"seccomp=unconfined"},
			want: swarm.Privileges{Seccomp: &swarm.SeccompOpts{Mode: swarm.SeccompModeUnconfined}},
		},
		{
			name: "seccomp builtin uses the daemon default",
			opts: []string{"seccomp:builtin"},
			want: swarm.Privileges{Seccomp: &swarm.SeccompOpts{Mode: swarm.SeccompModeDefault}},
		},
		{
			name: "seccomp relative profile is compacted",
			opts: []string{"seccomp=profiles/seccomp.json"},
			want: swarm.Privileges{Seccomp: customSeccomp},
		},
		{
			name: "seccomp relative profile with dot prefix",
			opts: []string{"seccomp=./profiles/seccomp.json"},
			want: swarm.Privileges{Seccomp: customSeccomp},
		},
		{
			name: "seccomp absolute profile",
			opts: []string{"seccomp=" + absProfile},
			want: swarm.Privileges{Seccomp: customSeccomp},
		},
		{
			name: "apparmor unconfined",
			opts: []string{"apparmor=unconfined"},
			want: swarm.Privileges{AppArmor: &swarm.AppArmorOpts{Mode: swarm.AppArmorModeDisabled}},
		},
		{
			name: "all supported entries",
			opts: []string{"no-new-privileges:true", "seccomp=profiles/seccomp.json", "apparmor:unconfined"},
			want: swarm.Privileges{
				NoNewPrivileges: true,
				Seccomp:         customSeccomp,
				AppArmor:        &swarm.AppArmorOpts{Mode: swarm.AppArmorModeDisabled},
			},
		},
		{
			name: "last entry wins",
			opts: []string{"seccomp=unconfined", "seccomp=profiles/seccomp.json", "no-new-privileges", "no-new-privileges=false"},
			want: swarm.Privileges{Seccomp: customSeccomp},
		},
		{
			name: "selinux label disable",
			opts: []string{"label=disable"},
			want: swarm.Privileges{SELinuxContext: &swarm.SELinuxContext{Disable: true}},
		},
		{
			name: "selinux label disable with colon",
			opts: []string{"label:disable"},
			want: swarm.Privileges{SELinuxContext: &swarm.SELinuxContext{Disable: true}},
		},
		{
			name: "selinux label fields are combined",
			opts: []string{"label=user:system_u", "label:role:system_r", "label=type:svirt_apache_t", "label=level:s0:c100,c200"},
			want: swarm.Privileges{SELinuxContext: &swarm.SELinuxContext{
				User:  "system_u",
				Role:  "system_r",
				Type:  "svirt_apache_t",
				Level: "s0:c100,c200",
			}},
		},
		{
			name: "selinux label last field entry wins",
			opts: []string{"label=type:first_t", "label=type:second_t"},
			want: swarm.Privileges{SELinuxContext: &swarm.SELinuxContext{Type: "second_t"}},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := swarmServicePrivileges(securityOptProject(workingDir, tc.opts...))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			want := map[string]swarm.Privileges{"app": tc.want}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("expected %+v, got %+v", want, got)
			}
		})
	}
}

func TestSwarmServicePrivileges_NoEntries(t *testing.T) {
	t.Parallel()

	got, err := swarmServicePrivileges(nil)
	if err != nil || got != nil {
		t.Fatalf("expected nil result for nil project, got %v, %v", got, err)
	}

	project := &types.Project{
		Services: types.Services{
			"app": {Name: "app"},
			"db":  {Name: "db", SecurityOpt: []string{}},
		},
	}

	got, err = swarmServicePrivileges(project)
	if err != nil || got != nil {
		t.Fatalf("expected nil result without entries, got %v, %v", got, err)
	}

	project.Services["web"] = types.ServiceConfig{Name: "web", SecurityOpt: []string{"no-new-privileges"}}

	got, err = swarmServicePrivileges(project)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := map[string]swarm.Privileges{"web": {NoNewPrivileges: true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("expected only services with entries %+v, got %+v", want, got)
	}
}

func TestSwarmServicePrivileges_Errors(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	writeSeccompProfile(t, filepath.Join(workingDir, "invalid.json"), "{not json")
	writeSeccompProfile(t, filepath.Join(workingDir, "null.json"), "null")
	writeSeccompProfile(t, filepath.Join(workingDir, "empty.json"), "{}")

	testCases := []struct {
		name            string
		opt             string
		wantUnsupported bool
		wantErrContains string
	}{
		{name: "selinux filetype label", opt: "label=filetype:svirt_image_t", wantUnsupported: true},
		{name: "selinux label without field", opt: "label=foo", wantUnsupported: true},
		{name: "unknown selinux label field", opt: "label=bogus:x", wantUnsupported: true},
		{name: "empty selinux label field", opt: "label=type:", wantErrContains: "requires a value"},
		{name: "named apparmor profile", opt: "apparmor=docker-default", wantUnsupported: true},
		{name: "systempaths", opt: "systempaths=unconfined", wantUnsupported: true},
		{name: "unknown key", opt: "foo=bar", wantUnsupported: true},
		{name: "invalid no-new-privileges value", opt: "no-new-privileges=maybe", wantErrContains: "invalid value for no-new-privileges"},
		{name: "empty seccomp value", opt: "seccomp=", wantErrContains: "requires a value"},
		{name: "missing separator", opt: "apparmor", wantErrContains: "invalid security_opt"},
		{name: "missing profile", opt: "seccomp=missing.json", wantErrContains: "opening seccomp profile (missing.json) failed"},
		{name: "directory instead of file", opt: "seccomp=.", wantErrContains: "must be a regular file"},
		{name: "invalid profile json", opt: "seccomp=invalid.json", wantErrContains: "invalid seccomp profile (invalid.json)"},
		{name: "null profile", opt: "seccomp=null.json", wantErrContains: "requires a defaultAction"},
		{name: "missing default action", opt: "seccomp=empty.json", wantErrContains: "requires a defaultAction"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := swarmServicePrivileges(securityOptProject(workingDir, "no-new-privileges", tc.opt))
			if err == nil {
				t.Fatalf("expected an error, got %+v", got)
			}

			if got != nil {
				t.Errorf("expected no privileges on error, got %+v", got)
			}

			if !strings.Contains(err.Error(), `service "app"`) {
				t.Errorf("expected the error to name the service, got %v", err)
			}

			if errors.Is(err, errUnsupportedSecurityOpt) != tc.wantUnsupported {
				t.Errorf("expected errors.Is(err, errUnsupportedSecurityOpt) to be %t, got error %v", tc.wantUnsupported, err)
			}

			if tc.wantErrContains != "" && !strings.Contains(err.Error(), tc.wantErrContains) {
				t.Errorf("expected the error to contain %q, got %v", tc.wantErrContains, err)
			}
		})
	}
}

func TestSeccompProfilePaths(t *testing.T) {
	t.Parallel()

	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no home directory: %v", err)
	}

	const workingDir = "/repo/stacks/app"

	service := types.ServiceConfig{
		Name: "app",
		SecurityOpt: []string{
			"no-new-privileges",
			"apparmor=unconfined",
			"label=type:svirt_apache_t",
			"seccomp",
			"seccomp=",
			"seccomp=unconfined",
			"seccomp:builtin",
			"seccomp=profiles/a.json",
			"seccomp:../shared/b.json",
			"seccomp=/etc/docker/c.json",
			"seccomp=~/d.json",
			"seccomp=~profile.json",
		},
	}

	project := &types.Project{WorkingDir: workingDir, Services: types.Services{"app": service}}

	got := SeccompProfilePaths(project, service)
	want := []string{
		"/repo/stacks/app/profiles/a.json",
		"/repo/stacks/shared/b.json",
		"/etc/docker/c.json",
		filepath.Join(home, "d.json"),
		filepath.Join(home, "profile.json"),
	}

	if !slices.Equal(got, want) {
		t.Errorf("expected %v, got %v", want, got)
	}
}

func TestHasChangedSecurityOptFiles(t *testing.T) {
	t.Parallel()

	const repoRoot = "/data/doco-cd/fake-repo-root"

	project := &types.Project{
		WorkingDir: repoRoot + "/stack",
		Services: types.Services{
			"relative": {Name: "relative", SecurityOpt: []string{"seccomp=profiles/seccomp.json"}},
			"absolute": {Name: "absolute", SecurityOpt: []string{"seccomp:" + repoRoot + "/shared/seccomp.json"}},
			"outside":  {Name: "outside", SecurityOpt: []string{"seccomp=/etc/docker/seccomp.json"}},
			"special":  {Name: "special", SecurityOpt: []string{"seccomp=unconfined", "no-new-privileges"}},
			"none":     {Name: "none"},
		},
	}

	testCases := []struct {
		name            string
		changePath      []string
		expectedChanges []string
	}{
		{
			name:            "relative profile changed",
			changePath:      []string{repoRoot + "/stack/profiles/seccomp.json"},
			expectedChanges: []string{"relative"},
		},
		{
			name:            "absolute profile inside the repository changed",
			changePath:      []string{repoRoot + "/shared/seccomp.json"},
			expectedChanges: []string{"absolute"},
		},
		{
			name:            "unrelated file changed",
			changePath:      []string{repoRoot + "/stack/profiles/other.json"},
			expectedChanges: []string{},
		},
		{
			name:            "no changes",
			changePath:      []string{},
			expectedChanges: []string{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			changes, _ := hasChangedSecurityOptFiles(changedPathMatcher(repoRoot, tc.changePath, nil), project, nil)

			slices.Sort(changes)
			slices.Sort(tc.expectedChanges)

			if !reflect.DeepEqual(changes, tc.expectedChanges) {
				t.Errorf("expected changes %v, but got %v", tc.expectedChanges, changes)
			}
		})
	}
}
