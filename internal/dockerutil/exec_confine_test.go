package dockerutil

import (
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

// A privileged exec (sidecar UID, root, or a user the runtime resolves itself)
// gets an absolute command and exactly one PATH, the system one, whatever PATH
// the caller passed.
func TestConfineExec_PrivilegedUserGetsAbsoluteCommandAndPinnedPath(t *testing.T) {
	for _, user := range []string{"1002:1002", "1002", "0:0", "0", "root", ""} {
		cmd, env, err := ConfineExec(user, []string{"sh", "-c", "base64 -d | crewship-sidecar"}, []string{hostileContainerPath, "KEEP=1"})
		if err != nil {
			t.Fatalf("user %q: %v", user, err)
		}
		if want := []string{"/bin/sh", "-c", "base64 -d | crewship-sidecar"}; !slices.Equal(cmd, want) {
			t.Errorf("user %q: cmd = %q, want %q", user, cmd, want)
		}
		if got := pathEntries(env); !slices.Equal(got, []string{"PATH=" + PrivilegedExecPath}) {
			t.Errorf("user %q: PATH entries = %q, want only the system PATH", user, got)
		}
		if !slices.Contains(env, "KEEP=1") {
			t.Errorf("user %q: other variables dropped: %q", user, env)
		}
	}
	// No Env at all: the exec would inherit the container PATH, so one is added.
	_, env, err := ConfineExec("1002:1002", []string{"/bin/sh"}, nil)
	if err != nil || !slices.Equal(env, []string{"PATH=" + PrivilegedExecPath}) {
		t.Fatalf("env = %q, err = %v; want the pinned PATH", env, err)
	}
	for _, dir := range strings.Split(PrivilegedExecPath, ":") {
		if strings.HasPrefix(dir, "/home/") || strings.HasPrefix(dir, "/opt/") || strings.Contains(dir, "npm-global") || strings.Contains(dir, "py-utils") {
			t.Fatalf("PrivilegedExecPath contains agent-writable %s", dir)
		}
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
