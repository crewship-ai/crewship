package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/runoutput"
	"github.com/crewship-ai/crewship/internal/work"
)

// cutAssignment is an assignment whose server stopped while its agent worked.
type cutAssignment struct {
	s     *Server
	store *work.Store
	run   orchestrator.RunState
	box   *captureContainer
	work  string
}

func newCutAssignment(t *testing.T, reason string) cutAssignment {
	t.Helper()
	return newCutAssignmentSaying(t, reason, "", "")
}

// newCutAssignmentSaying has the output of the agent, and how it ended if that
// was still recorded.
func newCutAssignmentSaying(t *testing.T, reason, output, end string) cutAssignment {
	t.Helper()
	s := newTestServerWithDeps(t)
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('retained-ws','Recovery','retained-ws')`)
	mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('retained-agent','retained-ws','Agent','retained','RUNNING')`)
	mustExec(t, s.db, `INSERT INTO chats(id,workspace_id,agent_id) VALUES('chat','retained-ws','retained-agent')`)
	c := cutAssignment{s: s, store: work.NewStore(s.db)}
	c.accept(t, "cut")
	a, err := c.store.Claim(t.Context(), work.ClaimOptions{LeaseOwner: "departed"})
	require.NoError(t, err)
	require.NoError(t, c.store.MarkStarting(t.Context(), a.Item.ID, a.RunID, a.Generation, "agent-run:"+a.RunID))
	require.NoError(t, c.store.Transition(t.Context(), work.TransitionRequest{WorkID: a.Item.ID, RunID: a.RunID, Generation: a.Generation, To: work.StateNeedsReconciliation, Reason: reason}))
	c.work = a.Item.ID

	c.run = seedHostOutputEnded(t, s, a.RunID, output, 0, end)
	c.run.Output.Adapter = "CODEX_CLI"
	c.run.Output.Authority = json.RawMessage(`{"start":"first"}`)
	raw, err := json.Marshal(c.run)
	require.NoError(t, err)
	require.NoError(t, s.state.Set(t.Context(), "agent_runs", c.run.ID, raw))
	c.box = &captureContainer{recoveredProbeContainer: &recoveredProbeContainer{mockContainer: &mockContainer{}, state: "running"}, exec: endedExec{running: true}}
	s.container = c.box
	s.orchestrator = orchestrator.New(s.container, s.state, s.logger)
	s.orchestrator.SetHostOutputRoot(filepath.Dir(filepath.Dir(c.run.Output.Directory)))
	return c
}

func (c cutAssignment) accept(t *testing.T, id string) {
	t.Helper()
	mustExec(t, c.s.db, `INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status,created_at) VALUES(?,'retained-ws','chat','retained-agent','retained-agent','work','PENDING',datetime('now'))`, id)
	tx, err := c.s.db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = work.AcceptAssignmentTx(t.Context(), tx, id)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
}

// pass is one round of the recovery loop, late enough for a result.
func (c cutAssignment) pass(t *testing.T) error {
	t.Helper()
	for id := range c.s.interruptedAssignments {
		c.s.interruptedAssignments[id] = time.Now().Add(-lostCaptureGrace)
	}
	_ = c.s.flushRetainedOutput(t.Context())
	return c.s.settleInterruptedAssignments(t.Context())
}

func (c cutAssignment) state(t *testing.T) work.State {
	t.Helper()
	item, err := c.store.Get(t.Context(), c.work)
	require.NoError(t, err)
	return item.State
}

func (c cutAssignment) requireHeld(t *testing.T) {
	t.Helper()
	for range 2 {
		_ = c.pass(t)
		require.Equal(t, work.StateNeedsReconciliation, c.state(t))
	}
}

// requireClosed checks that the work failed, and that its agent takes the next.
func (c cutAssignment) requireClosed(t *testing.T) {
	t.Helper()
	require.NoError(t, c.pass(t))
	require.NoError(t, c.pass(t))
	require.Equal(t, work.StateFailed, c.state(t))
	var attempts int
	require.NoError(t, c.s.db.QueryRow(`SELECT count(*) FROM work_attempts`).Scan(&attempts))
	require.Equal(t, 1, attempts, "nothing is started again")
	c.accept(t, "next")
	_, err := c.store.Claim(t.Context(), work.ClaimOptions{LeaseOwner: "next"})
	require.NoError(t, err, "the agent is free")
}

// Work of an issue held its agent for good once its result was lost: only chats
// were closed by the end of their container.
func TestInterruptedAssignment_EndsWithItsRuntime(t *testing.T) {
	for _, reason := range []string{
		"server shutdown: runtime stopped but its outcome was not returned",
		work.LeaseExpiredReasonPrefix + " in runtime phase running",
	} {
		t.Run(reason, func(t *testing.T) {
			c := newCutAssignment(t, reason)
			c.requireHeld(t)
			c.box.restarted, c.box.inspectErr = true, errors.New("runtime unavailable")
			require.Error(t, c.pass(t))
			c.requireHeld(t)
			c.box.inspectErr = nil
			c.requireClosed(t)
		})
	}
}

// The agent can also have finished in a container that runs on.
func TestInterruptedAssignment_EndsInARunningContainer(t *testing.T) {
	c := newCutAssignment(t, "protected host capture awaiting retained result")
	c.box.exec, c.box.left = endedExec{}, "LEFT"
	c.requireHeld(t)
	c.box.left = ""
	c.requireClosed(t)
}

func TestInterruptedAssignment_WaitsForALateResult(t *testing.T) {
	c := newCutAssignment(t, "protected host capture awaiting retained result")
	c.box.restarted = true
	require.NoError(t, c.s.settleInterruptedAssignments(t.Context()))
	require.NoError(t, c.s.settleInterruptedAssignments(t.Context()))
	require.Equal(t, work.StateNeedsReconciliation, c.state(t))
	c.requireClosed(t)
}

// Reading in a long output can take longer than any wait. A finished reply is
// never called interrupted; one without its last event is, after a while.
func TestInterruptedAssignment_AFinishedReplyIsNoInterruption(t *testing.T) {
	for name, tc := range map[string]struct {
		output string
		want   work.State
	}{
		"finished":   {codexLateAnswer + codexTurnEnd, work.StateNeedsReconciliation},
		"unfinished": {codexLateAnswer, work.StateFailed},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCutAssignmentSaying(t, "protected host capture awaiting retained result", tc.output, "exited")
			c.box.restarted = true
			// The pass that reads results has not come to this one yet.
			require.NoError(t, c.s.settleInterruptedAssignments(t.Context()))
			c.s.interruptedAssignments[c.run.ID] = time.Now().Add(-lostCaptureGrace)
			require.NoError(t, c.s.settleInterruptedAssignments(t.Context()))
			require.Equal(t, work.StateNeedsReconciliation, c.state(t))
			c.s.interruptedAssignments[c.run.ID] = time.Now().Add(-unreadableCaptureGrace)
			require.NoError(t, c.s.settleInterruptedAssignments(t.Context()))
			require.Equal(t, tc.want, c.state(t))
			if name == "finished" {
				_ = c.s.flushRetainedOutput(t.Context())
				require.Equal(t, work.StateSucceeded, c.state(t))
			}
		})
	}
}

// A host can refuse the signal of a stop, as Podman's AppArmor profile does. The
// stop a service restart asked for is then never confirmed, and the agent works
// on until it ends by itself: that end counts once nothing of the run is left.
func TestInterruptedAssignment_EndsAfterARefusedStop(t *testing.T) {
	forgotten := fmt.Errorf("inspect: %w", provider.ErrExecNotFound)
	for name, restoreErr := range map[string]error{"known execution": nil, "forgotten execution": forgotten} {
		t.Run(name, func(t *testing.T) {
			c := newCutAssignment(t, "server shutdown: runtime stopped but its outcome was not returned")
			var logged bytes.Buffer
			c.s.logger = slog.New(slog.NewTextHandler(&logged, nil))
			require.NoError(t, runoutput.RequestHostStop(filepath.Dir(c.run.Output.Directory)))
			c.requireHeld(t) // the agent works on
			c.box.exec, c.box.restoreErr = endedExec{}, restoreErr
			for _, left := range []string{"LEFT", "UNKNOWN"} {
				c.box.left = left
				c.requireHeld(t)
			}
			c.box.left = ""
			c.requireClosed(t)
			// A lasting reason is told once, not on every pass.
			require.Equal(t, 1, strings.Count(logged.String(), c.run.ID+": its agent still runs"), logged.String())
			if restoreErr == nil { // else the pass returns the answer of the runtime
				require.Equal(t, 1, strings.Count(logged.String(), "its stop is not confirmed"), logged.String())
			}
		})
	}
}

// A reply the agent finished in spite of a refused stop is delivered.
func TestInterruptedAssignment_ARefusedStopKeepsTheReply(t *testing.T) {
	c := newCutAssignmentSaying(t, "protected host capture awaiting retained result", codexLateAnswer+codexTurnEnd, "exited")
	require.NoError(t, runoutput.RequestHostStop(filepath.Dir(c.run.Output.Directory)))
	c.box.exec = endedExec{}
	require.NoError(t, c.pass(t))
	require.Equal(t, work.StateSucceeded, c.state(t))
}
