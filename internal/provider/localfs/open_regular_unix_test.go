//go:build !windows

package localfs

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// An agent can leave a named pipe in its folder; reading it must fail, not
// wait for a writer.
func TestReadRefusesNamedPipe(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600); err != nil {
		t.Skip(err)
	}
	p, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	go func() { _, err := p.Read(t.Context(), "pipe"); done <- err }()
	go func() { _, err := p.ReadGuarded(t.Context(), "pipe", nil); done <- err }()
	for range 2 {
		select {
		case err := <-done:
			if err == nil {
				t.Error("a named pipe was opened")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("reading a named pipe blocked")
		}
	}
}
