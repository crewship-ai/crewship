//go:build linux

package orchestrator

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A command that keeps starting a child in a session of its own and ends at
// once: by the time a stop signals what it has read, the reader's process is
// gone and its child belongs to process 1. No such child may outlive the stop.
func TestStopCatchesACommandThatKeepsDetaching(t *testing.T) {
	for _, detach := range []string{"setsid ", ""} {
		t.Run("with "+detach+"child", func(t *testing.T) {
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
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			for {
				stopped, err := o.StopRunAt(ctx, loc)
				if stopped {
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
