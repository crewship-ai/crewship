package docker

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// A pidfd stays bound to its original process even if the numeric PID is
// recycled. A readable descriptor means the process exited during the check.
func readKeeperStatus(pid int) ([]byte, error) {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return nil, sandboxDenied("PidfdOpen")
	}
	defer unix.Close(fd)
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return nil, sandboxDenied("ProcStatus")
	}
	n, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 0)
	if err != nil || n != 0 {
		return nil, sandboxDenied("PidfdPoll")
	}
	return data, nil
}
