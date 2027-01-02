//go:build !windows

package localfs

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// ownerOf gives f the owner and group of old, or returns fs.ErrPermission.
func ownerOf(f *os.File, old fs.FileInfo) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	have, ok := info.Sys().(*syscall.Stat_t)
	want, ok2 := old.Sys().(*syscall.Stat_t)
	if !ok || !ok2 {
		return fmt.Errorf("owner of the file is unknown: %w", fs.ErrPermission)
	}
	if have.Uid == want.Uid && have.Gid == want.Gid {
		return nil
	}
	if err := f.Chown(int(want.Uid), int(want.Gid)); err != nil {
		return fmt.Errorf("keep the owner of the file: %w: %w", fs.ErrPermission, err)
	}
	return nil
}
