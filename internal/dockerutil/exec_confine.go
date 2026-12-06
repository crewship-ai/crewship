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

// PrivilegedExecHome is the HOME a non-agent exec runs with: a path that does
// not exist under a root-owned, read-only root. The container's own HOME is
// /home/agent in most images, so a privileged curl, wget, git or shell would
// otherwise read the agent's ~/.curlrc, ~/.wgetrc (use_askpass runs a program)
// and similar files as the sidecar UID or as root.
const PrivilegedExecHome = "/nonexistent"

// privilegedExecEnvPath is the env(1) a non-agent exec is wrapped in. It is in
// a system directory on Debian, Ubuntu, Fedora and Alpine (busybox) alike.
const privilegedExecEnvPath = "/usr/bin/env"

// privilegedExecLoaderVars are the variables the C library or the dynamic
// loader act on before main: they would load agent code into the env(1)
// wrapper itself, ahead of its -i. A runtime exec merges its Env over the
// container's, so each is overridden with an empty value, which glibc and musl
// treat as unset for every name listed here. HOME, the locale and PATH are
// pinned beside them. The config-file variables of common tools are listed
// too, so a caller cannot pass them to the command either.
//
// A variable glibc's ld.so acts on by its mere presence must never be listed:
// an empty value sets it. See privilegedExecPresenceLoaderVars.
var privilegedExecLoaderVars = []string{
	"LD_PRELOAD", "LD_LIBRARY_PATH", "LD_AUDIT", "LD_DEBUG", "LD_DEBUG_OUTPUT",
	"LD_PROFILE", "LD_PROFILE_OUTPUT", "LD_ORIGIN_PATH",
	"LD_BIND_NOW", "LD_BIND_NOT", "LD_HWCAP_MASK",
	"LD_USE_LOAD_BIAS", "LD_ASSUME_KERNEL",
	"GLIBC_TUNABLES", "GCONV_PATH", "LOCPATH", "NLSPATH", "MALLOC_TRACE",
	"MALLOC_CHECK_", "MALLOC_PERTURB_", "HOSTALIASES", "RES_OPTIONS", "LOCALDOMAIN",
	"LANGUAGE", "XDG_CONFIG_HOME", "BASH_ENV", "ENV", "CURL_HOME", "WGETRC",
	// bash imports both at startup and enables every option they list;
	// SHELLOPTS=noexec makes a root helper's /bin/sh (bash on Fedora, RHEL
	// and UBI images) read its script without running it and exit 0, which
	// the legacy home copy would take for a finished copy and then remove
	// the source volume (security review 9, finding 1). Empty enables none.
	"SHELLOPTS", "BASHOPTS",
}

// privilegedExecPresenceLoaderVars are loader variables glibc's ld.so acts on
// when they are present at all, whatever their value: LD_TRACE_LOADED_OBJECTS
// turns every dynamically linked program into ldd (it prints its libraries
// and exits 0 without running), LD_TRACE_PRELINKING does the same on glibc
// before 2.36 (Debian 11, Ubuntu 22.04), LD_SHOW_AUXV dumps the auxiliary
// vector, and LD_DYNAMIC_WEAK changes symbol resolution. Every other variable
// ld.so reads (rtld.c process_envvars) is either overridden by
// PrivilegedExecWrapperEnv, where an empty value means unset, or only changes
// diagnostics (LD_WARN, LD_VERBOSE). Setting one to "" in the exec
// Env therefore switches it ON for env(1). That is what broke every
// privileged exec on glibc images: the sidecar launcher's env(1) printed its
// auxv and libraries, exited 0, and never ran /bin/sh.
//
// None of them loads code, and env -i already removes them for the command,
// so the wrapper Env leaves them alone. A caller still cannot pass them (any
// LD_ name is refused). An image or crew env that sets one keeps env(1) from
// running at all, and nothing an exec passes can unset a container variable
// (a runtime exec's Env is merged over the container's; env -u would run too
// late, inside the very env(1) the loader already turned into ldd). So the
// providers refuse a confined exec into such a container with
// CheckConfinedExecContainerEnv instead of reading its exit 0 as success
// (security review 4, finding 8). The sidecar launcher additionally requires
// its ready line.
var privilegedExecPresenceLoaderVars = []string{
	"LD_TRACE_LOADED_OBJECTS", "LD_TRACE_PRELINKING", "LD_SHOW_AUXV", "LD_DYNAMIC_WEAK",
}

// privilegedExecFixedEnv is the whole environment the confined command runs
// with, besides the variables its caller passed explicitly.
var privilegedExecFixedEnv = []string{
	"PATH=" + PrivilegedExecPath,
	"HOME=" + PrivilegedExecHome,
	"LANG=C.UTF-8",
}

// ConfineExec returns the command and environment an exec as user must run
// with. An agent exec is returned unchanged.
//
// Any other identity, including an empty user the runtime would resolve
// itself, runs its command under `/usr/bin/env -i`, so the command starts with
// an empty environment plus PATH=PrivilegedExecPath, HOME=PrivilegedExecHome,
// LANG and the caller's own variables. Nothing from the image or the crew's
// containerEnv reaches it: a runtime exec's Env is added to the container's,
// so without -i a privileged exec inherited HOME=/home/agent, XDG_CONFIG_HOME,
// CURL_HOME, WGETRC, BASH_ENV, LD_PRELOAD and the rest. The returned Env, which
// the runtime applies to env(1) itself, overrides the loader variables and
// pins PATH, HOME and the locale for that one step.
//
// Cmd[0] must be absolute and in a system directory; a bare name is resolved
// through a fixed table and anything else is refused. A caller variable named
// like a fixed or loader variable is dropped, and so is an entry without a
// value. The caller's variables travel on env(1)'s argv for the moment before
// it execs the command, so a privileged exec must not pass a secret in Env:
// none does, the sidecar takes its configuration on stdin.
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
	if path.Clean(name) != name || !inPrivilegedExecDir(name) || strings.Contains(name, "=") {
		return nil, nil, fmt.Errorf("privileged exec as %q: %q is not in a system directory", user, name)
	}
	confinedCmd := make([]string, 0, len(cmd)+len(env)+len(privilegedExecFixedEnv)+2)
	confinedCmd = append(confinedCmd, privilegedExecEnvPath, "-i")
	for _, kv := range env {
		key, _, ok := strings.Cut(kv, "=")
		if ok && privilegedExecCallerVar(key) {
			confinedCmd = append(confinedCmd, kv)
		}
	}
	confinedCmd = append(confinedCmd, privilegedExecFixedEnv...)
	confinedCmd = append(confinedCmd, name)
	confinedCmd = append(confinedCmd, cmd[1:]...)
	return confinedCmd, PrivilegedExecWrapperEnv(), nil
}

// PrivilegedExecWrapperEnv is the runtime Env of a confined exec: the fixed
// variables plus every loader variable set empty, so the env(1) wrapper itself
// starts without anything the container env could make it load.
func PrivilegedExecWrapperEnv() []string {
	out := make([]string, 0, len(privilegedExecFixedEnv)+len(privilegedExecLoaderVars)+1)
	out = append(out, privilegedExecFixedEnv...)
	out = append(out, "LC_ALL=C")
	for _, name := range privilegedExecLoaderVars {
		out = append(out, name+"=")
	}
	return out
}

// privilegedExecCallerVar reports whether a caller may set name for a
// privileged command: a plain identifier that is neither pinned here nor one
// the loader, a shell or a config file lookup acts on.
func privilegedExecCallerVar(name string) bool {
	if name == "" || strings.HasPrefix(name, "LD_") || strings.HasPrefix(name, "LC_") {
		return false
	}
	for i, r := range name {
		if r != '_' && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && (i == 0 || r < '0' || r > '9') {
			return false
		}
	}
	switch name {
	case "PATH", "HOME", "LANG":
		return false
	}
	return !slices.Contains(privilegedExecLoaderVars, name)
}

func inPrivilegedExecDir(name string) bool {
	return slices.Contains(privilegedExecDirs, path.Dir(name))
}

// ErrPresenceLoaderEnv refuses a confined exec into a container whose own
// environment sets a presence-only loader variable: env(1) would exit 0
// without running the command.
var ErrPresenceLoaderEnv = errors.New("privileged exec refused: the container environment sets a loader variable that stops every privileged command from running")

// CheckConfinedExecContainerEnv returns ErrPresenceLoaderEnv, naming the
// variables, when containerEnv (the container's configured Env: image plus
// crew containerEnv) sets any of privilegedExecPresenceLoaderVars. Every
// provider runs it before a confined exec, so no privileged step (sidecar
// launch, stop, pre-run install, audit drain, backup) reads a no-op as
// success.
func CheckConfinedExecContainerEnv(containerEnv []string) error {
	var set []string
	for _, kv := range containerEnv {
		name, _, _ := strings.Cut(kv, "=")
		if slices.Contains(privilegedExecPresenceLoaderVars, name) && !slices.Contains(set, name) {
			set = append(set, name)
		}
	}
	if len(set) == 0 {
		return nil
	}
	return fmt.Errorf("%w: remove %s from the crew's containerEnv or the image", ErrPresenceLoaderEnv, strings.Join(set, ", "))
}

// privilegedExecLibcVars are the privilegedExecLoaderVars without the LD_
// prefix that the C library acts on inside env(1) itself, before its -i
// clears the environment: GCONV_PATH and GLIBC_TUNABLES can load or change
// code, the rest change how the wrapper reads files and resolves names. The
// config-file variables of tools (XDG_CONFIG_HOME, BASH_ENV, CURL_HOME, …)
// are not listed: env(1) does not read them, and -i removes them for the
// command.
var privilegedExecLibcVars = []string{
	"GLIBC_TUNABLES", "GCONV_PATH", "LOCPATH", "NLSPATH", "MALLOC_TRACE",
	"MALLOC_CHECK_", "MALLOC_PERTURB_", "HOSTALIASES", "RES_OPTIONS", "LOCALDOMAIN",
}

// IsLoaderEnvName reports whether a container environment variable named
// name acts in a privileged exec's env(1) wrapper before its -i: any LD_
// name (the dynamic loader's, including the presence-only ones) or one of
// privilegedExecLibcVars. Only PrivilegedExecWrapperEnv keeps them from
// reaching a root env(1), so a runtime that cannot apply it refuses a
// privileged exec into a container that sets one
// (CheckUnoverriddenExecContainerEnv).
func IsLoaderEnvName(name string) bool {
	return strings.HasPrefix(name, "LD_") || slices.Contains(privilegedExecLibcVars, name)
}

// IsPresenceLoaderEnvName reports whether name is a loader variable glibc acts
// on by its presence, which nothing an exec passes can neutralise: a crew's
// containerEnv may not set one, because no privileged step (sidecar launch,
// root preflight) could run in its container (CheckConfinedExecContainerEnv).
// Every other loader variable (LD_PRELOAD, LD_AUDIT, LD_LIBRARY_PATH,
// GCONV_PATH, RES_OPTIONS, …) is set empty for env(1) by
// PrivilegedExecWrapperEnv and removed for the command by env -i, so a crew may
// keep it for its own tools (security review 6, finding 6).
func IsPresenceLoaderEnvName(name string) bool {
	return slices.Contains(privilegedExecPresenceLoaderVars, name)
}

// ErrUnoverriddenLoaderEnv refuses a confined exec on a runtime that cannot
// apply PrivilegedExecWrapperEnv into a container whose own environment sets
// a loader variable: env(1) would run as root with it.
var ErrUnoverriddenLoaderEnv = errors.New("privileged exec refused: the container environment sets a loader variable this container runtime cannot override")

// CheckUnoverriddenExecContainerEnv is CheckConfinedExecContainerEnv for a
// runtime that runs the confined command without PrivilegedExecWrapperEnv
// (an Apple container CLI whose environment transport is not verified).
// Besides the presence-only variables it refuses every variable
// IsLoaderEnvName names, so the crew's LD_PRELOAD, LD_LIBRARY_PATH, LD_AUDIT
// or GCONV_PATH never loads code into a root env(1).
func CheckUnoverriddenExecContainerEnv(containerEnv []string) error {
	if err := CheckConfinedExecContainerEnv(containerEnv); err != nil {
		return err
	}
	var set []string
	for _, kv := range containerEnv {
		name, _, _ := strings.Cut(kv, "=")
		if IsLoaderEnvName(name) && !slices.Contains(set, name) {
			set = append(set, name)
		}
	}
	if len(set) == 0 {
		return nil
	}
	return fmt.Errorf("%w: remove %s from the crew's containerEnv or the image, or upgrade the container runtime", ErrUnoverriddenLoaderEnv, strings.Join(set, ", "))
}

// privilegedExecCodeLoaderVars are the loader variables that load code into
// a dynamically linked program, and where a duplicate entry is not safe: glibc
// adds every LD_AUDIT occurrence, takes the first GCONV_PATH and parses every
// GLIBC_TUNABLES, and musl takes the first LD_PRELOAD and LD_LIBRARY_PATH.
// PrivilegedExecWrapperEnv neutralises them only on a runtime whose exec Env
// replaces a same-named container variable.
var privilegedExecCodeLoaderVars = []string{
	"LD_PRELOAD", "LD_AUDIT", "LD_LIBRARY_PATH", "GCONV_PATH", "GLIBC_TUNABLES",
}

// ErrAppendedLoaderEnv refuses a privileged exec on a runtime not proven to
// replace a container variable with the exec's value into a container whose
// own environment sets a code-loading loader variable.
var ErrAppendedLoaderEnv = errors.New("privileged exec refused: the container environment sets a code-loading loader variable this container runtime is not proven to override")

// CheckAppendedExecContainerEnv is CheckConfinedExecContainerEnv for a runtime
// that applies PrivilegedExecWrapperEnv but may append it to the container's
// environment instead of replacing the same-named variables (the Apple
// container CLI 1.x). Besides the presence-only variables it refuses LD_PRELOAD,
// LD_AUDIT, LD_LIBRARY_PATH, GCONV_PATH and GLIBC_TUNABLES, naming them.
func CheckAppendedExecContainerEnv(containerEnv []string) error {
	if err := CheckConfinedExecContainerEnv(containerEnv); err != nil {
		return err
	}
	var set []string
	for _, kv := range containerEnv {
		name, _, _ := strings.Cut(kv, "=")
		if slices.Contains(privilegedExecCodeLoaderVars, name) && !slices.Contains(set, name) {
			set = append(set, name)
		}
	}
	if len(set) == 0 {
		return nil
	}
	return fmt.Errorf("%w: remove %s from the crew's containerEnv or the image", ErrAppendedLoaderEnv, strings.Join(set, ", "))
}

// PrivilegedHelperShell is the shell a root helper container runs its script
// with: absolute, so the image's PATH (which may put agent-writable
// directories first) never resolves it.
const PrivilegedHelperShell = "/bin/sh"

// PrivilegedHelperEnv returns the Config.Env of a short-lived root helper
// container started from a crew image (bind-mount ownership, legacy home copy,
// egress fence). The image ENV carries the crew's containerEnv, and the helper
// mounts the agent's home, so without it PATH, LD_PRELOAD or LD_AUDIT could
// point at a file the agent wrote and run it as root. A container create's Env
// replaces the image's value for the same name on Docker and Podman alike, so
// the helper starts with the same environment as a confined exec's env(1):
// PATH, HOME and the locale pinned, every loader variable empty. imageEnv is
// the image's (or the crew container's) configured Env; a presence-only loader
// variable in it is refused, as before a confined exec, because no value the
// helper sets can switch it off.
func PrivilegedHelperEnv(imageEnv []string) ([]string, error) {
	if err := CheckConfinedExecContainerEnv(imageEnv); err != nil {
		return nil, err
	}
	return PrivilegedExecWrapperEnv(), nil
}
