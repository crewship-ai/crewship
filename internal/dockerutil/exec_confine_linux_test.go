//go:build linux

package dockerutil

// These tests run the confined argv for real on Linux, where /usr/bin/env is
// started by the dynamic loader the crew's environment talks to (glibc's
// ld.so, or musl's). They are what lets a crew keep LD_PRELOAD, LD_AUDIT,
// LD_LIBRARY_PATH and the C library variables in its containerEnv (security
// review 6, finding 6): the wrapper Env reaches env(1) and neutralises them.

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runMerged runs argv with the container environment merged with the exec
// Env the way a runtime merges them (the exec's value wins), and returns
// stdout and stderr.
func runMerged(t *testing.T, argv, containerEnv, execEnv []string) (string, string, error) {
	t.Helper()
	merged := map[string]string{}
	var order []string
	for _, kv := range append(append([]string{}, containerEnv...), execEnv...) {
		k, v, _ := strings.Cut(kv, "=")
		if _, seen := merged[k]; !seen {
			order = append(order, k)
		}
		merged[k] = v
	}
	run := exec.Command(argv[0], argv[1:]...)
	for _, k := range order {
		run.Env = append(run.Env, k+"="+merged[k])
	}
	var stdout, stderr bytes.Buffer
	run.Stdout, run.Stderr = &stdout, &stderr
	err := run.Run()
	return stdout.String(), stderr.String(), err
}

// A container environment that preloads and audits a library the loader
// cannot open makes ld.so say so on stderr for every dynamically linked
// program. Through the confined exec the wrapper Env sets both empty, so
// env(1) starts clean and the command runs. The control run without the
// wrapper Env proves the probe reaches the loader on this host.
func TestConfineExec_WrapperEnvNeutralisesCodeLoadingVariables(t *testing.T) {
	crewEnv := []string{
		"PATH=/usr/bin:/bin",
		"LD_PRELOAD=/nonexistent/r6-preload.so",
		"LD_AUDIT=/nonexistent/r6-audit.so",
		"LD_LIBRARY_PATH=/nonexistent/lib",
		"GCONV_PATH=/nonexistent/gconv",
		"GLIBC_TUNABLES=glibc.malloc.check=3",
		"LOCALDOMAIN=example.invalid",
		"RES_OPTIONS=ndots:9",
		"MALLOC_ARENA_MAX=2",
	}

	_, ctlErr, err := runMerged(t, []string{"/usr/bin/env", "true"}, crewEnv, nil)
	if err != nil {
		t.Fatalf("control run: %v (%s)", err, ctlErr)
	}
	if !strings.Contains(ctlErr, "r6-preload.so") {
		t.Fatalf("the dynamic loader here does not report an unloadable LD_PRELOAD (%q): the probe needs glibc, which every Linux CI image has", ctlErr)
	}

	cmd, env, err := ConfineExec("0:0", []string{"/bin/sh", "-c", "echo confined-command-ran"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := runMerged(t, cmd, crewEnv, env)
	if err != nil {
		t.Fatalf("confined run: %v (%s)", err, stderr)
	}
	if strings.Contains(stderr, "r6-preload.so") || strings.Contains(stderr, "r6-audit.so") {
		t.Fatalf("the crew's LD_PRELOAD/LD_AUDIT reached the privileged env(1): %s", stderr)
	}
	if strings.TrimSpace(stdout) != "confined-command-ran" {
		t.Fatalf("confined command output = %q (stderr %q), want it to have run", stdout, stderr)
	}
}

// Every loader variable the wrapper Env cannot neutralise, because ld.so acts
// on its presence, keeps env(1) from running its command on this host's
// glibc, and is in privilegedExecPresenceLoaderVars, so the save check and
// CheckConfinedExecContainerEnv refuse it. LD_TRACE_PRELINKING is a no-op on
// glibc 2.36 and later; it is listed for older images.
func TestConfineExec_PresenceLoaderVariablesStopEnv(t *testing.T) {
	cmd, env, err := ConfineExec("0:0", []string{"/bin/sh", "-c", "echo confined-command-ran"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	stdout, _, err := runMerged(t, cmd, []string{"PATH=/usr/bin:/bin", "LD_TRACE_LOADED_OBJECTS="}, env)
	if err == nil && strings.TrimSpace(stdout) == "confined-command-ran" {
		t.Fatal("LD_TRACE_LOADED_OBJECTS, even empty, did not stop env(1): the probe needs glibc, which every Linux CI image has")
	}
	for _, name := range []string{"LD_TRACE_LOADED_OBJECTS", "LD_TRACE_PRELINKING"} {
		stdout, stderr, err := runMerged(t, cmd, []string{"PATH=/usr/bin:/bin", name + "=1"}, env)
		ran := err == nil && strings.TrimSpace(stdout) == "confined-command-ran"
		if !ran && !IsPresenceLoaderEnvName(name) {
			t.Errorf("%s stops the privileged command (%q, %q) but is not refused", name, stdout, stderr)
		}
		t.Logf("%s present: command ran = %v", name, ran)
	}
	for _, name := range []string{"LD_PRELOAD", "LD_AUDIT", "LD_LIBRARY_PATH", "GCONV_PATH", "LOCALDOMAIN", "RES_OPTIONS", "MALLOC_ARENA_MAX"} {
		if IsPresenceLoaderEnvName(name) {
			t.Errorf("%s is neutralised by the wrapper Env but refused", name)
		}
	}
}

// A crew containerEnv of SHELLOPTS=noexec makes bash read a script without
// running it and exit 0. A root helper whose /bin/sh is bash (Fedora, RHEL,
// UBI images) would then report a copy that never ran as done, and the legacy
// home migration removes its source volume after exit 0 (security review 9,
// finding 1). The helper and wrapper Env set SHELLOPTS and BASHOPTS empty, so
// the script runs. The control run proves the probe works on this host.
func TestPrivilegedHelperEnv_NeutralisesBashShellOptions(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is required for this probe on Linux: %v", err)
	}
	sh := filepath.Join(t.TempDir(), "sh")
	if err := os.Symlink(bash, sh); err != nil {
		t.Fatal(err)
	}
	script := `if shopt -q nullglob; then echo nullglob-on; fi
printf "ran:%s\n" "${CREW_HELPER_MARKER-unset}"`
	containerEnv := []string{"PATH=/usr/bin:/bin", "CREW_HELPER_MARKER=inherited"}
	for _, tc := range []struct {
		option, control string
	}{
		{"SHELLOPTS=noexec", ""},
		{"BASHOPTS=nullglob", "nullglob-on\nran:inherited\n"},
	} {
		t.Run(tc.option, func(t *testing.T) {
			imageEnv := append(append([]string{}, containerEnv...), tc.option)
			stdout, stderr, err := runMerged(t, []string{sh, "-c", script}, imageEnv, nil)
			if err != nil || stdout != tc.control {
				t.Fatalf("control: stdout=%q stderr=%q err=%v", stdout, stderr, err)
			}
			helperEnv, err := PrivilegedHelperEnv(imageEnv)
			if err != nil {
				t.Fatal(err)
			}
			stdout, stderr, err = runMerged(t, PrivilegedHelperCommand(sh, "-c", script), imageEnv, helperEnv)
			if err != nil || stdout != "ran:unset\n" || stderr != "" {
				t.Fatalf("helper: stdout=%q stderr=%q err=%v", stdout, stderr, err)
			}
		})
	}
}
