package server

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/chatrunstate"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/work"
)

func chatStateOf(t *testing.T, s *Server, active bool) chatrunstate.State {
	t.Helper()
	raw, err := s.ChatRunState(t.Context(), "chat", active)
	require.NoError(t, err)
	return raw.(chatRunStateFrame).State
}

func appendTurn(t *testing.T, s *Server, m conversation.Message) {
	t.Helper()
	m.Timestamp = time.Now().UTC()
	require.NoError(t, s.convStore.Append(t.Context(), "chat", m))
}

// A server that died leaves its turn open until the lease expires. The chat
// refuses new messages all that time, so it may not read as finished, whatever
// the transcript ends with.
func TestChatStateNamesOpenTurnBeforeItIsParked(t *testing.T) {
	t.Parallel()
	reply := conversation.Message{ID: "reply", RunID: interruptedRun, Role: conversation.RoleAssistant, Content: "done"}
	asked := conversation.Message{ID: "asked-in-the-gap", Role: conversation.RoleUser, Content: "And?", AuthorUserID: "user"}
	note := conversation.Message{ID: "notrun-asked-in-the-gap", Role: conversation.RoleSystem, Content: "This message did not run."}
	for name, tail := range map[string][]conversation.Message{
		"reply saved":                     {reply},
		"message refused in the gap":      {asked, note},
		"reply saved and message refused": {reply, asked, note},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, store, _ := restartedChatServer(t, "PRESENT", false)
			s.recoverOrphanedRuns(t.Context())
			for _, m := range tail {
				appendTurn(t, s, m)
			}
			require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
			st := chatStateOf(t, s, false)
			require.Equal(t, chatrunstate.Running, st.Status)
			require.Equal(t, interruptedRun, st.RunID)
			require.Empty(t, st.HeldReason, "the turn is not parked yet")
		})
	}
}

// The normal end closes the turn before the stream ends. From then on nothing
// may show the run as going, and the next run has an id of its own.
func TestChatStateAfterNormalEndNamesNoRunningRun(t *testing.T) {
	s, store, _ := restartedChatServer(t, "ABSENT", false)
	appendTurn(t, s, conversation.Message{ID: "reply", RunID: interruptedRun, Role: conversation.RoleAssistant, Content: "done"})
	exit := 0
	require.NoError(t, store.FinishHostChat(t.Context(), interruptedRun, work.HostChatResult{Status: "COMPLETED", ObservedExit: &exit}))
	require.Equal(t, chatrunstate.Completed, chatStateOf(t, s, false).Status)
	require.NoError(t, nextChatTurn(store, t))
	st := chatStateOf(t, s, false)
	require.Equal(t, chatrunstate.Running, st.Status)
	require.Equal(t, "msg_next_turn", st.RunID)
}

// The ledger closes a turn before the journal has its end. A run that begins in
// between may not get the id of the one that has just ended.
func TestBeginningRunDoesNotGetTheIDOfTheClosedOne(t *testing.T) {
	s, store, _ := restartedChatServer(t, "ABSENT", false)
	appendTurn(t, s, conversation.Message{ID: "reply", RunID: interruptedRun, Role: conversation.RoleAssistant, Content: "done"})
	exit := 0
	require.NoError(t, store.FinishHostChat(t.Context(), interruptedRun, work.HostChatResult{Status: "COMPLETED", ObservedExit: &exit}))
	require.Empty(t, chatStateOf(t, s, true).RunID)
	require.NoError(t, nextChatTurn(store, t))
	require.Equal(t, "msg_next_turn", chatStateOf(t, s, true).RunID)
}

// A page that was open when the lease expired hears that the turn is parked,
// once, without asking.
func TestOpenPageLearnsThatTheTurnWasParked(t *testing.T) {
	s, store, _ := restartedChatServer(t, "PRESENT", false)
	page := s.wsHub.AddObserver("session:chat", "user", 8)
	defer s.wsHub.RemoveObserver("session:chat", page)
	heard := func(wait time.Duration) []chatrunstate.State {
		var states []chatrunstate.State
		for end := time.After(wait); ; {
			select {
			case raw := <-page.Frames():
				var frame struct {
					Type    string             `json:"type"`
					Payload chatrunstate.State `json:"payload"`
				}
				require.NoError(t, json.Unmarshal(raw, &frame))
				if frame.Type == "run_state" {
					states = append(states, frame.Payload)
				}
			case <-end:
				return states
			}
		}
	}
	require.NoError(t, s.announceParkedChats(t.Context()))
	require.Empty(t, heard(200*time.Millisecond), "nothing is parked yet")
	mustExec(t, s.db, `UPDATE work_attempts SET lease_expires_at='2000-01-01T00:00:00Z' WHERE run_id=?`, interruptedRun)
	out, err := store.RecoverExpiredLeases(t.Context())
	require.NoError(t, err)
	require.Len(t, out.Reconciliation, 1)
	require.NoError(t, s.announceParkedChats(t.Context()))
	require.NoError(t, s.announceParkedChats(t.Context()))
	states := heard(time.Second)
	require.Len(t, states, 1)
	require.Equal(t, chatrunstate.Running, states[0].Status)
	require.Equal(t, chatrunstate.HeldNeedsReconciliation, states[0].HeldReason)
	require.Equal(t, interruptedRun, states[0].RunID)
}

// A Stop in the gap has to free the chat for every record the dead server can
// have left.
func TestStopBeforeTheTurnIsParked(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, status, exec string
		lives              bool
	}{
		{"working agent", "running", "", true},
		{"agent gone", "running", "", false},
		{"lost observer", "error", "exec", false},
		{"finished, turn not closed", "completed", "exec", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, store, _ := restartedChatServer(t, "ABSENT", false)
			s.container.(*recoveredProbeContainer).lives = tc.lives
			raw, err := s.state.Get(t.Context(), "agent_runs", interruptedRun)
			require.NoError(t, err)
			var run orchestrator.RunState
			require.NoError(t, json.Unmarshal(raw, &run))
			run.Status, run.ExecID = tc.status, tc.exec
			raw, err = json.Marshal(run)
			require.NoError(t, err)
			require.NoError(t, s.state.Set(t.Context(), "agent_runs", interruptedRun, raw))
			require.NoError(t, s.inheritOpenChats(t.Context()))
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			stopped, reason := s.stopDetachedChat(ctx, "user", "chat")
			require.True(t, stopped || reason != "", "the server answers no_active_run")
			require.NoError(t, nextChatTurn(store, t), "stopped=%v reason=%q", stopped, reason)
		})
	}
}

// The same turn once its lease has expired: a restart frees it, and so does a
// Stop on a server that kept running.
func TestFinishedTurnThatWasNeverClosedFreesTheChat(t *testing.T) {
	t.Parallel()
	for _, stop := range []bool{false, true} {
		t.Run(map[bool]string{false: "by recovery", true: "by Stop"}[stop], func(t *testing.T) {
			t.Parallel()
			s, store, _ := restartedChatServer(t, "ABSENT", true)
			appendTurn(t, s, conversation.Message{ID: "reply", RunID: interruptedRun, Role: conversation.RoleAssistant, Content: "done"})
			raw, err := s.state.Get(t.Context(), "agent_runs", interruptedRun)
			require.NoError(t, err)
			var run orchestrator.RunState
			require.NoError(t, json.Unmarshal(raw, &run))
			run.Status, run.ExecID = "completed", "exec"
			raw, err = json.Marshal(run)
			require.NoError(t, err)
			require.NoError(t, s.state.Set(t.Context(), "agent_runs", interruptedRun, raw))
			if stop {
				stopped, reason := s.stopDetachedChat(t.Context(), "user", "chat")
				require.True(t, stopped || reason != "", "the server answers no_active_run")
			} else {
				s.recoverOrphanedRuns(t.Context())
			}
			require.NoError(t, nextChatTurn(store, t))
		})
	}
}
