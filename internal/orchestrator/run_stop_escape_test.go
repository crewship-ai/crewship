//go:build linux

package orchestrator

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A command that keeps starting a child in a session of its own and ends at
// once: by the time a stop signals what it has read, the reader's process is
// gone and its child belongs to process 1. No such child may outlive the stop.
func TestStopCatchesACommandThatKeepsDetaching(t *testing.T) {
	for _, tc := range []struct{ name, detach string }{{"with setsid child", "setsid "}, {"with child", ""}, {"beside busy neighbours", "setsid "}} {
		t.Run(tc.name, func(t *testing.T) {
			detach := tc.detach
			if tc.name == "beside busy neighbours" {
				// Another agent at work starts processes all the time.
				for range 3 {
					busy := exec.Command("sh", "-c", "while :; do env true; done")
					busy.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + agentHomeDir("bob", NewRunID())}
					busy.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
					if err := busy.Start(); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = syscall.Kill(-busy.Process.Pid, syscall.SIGKILL); _ = busy.Wait() })
				}
			}
			state := newMemState()
			o := New(stopProcessContainer{}, state, slog.Default())
			runID := NewRunID()
			loc := RunLocation{ContainerID: "test", AgentSlug: "eva", RunID: runID}
			home := agentHomeDir(loc.AgentSlug, runID)
			script := filepath.Join(t.TempDir(), "hop")
			if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 0.03\n"+detach+"\"$0\" </dev/null >/dev/null 2>&1 &\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			marked := func() (pids []string) {
				files, _ := filepath.Glob("/proc/[0-9]*/environ")
				for _, f := range files {
					if raw, err := os.ReadFile(f); err == nil && bytes.Contains(append([]byte{0}, raw...), []byte("\x00HOME="+home+"\x00")) {
						pids = append(pids, filepath.Base(filepath.Dir(f)))
					}
				}
				return pids
			}
			// The agent ignores TERM, so that the stop has to come back.
			_, done, output := startDirectRunProcess(t, runID, []string{"env", "HOME=" + home, "sh", "-c", "trap '' TERM; setsid " + script + " & while :; do sleep 1; done"})
			if err := awaitDirectRunAlive(o, loc, done, output, 5*time.Second); err != nil {
				t.Fatal(err)
			}
			time.Sleep(200 * time.Millisecond)
			if len(marked()) < 2 {
				t.Fatal("the fixture does not run")
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute) // a busy machine needs long for one look
			defer cancel()
			for {
				stopped, err := o.StopRunAt(ctx, loc)
				if stopped && ctx.Err() == nil {
					break
				}
				if ctx.Err() != nil {
					t.Fatalf("not stopped: %v, left %v", err, marked())
				}
				time.Sleep(100 * time.Millisecond)
			}
			for range 10 {
				if left := marked(); len(left) > 0 {
					t.Fatalf("confirmed as stopped while %v live on", left)
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}
