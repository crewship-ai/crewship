//go:build linux

package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

// ownSession makes this process the leader of its own session. started is false
// when it already is one, as in every exec of Docker and of crun 1.20 and later.
// Older crun does it only for an exec with a terminal. It fails for a process
// that leads a group but no session, and that one must not be captured: a stop
// takes the leader's session for the run.
func ownSession() (started bool, err error) {
	session, err := unix.Getsid(0)
	if err != nil {
		return false, fmt.Errorf("read the session: %w", err)
	}
	if session == os.Getpid() {
		return false, nil
	}
	if _, err := unix.Setsid(); err != nil {
		return false, fmt.Errorf("start a session: %w", err)
	}
	return true, nil
}

// runInSession becomes the command given in args, in a session of its own. The
// process ID the runtime knows, the arguments and the environment stay. What
// it writes never repeats an argument or a variable: both can hold secrets.
func runInSession(args []string, diagnostics io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(diagnostics, "start in session: command required")
		return 126
	}
	if _, err := ownSession(); err != nil {
		fmt.Fprintln(diagnostics, "start in session:", err)
		return 126
	}
	path, err := exec.LookPath(args[0])
	if err != nil {
		fmt.Fprintln(diagnostics, "start in session: command not found")
		return 127
	}
	err = syscall.Exec(path, args, os.Environ())
	fmt.Fprintln(diagnostics, "start in session:", err)
	return 126
}
