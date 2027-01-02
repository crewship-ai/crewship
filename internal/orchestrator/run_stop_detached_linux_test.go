//go:build linux

package orchestrator

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The older transport's stop by a person ends and spares the same detached
// processes as that of a protected run: TestTreeStopAndDetachedProcesses of the
// sidecar has the same table. Two things differ. It also ends one with two HOMEs,
// and it confirms the end beside one that leaves the protected stop in doubt; what
// may still run is then told by a look of its own.
func TestOlderStopAndDetachedProcesses(t *testing.T) {
	raw, err := os.ReadFile("testdata/detached_at_stop.json")
	if err != nil {
		t.Fatal(err)
	}
	var table struct {
		Cases []struct {
			Name      string   `json:"name"`
			Env       []string `json:"env"`
			Program   string   `json:"program"`
			Before    bool     `json:"before"`
			OlderEnds bool     `json:"older_ends"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &table); err != nil || len(table.Cases) == 0 {
		t.Fatal(err)
	}
	const home = "/crew/runs/eva/run_a1"
	for _, tc := range table.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			pid := 0
			ended := make(chan struct{})
			begin := func() {
				program, ready := "/bin/sh", ""
				if tc.Program != "" { // the kernel names a script by its file
					program = filepath.Join(t.TempDir(), tc.Program)
					if err := os.WriteFile(program, []byte("#!/bin/sh\nread x\n"), 0o700); err != nil {
						t.Fatal(err)
					}
					ready = tc.Program + "\n"
				}
				env := []string{}
				for _, v := range tc.Env {
					env = append(env, strings.ReplaceAll(v, "OWN", home))
				}
				cmd := exec.Command(program, "-c", "read x")
				cmd.Env = env
				if strings.Count(strings.Join(env, "\x00"), "HOME=") > 1 {
					// exec.Command drops a repeated variable.
					cmd = exec.Command("python3", append([]string{"-c", "import ctypes,sys\nl=ctypes.CDLL(None);n=len(sys.argv)\na=(ctypes.c_char_p*4)(b'sh',b'-c',b'read x',None)\ne=(ctypes.c_char_p*n)(*[x.encode() for x in sys.argv[1:]],None)\nl.execve(b'/bin/sh',a,e)"}, env...)...)
				}
				cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
				if _, err := cmd.StdinPipe(); err != nil {
					t.Fatal(err)
				}
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				pid = cmd.Process.Pid
				go func() { _ = cmd.Wait(); close(ended) }()
				t.Cleanup(func() { _ = cmd.Process.Kill(); <-ended })
				for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
					line, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
					name, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
					if ready != "" && string(name) == ready || ready == "" && strings.HasSuffix(string(line), "-c\x00read x\x00") {
						return
					}
					if time.Now().After(deadline) {
						t.Fatal("the detached process did not start")
					}
				}
			}
			if tc.Before {
				begin()
				time.Sleep(30 * time.Millisecond)
			}
			pidFile := filepath.Join(t.TempDir(), "agent.pid")
			agent := exec.Command("sh", "-c", `echo "$$ $(sed 's/^.*) //' /proc/$$/stat | cut -d' ' -f20)" > "$0"; echo ready; sleep 300 & wait`, pidFile)
			agent.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home}
			agent.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			out, err := agent.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := agent.Start(); err != nil {
				t.Fatal(err)
			}
			go func() { _ = agent.Wait() }()
			t.Cleanup(func() { _ = syscall.Kill(-agent.Process.Pid, syscall.SIGKILL) })
			if _, err := bufio.NewReader(out).ReadString('\n'); err != nil {
				t.Fatal(err)
			}
			if !tc.Before {
				begin()
			}
			answer := ""
			for deadline := time.Now().Add(10 * time.Second); !strings.Contains(answer, "ABSENT"); time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("never confirmed: %q", answer)
				}
				said, err := exec.Command("sh", "-c", runTreeStopProbe(pidFile, home, "KILL", []string{sinceRunStart}, false)).CombinedOutput()
				if answer = string(said); err != nil {
					t.Fatalf("%q, %v", answer, err)
				}
			}
			gone := false
			select {
			case <-ended:
				gone = true
			case <-time.After(100 * time.Millisecond):
			}
			if gone != tc.OlderEnds {
				t.Fatalf("ended=%v: %q", gone, answer)
			}
		})
	}
}
