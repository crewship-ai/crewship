//go:build unix

package main

import (
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

// TestPresenceRosterRunE_WatchExitsOnSignal exercises the --watch loop:
// initial render happens immediately, then a SIGINT (delivered to our own
// process; a test-local signal.Notify keeps the default kill behaviour
// disarmed for the whole window) cancels the NotifyContext and RunE
// returns nil before the first 1s tick fires.
func TestPresenceRosterRunE_WatchExitsOnSignal(t *testing.T) {
	// Keep a handler registered for the entire test so the raised SIGINT
	// can never hit the default terminate-the-process action.
	guard := make(chan os.Signal, 1)
	signal.Notify(guard, syscall.SIGINT)
	defer signal.Stop(guard)

	stub := clitest.NewStubServer()
	defer stub.Close()
	covSetupCli8(t, stub.URL())
	var polls atomic.Int64
	stub.OnGet("/api/v1/presence/roster", func(_ *http.Request, _ []byte) (int, []byte, string) {
		polls.Add(1)
		return 200, []byte(`{"rows":[],"count":0}`), "application/json"
	})
	covSetFlagCli8(t, presenceRosterCmd, "watch", "true")
	covSetFlagCli8(t, presenceRosterCmd, "interval", "1s")

	go func() {
		time.Sleep(80 * time.Millisecond)
		_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
	}()

	done := make(chan error, 1)
	out := covCaptureStdoutCli8(t, func() {
		done <- presenceRosterCmd.RunE(presenceRosterCmd, nil)
	})

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("watch RunE: %v", err)
		}
	default:
		t.Fatal("watch did not exit after SIGINT")
	}
	if polls.Load() < 1 {
		t.Error("expected at least the initial render poll")
	}
	if !strings.Contains(out, "polling every 1s") {
		t.Errorf("watch banner missing:\n%s", out)
	}
}

// TestPresenceRosterRunE_WatchTickAndRenderError lets one 1s tick fire:
// the initial render errors (500) and is swallowed, the tick render
// succeeds, then SIGINT exits. Pins the keep-looping-on-error contract.
func TestPresenceRosterRunE_WatchTickAndRenderError(t *testing.T) {
	guard := make(chan os.Signal, 1)
	signal.Notify(guard, syscall.SIGINT)
	defer signal.Stop(guard)

	stub := clitest.NewStubServer()
	defer stub.Close()
	covSetupCli8(t, stub.URL())
	var polls atomic.Int64
	stub.OnGet("/api/v1/presence/roster", func(_ *http.Request, _ []byte) (int, []byte, string) {
		if polls.Add(1) == 1 {
			return 500, []byte(`{"error":"first render fails"}`), "application/json"
		}
		return 200, []byte(`{"rows":[],"count":0}`), "application/json"
	})
	covSetFlagCli8(t, presenceRosterCmd, "watch", "true")
	covSetFlagCli8(t, presenceRosterCmd, "interval", "1s")

	go func() {
		time.Sleep(1300 * time.Millisecond)
		_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
	}()

	var runErr error
	covCaptureStdoutCli8(t, func() {
		runErr = presenceRosterCmd.RunE(presenceRosterCmd, nil)
	})
	if runErr != nil {
		t.Fatalf("watch RunE must swallow render errors: %v", runErr)
	}
	if polls.Load() < 2 {
		t.Errorf("expected initial + >=1 tick render, got %d polls", polls.Load())
	}
}
