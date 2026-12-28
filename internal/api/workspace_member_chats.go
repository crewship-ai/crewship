package api

import (
	"context"
	"database/sql"
	"fmt"
)

// leaveGroupChatsTx ends a person's places in what other people opened in a
// workspace: group chats with agents, private channels and groups. A place is a
// right to read, and it must not outlive the membership it was given to.
//
// It runs when somebody leaves, and again when they come back: earlier versions
// kept the places of a removed member, and coming back must not revive them.
// It only ever takes places away. Who opened a chat or a conversation stays its
// author and keeps the place they have; direct messages stay with their pair,
// and public channels are open to every member anyway.
func leaveGroupChatsTx(ctx context.Context, tx *sql.Tx, workspaceID, userID string) error {
	for _, q := range []string{
		`DELETE FROM chat_participants WHERE user_id=?
 AND chat_id IN (SELECT id FROM chats WHERE workspace_id=? AND created_by IS NOT ?)`,
		// A channel keeps the row: it also holds what was read and muted.
		`UPDATE workspace_conversation_members SET is_member=0 WHERE user_id=? AND is_member=1
 AND conversation_id IN (SELECT id FROM workspace_conversations WHERE workspace_id=? AND kind='channel' AND visibility='private' AND created_by IS NOT ?)`,
		`DELETE FROM workspace_conversation_members WHERE user_id=?
 AND conversation_id IN (SELECT id FROM workspace_conversations WHERE workspace_id=? AND kind='group' AND is_direct=0 AND created_by IS NOT ?)`,
	} {
		if _, err := tx.ExecContext(ctx, q, userID, workspaceID, userID); err != nil {
			return fmt.Errorf("end places in chats and conversations: %w", err)
		}
	}
	return nil
}
