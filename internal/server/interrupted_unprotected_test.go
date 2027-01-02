package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/work"
)

// idleBox also answers the count of processes, with only its own ones there.
type idleBox struct{ *recoveredProbeContainer }

func (b idleBox) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if strings.Contains(strings.Join(cfg.Cmd, " "), "crewship-idle-census-end") {
		const census = "50\n0 1 0 docker-init\n1001 7 1 sleep\n1001 50 0 sh\ncrewship-idle-census-end\n"
		return &provider.ExecResult{ExecID: "census", Reader: io.NopCloser(strings.NewReader(census))}, nil
	}
	return b.recoveredProbeContainer.Exec(ctx, cfg)
}

// newUnprotectedCut is an assignment cut off by a crash on a host that keeps no
// protected record of a run, in a container that runs on.
func newUnprotectedCut(t *testing.T) (cutAssignment, *recoveredProbeContainer) {
	t.Helper()
	c := newCutAssignment(t, work.LeaseExpiredReasonPrefix+" in runtime phase running")
	c.run.Output = nil
	c.saveRecord(t)
	mustExec(t, c.s.db, `INSERT INTO journal_entries(id,workspace_id,agent_id,ts,entry_type,severity,actor_type,summary,payload,trace_id) VALUES('started','retained-ws','retained-agent','2026-12-31T00:00:00.000Z','run.started','info','system','started','{}',?)`, c.run.ID)
	box := c.box.recoveredProbeContainer
	c.s.container = idleBox{box}
	c.s.orchestrator = orchestrator.New(c.s.container, c.s.state, c.s.logger)
	return c, box
}

func (c cutAssignment) saveRecord(t *testing.T) {
	t.Helper()
	raw, err := json.Marshal(c.run)
	require.NoError(t, err)
	require.NoError(t, c.s.state.Set(t.Context(), "agent_runs", c.run.ID, raw))
}

func (c cutAssignment) record(t *testing.T) orchestrator.RunState {
	t.Helper()
	raw, err := c.s.state.Get(t.Context(), "agent_runs", c.run.ID)
	require.NoError(t, err)
	var run orchestrator.RunState
	require.NoError(t, json.Unmarshal(raw, &run))
	return run
}

// Closing the work left the record of its run at work for good. The crew then
// never counted as idle, and a change of its network or image waited forever.
func TestInterruptedAssignment_EndsTheRecordOfItsRun(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		for _, earlier := range []bool{false, true} {
			name := map[bool]string{false: "cut off", true: "stopped by a person"}[stopped] + map[bool]string{false: "", true: ", closed by an earlier server"}[earlier]
			t.Run(name, func(t *testing.T) {
				c, box := newUnprotectedCut(t)
				if stopped {
					c.run.StopRequest = &orchestrator.RunStopRequest{Origin: orchestrator.WorkCancelOrigin}
					c.saveRecord(t)
				}
				box.answer = "PRESENT"
				if !earlier {
					c.s.recoverOrphanedRuns(t.Context())
				}
				box.state = "stopped"
				require.NoError(t, c.s.settleInterruptedAssignments(t.Context()))
				require.NotEqual(t, work.StateNeedsReconciliation, c.state(t))
				state := c.state(t)

				// The dispatcher writes the end of the run, before or after the record ends.
				dispatcherEnd := func() {
					_, err := c.s.journalWriter.EmitSync(t.Context(), journal.Entry{WorkspaceID: "retained-ws", AgentID: "retained-agent", TraceID: c.run.ID,
						Type: journal.EntryRunFailed, Severity: journal.SeverityError, ActorType: journal.ActorSystem, Summary: "interrupted"})
					require.NoError(t, err)
				}
				if earlier {
					dispatcherEnd()
				}

				// The container was started again, and the record still says running.
				box.state, box.answer = "running", "PRESENT"
				c.s.recoverOrphanedRuns(t.Context())
				c.s.reconcileRecoveredRuntimes(t.Context())
				require.Equal(t, "running", c.record(t).Status, "its agent is there")
				box.answer, box.left = "ABSENT", "LEFT"
				if !stopped { // a stop needs only the end of the agent
					c.s.reconcileRecoveredRuntimes(t.Context())
					require.Equal(t, "running", c.record(t).Status, "its command is there")
				}
				if !stopped {
					require.ErrorIs(t, c.s.orchestrator.VerifyRuntimeIdle(t.Context(), "crew", "runtime"), provider.ErrRuntimeOccupied)
				}
				box.left = "NOTHING"
				c.s.reconcileRecoveredRuntimes(t.Context())
				require.NoError(t, c.s.orchestrator.VerifyRuntimeIdle(t.Context(), "crew", "runtime"))
				require.NotEqual(t, "running", c.record(t).Status)
				require.NoError(t, c.s.flushRecoveredStops(t.Context()))
				require.False(t, c.record(t).StopJournalPending)
				// What the dispatcher takes that end from is still there.
				pending, err := c.store.PendingRunProjections(t.Context(), 10)
				require.NoError(t, err)
				require.Equal(t, []string{c.run.ID}, pending)
				if !earlier {
					require.Zero(t, recoveryTerminalCount(t, c.s, c.run.ID), "an end of its own")
					dispatcherEnd()
				}
				require.NoError(t, c.s.flushRecoveredStops(t.Context()))
				require.Equal(t, 1, recoveryTerminalCount(t, c.s, c.run.ID), "the history has exactly one end")
				require.Equal(t, state, c.state(t), "the work keeps its outcome")
				var attempts int
				require.NoError(t, c.s.db.QueryRow(`SELECT count(*) FROM work_attempts`).Scan(&attempts))
				require.Equal(t, 1, attempts, "nothing is started again")
			})
		}
	}
}

// Whoever stops the crew and starts it as soon as the work is closed finds the
// record ended too: one round of the recovery loop does both.
func TestInterruptedAssignment_ClosesWorkAndRecordInOneRound(t *testing.T) {
	c, box := newUnprotectedCut(t)
	box.answer = "PRESENT"
	c.s.recoverOrphanedRuns(t.Context())
	require.NoError(t, c.s.closeInterruptedWork(t.Context()))
	require.Equal(t, work.StateNeedsReconciliation, c.state(t))
	require.Equal(t, "running", c.record(t).Status)
	box.state = "stopped"
	require.NoError(t, c.s.closeInterruptedWork(t.Context()))
	require.Equal(t, work.StateFailed, c.state(t))
	require.NotEqual(t, "running", c.record(t).Status)
}

// A container that was started again has lost the file that names the agent's
// process: the run cannot be looked up, with or without tmux there. Its proven
// end then counts once a look finds nothing of it, also for a record an earlier
// server left behind. A start that may still come and open work keep theirs.
func TestInterruptedAssignment_EndsARecordThatCannotBeLookedUp(t *testing.T) {
	for _, answer := range []string{"NOTMUX", "UNKNOWN"} {
		for _, tried := range []bool{false, true} { // a person had tried to stop the agent
			t.Run(answer+map[bool]string{false: "", true: " after an unconfirmed stop"}[tried], func(t *testing.T) {
				c, box := newUnprotectedCut(t)
				box.answer = answer
				pass := func() {
					c.s.recoverOrphanedRuns(t.Context())
					c.s.reconcileRecoveredRuntimes(t.Context())
				}
				pass()
				require.Equal(t, "running", c.record(t).Status, "its work is open")
				box.state = "stopped"
				require.NoError(t, c.s.settleInterruptedAssignments(t.Context()))
				require.Equal(t, work.StateFailed, c.state(t))
				box.state = "running"
				if tried {
					c.run.StopRequest = &orchestrator.RunStopRequest{Origin: "agent_stop", State: "unconfirmed"}
				}
				c.run.StartingExecID = "starting"
				c.saveRecord(t)
				pass()
				require.Equal(t, "running", c.record(t).Status, "its start is not ruled out")
				c.run.StartingExecID = ""
				c.saveRecord(t)
				for _, left := range []string{"LEFT", "UNKNOWN"} {
					box.left = left
					pass()
					require.Equal(t, "running", c.record(t).Status, left)
				}
				box.left, box.err = "", errors.New("runtime unavailable")
				pass()
				require.Equal(t, "running", c.record(t).Status, "nobody can look")
				box.err = nil
				pass()
				require.NotEqual(t, "running", c.record(t).Status)
				require.NoError(t, c.s.flushRecoveredStops(t.Context()))
				require.Equal(t, work.StateFailed, c.state(t), "the work keeps its outcome")
				require.Zero(t, recoveryTerminalCount(t, c.s, c.run.ID), "the dispatcher writes the end")
				require.NoError(t, c.s.orchestrator.VerifyRuntimeIdle(t.Context(), "crew", "runtime"))
			})
		}
	}
}

// The work also ends in a container that runs on, once neither the agent nor a
// command it had started is left, and with it the record of the run.
func TestInterruptedAssignment_EndsWithTheCommandOfItsRun(t *testing.T) {
	for name, stopped := range map[string]bool{"cut off": false, "stopped by a person": true} {
		t.Run(name, func(t *testing.T) {
			c, box := newUnprotectedCut(t)
			want := work.StateFailed
			if stopped {
				mustExec(t, c.s.db, `UPDATE work_attempts SET cancel_requested_at=datetime('now')`)
				mustExec(t, c.s.db, `UPDATE assignments SET cancel_requested_at=datetime('now')`)
				want = work.StateCancelled
			}
			c.s.recoverOrphanedRuns(t.Context())
			for _, held := range []struct {
				state, identity, answer, left string
				err                           error
			}{
				{answer: "PRESENT"},
				{answer: "ABSENT", left: "LEFT"},
				{answer: "ABSENT", left: "UNKNOWN"},
				{answer: "no answer"},
				{err: errors.New("runtime unavailable")},
				{state: "creating", answer: "ABSENT"},
				{state: "stopping", answer: "ABSENT"},
				{identity: "replacement", answer: "ABSENT"},
			} {
				box.state, box.identity, box.answer, box.left, box.err = held.state, held.identity, held.answer, held.left, held.err
				for range 2 {
					c.s.reconcileRecoveredRuntimes(t.Context())
					_ = c.s.settleInterruptedAssignments(t.Context())
				}
				require.Equal(t, work.StateNeedsReconciliation, c.state(t), "%+v", held)
				require.Equal(t, "running", c.record(t).Status, "%+v", held)
			}
			box.state, box.identity, box.answer, box.left, box.err = "", "", "ABSENT", "", nil
			require.NoError(t, c.s.settleInterruptedAssignments(t.Context()))
			require.Equal(t, want, c.state(t))
			c.s.reconcileRecoveredRuntimes(t.Context())
			require.NotEqual(t, "running", c.record(t).Status)
			require.NoError(t, c.s.flushRecoveredStops(t.Context()))
			var attempts int
			require.NoError(t, c.s.db.QueryRow(`SELECT count(*) FROM work_attempts`).Scan(&attempts))
			require.Equal(t, 1, attempts, "nothing is started again")
			c.accept(t, "next")
			_, err := c.store.Claim(t.Context(), work.ClaimOptions{LeaseOwner: "next"})
			require.NoError(t, err, "the agent is free")
		})
	}
}

// A record with output of another version, or without a proven start, is no proof.
func TestInterruptedAssignment_KeepsAnUnclearRecord(t *testing.T) {
	for name, change := range map[string]func(*orchestrator.RunState){
		"other output": func(r *orchestrator.RunState) {
			r.Output = &orchestrator.RunOutputState{Version: 1, Directory: "/runs/x/output"}
		},
		"start not known":  func(r *orchestrator.RunState) { r.StartingExecID = "starting" },
		"no agent to find": func(r *orchestrator.RunState) { r.AgentSlug = "" },
	} {
		t.Run(name, func(t *testing.T) {
			c, box := newUnprotectedCut(t)
			change(&c.run)
			c.saveRecord(t)
			box.answer = "ABSENT"
			_ = c.s.settleInterruptedAssignments(t.Context())
			require.Equal(t, work.StateNeedsReconciliation, c.state(t))
		})
	}
}

// Work that still waits for its outcome keeps the record as it is.
func TestInterruptedAssignment_KeepsTheRecordOfOpenWork(t *testing.T) {
	c, box := newUnprotectedCut(t)
	box.answer = "ABSENT"
	c.s.recoverOrphanedRuns(t.Context())
	c.s.reconcileRecoveredRuntimes(t.Context())
	require.Equal(t, "running", c.record(t).Status)
	require.Equal(t, work.StateNeedsReconciliation, c.state(t))
}
