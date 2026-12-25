package backup

import (
	"context"
	"database/sql"
)

// endRestoredContentAccess ends every permission of an agent to add content in
// the workspaces a restore writes. The backup carries none, but a restore into
// an existing workspace keeps the target's own rows, and those were given for
// the Apps, owners and agents as they were before it. The owner allows the
// agent again. The table's trigger writes the audit entry.
func endRestoredContentAccess(ctx context.Context, tx *sql.Tx, dump *DBDump) error {
	if exists, err := tableExistsTx(ctx, tx, "artifact_content_consents"); err != nil || !exists {
		return err
	}
	workspaces := restoredWorkspaceIDs(dump)
	if len(workspaces) == 0 && dump.WorkspaceID != "" {
		workspaces = []string{dump.WorkspaceID} // a partial dump without its workspace row
	}
	for _, workspace := range workspaces {
		if _, err := tx.ExecContext(ctx, `UPDATE artifact_content_consents SET ended_at=strftime('%Y-%m-%dT%H:%M:%fZ','now'),end_reason='restored' WHERE workspace_id=? AND ended_at IS NULL`, workspace); err != nil {
			return err
		}
	}
	return nil
}

// forgetAbsentProposers clears the agent, chat and person of what waits for an
// App's owner where a restore brought none of them, such as a chat that was
// deleted or a person who had left. What they proposed waits on.
func forgetAbsentProposers(ctx context.Context, tx *sql.Tx) error {
	if exists, err := tableExistsTx(ctx, tx, "artifact_entry_proposals"); err != nil || !exists {
		return err
	}
	for column, table := range map[string]string{"agent_id": "agents", "chat_id": "chats", "human_user_id": "users"} {
		if _, err := tx.ExecContext(ctx, `UPDATE artifact_entry_proposals SET `+column+`=NULL WHERE `+column+` IS NOT NULL AND NOT EXISTS (SELECT 1 FROM `+table+` t WHERE t.id=artifact_entry_proposals.`+column+`)`); err != nil {
			return err
		}
	}
	return nil
}
