//go:build linux

package main

import (
	"errors"
	"io"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func init() {
	if len(os.Args) == 2 && os.Args[1] == probePeerFlag {
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
}

// The probe signalled only itself, which no security rule refuses. Where the
// rules refuse signals between processes, output was captured for runs that
// nothing could stop.
func TestProbeNeedsASignalThatReachesAnotherProcess(t *testing.T) {
	if err := probePeerSignal(); err != nil {
		t.Fatalf("signals reach another process here: %v", err)
	}
	var refused int
	send := sendProbeSignal
	t.Cleanup(func() { sendProbeSignal = send })
	sendProbeSignal = func(int) error { refused++; return unix.EPERM }
	if err := probePeerSignal(); !errors.Is(err, unix.EPERM) || refused != 1 {
		t.Fatalf("refused signal qualified the container: %v", err)
	}
}
