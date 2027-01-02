package api

import (
	"context"
	"database/sql"
	"fmt"
)

// addCrewCreatorTx makes the person who creates a crew its member, inside the
// transaction that creates it. The role stays NULL, which inherits the
// workspace role, the same as the onboarding wizard writes. Someone without a
// membership of the workspace gets none here either.
func addCrewCreatorTx(ctx context.Context, tx *sql.Tx, workspaceID, crewID, userID, now string) error {
	if userID == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO crew_members (id, crew_id, user_id, created_at)
		SELECT ?, ?, user_id, ? FROM workspace_members WHERE workspace_id = ? AND user_id = ?`,
		generateCUID(), crewID, now, workspaceID, userID); err != nil {
		return fmt.Errorf("add crew creator as member: %w", err)
	}
	return nil
}
