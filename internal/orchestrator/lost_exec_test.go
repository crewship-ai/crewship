package orchestrator

import (
	"context"
	"errors"
	"testing"
	"time"
)

// dev2 (rootful Podman), 3. 12.: the crew container's network was
// disconnected and reconnected mid-run. Podman lost the exec session: the
// stream ended and ExecInspect answered "not running, exit -1" while the agent
// CLI kept running in the container. The run was failed and its slot
// released, and the next message started a second agent process next to the
// first.
func TestRunAgent_LostExecStillAliveIsStoppedNotReleased(t *testing.T) {
	c := covNewRunContainer(covRunOpts{stream: "{}\n", agentExit: -1, tmuxAliveOut: "PRESENT", tmuxStopOut: "ABSENT"})
	o := New(c, newMemState(), covQuietLogger())
	o.SetDetachedExecMonitoring(time.Millisecond, time.Millisecond)
	req := covRunReq()
	req.RunID = "lost-exec-alive"
	err := o.RunAgent(context.Background(), req, nil)
	if !errors.Is(err, ErrDetachedExecStopped) {
		t.Fatalf("err = %v, want the confirmed stop of a still-running process", err)
	}
	var execErr *AdapterExecError
	if errors.As(err, &execErr) {
		t.Fatalf("exit -1 of a live process was reported as an exit: %v", execErr)
	}
}

func TestRunAgent_LostExecAbsentKeepsTheUnknownExit(t *testing.T) {
	c := covNewRunContainer(covRunOpts{stream: "{}\n", agentExit: -1, tmuxAliveOut: "ABSENT", tmuxStopOut: "ABSENT"})
	o := New(c, newMemState(), covQuietLogger())
	o.SetDetachedExecMonitoring(time.Millisecond, time.Millisecond)
	req := covRunReq()
	req.RunID = "lost-exec-absent"
	err := o.RunAgent(context.Background(), req, nil)
	var execErr *AdapterExecError
	if !errors.As(err, &execErr) || execErr.ExitCode != -1 {
		t.Fatalf("err = %v, want the adapter exit -1 to stand once the process is gone", err)
	}
}
