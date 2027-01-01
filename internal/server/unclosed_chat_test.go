package server

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/chatrunstate"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

// crewLookupContainer also answers which container a crew has.
type crewLookupContainer struct {
	*recoveredProbeContainer
	found string
}

func (c *crewLookupContainer) FindCrewContainer(context.Context, string, string) (string, bool, error) {
	return c.found, c.found != "", nil
}

// slotHandler is a chat handler that may still hold the chat's run slot.
type slotHandler struct{ busy bool }

func (h *slotHandler) HandleChatMessage(context.Context, string, string, string, func(ws.ChatEvent), ...ws.ChatMessageOption) error {
	return nil
}
func (h *slotHandler) ChatTurnActive(string) bool { return h.busy }

// unclosedChat is a running server whose turn was parked with the given record.
// A nil edit leaves no record at all.
func unclosedChat(t *testing.T, phase string, edit func(*orchestrator.RunState)) (*Server, *work.Store, *crewLookupContainer) {
	t.Helper()
	s, store, _ := restartedChatServer(t, "ABSENT", true)
	now := time.Now().UTC().Format(time.RFC3339)
	mustExec(t, s.db, `INSERT INTO crews (id,workspace_id,name,slug,created_at,updated_at) VALUES ('crew','ws','Crew','crew',?,?)`, now, now)
	mustExec(t, s.db, `UPDATE agents SET crew_id='crew' WHERE id='agent'`)
	mustExec(t, s.db, `UPDATE work_items SET crew_id='crew'`)
	mustExec(t, s.db, `UPDATE work_attempts SET runtime_phase=? WHERE run_id=?`, phase, interruptedRun)
	container := &crewLookupContainer{recoveredProbeContainer: s.container.(*recoveredProbeContainer), found: "runtime"}
	s.container = container
	if edit == nil {
		delete(s.state.(*mockState).data["agent_runs"], interruptedRun) // its Delete does nothing
		return s, store, container
	}
	setRunRecord(t, s, func(r *orchestrator.RunState) { r.CrewID = "crew"; edit(r) })
	return s, store, container
}

func setRunRecord(t *testing.T, s *Server, edit func(*orchestrator.RunState)) {
	t.Helper()
	raw, err := s.state.Get(t.Context(), "agent_runs", interruptedRun)
	require.NoError(t, err)
	var run orchestrator.RunState
	require.NoError(t, json.Unmarshal(raw, &run))
	edit(&run)
	raw, err = json.Marshal(run)
	require.NoError(t, err)
	require.NoError(t, s.state.Set(t.Context(), "agent_runs", interruptedRun, raw))
}

// recoveryPass is what the running server does every 30 seconds.
func recoveryPass(t *testing.T, s *Server) {
	t.Helper()
	require.NoError(t, s.closeUnclosedTurns(t.Context()))
	s.reconcileRecoveredRuntimes(t.Context())
	require.NoError(t, s.flushRecoveredStops(t.Context()))
}

func chatTexts(t *testing.T, s *Server) (texts []string) {
	t.Helper()
	msgs, err := s.convStore.Read(t.Context(), "chat", 0, 0)
	require.NoError(t, err)
	for _, m := range msgs {
		texts = append(texts, m.Content)
	}
	return texts
}

var wholeReply = conversation.Message{ID: "reply", RunID: interruptedRun, Role: conversation.RoleAssistant, Content: "done"}

// Every state the record of an open turn can be in has somebody who frees the
// chat. A record that proves the end of the agent frees it at once. Any other
// waits for the container, or for a Stop that proves that end.
func TestEveryUnclosedChatTurnIsFreed(t *testing.T) {
	status := func(status, exec string) func(*orchestrator.RunState) {
		return func(r *orchestrator.RunState) { r.Status, r.ExecID = status, exec }
	}
	for _, tc := range []struct {
		name, phase string
		edit        func(*orchestrator.RunState)
		corrupt     string
		reply       bool
		atOnce      bool
		status      string
		stopped     bool
	}{
		{name: "completed with reply", phase: "confirmed", edit: status("completed", "exec"), reply: true, atOnce: true, status: "COMPLETED"},
		{name: "completed without reply", phase: "confirmed", edit: status("completed", "exec"), atOnce: true, status: "CANCELLED"},
		{name: "cancelled", phase: "confirmed", edit: func(r *orchestrator.RunState) {
			r.Status, r.ExecID = "cancelled", "exec"
			r.StopRequest = &orchestrator.RunStopRequest{Origin: orchestrator.ChatStopOrigin}
		}, atOnce: true, status: "CANCELLED", stopped: true},
		{name: "cancelled, request not stored", phase: "confirmed", edit: status("cancelled", "exec"), atOnce: true, status: "CANCELLED", stopped: true},
		{name: "error", phase: "confirmed", edit: status("error", "exec"), status: "CANCELLED"},
		{name: "error without exec id", phase: "requested", edit: status("error", ""), status: "CANCELLED"},
		{name: "error, start not confirmed", phase: "requested", edit: status("error", "exec"), status: "CANCELLED"},
		{name: "running, lost by this server", phase: "confirmed", edit: status("running", "exec"), status: "CANCELLED"},
		{name: "running without container", phase: "confirmed", edit: func(r *orchestrator.RunState) { r.ContainerID = "" }, status: "CANCELLED"},
		{name: "running without agent slug", phase: "confirmed", edit: func(r *orchestrator.RunState) { r.AgentSlug = "" }, status: "CANCELLED"},
		{name: "no record", phase: "confirmed", status: "CANCELLED"},
		{name: "unreadable record", phase: "confirmed", corrupt: `{"id":7,"agent_id":"agent"`, status: "CANCELLED"},
	} {
		start := func(t *testing.T) (*Server, *work.Store, *crewLookupContainer) {
			s, store, container := unclosedChat(t, tc.phase, tc.edit)
			if tc.corrupt != "" {
				require.NoError(t, s.state.Set(t.Context(), "agent_runs", interruptedRun, []byte(tc.corrupt)))
			}
			if tc.reply {
				appendTurn(t, s, wholeReply)
			}
			require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
			return s, store, container
		}
		closed := func(t *testing.T, s *Server, store *work.Store) {
			p, _, err := store.RunProjection(t.Context(), interruptedRun)
			require.NoError(t, err)
			require.True(t, p.Ready)
			require.Equal(t, tc.status, p.Status)
			texts := chatTexts(t, s)
			if tc.reply || tc.stopped {
				require.NotContains(t, texts, unknownResultChatMessage)
			} else {
				require.Contains(t, texts, unknownResultChatMessage)
			}
			recoveryPass(t, s)
			require.Equal(t, texts, chatTexts(t, s), "a second pass adds nothing")
			if tc.status == "CANCELLED" {
				require.Equal(t, 1, recoveryTerminalCount(t, s, interruptedRun))
			}
			require.NotEqual(t, chatrunstate.Running, chatStateOf(t, s, false).Status)
			require.NoError(t, nextChatTurn(store, t))
		}
		t.Run(tc.name+"/recovery", func(t *testing.T) {
			s, store, container := start(t)
			recoveryPass(t, s)
			if !tc.atOnce {
				require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork, "the container still runs")
				container.state = "stopped"
				recoveryPass(t, s)
			}
			closed(t, s, store)
		})
		t.Run(tc.name+"/restart", func(t *testing.T) {
			s, store, container := start(t)
			container.state = "stopped"
			s.recoverOrphanedRuns(t.Context())
			recoveryPass(t, s)
			require.NoError(t, nextChatTurn(store, t))
		})
		t.Run(tc.name+"/Stop", func(t *testing.T) {
			s, store, _ := start(t)
			stopped, reason := s.stopDetachedChat(t.Context(), "user", "chat")
			require.Equal(t, tc.stopped, stopped)
			if !tc.stopped {
				require.Equal(t, ws.CancelReasonEnded, reason)
			}
			closed(t, s, store)
		})
		if !tc.atOnce {
			t.Run(tc.name+"/Stop without proof", func(t *testing.T) {
				s, store, container := start(t)
				container.err = errors.New("unavailable")
				stopped, reason := s.stopDetachedChat(t.Context(), "user", "chat")
				require.False(t, stopped)
				require.Equal(t, ws.CancelReasonUnconfirmed, reason)
				require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
			})
		}
	}
}

// The container of a crew that has none any more took the agent with it.
func TestUnrecordedTurnOfARemovedContainerIsFreed(t *testing.T) {
	s, store, container := unclosedChat(t, "confirmed", nil)
	container.found, container.state = "", "stopped"
	recoveryPass(t, s)
	require.NoError(t, nextChatTurn(store, t))
}

// The reply of a finished run is saved, and its turn closed, after the run has
// ended, and by then the lease may have expired. Nobody may close the turn in
// between: only the chat's run slot says that somebody still does.
func TestTurnThatIsBeingFinishedIsLeftAlone(t *testing.T) {
	s, store, _ := unclosedChat(t, "confirmed", func(r *orchestrator.RunState) { r.Status, r.ExecID = "completed", "exec" })
	slot := &slotHandler{busy: true}
	s.SetChatHandler(slot)
	recoveryPass(t, s)
	stopped, reason := s.stopDetachedChat(t.Context(), "user", "chat")
	require.False(t, stopped)
	require.Equal(t, ws.CancelReasonUnconfirmed, reason)
	require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
	require.Empty(t, chatTexts(t, s))
	appendTurn(t, s, wholeReply)
	slot.busy = false
	recoveryPass(t, s)
	require.Equal(t, []string{"done"}, chatTexts(t, s))
	require.NoError(t, nextChatTurn(store, t))
}

// A turn that is not over may be one this process is about to finish.
func TestRunningTurnIsNotClosedWithoutARestart(t *testing.T) {
	s, store, _ := restartedChatServer(t, "ABSENT", false)
	setRunRecord(t, s, func(r *orchestrator.RunState) { r.Status, r.ExecID = "completed", "exec" })
	recoveryPass(t, s)
	require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
	require.NoError(t, s.inheritOpenChats(t.Context()))
	recoveryPass(t, s)
	require.NoError(t, nextChatTurn(store, t))
}

// The outcome the finished run reports and the one recovery records can come in
// either order. The first one stays.
func TestLateOutcomeChangesNothing(t *testing.T) {
	exit := 0
	late := work.HostChatResult{Status: "COMPLETED", ObservedExit: &exit}
	for _, reply := range []bool{true, false} {
		for _, recoveryFirst := range []bool{true, false} {
			t.Run(map[bool]string{true: "reply", false: "no reply"}[reply]+"/"+map[bool]string{true: "recovery first", false: "outcome first"}[recoveryFirst], func(t *testing.T) {
				s, store, _ := restartedChatServer(t, "ABSENT", false)
				setRunRecord(t, s, func(r *orchestrator.RunState) { r.Status, r.ExecID = "completed", "exec" })
				require.NoError(t, s.inheritOpenChats(t.Context()))
				if reply {
					appendTurn(t, s, wholeReply)
				}
				want := "COMPLETED"
				if recoveryFirst {
					recoveryPass(t, s)
					if !reply {
						want = "CANCELLED"
					}
					require.NoError(t, store.FinishHostChat(t.Context(), interruptedRun, late))
				} else {
					require.NoError(t, store.FinishHostChat(t.Context(), interruptedRun, late))
				}
				texts := chatTexts(t, s)
				recoveryPass(t, s)
				require.Equal(t, texts, chatTexts(t, s))
				p, _, err := store.RunProjection(t.Context(), interruptedRun)
				require.NoError(t, err)
				require.Equal(t, want, p.Status)
				require.NoError(t, nextChatTurn(store, t))
			})
		}
	}
}

// A protected run keeps its output in a capture. Only that settles its turn,
// with its own time and result, also when the reply is saved already.
func TestCapturedRunIsLeftToItsCapture(t *testing.T) {
	for _, status := range []string{"completed", "cancelled", "error", "running"} {
		t.Run(status, func(t *testing.T) {
			s, store, _ := unclosedChat(t, "confirmed", func(r *orchestrator.RunState) {
				r.Status, r.ExecID = status, "exec"
				r.Output = &orchestrator.RunOutputState{Version: 2, Directory: "/runs/output"}
			})
			appendTurn(t, s, wholeReply)
			before, err := s.state.Get(t.Context(), "agent_runs", interruptedRun)
			require.NoError(t, err)
			require.NoError(t, s.closeUnclosedTurns(t.Context()))
			require.Equal(t, turnStillOpen, s.endUnclosedTurn(t.Context(), interruptedRun))
			after, err := s.state.Get(t.Context(), "agent_runs", interruptedRun)
			require.NoError(t, err)
			require.JSONEq(t, string(before), string(after))
			require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
			require.Equal(t, []string{"done"}, chatTexts(t, s))
		})
	}
}
