package dockerutil

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
)

// AgentExecUID is the crew agent's UID. An exec as this UID runs with the
// agent's own privileges, so it keeps the container's PATH.
const AgentExecUID = "1001"

// PrivilegedExecPath is the only PATH an exec as any other identity sees: the
// image's system directories, which are root-owned and on a read-only root
// filesystem in a crew container.
//
// The container's own PATH puts agent-writable directories first
// (/opt/crewship/bin, /opt/mise/data/shims, /home/agent/.local/bin,
// /opt/crew-tools/bin, see devcontainer.AgentToolPathDirs). An exec that
// leaves Env unset inherits that PATH, and the runtime resolves a bare
// Cmd[0], and every bare name inside an `sh -c` body, through it. A file the
// agent plants as ~/.local/bin/sh then runs as the sidecar UID or as root on
// the next such exec. The sbin directories are included because root steps
// (apt-get through dpkg) need them.
const PrivilegedExecPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// privilegedExecDirs are the directories an absolute privileged Cmd[0] may
// live in: exactly the PrivilegedExecPath entries.
var privilegedExecDirs = strings.Split(PrivilegedExecPath, ":")

// privilegedExecCommands maps the bare names privileged callers have used to
// the absolute path that exists on Debian, Ubuntu, Fedora and Alpine alike.
// Callers should pass absolute paths; this is the fixed fallback, and a name
// not listed here is refused rather than looked up.
var privilegedExecCommands = map[string]string{
	"sh":     "/bin/sh",
	"cat":    "/bin/cat",
	"base64": "/usr/bin/base64",
	"tar":    "/bin/tar",
	"pkill":  "/usr/bin/pkill",
	"sync":   "/bin/sync",
	"env":    "/usr/bin/env",
}

// IsAgentExecUser reports whether user ("uid" or "uid:gid") runs as the
// agent UID.
func IsAgentExecUser(user string) bool {
	uid, _, _ := strings.Cut(strings.TrimSpace(user), ":")
	return uid == AgentExecUID
}

// ConfineExec returns the command and environment an exec as user must run
// with. An agent exec is returned unchanged. Any other identity, including an
// empty user the runtime would resolve itself, gets an absolute Cmd[0] from
// the system directories and PATH pinned to PrivilegedExecPath, overriding
// any PATH the caller or the container supplies. A bare name that is not in
// the fixed table, or an absolute path outside the system directories, is
// refused.
func ConfineExec(user string, cmd, env []string) ([]string, []string, error) {
	if IsAgentExecUser(user) {
		return cmd, env, nil
	}
	if len(cmd) == 0 || cmd[0] == "" {
		return nil, nil, errors.New("privileged exec: empty command")
	}
	name := cmd[0]
	if !strings.HasPrefix(name, "/") {
		abs, ok := privilegedExecCommands[name]
		if !ok {
			return nil, nil, fmt.Errorf("privileged exec as %q: command %q must be an absolute path", user, name)
		}
		name = abs
	}
	if path.Clean(name) != name || !inPrivilegedExecDir(name) {
		return nil, nil, fmt.Errorf("privileged exec as %q: %q is not in a system directory", user, name)
	}
	confinedCmd := append([]string{name}, cmd[1:]...)
	confinedEnv := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, "PATH=") {
			confinedEnv = append(confinedEnv, kv)
		}
	}
	confinedEnv = append(confinedEnv, "PATH="+PrivilegedExecPath)
	return confinedCmd, confinedEnv, nil
}

func inPrivilegedExecDir(name string) bool {
	return slices.Contains(privilegedExecDirs, path.Dir(name))
}
