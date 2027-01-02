//go:build unix

package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/provider/bbolt"
)

// startedAgain is a running container that can have been started again.
type startedAgain struct {
	removedContainerStatus
	again atomic.Bool
	err   error
}

func (c *startedAgain) HostCaptureStartEnded(_ context.Context, authority json.RawMessage, id string) (bool, error) {
	if string(authority) != `{"start":"first"}` || id != "container" {
		return false, errors.New("foreign authority")
	}
	return c.again.Load() && c.err == nil, c.err
}

func startedAgainFixture(t *testing.T) (*Orchestrator, *startedAgain, RunState) {
	t.Helper()
	root := t.TempDir()
	state, err := bbolt.New(filepath.Join(t.TempDir(), "state.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = state.Close() })
	run := RunState{ID: "started-again", Status: "running", ContainerID: "container", ExecID: "exec", AgentID: "agent-id", AgentSlug: "agent", Output: &RunOutputState{
		Version: 2, Directory: filepath.Join(root, "started-again", "output"), Deadline: time.Now().Add(time.Hour), Adapter: "CLAUDE_CODE", Authority: json.RawMessage(`{"start":"first"}`),
	}}
	raw, err := json.Marshal(run)
	require.NoError(t, err)
	require.NoError(t, state.Set(t.Context(), "agent_runs", run.ID, raw))
	container := &startedAgain{removedContainerStatus: removedContainerStatus{state: "running"}}
	o := &Orchestrator{state: state, container: container, logger: covQuietLogger(), detached: map[string]*detachedHold{}}
	o.SetHostOutputRoot(root)
	return o, container, run
}

func TestStopRunAtHostRunOfAnEarlierStartIsStopped(t *testing.T) {
	o, container, run := startedAgainFixture(t)
	location := RunLocation{ContainerID: run.ContainerID, AgentSlug: run.AgentSlug, RunID: run.ID}
	stopped, err := o.StopRunAt(t.Context(), location)
	require.Error(t, err)
	require.False(t, stopped)
	container.again.Store(true)
	container.err = errors.New("daemon unreachable")
	stopped, err = o.StopRunAt(t.Context(), location)
	require.Error(t, err)
	require.False(t, stopped)
	container.err = nil
	stopped, err = o.StopRunAt(t.Context(), location)
	require.NoError(t, err)
	require.True(t, stopped)
}

func TestHostDetachedHoldEndsWithItsContainerStart(t *testing.T) {
	o, container, run := startedAgainFixture(t)
	released := make(chan struct{})
	h := &detachedHold{runID: run.ID, containerID: run.ContainerID, req: AgentRunRequest{RunID: run.ID, HostOutputDir: o.hostOutputRoot}, release: func() { close(released) }}
	require.NoError(t, o.registerDetachedHold(h, time.Millisecond))
	select {
	case <-released:
		t.Fatal("a live start released its capacity")
	case <-time.After(30 * time.Millisecond):
	}
	container.again.Store(true)
	select {
	case <-released:
	case <-time.After(2 * time.Second):
		t.Fatal("an ended start kept its capacity")
	}
}

func TestSettleLostCaptureKeepsAStopUnderWay(t *testing.T) {
	for _, tc := range []struct {
		name, status, origin string
		stop                 *RunStopRequest
	}{
		{"no stop", "error", DetachedConfirmedGoneOrigin, nil},
		{"stop under way", "cancelled", ChatStopOrigin, &RunStopRequest{Origin: ChatStopOrigin}},
		{"failed stop", "error", DetachedConfirmedGoneOrigin, &RunStopRequest{Origin: ChatStopOrigin, State: StopStateUnconfirmed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, _, run := startedAgainFixture(t)
			run.StopRequest = tc.stop
			raw, err := json.Marshal(run)
			require.NoError(t, err)
			require.NoError(t, o.state.Set(t.Context(), "agent_runs", run.ID, raw))
			require.NoError(t, o.SettleLostCapture(t.Context(), run, false))
			raw, err = o.state.Get(t.Context(), "agent_runs", run.ID)
			require.NoError(t, err)
			var got RunState
			require.NoError(t, json.Unmarshal(raw, &got))
			require.Equal(t, tc.status, got.Status)
			require.Equal(t, tc.origin, got.StopOrigin)
			require.True(t, got.StopJournalPending)
			require.Equal(t, LostCaptureReason, got.Output.Unprojected)
		})
	}
}
