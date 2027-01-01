package server

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/work"
)

// lateStartContainer rules a late start out only once it is told to.
type lateStartContainer struct {
	*recoveredProbeContainer
	rulesOut bool
}

func (c *lateStartContainer) SettleExec(_ context.Context, containerID, execID string) error {
	if containerID != "runtime" || execID != "agent-exec" || c.lives || !c.rulesOut {
		return errors.New("it may still start")
	}
	return nil
}

// The server ended after it had asked for the start of an agent and before it
// had the answer. An empty container proves nothing then: the agent may appear
// after the next server has started, and the one after that.
func TestRestartWithAnUnknownStart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                         string
		background, stopped, appears bool
		containerGone                bool
		want                         work.State
	}{
		{name: "chat", want: work.StateCancelled},
		{name: "chat, stopped", stopped: true, want: work.StateCancelled},
		{name: "chat, stopped, the agent appears", stopped: true, appears: true, want: work.StateCancelled},
		{name: "chat, the container is gone", containerGone: true, want: work.StateCancelled},
		{name: "background", background: true, want: work.StateNeedsReconciliation},
		{name: "background, stopped", background: true, stopped: true, want: work.StateCancelled},
		{name: "background, stopped, the agent appears", background: true, stopped: true, appears: true, want: work.StateCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, store, _ := restartedChatServer(t, "ABSENT", true)
			ctr := &lateStartContainer{recoveredProbeContainer: s.container.(*recoveredProbeContainer)}
			if tc.background {
				mustExec(t, s.db, `UPDATE work_items SET source='schedule', domain_kind='scheduled_run' WHERE id=(SELECT work_id FROM work_attempts WHERE run_id=?)`, interruptedRun)
			}
			if tc.stopped {
				setStopRequest(t, s, orchestrator.RunStopRequest{Origin: orchestrator.ChatStopOrigin, At: time.Now()})
			}
			record := func() (run orchestrator.RunState) {
				t.Helper()
				raw, err := s.state.Get(t.Context(), "agent_runs", interruptedRun)
				if err != nil || json.Unmarshal(raw, &run) != nil {
					t.Fatalf("read the record: %v", err)
				}
				return run
			}
			run := record()
			run.StartingExecID = "agent-exec"
			raw, err := json.Marshal(run)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.state.Set(t.Context(), "agent_runs", interruptedRun, raw); err != nil {
				t.Fatal(err)
			}
			state := func() (state string) {
				t.Helper()
				if err := s.db.QueryRow(`SELECT w.state FROM work_items w JOIN work_attempts a ON a.work_id=w.id WHERE a.run_id=?`, interruptedRun).Scan(&state); err != nil {
					t.Fatal(err)
				}
				return state
			}
			boot := func() {
				t.Helper()
				s.container, s.recoveredRuntimes = ctr, nil
				s.orchestrator = orchestrator.New(ctr, s.state, s.logger)
				s.recoverOrphanedRuns(t.Context())
				ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
				defer cancel()
				s.resumeRequestedStops(ctx).Wait()
			}
			if tc.containerGone {
				ctr.state = "stopped"
				boot()
			} else {
				for i := range 3 {
					boot()
					s.reconcileRecoveredRuntimes(t.Context())
					if err := s.flushRecoveredStops(t.Context()); err != nil {
						t.Fatal(err)
					}
					if run := record(); run.Status != "running" || run.StopUnderWay() != tc.stopped {
						t.Fatalf("restart %d: the run is %s, its stop %+v", i+1, run.Status, run.StopRequest)
					}
					if n := recoveryTerminalCount(t, s, interruptedRun); n != 0 || state() != string(work.StateNeedsReconciliation) {
						t.Fatalf("restart %d told an end nobody has seen: %d, %s", i+1, n, state())
					}
					if !tc.background && nextChatTurn(store, t) == nil {
						t.Fatalf("restart %d let a second agent in", i+1)
					}
				}
				if ctr.lives = tc.appears; tc.appears {
					s.reconcileRecoveredRuntimes(t.Context())
					if ctr.lives {
						t.Fatal("the agent appeared after its stop and works on")
					}
				}
				ctr.rulesOut = true
				for range 2 {
					s.reconcileRecoveredRuntimes(t.Context())
				}
			}
			if err := s.flushRecoveredStops(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := state(); got != string(tc.want) {
				t.Fatalf("with the proof the work is %s, want %s; record %+v", got, tc.want, record())
			}
			if tc.want == work.StateCancelled && record().Status != "cancelled" {
				t.Fatalf("the run is %s", record().Status)
			}
			if !tc.background {
				if err := nextChatTurn(store, t); err != nil {
					t.Fatalf("the next message is refused: %v", err)
				}
			}
		})
	}
}
