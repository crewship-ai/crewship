//go:build linux

package writerlease

import (
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

func lock(file *os.File) error {
	for {
		err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return ErrHeld
		}
		return err
	}
}

func lockSQLite(file *os.File) error {
	region := unix.Flock_t{Type: unix.F_WRLCK, Whence: int16(io.SeekStart), Start: sqliteLockStart, Len: sqliteLockLength}
	for {
		err := unix.FcntlFlock(file.Fd(), unix.F_OFD_SETLK, &region)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EACCES) {
			return ErrHeld
		}
		return err
	}
}
