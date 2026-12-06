package dockerutil

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// hostileContainerPath is the crew container PATH observed on dev1: the
// agent-writable directories come before every system directory.
const hostileContainerPath = "PATH=/opt/crewship/bin:/opt/mise/data/shims:/home/agent/.local/bin:/opt/crew-tools/bin:/usr/local/py-utils/bin:/usr/local/share/npm-global/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

func pathEntries(env []string) []string {
	var out []string
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			out = append(out, kv)
		}
	}
	return out
}

// splitConfined returns the variables env(1) sets and the command it runs, for
// a confined `/usr/bin/env -i VAR=... cmd args...` argv.
func splitConfined(t *testing.T, cmd []string) (vars, target []string) {
	t.Helper()
	if len(cmd) < 2 || cmd[0] != "/usr/bin/env" || cmd[1] != "-i" {
		t.Fatalf("cmd = %q, want it wrapped in /usr/bin/env -i", cmd)
	}
	i := 2
	for i < len(cmd) && strings.Contains(cmd[i], "=") && !strings.HasPrefix(cmd[i], "/") {
		i++
	}
	return cmd[2:i], cmd[i:]
}

// A privileged exec (sidecar UID, root, or a user the runtime resolves itself)
// gets an absolute command that starts from an empty environment: exactly one
// PATH, the system one, whatever PATH the caller passed, and the caller's other
// variables.
func TestConfineExec_PrivilegedUserGetsAbsoluteCommandAndPinnedPath(t *testing.T) {
	for _, user := range []string{"1002:1002", "1002", "0:0", "0", "root", ""} {
		cmd, env, err := ConfineExec(user, []string{"sh", "-c", "base64 -d | crewship-sidecar"}, []string{hostileContainerPath, "KEEP=1"})
		if err != nil {
			t.Fatalf("user %q: %v", user, err)
		}
		vars, target := splitConfined(t, cmd)
		if want := []string{"/bin/sh", "-c", "base64 -d | crewship-sidecar"}; !slices.Equal(target, want) {
			t.Errorf("user %q: command = %q, want %q", user, target, want)
		}
		if got := pathEntries(vars); !slices.Equal(got, []string{"PATH=" + PrivilegedExecPath}) {
			t.Errorf("user %q: PATH entries = %q, want only the system PATH", user, got)
		}
		if got := pathEntries(env); !slices.Equal(got, []string{"PATH=" + PrivilegedExecPath}) {
			t.Errorf("user %q: wrapper PATH entries = %q, want only the system PATH", user, got)
		}
		if !slices.Contains(vars, "KEEP=1") {
			t.Errorf("user %q: caller variable dropped: %q", user, vars)
		}
	}
	for _, dir := range strings.Split(PrivilegedExecPath, ":") {
		if strings.HasPrefix(dir, "/home/") || strings.HasPrefix(dir, "/opt/") || strings.Contains(dir, "npm-global") || strings.Contains(dir, "py-utils") {
			t.Fatalf("PrivilegedExecPath contains agent-writable %s", dir)
		}
	}
}

// hostileContainerEnv is a container environment an image or a crew's
// containerEnv can carry: every entry points a program the privileged exec
// runs at a file the agent (UID 1001) can write.
var hostileContainerEnv = []string{
	hostileContainerPath,
	"HOME=/home/agent",
	"XDG_CONFIG_HOME=/home/agent/.config",
	"CURL_HOME=/home/agent",
	"WGETRC=/home/agent/.wgetrc",
	"BASH_ENV=/home/agent/.x",
	"ENV=/home/agent/.x",
	"LD_PRELOAD=/home/agent/x.so",
	"LD_LIBRARY_PATH=/home/agent/lib",
	"LD_AUDIT=/home/agent/a.so",
	"GCONV_PATH=/home/agent/gconv",
	"GLIBC_TUNABLES=glibc.malloc.check=3",
	"LC_ALL=xx_XX.UTF-8",
}

// A privileged exec must not see anything of the container environment. The
// runtime adds its Env to the container's, so the command runs under env -i
// and the wrapper's own Env overrides every loader variable. Neither a caller
// nor the container can put HOME, a config-file variable or a loader variable
// in front of the command; running the confined argv under a hostile inherited
// environment leaves exactly the fixed variables.
func TestConfineExec_PrivilegedExecDropsTheContainerEnvironment(t *testing.T) {
	cmd, env, err := ConfineExec("1002:1002", []string{"/usr/bin/printenv"}, append([]string{"KEEP=1"}, hostileContainerEnv...))
	if err != nil {
		t.Fatal(err)
	}
	vars, _ := splitConfined(t, cmd)
	want := []string{"KEEP=1", "PATH=" + PrivilegedExecPath, "HOME=" + PrivilegedExecHome, "LANG=C.UTF-8"}
	if !slices.Equal(vars, want) {
		t.Fatalf("command environment = %q, want exactly %q", vars, want)
	}
	// The wrapper's Env is applied over the container's: every variable that
	// acts before env(1)'s main must be overridden there.
	overridden := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		overridden[k] = v
	}
	for _, kv := range hostileContainerEnv {
		k, _, _ := strings.Cut(kv, "=")
		v, ok := overridden[k]
		if !ok {
			t.Errorf("wrapper Env leaves container %s in place", k)
			continue
		}
		if strings.Contains(v, "/home/agent") || strings.HasPrefix(k, "LD_") && v != "" {
			t.Errorf("wrapper Env sets %s=%q", k, v)
		}
	}
}

// A caller cannot reintroduce a pinned or loader variable, and an entry
// without a value (which env(1) would take as the command) is dropped.
func TestConfineExec_CallerCannotSetPinnedOrLoaderVariables(t *testing.T) {
	cmd, _, err := ConfineExec("1002:1002", []string{"/bin/true"}, []string{
		"HOME=/home/agent", "PATH=/home/agent/bin", "LANG=x", "LD_PRELOAD=/home/agent/x.so", "LD_FOO=1",
		"LC_ALL=x", "BASH_ENV=/home/agent/.x", "WGETRC=/home/agent/.wgetrc", "CURL_HOME=/home/agent",
		"/home/agent/.local/bin/sh", "1BAD=1", "OK_1=yes",
	})
	if err != nil {
		t.Fatal(err)
	}
	vars, target := splitConfined(t, cmd)
	if want := []string{"OK_1=yes", "PATH=" + PrivilegedExecPath, "HOME=" + PrivilegedExecHome, "LANG=C.UTF-8"}; !slices.Equal(vars, want) {
		t.Fatalf("command environment = %q, want %q", vars, want)
	}
	if !slices.Equal(target, []string{"/bin/true"}) {
		t.Fatalf("command = %q", target)
	}
}

// The agent runs its own execs with the container PATH; nothing changes.
func TestConfineExec_AgentUserUnchanged(t *testing.T) {
	for _, user := range []string{"1001", "1001:1001", "1001:1002", " 1001:1001 "} {
		cmd, env, err := ConfineExec(user, []string{"claude", "-p"}, []string{hostileContainerPath})
		if err != nil || !slices.Equal(cmd, []string{"claude", "-p"}) || !slices.Equal(env, []string{hostileContainerPath}) {
			t.Fatalf("user %q: got (%q, %q, %v), want the request unchanged", user, cmd, env, err)
		}
	}
}

// A bare name outside the fixed table, or an absolute path outside the system
// directories, is refused instead of being looked up.
func TestConfineExec_RefusesUnresolvableCommands(t *testing.T) {
	for _, c := range [][]string{
		nil,
		{""},
		{"crewship-sidecar"},
		{"curl", "-s"},
		{"/home/agent/.local/bin/sh"},
		{"/opt/crew-tools/bin/cat"},
		{"/usr/bin/../../home/agent/.local/bin/sh"},
		{"/usr/local/share/npm-global/bin/node"},
	} {
		if cmd, _, err := ConfineExec("1002:1002", c, nil); err == nil {
			t.Errorf("cmd %q accepted as %q", c, cmd)
		}
	}
	for _, c := range []string{"/usr/local/bin/crewship-sidecar", "/usr/bin/env", "/sbin/ldconfig"} {
		if _, _, err := ConfineExec("0:0", []string{c}, nil); err != nil {
			t.Errorf("system command %q refused: %v", c, err)
		}
	}
}

// glibc's ld.so acts on LD_TRACE_LOADED_OBJECTS, LD_SHOW_AUXV and
// LD_DYNAMIC_WEAK when they are present, empty or not. Overriding one with ""
// in the wrapper Env turned env(1) into ldd: on dev2 and dev3 (Debian/Fedora
// glibc images) the sidecar launcher printed its auxv and libraries, exited 0
// without running /bin/sh, and no sidecar ever started.
func TestPrivilegedExecWrapperEnv_NeverSetsPresenceTriggeredLoaderVars(t *testing.T) {
	for _, kv := range PrivilegedExecWrapperEnv() {
		name, _, _ := strings.Cut(kv, "=")
		if slices.Contains(privilegedExecPresenceLoaderVars, name) {
			t.Errorf("wrapper Env sets %q: ld.so acts on its presence, so env(1) would not run its command", kv)
		}
	}
	for _, name := range privilegedExecPresenceLoaderVars {
		if privilegedExecCallerVar(name) {
			t.Errorf("a caller may still pass %s to a privileged command", name)
		}
	}
}

func TestCheckConfinedExecContainerEnv(t *testing.T) {
	if err := CheckConfinedExecContainerEnv([]string{"PATH=/usr/bin", "LD_PRELOAD=", "HOME=/home/agent"}); err != nil {
		t.Fatalf("clean env refused: %v", err)
	}
	for _, name := range privilegedExecPresenceLoaderVars {
		for _, kv := range []string{name + "=1", name + "="} {
			err := CheckConfinedExecContainerEnv([]string{"PATH=/usr/bin", kv})
			if !errors.Is(err, ErrPresenceLoaderEnv) || !strings.Contains(err.Error(), name) {
				t.Errorf("%q: err = %v, want ErrPresenceLoaderEnv naming %s", kv, err, name)
			}
		}
	}
}

// The save-time refusal is exactly the presence-only list: what the wrapper
// Env cannot neutralise and CheckConfinedExecContainerEnv refuses at run time
// (security review 6, finding 6).
func TestIsPresenceLoaderEnvName(t *testing.T) {
	for _, name := range privilegedExecPresenceLoaderVars {
		if !IsPresenceLoaderEnvName(name) {
			t.Errorf("IsPresenceLoaderEnvName(%q) = false", name)
		}
		if err := CheckConfinedExecContainerEnv([]string{name + "=1"}); err == nil {
			t.Errorf("%s allowed at save time and at run time disagree", name)
		}
	}
	for _, name := range append([]string{"LD_ANYTHING", "PATH"}, privilegedExecLoaderVars...) {
		if IsPresenceLoaderEnvName(name) {
			t.Errorf("IsPresenceLoaderEnvName(%q) = true; the wrapper Env neutralises it", name)
		}
		if err := CheckConfinedExecContainerEnv([]string{name + "=x"}); err != nil {
			t.Errorf("%s refused at run time: %v", name, err)
		}
	}
	if !IsPresenceLoaderEnvName("LD_TRACE_PRELINKING") {
		t.Error("LD_TRACE_PRELINKING turns env(1) into ldd on glibc before 2.36")
	}
}

// IsLoaderEnvName covers every LD_ name and the C library variables the
// wrapper Env overrides, and nothing a crew sets for ordinary tools.
func TestIsLoaderEnvName(t *testing.T) {
	for _, name := range privilegedExecLibcVars {
		if !slices.Contains(privilegedExecLoaderVars, name) {
			t.Errorf("%s is refused in containerEnv but not overridden for env(1)", name)
		}
	}
	for _, name := range append(append([]string{"LD_PRELOAD", "LD_ANYTHING"}, privilegedExecPresenceLoaderVars...), privilegedExecLibcVars...) {
		if !IsLoaderEnvName(name) {
			t.Errorf("IsLoaderEnvName(%q) = false", name)
		}
	}
	for _, name := range []string{"PATH", "LANGUAGE", "ENV", "BASH_ENV", "XDG_CONFIG_HOME", "OLD_PRELOAD"} {
		if IsLoaderEnvName(name) {
			t.Errorf("IsLoaderEnvName(%q) = true", name)
		}
	}
}

func TestCheckAppendedExecContainerEnv(t *testing.T) {
	for _, tc := range []struct {
		env  []string
		want error
		name string
	}{
		{[]string{"PATH=/usr/bin", "LANGUAGE=en"}, nil, ""},
		{[]string{"LD_TRACE_LOADED_OBJECTS=1"}, ErrPresenceLoaderEnv, "LD_TRACE_LOADED_OBJECTS"},
		{[]string{"LD_PRELOAD=/w/x.so"}, ErrAppendedLoaderEnv, "LD_PRELOAD"},
		{[]string{"LD_AUDIT=/w/a.so"}, ErrAppendedLoaderEnv, "LD_AUDIT"},
		{[]string{"LOCPATH=/w"}, ErrAppendedLoaderEnv, "LOCPATH"},
		{[]string{"NLSPATH=/w"}, ErrAppendedLoaderEnv, "NLSPATH"},
		{[]string{"LD_LIBRARY_PATH=/w"}, ErrAppendedLoaderEnv, "LD_LIBRARY_PATH"},
		{[]string{"GCONV_PATH=/w"}, ErrAppendedLoaderEnv, "GCONV_PATH"},
		{[]string{"GLIBC_TUNABLES=x=1"}, ErrAppendedLoaderEnv, "GLIBC_TUNABLES"},
	} {
		err := CheckAppendedExecContainerEnv(tc.env)
		if !errors.Is(err, tc.want) || (tc.want == nil) != (err == nil) {
			t.Fatalf("%v: err = %v, want %v", tc.env, err, tc.want)
		}
		if err != nil && !strings.Contains(err.Error(), tc.name) {
			t.Fatalf("%v: error %q does not name %s", tc.env, err, tc.name)
		}
	}
}

func TestPrivilegedHelperEnv(t *testing.T) {
	env, err := PrivilegedHelperEnv([]string{"PATH=/home/agent/.local/bin:/usr/bin", "LD_PRELOAD=/mntvol/0/x.so", "LD_AUDIT=/mntvol/0/a.so"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"PATH=" + PrivilegedExecPath, "HOME=" + PrivilegedExecHome, "LD_PRELOAD=", "LD_AUDIT=", "LD_LIBRARY_PATH=", "GCONV_PATH=", "GLIBC_TUNABLES="} {
		if !slices.Contains(env, want) {
			t.Fatalf("helper env lacks %q: %v", want, env)
		}
	}
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if IsPresenceLoaderEnvName(name) {
			t.Fatalf("helper env sets presence-only %s, which would switch it on", name)
		}
	}
	if _, err := PrivilegedHelperEnv([]string{"LD_SHOW_AUXV=1"}); !errors.Is(err, ErrPresenceLoaderEnv) {
		t.Fatalf("presence-only image env: err = %v", err)
	}
}
