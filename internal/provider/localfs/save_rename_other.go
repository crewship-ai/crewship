//go:build !linux

package localfs

import "os"

// renameNew renames temp to leaf in dir unless leaf exists (fs.ErrExist).
func renameNew(dir *os.Root, temp, leaf string) error { return renameChecked(dir, temp, leaf) }
