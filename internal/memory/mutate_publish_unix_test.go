//go:build unix

package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPublishRootedCASHonorsLocalLockAndRejectsStaleContent(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "AGENT.md")
	first := []byte("original\n")
	if err := os.WriteFile(path, first, 0o644); err != nil {
		t.Fatal(err)
	}
	lock := NewFileLock(path + ".lock")
	if err := lock.LockContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	duringLocalWrite, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	if err := PublishRootedCAS(duringLocalWrite, root, path, sha256Hex(first), []byte("UI draft\n")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("publication ignored canonical lock: %v", err)
	}
	updated := []byte("local update\n")
	if err := WriteFileDurable(path, updated, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err := PublishRootedCAS(t.Context(), root, path, sha256Hex(first), []byte("stale draft\n")); !errors.Is(err, ErrMemoryConflict) {
		t.Fatalf("stale edit accepted: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(updated) {
		t.Fatalf("local edit lost: %q, %v", got, err)
	}
	if err := PublishRootedCAS(t.Context(), root, path, sha256Hex(updated), []byte("refreshed draft\n")); err != nil {
		t.Fatal(err)
	}
}

func TestPublishRootedCASRefusesSymlink(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "AGENT.md")
	other := filepath.Join(root, "other.md")
	if err := os.WriteFile(other, []byte("ordinary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, path); err != nil {
		t.Fatal(err)
	}
	if err := PublishRootedCAS(t.Context(), root, path, sha256Hex([]byte("ordinary\n")), nil); err == nil {
		t.Fatal("publication accepted a symlink")
	}
	if got, err := os.ReadFile(other); err != nil || string(got) != "ordinary\n" {
		t.Fatalf("other document changed: %q, %v", got, err)
	}
}
