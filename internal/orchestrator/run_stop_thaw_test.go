//go:build linux

package orchestrator

import (
	"bytes"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func procState(pid string) string {
	raw, _ := os.ReadFile("/proc/" + pid + "/stat")
	if i := bytes.LastIndexByte(raw, ')'); i >= 0 && len(raw) > i+2 {
		return string(raw[i+2])
	}
	return ""
}

// The stop freezes what it finds. Whatever ends the stop in the middle of that,
// nothing stays frozen, and no answer claims an end.
func TestCutOffStopLeavesNothingFrozen(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGKILL, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			o := New(stopProcessContainer{}, newMemState(), slog.Default())
			runID := NewRunID()
			loc := RunLocation{ContainerID: "test", AgentSlug: "eva", RunID: runID}
			_, done, output := startDirectRunProcess(t, runID, []string{"sh", "-c", "while :; do sleep 1; done"})
			if err := awaitDirectRunAlive(o, loc, done, output, 5*time.Second); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(directRunPIDFile(runID))
			if err != nil {
				t.Fatal(err)
			}
			agent := strings.Fields(string(raw))[0]

			// From the second look on, the process table takes long: the first one
			// has frozen the agent by then. Only its reader is given root.
			awk, err := exec.LookPath("awk")
			if err != nil {
				t.Fatal("this test needs awk")
			}
			bin := t.TempDir()
			slow := "#!/bin/sh\ncase \"$*\" in *root=*) if [ -e " + bin + "/seen ]; then sleep 2; fi; : > " + bin + "/seen;; esac\nexec " + awk + " \"$@\"\n"
			if err := os.WriteFile(filepath.Join(bin, "awk"), []byte(slow), 0o700); err != nil {
				t.Fatal(err)
			}
			var answer bytes.Buffer
			probe := exec.Command("sh", "-c", runTreeStopProbe(directRunPIDFile(runID), agentHomeDir(loc.AgentSlug, runID), "KILL", nil, false)+"echo NEXT")
			probe.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
			probe.Stdout = &answer
			if err := probe.Start(); err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(5 * time.Second); procState(agent) != "T"; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("never frozen, state %q", procState(agent))
				}
			}
			// The reader is the child that has the trap; the guard ignores TERM.
			readers := 0
			stats, _ := filepath.Glob("/proc/[0-9]*/stat")
			for _, f := range stats {
				raw, _ := os.ReadFile(f)
				i := bytes.LastIndexByte(raw, ')')
				if i < 0 {
					continue
				}
				pid := filepath.Base(filepath.Dir(f))
				if strings.Fields(string(raw[i+1:]))[1] != strconv.Itoa(probe.Process.Pid) {
					continue
				}
				status, _ := os.ReadFile("/proc/" + pid + "/status")
				_, ignored, _ := strings.Cut(string(status), "SigIgn:\t")
				mask, _ := strconv.ParseUint(strings.Fields(ignored + " 0")[0], 16, 64)
				if mask&(1<<(uint(syscall.SIGTERM)-1)) != 0 {
					continue
				}
				n, _ := strconv.Atoi(pid)
				_ = syscall.Kill(n, sig)
				readers++
			}
			if readers != 1 {
				t.Fatalf("found %d readers", readers)
			}
			_ = probe.Wait()
			if s := procState(agent); s == "T" || s == "" {
				t.Fatalf("the agent is left in state %q", s)
			}
			if s := answer.String(); strings.Contains(s, "ABSENT") || strings.Contains(s, "NEXT") {
				t.Fatalf("a stop that was cut off answers %q", s)
			}
		})
	}
}
