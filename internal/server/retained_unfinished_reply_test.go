package server

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/work"
)

func (c retainedChat) outcome(t *testing.T) (work.State, work.RunProjection) {
	t.Helper()
	p, owned, err := c.store.RunProjection(t.Context(), c.run.ID)
	require.NoError(t, err)
	require.True(t, owned)
	var state work.State
	require.NoError(t, c.s.db.QueryRow(`SELECT w.state FROM work_items w JOIN work_attempts a ON a.work_id=w.id WHERE a.run_id=?`, c.run.ID).Scan(&state))
	return state, p
}

// A zero exit without the final event is no success. The turn ends with one
// explanation once the container is gone, and nothing runs again.
func TestUnfinishedReplyEndsTheChatOnce(t *testing.T) {
	for _, gone := range []string{"stopped", "error"} {
		t.Run(gone, func(t *testing.T) {
			c := newRetainedChat(t, "CODEX_CLI", codexLateAnswer, 0, "exited")
			runtime := &recoveredProbeContainer{mockContainer: &mockContainer{}, state: "running"}
			c.s.container = runtime
			require.Error(t, c.s.flushRetainedOutput(t.Context()))
			require.Empty(t, c.replies(t))
			require.ErrorIs(t, c.nextTurn(t), work.ErrNoWork)

			runtime.state = gone
			for range 2 {
				require.NoError(t, c.s.flushRetainedOutput(t.Context()))
				replies := c.replies(t)
				require.Len(t, replies, 1)
				require.Equal(t, "late answer", replies[0].Content)
				require.Equal(t, unfinishedReplyChatMessage, failureText(replies[0]))
				require.Len(t, replies[0].Parts, 2, "the partial reply and one explanation")
				require.Len(t, *c.events, 1)
				require.Equal(t, 1, recoveryTerminalCount(t, c.s, c.run.ID))
				require.Equal(t, 2, c.messageCount(t))
			}
			state, p := c.outcome(t)
			require.Equal(t, work.StateFailed, state)
			require.Equal(t, "FAILED", p.Status)
			require.Equal(t, unfinishedReplyChatMessage, *p.Result.ErrorMessage)
			_, _, err := c.store.BeginHostChat(t.Context(), c.req)
			require.ErrorIs(t, err, work.ErrStaleGeneration, "the same message never runs again")
			var attempts int
			require.NoError(t, c.s.db.QueryRow(`SELECT count(*) FROM work_attempts`).Scan(&attempts))
			require.Equal(t, 1, attempts)
			require.NoError(t, c.nextTurn(t))
		})
	}
}

// A stop keeps its own reason when the reply has no final event. The end of the
// agent must be proven; what it may have left behind is said, not waited for.
func TestStoppedUnfinishedReplyStaysStopped(t *testing.T) {
	for _, tc := range []struct {
		name, state, reason string
		code                int
		settled, warned     bool
	}{
		{"container gone", "stopped", "exited", 0, true, false},
		{"agent ended, container runs", "running", "exited", 0, true, true},
		{"forced end, container gone", "stopped", "execution_cancelled", 137, true, false},
		{"forced end without proof", "running", "execution_cancelled", 137, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRetainedChat(t, "CODEX_CLI", codexLateAnswer, tc.code, tc.reason)
			c.s.container = &recoveredProbeContainer{mockContainer: &mockContainer{}, state: tc.state}
			c.s.orchestrator = orchestratorFor(t, c)
			c.run.StopRequest = &orchestrator.RunStopRequest{Origin: orchestrator.ChatStopOrigin, At: time.Now().UTC()}
			c.saveRun(t)
			if !tc.settled {
				require.Error(t, c.s.flushRetainedOutput(t.Context()))
				require.Empty(t, c.replies(t))
				require.ErrorIs(t, c.nextTurn(t), work.ErrNoWork)
				return
			}
			for range 2 {
				require.NoError(t, c.s.flushRetainedOutput(t.Context()))
			}
			replies := c.replies(t)
			require.Len(t, replies, 1)
			require.True(t, isInterrupted(replies[0].Metadata))
			want := ""
			if tc.warned {
				want = leftCommandChatMessage
			}
			require.Equal(t, want, failureText(replies[0]))
			state, p := c.outcome(t)
			require.Equal(t, work.StateCancelled, state)
			require.Equal(t, "CANCELLED", p.Status)
			require.NotContains(t, c.stored(t), unfinishedReplyChatMessage)
			require.NoError(t, c.nextTurn(t))
		})
	}
}

// orchestratorFor gives c an orchestrator that asks the container of its server.
func orchestratorFor(t *testing.T, c retainedChat) *orchestrator.Orchestrator {
	t.Helper()
	o := orchestrator.New(c.s.container, c.s.state, c.s.logger)
	o.SetHostOutputRoot(filepath.Dir(filepath.Dir(c.run.Output.Directory)))
	return o
}
