//go:build windows

package localfs

import (
	"io/fs"
	"os"
)

// ownerOf has nothing to do: a new file inherits the access of its folder.
func ownerOf(*os.File, fs.FileInfo) error { return nil }
