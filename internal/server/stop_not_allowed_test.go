package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

// readers may read every chat.
type readers map[string]bool

func (r readers) CanSubscribe(_ context.Context, userID, _ string) (bool, error) {
	return r[userID], nil
}

// Somebody who may read a blocked chat but not free it is told so. Everybody
// else, and everybody while the run is still going, hears what they did before.
func TestStopOfAnotherPersonsTurnSaysWhoCanStopIt(t *testing.T) {
	s, store, _ := restartedChatServer(t, "ABSENT", true)
	now := time.Now().UTC().Format(time.RFC3339)
	for _, user := range []string{"member", "stranger"} {
		mustExec(t, s.db, `INSERT INTO users (id, email, created_at, updated_at) VALUES (?,?,?,?)`, user, user+"@x", now, now)
	}
	mustExec(t, s.db, `INSERT INTO workspace_members (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('m-member','ws','member','MEMBER',?,?)`, now, now)
	s.SetChannelAuthorizer(readers{"member": true, "user": true})
	slot := &slotHandler{}
	s.SetChatHandler(slot)
	stop := func(user, want string) {
		t.Helper()
		stopped, reason := s.stopDetachedChat(t.Context(), user, "chat")
		require.False(t, stopped)
		require.Equal(t, want, reason)
	}
	stop("member", ws.CancelReasonNotAllowed)
	stop("stranger", "")
	slot.busy = true
	stop("member", "")
	slot.busy = false
	require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork, "the refusal changes nothing")
	stop("user", ws.CancelReasonEnded)
	require.NoError(t, nextChatTurn(store, t))
	stop("member", "")
}
