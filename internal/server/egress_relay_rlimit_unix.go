//go:build unix

package server

import "syscall"

// openFileLimit is the process's soft open file limit; the Go runtime raises
// it to the hard limit at start-up. 0 when it cannot be read.
func openFileLimit() uint64 {
	var r syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &r); err != nil {
		return 0
	}
	return uint64(r.Cur)
}
