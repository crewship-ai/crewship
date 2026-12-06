package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
	"golang.org/x/sys/unix"
)

// /tmp is sticky. A private directory owned by the sidecar keeps both the
// agent UID and pre-planted files out of the shutdown protocol.
const sidecarControlDir = "/tmp/.crewship-sidecar-control"

func openSidecarPID(dir string, create bool) (*os.File, error) {
	flags := os.O_RDWR | unix.O_NOFOLLOW
	if create {
		if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		flags |= os.O_CREATE
	}
	var st unix.Stat_t
	if err := unix.Lstat(dir, &st); err != nil {
		return nil, err
	}
	if st.Mode&(unix.S_IFMT|0777) != unix.S_IFDIR|0700 || int(st.Uid) != os.Geteuid() {
		return nil, fmt.Errorf("unsafe sidecar control directory")
	}
	return os.OpenFile(filepath.Join(dir, "sidecar.pid"), flags, 0600)
}

// Keep the lock until the server has closed the listener and drained. Writing
// the locked inode requests shutdown without a cross-process signal.
func enableManagedStop(dir string, cancel func()) (func(), error) {
	f, err := openSidecarPID(dir, true)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	if err = f.Truncate(0); err == nil {
		_, err = fmt.Fprintln(f, os.Getpid())
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		f.Close()
		return nil, err
	}
	if err = w.Add(f.Name()); err != nil {
		w.Close()
		f.Close()
		return nil, err
	}
	go func() {
		select {
		case _, ok := <-w.Events:
			if ok {
				cancel()
			}
		case _, ok := <-w.Errors:
			if ok {
				cancel()
			}
		}
	}()
	return func() { w.Close(); f.Close() }, nil
}

func requestManagedStop(dir string) error {
	f, err := openSidecarPID(dir, false)
	if err != nil {
		return err
	}
	defer f.Close()
	lock := func() error { return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) }
	if err = lock(); err == nil {
		return fmt.Errorf("no managed sidecar holds the PID file")
	} else if !errors.Is(err, unix.EWOULDBLOCK) {
		return err
	}
	if _, err = f.WriteAt([]byte("stop\n"), 0); err != nil {
		return err
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if err = lock(); !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for sidecar shutdown")
}
