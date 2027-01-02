//go:build linux

package main

import (
	"bufio"
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/crewship-ai/crewship/internal/provider"
)

func init() {
	if len(os.Args) == 2 && os.Args[1] == "--host-capture-probe-v1" {
		os.Exit(runStopProcessCommand([]string{"--probe"}, os.Stdout))
	}
	if len(os.Args) > 1 && os.Args[1] == provider.StartInSessionFlag {
		os.Exit(runInSession(os.Args[2:], os.Stderr))
	}
}

func inSession(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exec.Command(self, append([]string{provider.StartInSessionFlag}, args...)...)
}

// crun before 1.20 leaves an exec without a terminal in a session of somebody
// else. A stop then ended the agent alone and could not confirm the end.
func TestStopConfirmsAnAgentTheRuntimeStartedOutsideASessionOfItsOwn(t *testing.T) {
	adoptOrphansInTestProcess(t)
	cmd := inSession(t, "/bin/sh", "-c", `sleep 300 & setsid sleep 300 & echo ready; wait`)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("agent not ready: %q %v", line, err)
	}
	var pinned []int
	for deadline := time.Now().Add(5 * time.Second); len(pinned) < 2; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the agent's processes did not appear")
		}
		procs, err := scanProcesses()
		if err != nil {
			t.Fatal(err)
		}
		if tree := treeOf(cmd.Process.Pid, procs); len(tree) >= 2 {
			for _, p := range tree {
				fd, err := unix.PidfdOpen(p.pid, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer unix.Close(fd)
				pinned = append(pinned, fd)
			}
		}
	}
	start, err := processStartTicks(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	var diagnostics bytes.Buffer
	code := runStopProcessCommand([]string{"--pid", strconv.Itoa(cmd.Process.Pid), "--starttime", strconv.FormatUint(start, 10)}, &diagnostics)
	if code != stopConfirmedExit || survivors(pinned) != 0 {
		t.Fatalf("stop exit %d, want %d; %d processes left; %s", code, stopConfirmedExit, survivors(pinned), diagnostics.String())
	}
}

// The runtime identifies the agent by the process it started, so nothing may
// fork in between, whether that process leads a session already or not.
func TestStartInSessionBecomesTheCommand(t *testing.T) {
	for name, attr := range map[string]*syscall.SysProcAttr{"no session of its own": nil, "leads its session": {Setsid: true}} {
		t.Run(name, func(t *testing.T) {
			cmd := inSession(t, "sh", "-c", `read -r line; echo "$$ $(awk '{print $6}' /proc/$$/stat) $line $1 $KEPT"; exit 7`, "sh", "two words")
			cmd.SysProcAttr = attr
			cmd.Env = append(os.Environ(), "KEPT=value")
			cmd.Stdin = strings.NewReader("input\n")
			var out bytes.Buffer
			cmd.Stdout = &out
			err := cmd.Run()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 7 {
				t.Fatalf("exit code lost: %v", err)
			}
			pid := strconv.Itoa(cmd.Process.Pid)
			if want := pid + " " + pid + " input two words value\n"; out.String() != want {
				t.Fatalf("got %q, want %q", out.String(), want)
			}
		})
	}
}

// setsid refuses a process that leads its group. The command must not run then,
// and the refusal must not repeat what it was given.
func TestStartInSessionRunsNothingWithoutASession(t *testing.T) {
	ran := filepath.Join(t.TempDir(), "ran")
	cmd := inSession(t, "sh", "-c", `touch "$1"`, "sh", ran, "secret-argument")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(), "TOKEN=secret-variable")
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 126 {
		t.Fatalf("group leader: %v %s", err, out)
	}
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the command ran without a session: %v", err)
	}
	if !strings.Contains(string(out), "start a session") || strings.Contains(string(out), "secret") {
		t.Fatalf("diagnostics: %s", out)
	}
	out, err = inSession(t, "crewship-no-such-command", "secret-argument").CombinedOutput()
	if !errors.As(err, &exit) || exit.ExitCode() != 127 || strings.Contains(string(out), "secret") {
		t.Fatalf("missing command: %v %s", err, out)
	}
}

// The probe runs as the agent will, and refuses where no session can be had.
func TestCaptureProbeTellsHowTheAgentMustStart(t *testing.T) {
	if os.Geteuid() != 1001 {
		t.Skip("the probe answers only the workload user 1001")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		attr *syscall.SysProcAttr
		want string
	}{
		{"no session of its own", nil, provider.CaptureStartsSession},
		{"leads its session", &syscall.SysProcAttr{Setsid: true}, provider.CaptureLeadsSession},
		{"leads only its group", &syscall.SysProcAttr{Setpgid: true}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(self, "--host-capture-probe-v1")
			cmd.SysProcAttr = tc.attr
			out, err := cmd.CombinedOutput()
			if tc.want == "" {
				if err == nil || !strings.Contains(string(out), "start a session") {
					t.Fatalf("captured without a session: %v %s", err, out)
				}
				return
			}
			if fields := strings.Fields(string(out)); err != nil || len(fields) != 3 || fields[2] != tc.want {
				t.Fatalf("probe: %v %s", err, out)
			}
		})
	}
}
