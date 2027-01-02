package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestManagedStopWaitsForShutdown(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "control")
	requested := make(chan struct{})
	release, err := enableManagedStop(dir, func() { close(requested) })
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	if other, err := enableManagedStop(dir, func() {}); err == nil {
		other()
		t.Fatal("second sidecar took the lock")
	}
	result := make(chan error, 1)
	go func() { result <- requestManagedStop(dir) }()
	select {
	case <-requested:
	case err := <-result:
		t.Fatalf("premature return: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown not requested")
	}
	select {
	case err := <-result:
		t.Fatalf("returned before drain: %v", err)
	default:
	}
	release()
	release = nil
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if err := requestManagedStop(dir); err == nil {
		t.Fatal("stale PID file accepted")
	}
}
func TestManagedStopRejectsForeignControlDirectory(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "control")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if _, err := openSidecarPID(link, true); err == nil {
		t.Fatal("followed directory symlink")
	}
}
