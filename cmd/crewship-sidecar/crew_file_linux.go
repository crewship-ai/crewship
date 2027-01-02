package main

import (
	"io/fs"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

const crewFileNonblock = unix.O_NONBLOCK

func openCrewFileRoot(tree string) (*os.Root, error) {
	switch tree {
	case "/output":
		return os.OpenRoot("/output")
	case "/crew/shared":
		// The crew can rename entries in /crew. Pin a real shared directory
		// without following a link in its place. The proc descriptor points
		// at the opened directory even if its name changes.
		fd, err := unix.Open("/crew/shared", unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, err
		}
		defer unix.Close(fd)
		return os.OpenRoot("/proc/self/fd/" + strconv.Itoa(fd))
	default:
		return nil, fs.ErrInvalid
	}
}
