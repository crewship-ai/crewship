package api

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// memberRemovalTimeLayout keeps removed_at sortable as text: a fixed
// nanosecond fraction, always UTC. time.RFC3339Nano parses it.
const memberRemovalTimeLayout = "2006-01-02T15:04:05.000000000Z"

// recordMemberRemovalTx remembers, in the removal's own transaction, that
// memberUserID was removed from workspaceID. A workspace or crew restore of a
// bundle made before this moment skips the bundle's membership rows for this
// person (internal/backup, memberRemovalFence), so a restore cannot hand the
// access back. A later removal moves removed_at forward; becoming a member
// again by any path clears the row (trigger workspace_member_removal_cleared).
func recordMemberRemovalTx(ctx context.Context, tx *sql.Tx, workspaceID, memberUserID, actorID string) error {
	var removedBy any
	if actorID != "" {
		removedBy = actorID
	}
	now := time.Now().UTC().Format(memberRemovalTimeLayout)
	if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_member_removals(workspace_id,user_id,removed_at,removed_by)
		VALUES(?,?,?,?)
		ON CONFLICT(workspace_id,user_id) DO UPDATE SET removed_at=excluded.removed_at, removed_by=excluded.removed_by
		WHERE excluded.removed_at > workspace_member_removals.removed_at`,
		workspaceID, memberUserID, now, removedBy); err != nil {
		return fmt.Errorf("record member removal: %w", err)
	}
	return nil
}
