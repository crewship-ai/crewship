package localfs

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// renameNew renames temp to leaf in dir unless leaf exists (fs.ErrExist).
func renameNew(dir *os.Root, temp, leaf string) error {
	d, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	fd := int(d.Fd())
	err = unix.Renameat2(fd, temp, fd, leaf, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
		return renameChecked(dir, temp, leaf) // the file system does not know the flag
	}
	if err != nil {
		return &os.LinkError{Op: "renameat2", Old: temp, New: leaf, Err: err}
	}
	return nil
}
