//go:build linux

package main

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// markedExec starts a session leader like an agent's own exec, which leaves one
// detached process behind under this process, as the container's init would have
// it. left says whether the exec itself has ended. env is the whole environment.
func markedExec(t *testing.T, env, leftEnv []string, ended bool) (leader *exec.Cmd, left int) {
	t.Helper()
	wait := "sleep 300"
	if ended {
		wait = ":"
	}
	// The subshell ends at once, so its setsid child is an orphan.
	prefix := "env -i PATH=" + os.Getenv("PATH")
	for _, v := range leftEnv {
		prefix += " '" + v + "'"
	}
	cmd := exec.Command("/bin/sh", "-c", `(setsid `+prefix+` sh -c 'echo $$; exec sleep 300' &); `+wait)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() })
	if _, err := bufio.NewReader(out).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		procs, err := scanProcesses()
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range procs {
			line, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", p.pid))
			if p.ppid == os.Getpid() && p.pid != cmd.Process.Pid && p.session == p.pid && string(line) == "sleep\x00300\x00" {
				left = p.pid
			}
		}
		if left != 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the detached process never appeared")
		}
	}
	if ended {
		_ = cmd.Wait()
	}
	return cmd, left
}

// A detached process of another run has the shape of an orphan of the stopped
// one. Only the mark of that other run in its environment tells them apart.
func TestTreeStopBesideADetachedProcessOfAnotherRun(t *testing.T) {
	const own, other = "HOME=/crew/runs/eva/run_a1", "HOME=/crew/runs/bob/run_b2"
	for _, tc := range []struct {
		name      string
		stopped   []string // environment of the stopped agent
		left      []string // and of the detached process
		ended     bool     // the other agent has ended
		orphan    bool     // the stopped agent left a detached process as well
		confirmed bool
	}{
		{"the other agent works", []string{own}, []string{other}, false, false, true},
		{"the other agent has ended", []string{own}, []string{other}, true, false, true},
		{"the stopped agent left one too", []string{own}, []string{other}, true, true, true},
		{"and the other agent works", []string{own}, []string{other}, false, true, true},
		{"a HOME outside the runs", []string{own}, []string{"HOME=bob/run_b2"}, true, false, false},
		{"a HOME that only begins like one", []string{own}, []string{"HOME=/crew/runs/bob/run_b2/../../eva"}, true, false, false},
		{"a HOME that only ends like one", []string{own}, []string{"HOME=/workspace/crew/runs/bob/run_b2"}, true, false, false},
		{"another run of the same agent", []string{own}, []string{"HOME=/crew/runs/eva/run_a2"}, true, false, true},
		{"it is of the stopped agent", []string{own}, []string{own}, true, false, true},
		{"of the stopped agent, with a folder of its own", []string{own}, []string{own + "/app"}, true, false, false},
		{"it says nothing", []string{own}, []string{"A=1"}, true, false, false},
		{"it has a HOME of its own", []string{own}, []string{"HOME=/workspace/db"}, true, false, false},
		{"it only quotes the other run", []string{own}, []string{"NOTE=x\n" + other}, true, false, false},
		{"it names two runs", []string{own}, []string{other, "NOTE=" + own}, true, false, false},
		{"it is in a terminal the other run started", []string{own}, []string{other, "TMUX=/tmp/tmux-1001/default,7,0"}, true, false, false},
		{"the stopped agent has no mark", []string{"HOME=/root"}, []string{other}, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adoptOrphansInTestProcess(t)
			orphan := ""
			if tc.orphan { // it inherits the agent's own environment
				orphan = "(setsid sleep 299 &); sleep 0.1; "
			}
			leader := exec.Command("/bin/sh", "-c", "setsid sleep 300 & "+orphan+"echo ready; wait")
			leader.Env = append([]string{"PATH=" + os.Getenv("PATH")}, tc.stopped...)
			leader.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			out, err := leader.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := leader.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = syscall.Kill(-leader.Process.Pid, syscall.SIGKILL); _ = leader.Wait() })
			if _, err := bufio.NewReader(out).ReadString('\n'); err != nil {
				t.Fatal(err)
			}
			start, err := processStartTicks(leader.Process.Pid)
			if err != nil {
				t.Fatal(err)
			}
			_, left := markedExec(t, []string{other}, tc.left, tc.ended)
			fd, err := unix.PidfdOpen(left, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Close(fd)
			var diagnostics bytes.Buffer
			confirmed, err := stopExactTree(leader.Process.Pid, start, &diagnostics)
			if err != nil || confirmed != tc.confirmed {
				t.Fatalf("confirmed=%v %v: %s", confirmed, err, diagnostics.String())
			}
			if ended := pidfdExited(fd); ended != (tc.left[0] == own && len(tc.left) == 1) {
				t.Fatalf("the detached process ended: %v", ended)
			}
		})
	}
}
