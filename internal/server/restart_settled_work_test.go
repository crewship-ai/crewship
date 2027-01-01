package server

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/work"
)

// A person settles the work of an agent whose start is unknown. The run has no
// other owner then, so the proof that its process is gone has to end it too.
func TestSettledWorkEndsItsRunOnceTheProcessIsGone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                       string
		background, open, busy     bool
		containerGone, releasedOld bool
	}{
		{name: "chat"},
		{name: "chat, container gone", containerGone: true},
		{name: "chat, the agent has another run", busy: true},
		{name: "background", background: true},
		{name: "background, container gone", background: true, containerGone: true},
		{name: "background, the agent has another run", background: true, busy: true},
		{name: "background, released by an earlier server", background: true, releasedOld: true},
		{name: "background, nobody settled it", background: true, open: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, store, _ := restartedChatServer(t, "ABSENT", true)
			ctr := &lateStartContainer{recoveredProbeContainer: s.container.(*recoveredProbeContainer)}
			if tc.background {
				mustExec(t, s.db, `UPDATE work_items SET source='schedule', domain_kind='scheduled_run' WHERE id=(SELECT work_id FROM work_attempts WHERE run_id=?)`, interruptedRun)
			}
			changeRun(t, s, func(r *orchestrator.RunState) { r.StartingExecID = "agent-exec" })
			query := func(q string, args ...any) (value string) {
				t.Helper()
				if err := s.db.QueryRow(q, args...).Scan(&value); err != nil {
					t.Fatal(err)
				}
				return value
			}
			want := string(work.StateNeedsReconciliation)
			if !tc.open {
				want = string(work.StateFailed)
				var id string
				var generation int64
				if err := s.db.QueryRow(`SELECT id, generation FROM work_items`).Scan(&id, &generation); err != nil {
					t.Fatal(err)
				}
				if err := store.Resolve(t.Context(), id, generation, work.StateFailed, "user", "checked"); err != nil {
					t.Fatal(err)
				}
			}
			boot := func() {
				t.Helper()
				s.container, s.recoveredRuntimes = ctr, nil
				s.orchestrator = orchestrator.New(ctr, s.state, s.logger)
				s.recoverOrphanedRuns(t.Context())
			}
			pass := func() {
				t.Helper()
				s.reconcileRecoveredRuntimes(t.Context())
				if err := s.flushRecoveredStops(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			check := func(when string, ends int, status string) {
				t.Helper()
				if n := recoveryTerminalCount(t, s, interruptedRun); n != ends {
					t.Fatalf("%s: the run has %d ends, want %d", when, n, ends)
				}
				if got := query(`SELECT status FROM agents WHERE id='agent'`); got != status {
					t.Fatalf("%s: the agent is %s, want %s", when, got, status)
				}
				if got := query(`SELECT w.state FROM work_items w JOIN work_attempts a ON a.work_id=w.id WHERE a.run_id=?`, interruptedRun); got != want {
					t.Fatalf("%s: the work became %s, want %s", when, got, want)
				}
			}
			boot()
			pass()
			check("without a proof", 0, "RUNNING")

			if tc.releasedOld {
				ctr.answer = "UNKNOWN"
				changeRun(t, s, func(r *orchestrator.RunState) { r.StartRuledOut, r.StartReleased = true, true })
			} else if tc.containerGone {
				ctr.state = "stopped"
			} else {
				ctr.rulesOut = true
			}
			if tc.busy {
				raw, err := json.Marshal(orchestrator.RunState{ID: "msg_next", WorkspaceID: "ws", AgentID: "agent", AgentSlug: "agent", ContainerID: "runtime", Status: "running", StartedAt: time.Now()})
				if err != nil {
					t.Fatal(err)
				}
				if err := s.state.Set(t.Context(), "agent_runs", "msg_next", raw); err != nil {
					t.Fatal(err)
				}
			}
			pass()
			pass()
			ends, status := 1, "IDLE"
			if tc.open {
				ends = 0
			}
			if tc.open || tc.busy {
				status = "RUNNING"
			}
			check("with the proof", ends, status)
			if tc.open {
				return
			}
			if got := query(`SELECT entry_type || ' ' || json_extract(payload,'$.error_message') FROM journal_entries WHERE id=?`, "recovered-stop:"+interruptedRun); got != "run.failed The agent's process is confirmed gone, but the result of this run is not known. Its work was already settled." {
				t.Fatalf("the end reads %q", got)
			}
			if !tc.background {
				if err := nextChatTurn(store, t); err != nil {
					t.Fatalf("the next message is refused: %v", err)
				}
			}
			if !tc.busy {
				boot()
				pass()
				check("after a further restart", 1, "IDLE")
			}
		})
	}
}
