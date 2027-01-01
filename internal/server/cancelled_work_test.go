package server

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/work"
)

// cancelledWork turns the turn of restartedChatServer into background work whose
// cancel the earlier server had accepted, but not told the run's record.
func cancelledWork(t *testing.T, s *Server, source, kind, by string) {
	t.Helper()
	mustExec(t, s.db, `UPDATE work_items SET source=?, domain_kind=? WHERE id=(SELECT work_id FROM work_attempts WHERE run_id=?)`, source, kind, interruptedRun)
	mustExec(t, s.db, `UPDATE work_attempts SET cancel_requested_at=?, cancel_requested_by=?, cancel_reason='issue stopped' WHERE run_id=?`,
		time.Now().UTC().Format(time.RFC3339Nano), by, interruptedRun)
}

func changeRun(t *testing.T, s *Server, change func(*orchestrator.RunState)) {
	t.Helper()
	run := storedRun(t, s)
	change(&run)
	raw, err := json.Marshal(run)
	if err == nil {
		err = s.state.Set(t.Context(), "agent_runs", interruptedRun, raw)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func storedRun(t *testing.T, s *Server) (run orchestrator.RunState) {
	t.Helper()
	raw, err := s.state.Get(t.Context(), "agent_runs", interruptedRun)
	if err == nil {
		err = json.Unmarshal(raw, &run)
	}
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// boot is what the start of a server does with the runs of the earlier one.
func boot(t *testing.T, s *Server) {
	t.Helper()
	s.recoverOrphanedRuns(t.Context())
	s.resumeRequestedStops(t.Context()).Wait()
	s.reconcileRecoveredRuntimes(t.Context())
	if err := s.flushRecoveredStops(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// The server went away between an accepted cancel and the end of the run. The
// next one used to leave the work, its task and its agent waiting for a person,
// although the agent was gone.
func TestRestartFinishesCancelledWork(t *testing.T) {
	t.Parallel()
	kinds := []struct{ name, source, kind, by string }{
		{"issue", "assignment", "assignment", "assignment"},
		{"schedule", "schedule", "agent_run", "user"},
		{"webhook", "webhook", "agent_run", "user"},
		{"agent stop", "assignment", "assignment", "agent_stop"},
	}
	cases := []struct {
		name   string
		parked bool // the shutdown had put the work aside, else it was killed
		lives  bool
		left   string
		change func(*orchestrator.RunState)
		want   work.State
	}{
		{name: "the agent is gone", parked: true, want: work.StateCancelled},
		{name: "the server was killed", want: work.StateCancelled},
		{name: "the agent lives", parked: true, lives: true, want: work.StateCancelled},
		{name: "the end was seen", change: func(r *orchestrator.RunState) { r.Status = "error" }, want: work.StateCancelled},
		{name: "a command is left", parked: true, left: "LEFT", want: work.StateNeedsReconciliation},
		{name: "nobody can look", parked: true, left: "UNKNOWN", want: work.StateNeedsReconciliation},
	}
	for _, k := range kinds {
		for _, tc := range cases {
			t.Run(k.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				s, store, _ := restartedChatServer(t, "ABSENT", tc.parked)
				cancelledWork(t, s, k.source, k.kind, k.by)
				ctr := s.container.(*recoveredProbeContainer)
				ctr.lives, ctr.left = tc.lives, tc.left
				if tc.change != nil {
					changeRun(t, s, tc.change)
				}
				for start := range 3 {
					boot(t, s)
					var state, reason, runStatus string
					var confirmed bool
					var attempts int
					if err := s.db.QueryRow(`SELECT w.state, w.state_reason, a.run_status, a.runtime_end_confirmed_at IS NOT NULL, (SELECT COUNT(*) FROM work_attempts)
 FROM work_items w JOIN work_attempts a ON a.work_id=w.id WHERE a.run_id=?`, interruptedRun).Scan(&state, &reason, &runStatus, &confirmed, &attempts); err != nil {
						t.Fatal(err)
					}
					settled := tc.want == work.StateCancelled
					if state != string(tc.want) || (runStatus == "CANCELLED") != settled || confirmed != settled || attempts != 1 {
						t.Fatalf("start %d: work %s (%s), run %q, confirmed %v, %d attempts; want %s", start, state, reason, runStatus, confirmed, attempts, tc.want)
					}
					if settled && (reason == work.ReasonAgentStopped) != (k.by == "agent_stop") {
						t.Fatalf("the work says %q", reason)
					}
					ids, err := store.PendingRunProjections(t.Context(), 10)
					if err != nil || (len(ids) == 1) != settled {
						t.Fatalf("runs whose history is due: %v, %v", ids, err)
					}
				}
			})
		}
	}
}

// Without a proof nothing may be settled, and nothing else may be taken over.
func TestRestartLeavesOtherWorkAlone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, *Server)
		probe   string
		asked   bool // the run's record knows of the cancel afterwards
	}{
		{name: "no cancel", prepare: func(t *testing.T, s *Server) {
			mustExec(t, s.db, `UPDATE work_attempts SET cancel_requested_at=NULL, cancel_requested_by=''`)
		}},
		{name: "a later attempt", prepare: func(t *testing.T, s *Server) { mustExec(t, s.db, `UPDATE work_items SET generation=generation+1`) }},
		{name: "a completed run", prepare: func(t *testing.T, s *Server) {
			changeRun(t, s, func(r *orchestrator.RunState) { r.Status = "completed" })
		}},
		{name: "nothing says that it started", prepare: func(t *testing.T, s *Server) {
			mustExec(t, s.db, `UPDATE work_attempts SET runtime_phase='requested'`)
		}},
		{name: "its start is not ruled out", asked: true, prepare: func(t *testing.T, s *Server) {
			mustExec(t, s.db, `UPDATE work_attempts SET runtime_phase='requested'`)
			changeRun(t, s, func(r *orchestrator.RunState) { r.StartingExecID = "starting" })
		}},
		{name: "the runtime does not say", probe: "UNKNOWN", asked: true, prepare: func(*testing.T, *Server) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.probe == "" {
				tc.probe = "ABSENT"
			}
			s, _, _ := restartedChatServer(t, tc.probe, true)
			cancelledWork(t, s, "assignment", "assignment", "assignment")
			tc.prepare(t, s)
			before := storedRun(t, s)
			for range 2 {
				ctx := t.Context()
				s.recoverOrphanedRuns(ctx)
				s.reconcileRecoveredRuntimes(ctx)
				if err := s.flushRecoveredStops(ctx); err != nil {
					t.Fatal(err)
				}
				var state, runStatus string
				if err := s.db.QueryRow(`SELECT w.state, a.run_status FROM work_items w JOIN work_attempts a ON a.work_id=w.id WHERE a.run_id=?`, interruptedRun).Scan(&state, &runStatus); err != nil {
					t.Fatal(err)
				}
				if state != string(work.StateNeedsReconciliation) || runStatus != "" {
					t.Fatalf("work %s, run %q", state, runStatus)
				}
				run := storedRun(t, s)
				if (run.StopRequest != nil) != tc.asked || run.Status != before.Status || run.StartingExecID != before.StartingExecID {
					t.Fatalf("the record is %+v", run)
				}
			}
		})
	}
}

// Cancelled work ends its own run. A routine that run had started goes on, as it
// does without a restart.
func TestAdoptedCancelLeavesRoutinesAlone(t *testing.T) {
	for by, want := range map[string]bool{"assignment": false, "agent_stop": true} {
		s, _, _ := restartedChatServer(t, "ABSENT", true)
		cancelledWork(t, s, "assignment", "assignment", by)
		boot(t, s)
		if got, err := s.orchestrator.StopEndsRoutines(t.Context(), interruptedRun); err != nil || got != want {
			t.Fatalf("cancelled by %s: its routines end: %v %v", by, got, err)
		}
	}
}

var errClosed = errors.New("database not open")

// closingState fails once it is closed, like the real store.
type closingState struct {
	*mockState
	closed chan struct{}
}

func (c *closingState) Close() error { close(c.closed); return nil }

// The dispatcher stops agents while the server goes down, and has to write down
// how they ended. The run records used to be closed under its hands.
func TestShutdownWaitsForAgentWork(t *testing.T) {
	for _, tc := range []struct {
		name  string
		takes time.Duration
		limit time.Duration
		ended bool
	}{
		{"it ends in time", 400 * time.Millisecond, 20 * time.Second, true},
		{"it does not end", 20 * time.Second, 300 * time.Millisecond, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServerWithDeps(t)
			state := &closingState{mockState: newMockState(), closed: make(chan struct{})}
			s.state = state
			wrote, release := make(chan error, 1), make(chan struct{})
			defer close(release)
			s.OwnWorkDispatcher(func() {
				select {
				case <-time.After(tc.takes):
				case <-release:
				}
				select {
				case <-state.closed:
					wrote <- errClosed
				default:
					wrote <- s.db.Ping()
				}
			})
			s.workDispatcher.limit = tc.limit
			begun := time.Now()
			if err := s.Shutdown(); err != nil {
				t.Fatal(err)
			}
			s.StopWorkDispatcher() // the caller of Shutdown asks as well
			if took := time.Since(begun); took > 10*time.Second {
				t.Fatalf("the shutdown took %s", took)
			}
			select {
			case err := <-wrote:
				if !tc.ended || err != nil {
					t.Fatalf("the dispatcher wrote after the end: %v", err)
				}
			default:
				if tc.ended {
					t.Fatal("the server left before its agent work had ended")
				}
			}
		})
	}
}
