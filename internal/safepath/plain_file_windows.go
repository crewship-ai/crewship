package safepath

import (
	"io/fs"
	"os"

	"golang.org/x/sys/windows"
)

// Windows has no named pipes in the file tree.
const openNonblock = 0

func checkSingleName(file *os.File, _ fs.FileInfo) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info); err != nil {
		return err
	}
	if info.NumberOfLinks != 1 {
		return ErrLink
	}
	return nil
}
