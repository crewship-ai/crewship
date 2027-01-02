package api

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/work"
)

func TestHostChatLateExitAfterCancel(t *testing.T) {
	for _, tc := range []struct {
		status string
		exit   int
		state  work.State
	}{{"COMPLETED", 0, work.StateSucceeded}, {"FAILED", 1, work.StateFailed}} {
		t.Run(tc.status, func(t *testing.T) {
			ctx := t.Context()
			rig := newHostChatControlRig(t)
			store := work.NewStore(rig.h.db)
			binding, _, err := store.HostChatAttempt(ctx, rig.run)
			require.NoError(t, err)
			_, err = store.RequestCancel(ctx, rig.workID, rig.user, "stop")
			require.NoError(t, err)
			require.True(t, rig.cancelRequested(t))
			code, body := rig.phase(t, "FAILED", "finish", nil)
			require.Equal(t, 409, code, body)
			require.Contains(t, body, "Work outcome is not confirmed")
			require.Equal(t, string(work.StateNeedsReconciliation), rig.state(t))
			next := work.HostChatRequest{RunID: "msg_next", WorkspaceID: rig.ws, AgentID: binding.AgentID, ChatID: "control-chat", UserID: rig.user, TriggerMessageID: "next"}
			_, _, err = store.BeginHostChat(ctx, next)
			require.ErrorIs(t, err, work.ErrNoWork)
			// A second caller finish cannot take over a parked attempt.
			code, _ = rig.phase(t, tc.status, "finish", &tc.exit)
			require.Equal(t, 409, code)
			// Only the protected replay can bring the actual result back.
			result := work.RunResult{ExitCode: &tc.exit, CompletedAt: time.Now().UTC().Format(time.RFC3339Nano)}
			owned, err := store.RecoverRetainedResult(ctx, rig.run, result, tc.exit == 0)
			require.NoError(t, err)
			require.True(t, owned)
			for range 2 {
				code, body = rig.phase(t, tc.status, "finish", &tc.exit)
				require.Equal(t, 200, code, body)
			}
			after, _, err := store.HostChatAttempt(ctx, rig.run)
			require.NoError(t, err)
			require.Equal(t, binding.Generation, after.Generation)
			require.Equal(t, binding.WorkID, after.WorkID)
			require.Equal(t, tc.state, after.State)
			var n int
			require.NoError(t, rig.h.db.QueryRowContext(ctx, `SELECT count(*) FROM journal_entries WHERE trace_id=? AND entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout')`, rig.run).Scan(&n))
			require.Equal(t, 1, n)
			_, _, err = store.BeginHostChat(ctx, next)
			require.NoError(t, err)
		})
	}
}
