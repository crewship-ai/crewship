//go:build unix

package main

import (
	"bufio"
	"flag"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// runMain executes main() in-process: flags reset, stdin scripted, stdout
// captured. Once the sidecar reports SIDECAR_READY, a SIGTERM triggers the
// graceful-shutdown path and main returns.
func runMain(t *testing.T, stdin string) {
	t.Helper()

	withStdin(t, stdin)

	// Fresh FlagSet so repeated main() calls don't trip "flag redefined".
	oldArgs, oldFlags := os.Args, flag.CommandLine
	os.Args = []string{"crewship-sidecar", "-addr", "127.0.0.1:0"}
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ContinueOnError)
	t.Cleanup(func() {
		os.Args = oldArgs
		flag.CommandLine = oldFlags
	})

	// Capture stdout so the SIDECAR_READY line can gate the SIGTERM.
	rOut, wOut, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStdout := os.Stdout
	os.Stdout = wOut
	t.Cleanup(func() {
		os.Stdout = oldStdout
		wOut.Close()
		rOut.Close()
	})

	ready := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(rOut)
		for sc.Scan() {
			if strings.Contains(sc.Text(), "SIDECAR_READY") {
				ready <- sc.Text()
				return
			}
		}
		close(ready)
	}()

	done := make(chan struct{})
	go func() {
		main()
		close(done)
	}()

	select {
	case line, ok := <-ready:
		if !ok {
			t.Fatal("stdout closed before SIDECAR_READY")
		}
		if !strings.Contains(line, "SIDECAR_READY") {
			t.Fatalf("unexpected readiness line %q", line)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("sidecar never reported SIDECAR_READY")
	}

	// Graceful shutdown via the signal handler main installs.
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("main did not exit after SIGTERM")
	}
}

// Full main() lifecycle with the modern object-format stdin payload.
func TestMain_ObjectInputLifecycle(t *testing.T) {
	runMain(t, `{"credentials":[{"provider":"anthropic","value":"sk-test"}],"network_policy":{}}`)
}

// Legacy array-of-credentials stdin payload takes the fallback parse path.
func TestMain_LegacyArrayInputLifecycle(t *testing.T) {
	runMain(t, `[{"provider":"openai","value":"sk-legacy"}]`)
}
