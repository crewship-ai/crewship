package server

import (
	"context"
	"encoding/json"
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

// Work that still waits for its outcome keeps the record as it is.
func TestInterruptedAssignment_KeepsTheRecordOfOpenWork(t *testing.T) {
	c, box := newUnprotectedCut(t)
	box.answer = "ABSENT"
	c.s.recoverOrphanedRuns(t.Context())
	c.s.reconcileRecoveredRuntimes(t.Context())
	require.Equal(t, "running", c.record(t).Status)
	require.Equal(t, work.StateNeedsReconciliation, c.state(t))
}
