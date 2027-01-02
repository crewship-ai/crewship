//go:build unix

package runoutput

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// unreadExecutor behaves like Docker: it does not report the end of a command
// while output of that command is left unread.
type unreadExecutor struct {
	kill    chan struct{}
	once    sync.Once
	settled chan struct{}
	stopErr error
}

func (e *unreadExecutor) Start(context.Context, HostCommand) (*HostExecution, error) {
	e.kill, e.settled = make(chan struct{}), make(chan struct{})
	out, writer := io.Pipe()
	go func() {
		defer close(e.settled)
		defer writer.Close()
		line := append(bytes.Repeat([]byte("x"), 999), '\n')
		for {
			if _, err := writer.Write(line); err != nil {
				return
			}
			select {
			case <-e.kill:
				// What was already in the pipe still has to be read.
				_, _ = writer.Write(bytes.Repeat(line, 64))
				return
			default:
			}
		}
	}()
	return &HostExecution{ID: "owned-exec", Stdout: out, Stderr: io.NopCloser(bytes.NewReader(nil))}, nil
}

func (e *unreadExecutor) Inspect(ctx context.Context, _ string) (bool, int, error) {
	select {
	case <-e.kill:
	default:
		return true, 0, nil
	}
	select {
	case <-e.settled:
		return false, 137, nil
	case <-ctx.Done():
		return false, -1, ctx.Err()
	}
}

func (e *unreadExecutor) Stop(ctx context.Context, _ string) error {
	e.once.Do(func() { close(e.kill) })
	select {
	case <-e.settled:
	case <-ctx.Done():
		e.stopErr = errors.New("the end was not confirmed")
	}
	return e.stopErr
}

// A run that writes more than is kept goes on until it is stopped, and a stop in
// the middle of its output is recorded as a stop, with proof of its end.
func TestHostCaptureOverflowEndsOnlyWithAStop(t *testing.T) {
	input := hostFixtureInput(t)
	createHostFixtureDir(t, input)
	input.Deadline = time.Now().Add(time.Second)
	input.MaxBytes = terminalReserve + chunkBytes*2
	started := time.Now()
	result, err := CaptureHost(t.Context(), input, &unreadExecutor{})
	if err != nil || result.Reason != "execution_cancelled" || result.ExitCode != 137 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if took := time.Since(started); took < time.Second || took > 4*time.Second {
		t.Fatalf("the end took %s", took)
	}
}

// Output that cannot be stored any more stops the run with proof of its end, so
// that its chat does not wait for the whole container.
func TestHostCaptureThatCannotBeStoredIsReadToItsEnd(t *testing.T) {
	input := hostFixtureInput(t)
	createHostFixtureDir(t, input)
	input.Deadline = time.Now().Add(30 * time.Second)
	input.MaxBytes = terminalReserve + chunkBytes*2
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = os.RemoveAll(filepath.Join(input.Directory, "output"))
	}()
	executor := &unreadExecutor{}
	started := time.Now()
	result, err := CaptureHost(t.Context(), input, executor)
	if err == nil || result.Reason != "output_error" || result.ExitCode != 137 || executor.stopErr != nil {
		t.Fatalf("result=%+v err=%v stop=%v", result, err, executor.stopErr)
	}
	if took := time.Since(started); took > 4*time.Second {
		t.Fatalf("the end took %s", took)
	}
}
