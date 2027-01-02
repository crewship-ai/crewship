//go:build linux

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// detachedCase is a row of the table both stop paths are tested with.
type detachedCase struct {
	Name      string   `json:"name"`
	Env       []string `json:"env"`
	Program   string   `json:"program"`
	Before    bool     `json:"before"` // it was there before the agent
	Ended     bool     `json:"ended"`
	Confirmed bool     `json:"confirmed"`
}

const stoppedHomeForTest = "/crew/runs/eva/run_a1"

// startMarkedAgent starts a session leader with the environment of a run.
func startMarkedAgent(t *testing.T, script string) (*exec.Cmd, uint64) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script+" echo ready; sleep 300 & wait")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + stoppedHomeForTest}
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
	start, err := processStartTicks(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	return cmd, start
}

// A process of a run that detached from its agent is ended with it, and nothing
// else is. TestOlderStopAndDetachedProcesses has the same table.
func TestTreeStopAndDetachedProcesses(t *testing.T) {
	raw, err := os.ReadFile("../../internal/orchestrator/testdata/detached_at_stop.json")
	if err != nil {
		t.Fatal(err)
	}
	var table struct {
		Cases []detachedCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &table); err != nil || len(table.Cases) == 0 {
		t.Fatal(err)
	}
	for _, tc := range table.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			adoptOrphansInTestProcess(t)
			fd := -1
			begin := func() {
				// This process stands in for init, so its child in a session of
				// its own is what an orphan is there.
				program, ready := "/bin/sh", ""
				if tc.Program != "" { // the kernel names a script by its file
					program = filepath.Join(t.TempDir(), tc.Program)
					if err := os.WriteFile(program, []byte("#!/bin/sh\nread x\n"), 0o700); err != nil {
						t.Fatal(err)
					}
					ready = tc.Program + "\n"
				}
				cmd := exec.Command(program, "-c", "read x")
				cmd.Env = []string{}
				for _, v := range tc.Env {
					cmd.Env = append(cmd.Env, strings.ReplaceAll(v, "OWN", stoppedHomeForTest))
				}
				if hasTwoHomes(cmd.Env) {
					// exec.Command drops a repeated variable.
					cmd = exec.Command("python3", append([]string{"-c", "import ctypes,sys\nl=ctypes.CDLL(None);n=len(sys.argv)\na=(ctypes.c_char_p*4)(b'sh',b'-c',b'read x',None)\ne=(ctypes.c_char_p*n)(*[x.encode() for x in sys.argv[1:]],None)\nl.execve(b'/bin/sh',a,e)"}, cmd.Env...)...)
				}
				cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
				if _, err := cmd.StdinPipe(); err != nil {
					t.Fatal(err)
				}
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
				if fd, err = unix.PidfdOpen(cmd.Process.Pid, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { unix.Close(fd) })
				for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
					line, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", cmd.Process.Pid))
					name, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", cmd.Process.Pid))
					if ready != "" && string(name) == ready || ready == "" && bytes.HasSuffix(line, []byte("-c\x00read x\x00")) {
						return
					}
					if time.Now().After(deadline) {
						t.Fatal("the detached process did not start")
					}
				}
			}
			if tc.Before {
				begin()
				time.Sleep(30 * time.Millisecond) // the kernel counts in ticks of 10 ms
			}
			leader, start := startMarkedAgent(t, "")
			if !tc.Before {
				begin()
			}
			var diagnostics bytes.Buffer
			confirmed, err := stopExactTree(leader.Process.Pid, start, &diagnostics)
			ended := waitPidfdExit(fd, 100*time.Millisecond)
			if err != nil || confirmed != tc.Confirmed || ended != tc.Ended {
				t.Fatalf("confirmed=%v ended=%v %v: %s", confirmed, ended, err, diagnostics.String())
			}
		})
	}
}

func hasTwoHomes(env []string) bool {
	return strings.Count("\x00"+strings.Join(env, "\x00"), "\x00HOME=") > 1
}

func ownProcessesLeft(t *testing.T) (left []int) {
	t.Helper()
	procs, err := scanProcesses()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range procs {
		env, _ := os.ReadFile(fmt.Sprintf("/proc/%d/environ", p.pid))
		if !processDead(p) && bytes.Contains(env, []byte("HOME="+stoppedHomeForTest+"\x00")) {
			left = append(left, p.pid)
		}
	}
	return left
}

// What people write: a server in the background, with children, that goes on
// starting more of them while it is stopped. No process of the run is left.
func TestTreeStopEndsEverythingTheRunDetached(t *testing.T) {
	for name, script := range map[string]string{
		"nohup":                          `(nohup sh -c 'sleep 300 & wait' >/dev/null 2>&1 &);`,
		"setsid":                         `(setsid sh -c 'setsid sleep 300 & sleep 300' >/dev/null 2>&1 &);`,
		"one that keeps starting others": `(setsid sh -c 'while :; do setsid sleep 30 & sleep 0.02; done' >/dev/null 2>&1 &);`,
		"children without the mark":      `(setsid sh -c 'env -i /bin/sleep 300 & wait' >/dev/null 2>&1 &);`,
		"one that hands over to a child": `cat > /tmp/hop-$$ <<'F'
sleep 0.05
setsid sh "$0" >/dev/null 2>&1 &
F
(setsid sh /tmp/hop-$$ >/dev/null 2>&1 &);`,
	} {
		t.Run(name, func(t *testing.T) {
			adoptOrphansInTestProcess(t)
			leader, start := startMarkedAgent(t, script)
			time.Sleep(150 * time.Millisecond)
			// One that hands over has fewer for a moment.
			for ready := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
				n := len(ownProcessesLeft(t))
				if n >= 3 {
					break
				}
				if time.Now().After(ready) {
					t.Fatalf("only %d processes before the stop", n)
				}
			}
			var diagnostics bytes.Buffer
			began := time.Now()
			confirmed, err := stopExactTree(leader.Process.Pid, start, &diagnostics)
			took := time.Since(began)
			left := ownProcessesLeft(t)
			if err != nil || !confirmed || len(left) != 0 || took > stopBudget {
				t.Fatalf("confirmed=%v %v after %s, left %v: %s", confirmed, err, took, left, diagnostics.String())
			}
			t.Logf("ended in %s", took.Round(time.Millisecond))
		})
	}
}
