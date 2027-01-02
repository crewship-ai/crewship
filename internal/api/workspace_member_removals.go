package api

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// recordMemberRemovalTx remembers, in the removal's own transaction, that
// memberUserID was removed from workspaceID. While the row exists, a
// workspace or crew restore skips the bundle's membership rows for this
// person (internal/backup, memberRemovalFence), so a restore cannot hand the
// access back, whatever time the bundle claims. A later removal moves removed_at forward; becoming a member
// again by any path clears the row (trigger workspace_member_removal_cleared).
func recordMemberRemovalTx(ctx context.Context, tx *sql.Tx, workspaceID, memberUserID, actorID string) error {
	var removedBy any
	if actorID != "" {
		removedBy = actorID
	}
	// tsformat keeps removed_at fixed-width, so the SQL ">" below orders it.
	now := tsformat.Format(time.Now())
	if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_member_removals(workspace_id,user_id,removed_at,removed_by)
		VALUES(?,?,?,?)
		ON CONFLICT(workspace_id,user_id) DO UPDATE SET removed_at=excluded.removed_at, removed_by=excluded.removed_by
		WHERE excluded.removed_at > workspace_member_removals.removed_at`,
		workspaceID, memberUserID, now, removedBy); err != nil {
		return fmt.Errorf("record member removal: %w", err)
	}
	return nil
}
