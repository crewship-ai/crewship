package server

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/chatrunstate"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// survivorState is what a page that opens the chat is told about its run.
func survivorState(t *testing.T, s *Server) chatrunstate.State {
	t.Helper()
	frame, err := s.ChatRunState(t.Context(), "chat", false)
	require.NoError(t, err)
	return frame.(chatRunStateFrame).State
}

// After a crash the agent works on in its container. The chat says so only while
// its process is found, and it says that the reply is lost, because it is.
func TestChatSaysThatItsAgentOutlivedTheServer(t *testing.T) {
	for _, parked := range []bool{false, true} {
		t.Run(map[bool]string{false: "the lease still counts", true: "parked"}[parked], func(t *testing.T) {
			s, _, _ := restartedChatServer(t, "ABSENT", parked)
			c := s.container.(*recoveredProbeContainer)
			c.lives = true
			s.recoverOrphanedRuns(t.Context())
			require.Empty(t, survivorState(t, s).SurvivedRestart, "one look at the start may find an agent that is just ending")

			s.reconcileRecoveredRuntimes(t.Context())
			st := survivorState(t, s)
			require.Equal(t, chatrunstate.Running, st.Status)
			require.Equal(t, chatrunstate.SurvivedReplyLost, st.SurvivedRestart)

			c.err = errors.New("the runtime does not answer")
			s.reconcileRecoveredRuntimes(t.Context())
			require.Empty(t, survivorState(t, s).SurvivedRestart, "nobody knows now")

			c.err, c.lives = nil, false
			s.reconcileRecoveredRuntimes(t.Context())
			require.NoError(t, s.flushRecoveredStops(t.Context()))
			msgs, err := s.convStore.Read(t.Context(), "chat", 0, 0)
			require.NoError(t, err)
			require.Len(t, msgs, 1)
			require.Equal(t, outlivedServerChatMessage, msgs[0].Content)
			st = survivorState(t, s)
			require.Equal(t, chatrunstate.Interrupted, st.Status)
			require.Empty(t, st.SurvivedRestart)
		})
	}
}

// Nobody saw the agent at work after the restart: the chat claims nothing about it.
func TestChatKeepsItsWordsWhenNobodySawTheAgentSurvive(t *testing.T) {
	for name, atBoot := range map[string]bool{"it was gone at the start": false, "only the start found it": true} {
		t.Run(name, func(t *testing.T) {
			s, _, _ := restartedChatServer(t, "ABSENT", false)
			c := s.container.(*recoveredProbeContainer)
			c.lives = atBoot
			s.recoverOrphanedRuns(t.Context())
			c.lives = false
			s.reconcileRecoveredRuntimes(t.Context())
			require.NoError(t, s.flushRecoveredStops(t.Context()))
			msgs, err := s.convStore.Read(t.Context(), "chat", 0, 0)
			require.NoError(t, err)
			require.Len(t, msgs, 1)
			require.Equal(t, interruptedChatMessage, msgs[0].Content)
		})
	}
}

// What became of a stop says more than that the agent works.
func TestChatSaysWhatBecameOfTheStopOfASurvivor(t *testing.T) {
	s, _, _ := restartedChatServer(t, "ABSENT", false)
	s.container.(*recoveredProbeContainer).lives = true
	raw, err := s.state.Get(t.Context(), "agent_runs", interruptedRun)
	require.NoError(t, err)
	var run orchestrator.RunState
	require.NoError(t, json.Unmarshal(raw, &run))
	run.StopRequest = &orchestrator.RunStopRequest{Origin: orchestrator.ChatStopOrigin, State: orchestrator.StopStateRefused}
	raw, err = json.Marshal(run)
	require.NoError(t, err)
	require.NoError(t, s.state.Set(t.Context(), "agent_runs", interruptedRun, raw))
	s.recoverOrphanedRuns(t.Context())
	s.reconcileRecoveredRuntimes(t.Context())
	st := survivorState(t, s)
	require.Equal(t, chatrunstate.StopRefused, st.StopState)
	require.Empty(t, st.SurvivedRestart)
}

// A protected run may have lost its collector together with the server, so the
// chat promises no reply and denies none. It claims nothing at all once the
// runtime does not find the agent.
func TestChatPromisesNoReplyOfAProtectedSurvivor(t *testing.T) {
	c, box := newLostChat(t, 0, "")
	c.s.recoveredRuntimes = map[string]orchestrator.RunState{c.run.ID: c.run}
	for _, tc := range []struct {
		name string
		exec endedExec
		want string
	}{
		{"its agent works", endedExec{running: true}, chatrunstate.SurvivedReplyUnknown},
		{"no answer", endedExec{err: errors.New("the runtime does not answer")}, ""},
		{"it works after all", endedExec{running: true}, chatrunstate.SurvivedReplyUnknown},
		{"it ended", endedExec{}, ""},
	} {
		box.exec = tc.exec
		c.s.reconcileRecoveredRuntimes(t.Context())
		require.Equal(t, tc.want, survivorState(t, c.s).SurvivedRestart, tc.name)
	}
}
