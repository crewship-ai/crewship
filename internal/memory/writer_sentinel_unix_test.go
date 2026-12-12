//go:build !windows

package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSentinelReplacedBeforeFlock(t *testing.T) {
	for _, mode := range []string{"unlinked", "replaced", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var stale, replacement *os.File
			attempts := 0
			open := func(name string, flags int, perm os.FileMode) (*os.File, error) {
				attempts++
				f, err := root.OpenFile(name, flags, perm)
				if err != nil {
					t.Fatal(err)
				}
				switch attempts {
				case 1:
					// Force the purge between open and flock, before the waiter
					// can validate its descriptor. No scheduler timing involved.
					stale = f
					if err := root.Remove(name); err != nil {
						t.Fatal(err)
					}
					if mode != "unlinked" {
						replacement, err = root.OpenFile(name, flags|os.O_EXCL, perm)
						if err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { replacement.Close() })
						if err := unix.Flock(int(replacement.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
							t.Fatal(err)
						}
					}
				case 2:
					if _, err := stale.Stat(); !errors.Is(err, os.ErrClosed) {
						t.Fatalf("stale descriptor still open: %v", err)
					}
					if mode == "canceled" {
						cancel()
					} else if replacement != nil {
						if err := unix.Flock(int(replacement.Fd()), unix.LOCK_UN); err != nil {
							t.Fatal(err)
						}
					}
				default:
					t.Fatal("unexpected extra open")
				}
				return f, nil
			}
			held, err := lockSentinel(ctx, "model.lock", false, open, root.Lstat)
			if held != nil {
				defer held.Close()
			}
			if attempts != 2 {
				t.Fatalf("opens = %d, want 2", attempts)
			}
			if mode == "canceled" {
				if !errors.Is(err, context.Canceled) || held != nil {
					t.Fatalf("canceled lock = %v, %v", held, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			probe, err := root.OpenFile("model.lock", os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer probe.Close()
			try := func() error { return unix.Flock(int(probe.Fd()), unix.LOCK_EX|unix.LOCK_NB) }
			if err := try(); !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
				t.Fatalf("current inode must exclude a second writer: %v", err)
			}
			if err := held.Close(); err != nil {
				t.Fatal(err)
			}
			if err := try(); err != nil {
				t.Fatalf("lock after release: %v", err)
			}
		})
	}
}

func TestSentinelCanceledDuringValidation(t *testing.T) {
	name := filepath.Join(t.TempDir(), "model.lock")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lstat := func(path string) (os.FileInfo, error) {
		probe, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer probe.Close()
		err = unix.Flock(int(probe.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			t.Fatalf("validation must run under lock: %v", err)
		}
		cancel()
		return os.Lstat(path)
	}
	f, err := lockSentinel(ctx, name, false, os.OpenFile, lstat)
	if f != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("lock = %v, %v", f, err)
	}
	probe, err := os.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := unix.Flock(int(probe.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatalf("canceled lock not released: %v", err)
	}
}

func TestSentinelOpenFailures(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failure  error
		want     error
		attempts int
	}{
		{"transient", os.ErrNotExist, nil, 2},
		{"missing-parent", os.ErrNotExist, os.ErrNotExist, 1},
		{"persistent", os.ErrNotExist, os.ErrNotExist, sentinelAttempts},
		{"permission", unix.EACCES, unix.EACCES, 1},
		{"canceled", nil, context.Canceled, 0},
		{"cancel-retry", os.ErrNotExist, context.Canceled, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			dir := t.TempDir()
			if tc.name == "missing-parent" {
				dir = filepath.Join(dir, "absent")
			}
			if tc.name == "canceled" {
				cancel()
			}
			attempts := 0
			open := func(name string, flags int, perm os.FileMode) (*os.File, error) {
				attempts++
				if attempts > tc.attempts {
					t.Fatal("unexpected retry")
				}
				if tc.name == "cancel-retry" {
					cancel()
				}
				if tc.name == "transient" && attempts == 2 || tc.name == "missing-parent" {
					return os.OpenFile(name, flags, perm)
				}
				return nil, tc.failure
			}
			f, err := lockSentinel(ctx, filepath.Join(dir, "model.lock"), false, open, os.Lstat)
			if f != nil {
				defer f.Close()
			}
			if !errors.Is(err, tc.want) || attempts != tc.attempts || (f == nil) != (tc.want != nil) {
				t.Fatalf("got %d opens, file %v, error %v", attempts, f, err)
			}
		})
	}
}
