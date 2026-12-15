package devcontainer

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

type testProvisionExecDaemon struct {
	mockDockerClient
	conn    net.Conn
	inspect func() client.ExecInspectResult
}

func (d *testProvisionExecDaemon) ExecAttach(context.Context, string, client.ExecAttachOptions) (client.ExecAttachResult, error) {
	return client.ExecAttachResult{HijackedResponse: client.NewHijackedResponse(d.conn, "application/vnd.docker.raw-stream")}, nil
}

func (d *testProvisionExecDaemon) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	return d.inspect(), nil
}

func TestProvisionExecClosesAttachOnCancellation(t *testing.T) {
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	if err := peer.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	daemon := &testProvisionExecDaemon{conn: conn, inspect: func() client.ExecInspectResult {
		t.Error("canceled attach must not inspect exit")
		return client.ExecInspectResult{}
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		_, _, err := NewInstaller(daemon, testLogger()).execInContainer(ctx, "scratch", []string{"fixture"}, nil)
		finished <- err
	}()
	select {
	case err := <-finished:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("attach returned %v, want context deadline", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled attach remained blocked")
	}
	if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("cancel did not close the attached socket: %v", err)
	}
}

func TestProvisionExecRejectsIncompleteStream(t *testing.T) {
	for _, test := range []struct{ name, output, failure string }{
		{"truncated frame", string(framed("fixture"))[:11], "unexpected EOF"},
		{"output limit", strings.Repeat("x", maxProvisionExecOutput+1), "output exceeded"},
	} {
		t.Run(test.name, func(t *testing.T) {
			conn, peer := net.Pipe()
			defer conn.Close()
			defer peer.Close()
			go func() {
				defer peer.Close()
				_, _ = io.WriteString(peer, test.output)
			}()
			daemon := &testProvisionExecDaemon{conn: conn, inspect: func() client.ExecInspectResult {
				t.Error("incomplete attach must not inspect exit")
				return client.ExecInspectResult{}
			}}
			out, code, err := NewInstaller(daemon, testLogger()).execCaptureInContainerAsUser(t.Context(), "scratch", []string{"fixture"}, "0:0", nil)
			if out != "" || code != -1 || err == nil || !strings.Contains(err.Error(), test.failure) {
				t.Fatalf("incomplete attach returned output length %d, exit %d, error %v", len(out), code, err)
			}
		})
	}
}

func TestProvisionExecWaitsForExitAfterEOF(t *testing.T) {
	conn, peer := net.Pipe()
	defer conn.Close()
	peer.Close()
	calls := 0
	daemon := &testProvisionExecDaemon{conn: conn, inspect: func() client.ExecInspectResult {
		calls++
		return client.ExecInspectResult{Running: calls == 1, ExitCode: 7}
	}}
	_, code, err := NewInstaller(daemon, testLogger()).execInContainer(t.Context(), "scratch", []string{"fixture"}, nil)
	if err != nil || code != 7 || calls != 2 {
		t.Fatalf("wanted verified exit 7 after one running status, got code %d, %d calls, error %v", code, calls, err)
	}
}

// Podman under load reports a stopped exec with exit code -1 before it records
// the real code. That interim status must not become the command's result.
func TestProvisionExecWaitsForRecordedExitCode(t *testing.T) {
	conn, peer := net.Pipe()
	defer conn.Close()
	peer.Close()
	calls := 0
	daemon := &testProvisionExecDaemon{conn: conn, inspect: func() client.ExecInspectResult {
		calls++
		if calls < 3 {
			return client.ExecInspectResult{Running: false, ExitCode: -1}
		}
		return client.ExecInspectResult{ExitCode: 0}
	}}
	_, code, err := NewInstaller(daemon, testLogger()).execInContainer(t.Context(), "scratch", []string{"fixture"}, nil)
	if err != nil || code != 0 || calls != 3 {
		t.Fatalf("wanted recorded exit 0 after two unknown statuses, got code %d, %d calls, error %v", code, calls, err)
	}
}

func TestProvisionExecRejectsUnknownExitAfterWaitDeadline(t *testing.T) {
	conn, peer := net.Pipe()
	defer conn.Close()
	peer.Close()
	daemon := &testProvisionExecDaemon{conn: conn, inspect: func() client.ExecInspectResult {
		return client.ExecInspectResult{Running: false, ExitCode: -1}
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	_, code, err := NewInstaller(daemon, testLogger()).execInContainer(ctx, "scratch", []string{"fixture"}, nil)
	if !errors.Is(err, context.DeadlineExceeded) || code != -1 {
		t.Fatalf("unknown exit returned code %d, error %v", code, err)
	}
}

type testScratchCleanupDaemon struct {
	mockCommitClient
	stopErr, removeErr error
}

func (d *testScratchCleanupDaemon) ContainerStop(ctx context.Context, _ string, _ client.ContainerStopOptions) (client.ContainerStopResult, error) {
	<-ctx.Done()
	d.stopErr = ctx.Err()
	return client.ContainerStopResult{}, d.stopErr
}

func (d *testScratchCleanupDaemon) ContainerRemove(ctx context.Context, _ string, _ client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	d.removeErr = ctx.Err()
	return client.ContainerRemoveResult{}, d.removeErr
}

func TestProvisionScratchCleanupGivesRemoveItsOwnTimeout(t *testing.T) {
	daemon := &testScratchCleanupDaemon{}
	cleanupProvisioningContainer(daemon, "scratch", 30*time.Millisecond)
	if !errors.Is(daemon.stopErr, context.DeadlineExceeded) || daemon.removeErr != nil {
		t.Fatalf("cleanup budgets: stop %v, remove %v", daemon.stopErr, daemon.removeErr)
	}
}

func TestProvisionExecRejectsRunningExitAfterWaitDeadline(t *testing.T) {
	conn, peer := net.Pipe()
	defer conn.Close()
	peer.Close()
	calls := 0
	daemon := &testProvisionExecDaemon{conn: conn, inspect: func() client.ExecInspectResult {
		calls++
		return client.ExecInspectResult{Running: true}
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	_, code, err := NewInstaller(daemon, testLogger()).execInContainer(ctx, "scratch", []string{"fixture"}, nil)
	if !errors.Is(err, context.DeadlineExceeded) || code != -1 || calls == 0 {
		t.Fatalf("unfinished exec returned code %d, %d inspections, error %v", code, calls, err)
	}
}

func TestProvisionExecDrainsNoisyInstallationLogs(t *testing.T) {
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	written := make(chan error, 1)
	go func() {
		defer peer.Close()
		_, err := peer.Write(framed(strings.Repeat("x", maxProvisionExecOutput+20)))
		written <- err
	}()
	daemon := &testProvisionExecDaemon{conn: conn, inspect: func() client.ExecInspectResult {
		return client.ExecInspectResult{ExitCode: 0}
	}}
	out, code, err := NewInstaller(daemon, testLogger()).execInContainer(t.Context(), "scratch", []string{"fixture"}, nil)
	if err != nil || code != 0 || !strings.HasSuffix(out, "[remaining provisioning output omitted]") {
		t.Fatalf("noisy install returned length %d, exit %d, error %v", len(out), code, err)
	}
	if err := <-written; err != nil {
		t.Fatalf("logging limit interrupted the stream: %v", err)
	}
}
