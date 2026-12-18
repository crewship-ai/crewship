//go:build !windows

package memory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// Lock acquires an exclusive advisory lock on the sentinel file. The
// sentinel is created on first call; subsequent calls re-open it. The
// flock(2) state lives per-fd, so a persistent on-disk lockfile does
// not "stay locked" across runs.
func (l *writeLock) Lock() error {
	return l.LockContext(context.Background())
}

// LockContext waits for the sentinel while the context is active.
func (l *writeLock) LockContext(ctx context.Context) error {
	// O_NOFOLLOW refuses to open the sentinel if its final component is a
	// symlink (open fails with ELOOP), so an attacker who can plant a symlink
	// where the lockfile lives can't steer this O_CREATE|O_RDWR open onto an
	// arbitrary file (review #926). We deliberately do NOT add O_EXCL: the
	// sentinel is a persistent on-disk file that legitimate repeated locks
	// reuse, and O_EXCL would fail every lock after the first.
	if root, rel, ok, err := crewRootFor(l.path); ok {
		// Inside a crew directory the sentinel is opened through a root on
		// it, so a link swapped into the chain cannot redirect the open.
		if err != nil {
			return fmt.Errorf("open lockfile: %w", err)
		}
		defer root.Close()
		rl := &RootFileLock{root: root, name: rel}
		if err := rl.LockContext(ctx); err != nil {
			return err
		}
		l.f = rl.f
		return nil
	}
	shared := inSharedTree(filepath.Dir(l.path))
	f, err := lockSentinel(ctx, l.path, shared, os.OpenFile, os.Lstat)
	if err != nil {
		return err
	}
	l.f = f
	return nil
}

// Lock acquires an exclusive advisory lock beneath the opened root.
func (l *RootFileLock) Lock() error {
	return l.LockContext(context.Background())
}

// LockContext waits for the rooted sentinel while the context is active.
func (l *RootFileLock) LockContext(ctx context.Context) error {
	if l.root == nil {
		return fmt.Errorf("open lockfile: root is nil")
	}
	parent, statErr := l.root.Stat(filepath.Dir(l.name))
	shared := statErr == nil && isSharedDir(parent)
	f, err := lockSentinel(ctx, l.name, shared, l.root.OpenFile, l.root.Lstat)
	if err != nil {
		return err
	}
	l.f = f
	return nil
}

// removeUnderLock can unlink a sentinel while another caller is opening
// it or waiting in flock. Bound retries even for a background context.
const sentinelAttempts = 16

func lockSentinel(ctx context.Context, name string, shared bool,
	open func(string, int, os.FileMode) (*os.File, error),
	lstat func(string) (os.FileInfo, error),
) (*os.File, error) {
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		f, err := open(name, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
		if err == nil {
			// Shared memory may have another uid as the next locker (#4777).
			shareLockFile(f, shared)
			if err := lockFileContext(ctx, f); err != nil {
				_ = f.Close()
				return nil, fmt.Errorf("flock: %w", err)
			}
			current, checkErr := sentinelCurrent(f, name, lstat)
			if checkErr == nil && current && ctx.Err() == nil {
				return f, nil
			}
			_ = f.Close()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if checkErr != nil {
				return nil, checkErr
			}
			err = errors.New("lock sentinel replaced")
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("open lockfile: %w", err)
		}
		// An unlink racing O_CREATE can itself yield ENOENT on Darwin.
		// Never create a missing parent or retry unrelated open errors.
		if attempt >= sentinelAttempts {
			return nil, fmt.Errorf("open lockfile: %w", err)
		}
		if parent, parentErr := lstat(filepath.Dir(name)); parentErr != nil || !parent.IsDir() {
			return nil, fmt.Errorf("open lockfile: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Millisecond << min(attempt-1, 4)):
		}
	}
}

// Only the inode still named by the sentinel excludes new arrivals.
func sentinelCurrent(f *os.File, name string, lstat func(string) (os.FileInfo, error)) (bool, error) {
	held, err := f.Stat()
	if err != nil {
		return false, fmt.Errorf("stat lockfile: %w", err)
	}
	current, err := lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lstat lockfile: %w", err)
	}
	return os.SameFile(held, current), nil
}

func lockFileContext(ctx context.Context, file *os.File) error {
	if ctx.Done() == nil {
		return unix.Flock(int(file.Fd()), unix.LOCK_EX)
	}
	return retryFileLock(ctx, func() (bool, error) {
		err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EINTR) {
			return false, nil
		}
		return err == nil, err
	})
}

// Unlock releases the root-anchored advisory lock and closes its fd.
func (l *RootFileLock) Unlock() error {
	if l.f == nil {
		return nil
	}
	var firstErr error
	if err := unix.Flock(int(l.f.Fd()), unix.LOCK_UN); err != nil {
		firstErr = err
	}
	if err := l.f.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	l.f = nil
	return firstErr
}

// Unlock releases the advisory lock and closes the underlying fd.
// Idempotent — calling Unlock on an unlocked writeLock is a no-op.
func (l *writeLock) Unlock() error {
	if l.f == nil {
		return nil
	}
	var firstErr error
	if err := unix.Flock(int(l.f.Fd()), unix.LOCK_UN); err != nil {
		firstErr = err
	}
	if err := l.f.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	l.f = nil
	return firstErr
}
