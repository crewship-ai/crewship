package server

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatrunstate"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/work"
)

func setStopRequest(t *testing.T, s *Server, request orchestrator.RunStopRequest) {
	t.Helper()
	raw, err := s.state.Get(t.Context(), "agent_runs", interruptedRun)
	var run orchestrator.RunState
	if err != nil || json.Unmarshal(raw, &run) != nil {
		t.Fatal(err)
	}
	run.StopRequest = &request
	if raw, err = json.Marshal(run); err != nil {
		t.Fatal(err)
	}
	if err := s.state.Set(t.Context(), "agent_runs", interruptedRun, raw); err != nil {
		t.Fatal(err)
	}
}

// The server restarts between a person's stop and its confirmation. The chat
// must not blame the restart, nor ask for a message whose work may be half done.
func TestRestartDuringAStopKeepsTheStop(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		request      orchestrator.RunStopRequest
		lives        bool // at boot, until a signal reaches it
		left         string
		says         string
		status       chatrunstate.Status
		commandsLeft bool
	}{
		{"gone at boot", orchestrator.RunStopRequest{Origin: orchestrator.ChatStopOrigin, Ending: true}, false, "LEFT", "may still finish, with its effects", chatrunstate.Stopped, true},
		{"gone at boot, nobody can look", orchestrator.RunStopRequest{Origin: orchestrator.ChatStopOrigin}, false, "UNKNOWN", "may still finish, with its effects", chatrunstate.Stopped, true},
		{"gone at boot with all it started", orchestrator.RunStopRequest{Origin: orchestrator.ChatStopOrigin, Ending: true}, false, "NOTHING", "", chatrunstate.Stopped, false},
		{"the signal had not reached it", orchestrator.RunStopRequest{Origin: orchestrator.ChatStopOrigin}, true, "NOTHING", "", chatrunstate.Stopped, false},
		{"stopped from the agent's page", orchestrator.RunStopRequest{Origin: "agent_stop"}, false, "LEFT", "may still finish, with its effects", chatrunstate.Stopped, true},
		{"that stop had failed", orchestrator.RunStopRequest{Origin: orchestrator.ChatStopOrigin, State: orchestrator.StopStateRefused}, false, "NOTHING", unknownResultChatMessage, chatrunstate.Interrupted, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, store, _ := restartedChatServer(t, "ABSENT", true)
			ctr := s.container.(*recoveredProbeContainer)
			ctr.lives, ctr.left = tc.lives, tc.left
			tc.request.At = time.Now()
			setStopRequest(t, s, tc.request)
			if tc.lives {
				state := s.deriveChatRunState(t.Context(), "chat", false, nil, 1)
				if state.Status != chatrunstate.Running || state.StopState != chatrunstate.StopUnconfirmed {
					t.Fatalf("before the end the page is told %+v", state)
				}
			}
			s.recoverOrphanedRuns(t.Context())
			s.resumeRequestedStops(t.Context()).Wait()

			msgs, err := s.convStore.Read(t.Context(), "chat", 0, 0)
			if err != nil || len(msgs) != 1 || !strings.Contains(msgs[0].Content, tc.says) ||
				strings.Contains(msgs[0].Content, "restart") || strings.Contains(msgs[0].Content, "retry") {
				t.Fatalf("the chat says %+v, %v; want %q", msgs, err, tc.says)
			}
			if tc.says == "" && !isStoppedMark(msgs[0]) {
				t.Fatalf("the chat shows %+v, want the bare mark of a stop", msgs[0])
			}
			state := s.deriveChatRunState(t.Context(), "chat", false, msgs, 1)
			if state.Status != tc.status || (state.StopState == chatrunstate.StopCommandMayFinish) != tc.commandsLeft {
				t.Fatalf("the page is told %+v", state)
			}
			if n := recoveryTerminalCount(t, s, interruptedRun); n != 1 {
				t.Fatalf("%d terminal entries", n)
			}
			attempt, _, err := store.HostChatAttempt(t.Context(), interruptedRun)
			want := work.StateCancelled
			if tc.request.State == orchestrator.StopStateRefused {
				want = work.StateFailed // it ended by itself, as its history says
			}
			if err != nil || attempt.State != want {
				t.Fatalf("turn %s, %v", attempt.State, err)
			}
			if err := nextChatTurn(store, t); err != nil {
				t.Fatalf("the next message is refused: %v", err)
			}
		})
	}
}

// isStoppedMark: what a server that was not restarted saves for a stopped reply.
func isStoppedMark(m conversation.Message) bool {
	return m.Role == conversation.RoleAssistant && m.Content == "" && m.RunID == interruptedRun && isInterrupted(m.Metadata)
}

// The server died after it had recorded the run as cancelled and before it
// closed the chat, the work and the history.
func TestRestartFinishesACancelledRun(t *testing.T) {
	t.Parallel()
	for _, marked := range []bool{false, true} {
		t.Run(map[bool]string{false: "nothing saved", true: "mark saved"}[marked], func(t *testing.T) {
			t.Parallel()
			s, store, _ := restartedChatServer(t, "ABSENT", false)
			setStopRequest(t, s, orchestrator.RunStopRequest{Origin: orchestrator.ChatStopOrigin, At: time.Now(), Ending: true})
			setRunStatus(t, s, "cancelled")
			if marked {
				if err := s.convStore.Append(t.Context(), "chat", conversation.Message{ID: "old", RunID: interruptedRun, Role: conversation.RoleAssistant,
					Metadata: map[string]any{"interrupted": true}}); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 { // a second boot changes nothing
				s.recoverOrphanedRuns(t.Context())
				s.resumeRequestedStops(t.Context()).Wait()
				attempt, _, err := store.HostChatAttempt(t.Context(), interruptedRun)
				if err != nil || attempt.State != work.StateCancelled {
					t.Fatalf("turn %s, %v", attempt.State, err)
				}
				if n := recoveryTerminalCount(t, s, interruptedRun); n != 1 {
					t.Fatalf("%d terminal entries", n)
				}
				msgs, err := s.convStore.Read(t.Context(), "chat", 0, 0)
				if err != nil || len(msgs) != 1 || !isStoppedMark(msgs[0]) {
					t.Fatalf("the chat shows %+v, %v", msgs, err)
				}
				if state := s.deriveChatRunState(t.Context(), "chat", false, msgs, 1); state.Status != chatrunstate.Stopped || state.StopState != "" {
					t.Fatalf("the page is told %+v", state)
				}
			}
			var agent string
			if err := s.db.QueryRow(`SELECT status FROM agents WHERE id='agent'`).Scan(&agent); err != nil || agent != "IDLE" {
				t.Fatalf("agent %s, %v", agent, err)
			}
			if err := nextChatTurn(store, t); err != nil {
				t.Fatalf("the next message is refused: %v", err)
			}
		})
	}
}

// A run of a schedule, a webhook or a task has no chat. Its work is cancelled
// only with proof that nothing of the run is left; otherwise a person decides.
func TestRestartSettlesStoppedBackgroundWork(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, status, left string
		lives              bool
		want               work.State
	}{
		{"it lived until the stop was repeated", "running", "NOTHING", true, work.StateCancelled},
		{"its end was recorded already", "cancelled", "NOTHING", false, work.StateCancelled},
		{"a command is left", "running", "LEFT", true, work.StateNeedsReconciliation},
		{"nobody can look", "cancelled", "UNKNOWN", false, work.StateNeedsReconciliation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, store, _ := restartedChatServer(t, "ABSENT", true)
			ctr := s.container.(*recoveredProbeContainer)
			ctr.lives, ctr.left = tc.lives, tc.left
			mustExec(t, s.db, `UPDATE work_items SET source='schedule', domain_kind='scheduled_run' WHERE id=(SELECT work_id FROM work_attempts WHERE run_id=?)`, interruptedRun)
			setStopRequest(t, s, orchestrator.RunStopRequest{Origin: "agent_stop", At: time.Now(), Ending: !tc.lives})
			setRunStatus(t, s, tc.status)
			for range 2 {
				s.recoverOrphanedRuns(t.Context())
				s.resumeRequestedStops(t.Context()).Wait()
				if err := s.flushRecoveredStops(t.Context()); err != nil {
					t.Fatal(err)
				}
				var state, runStatus string
				var asked, confirmed bool
				if err := s.db.QueryRow(`SELECT w.state, a.run_status, a.cancel_requested_at IS NOT NULL, a.runtime_end_confirmed_at IS NOT NULL
 FROM work_items w JOIN work_attempts a ON a.work_id=w.id WHERE a.run_id=?`, interruptedRun).Scan(&state, &runStatus, &asked, &confirmed); err != nil {
					t.Fatal(err)
				}
				settled := tc.want == work.StateCancelled
				if state != string(tc.want) || (runStatus == "CANCELLED") != settled || asked != settled || confirmed != settled {
					t.Fatalf("work %s, run %q, asked %v, confirmed %v; want %s", state, runStatus, asked, confirmed, tc.want)
				}
				ids, err := store.PendingRunProjections(t.Context(), 10)
				if err != nil || (len(ids) == 1) != settled {
					t.Fatalf("runs whose history is due: %v, %v", ids, err)
				}
			}
		})
	}
}

func setRunStatus(t *testing.T, s *Server, status string) {
	t.Helper()
	raw, err := s.state.Get(t.Context(), "agent_runs", interruptedRun)
	var run orchestrator.RunState
	if err != nil || json.Unmarshal(raw, &run) != nil {
		t.Fatal(err)
	}
	run.Status = status
	if raw, err = json.Marshal(run); err != nil {
		t.Fatal(err)
	}
	if err := s.state.Set(t.Context(), "agent_runs", interruptedRun, raw); err != nil {
		t.Fatal(err)
	}
}

// The server may leave only after a cancelled routine has ended its script.
func TestShutdownWaitsForCancelledRoutines(t *testing.T) {
	s := newTestServerWithDeps(t)
	runs := pipeline.NewRunRegistry()
	s.APIRouter().PipelinesHandler.SetRunRegistry(runs)
	server, stop := context.WithCancel(context.Background())
	s.runCancel = stop
	ctx, release, err := runs.Acquire(server, pipeline.AcquireOpts{RunID: "routine", WorkspaceID: "ws"})
	if err != nil {
		t.Fatal(err)
	}
	var killed atomic.Bool
	go func() {
		defer release()
		<-ctx.Done()
		time.Sleep(300 * time.Millisecond) // the step kills its script
		killed.Store(true)
	}()
	if err := s.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if !killed.Load() {
		t.Fatal("the server left before the routine had ended its script")
	}
}
