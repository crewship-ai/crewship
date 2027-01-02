//go:build unix

package dockerutil

// These tests run the confined argv for real, so they need /usr/bin/env and
// /bin/sh. Every unix host CI runs on has both; the build tag keeps them off
// Windows at compile time instead of a runtime skip that reads as a pass.

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// Run the confined argv for real, the way a runtime does: the container
// environment merged with the exec Env, then the command. Only the fixed
// variables reach the command.
func TestConfineExec_ConfinedCommandSeesOnlyFixedEnvironment(t *testing.T) {
	cmd, env, err := ConfineExec("0:0", []string{"/usr/bin/env"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	run := exec.Command(cmd[0], cmd[1:]...)
	merged := map[string]string{}
	for _, kv := range append(append([]string{}, hostileContainerEnv...), env...) {
		k, v, _ := strings.Cut(kv, "=")
		merged[k] = v
	}
	for k, v := range merged {
		run.Env = append(run.Env, k+"="+v)
	}
	out, err := run.Output()
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(strings.TrimSpace(string(out)))
	slices.Sort(got)
	want := []string{"HOME=" + PrivilegedExecHome, "LANG=C.UTF-8", "PATH=" + PrivilegedExecPath}
	if !slices.Equal(got, want) {
		t.Fatalf("command environment = %q, want %q", got, want)
	}
}

// Run the confined argv for real through the wrapper Env alone and check the
// command itself ran. On a glibc host this is the regression above: env(1)
// printed its auxv instead of running the command.
func TestConfineExec_WrappedCommandActuallyRuns(t *testing.T) {
	cmd, env, err := ConfineExec("1002:1002", []string{"/bin/sh", "-c", "echo confined-command-ran"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	run := exec.Command(cmd[0], cmd[1:]...)
	run.Env = env
	out, err := run.Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != "confined-command-ran" {
		t.Fatalf("confined command output = %q, want it to have run", got)
	}
}
