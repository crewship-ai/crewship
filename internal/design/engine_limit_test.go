package design

import (
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"
)

// A full set of engine processes makes the next caller wait, and that caller
// leaves with its own context without starting a process.
func TestRunWaitsForFreeProcessSlot(t *testing.T) {
	for range maxProcesses {
		processes <- struct{}{}
	}
	started := make(chan struct{}, 2)
	e := Engine{command: func(context.Context) (*exec.Cmd, error) {
		started <- struct{}{}
		return nil, ErrInvalid
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := runLimited(ctx, e, Request{}); !errors.Is(err, ErrUnavailable) {
		t.Errorf("full: err = %v, want ErrUnavailable", err)
	}
	if len(started) != 0 {
		t.Error("an engine started beyond the limit")
	}
	for range maxProcesses {
		<-processes
	}
	if _, err := runLimited(context.Background(), e, Request{}); !errors.Is(err, ErrInvalid) {
		t.Errorf("free: err = %v, want the engine's own error", err)
	}
	if len(started) != 1 || len(processes) != 0 {
		t.Errorf("started = %d, slots still held = %d", len(started), len(processes))
	}
}
