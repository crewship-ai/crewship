//go:build !windows

package safepath

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// openNonblock keeps opening a named pipe from waiting for a writer.
const openNonblock = syscall.O_NONBLOCK

func checkSingleName(_ *os.File, info fs.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("file link count is unavailable")
	}
	if st.Nlink != 1 {
		return ErrLink
	}
	return nil
}
