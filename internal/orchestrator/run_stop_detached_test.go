//go:build linux

package orchestrator

import (
	"context"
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

// A person's stop also ends what the run had detached since its start, and
// nothing that is not provably the run's own.
func TestStopEndsDetachedProcessesOfTheRunOnly(t *testing.T) {
	for _, asked := range []bool{true, false} {
		t.Run(map[bool]string{true: "a person asked", false: "nobody asked"}[asked], func(t *testing.T) {
			o := New(stopProcessContainer{}, newMemState(), slog.Default())
			runID := NewRunID()
			loc := RunLocation{ContainerID: "test", AgentSlug: "eva", RunID: runID}
			home, dir := agentHomeDir(loc.AgentSlug, runID), t.TempDir()
			// The kernel takes the name from the file. A copied program would not do:
			// where one program has many names, it goes by its name too. This waits
			// for a pipe nobody writes to, so it has no child of its own.
			tmux, pipe := filepath.Join(dir, "tmux: server"), filepath.Join(dir, "pipe")
			if err := syscall.Mkfifo(pipe, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(tmux, []byte("#!/bin/sh\nread -r never < '"+pipe+"'\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			// detach starts name in a session of its own whose parent is gone.
			detach := func(name, env, program string) string {
				return "(" + env + " setsid sh -c 'echo $$ > \"$0\"; exec \"$1\" 60' '" + filepath.Join(dir, name) + "' '" + program + "' </dev/null >/dev/null 2>&1 &)"
			}
			pid := func(name string) int {
				for range 300 {
					if raw, _ := os.ReadFile(filepath.Join(dir, name)); len(raw) > 0 {
						n, err := strconv.Atoi(strings.TrimSpace(string(raw)))
						if err != nil {
							t.Fatal(err)
						}
						return n
					}
					time.Sleep(10 * time.Millisecond)
				}
				t.Fatalf("%s did not start", name)
				return 0
			}
			lives := func(pid int) bool {
				stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
				if err != nil {
					return false
				}
				rest := stat[strings.LastIndexByte(string(stat), ')')+1:]
				return !strings.HasPrefix(string(rest), " Z") && !strings.HasPrefix(string(rest), " X")
			}
			t.Cleanup(func() {
				files, _ := filepath.Glob(filepath.Join(dir, "*.pid"))
				for _, f := range files {
					_ = syscall.Kill(pid(filepath.Base(f)), syscall.SIGKILL)
				}
			})
			sh := func(line string) {
				if out, err := exec.Command("sh", "-c", line).CombinedOutput(); err != nil {
					t.Fatalf("%v: %s", err, out)
				}
			}
			otherHome := "env HOME=" + agentHomeDir(loc.AgentSlug, "run_earlier")
			// The same HOME, but older than the CLI: a time of its own proves nothing.
			sh(detach("earlier.pid", otherHome, "sleep"))
			pid("earlier.pid")
			sh(detach("older-tmux.pid", "env HOME="+home, tmux))
			pid("older-tmux.pid")
			time.Sleep(30 * time.Millisecond)
			agent := "trap '" + `echo "$0" >/dev/null; ` + strings.ReplaceAll(detach("during.pid", "", "sleep"), "'", `'\''`) + "; exit 143' TERM; " +
				detach("before.pid", "", "sleep") + "; " +
				detach("unmarked.pid", "env -i PATH=\"$PATH\"", "sleep") + "; " +
				detach("ownhome.pid", "env HOME=/workspace/db", "sleep") + "; " +
				detach("tmux.pid", "", tmux) + "; " +
				detach("intmux.pid", "env TMUX=/tmp/tmux-1001/default,1,0", "sleep") + "; while :; do sleep 0.1; done"
			_, done, output := startDirectRunProcess(t, runID, []string{"env", "HOME=" + home, "sh", "-c", agent})
			if err := awaitDirectRunAlive(o, loc, done, output, 5*time.Second); err != nil {
				t.Fatal(err)
			}
			sh(detach("concurrent.pid", "env HOME="+agentHomeDir("eva", "run_concurrent"), "sleep"))
			for _, name := range []string{"before.pid", "unmarked.pid", "ownhome.pid", "tmux.pid", "intmux.pid", "concurrent.pid"} {
				if !lives(pid(name)) {
					t.Fatalf("%s is not running", name)
				}
			}
			if asked {
				o.stopRequests.request(runID)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			for {
				stopped, err := o.StopRunAt(ctx, loc)
				if stopped && ctx.Err() == nil {
					break
				}
				if ctx.Err() != nil {
					t.Fatalf("not stopped: %v", err)
				}
				time.Sleep(100 * time.Millisecond)
			}
			for _, name := range []string{"earlier.pid", "older-tmux.pid", "concurrent.pid", "unmarked.pid", "ownhome.pid", "tmux.pid", "intmux.pid"} {
				if !lives(pid(name)) {
					t.Errorf("the stop ended %s", name)
				}
			}
			if got := lives(pid("before.pid")); got == asked {
				t.Errorf("the process detached before the stop lives: %v", got)
			}
			if lives(pid("during.pid")) {
				t.Error("the process detached during the stop lives")
			}
			if got := o.StopLeftCommands(runID); got != asked {
				t.Errorf("unmarked processes admitted: %v, want %v", got, asked)
			}
		})
	}
}
