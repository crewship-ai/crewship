package database

import (
	"context"
	"database/sql"
	"fmt"
)

// ReconcileRestoredSkillOwners settles who owns the skills a restore touched
// (migration 20261217183356). It runs inside the restore transaction for
// every bundle, after the scoped replays, limited to skills that live agents
// of the restored workspaces hold.
//
//   - Owned by another live workspace: the skill keeps its id across a
//     restore (skill names are instance-wide), so a fork beside its source
//     lands its agents on the source's row. Neither workspace may then change
//     what the other runs, so the skill becomes unowned: both still see and
//     run it, and an instance administrator decides where it belongs.
//   - Owned by a workspace that does not exist here (or was deleted): the
//     owner a bundle from another instance named. It goes to the one
//     restored workspace whose live agents hold it, else it becomes unowned.
//
// Skills a restored workspace owns, bundled skills and unowned skills are
// left alone. A second run changes nothing.
func ReconcileRestoredSkillOwners(ctx context.Context, tx *sql.Tx, workspaceIDs []string) error {
	scope, ok, err := workspaceScopeJSON(workspaceIDs)
	if err != nil || !ok {
		return err
	}
	// A target without the owner column (a schema older than the
	// migration, as some restore tests build) has nothing to settle.
	var hasOwner int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('skills') WHERE name = 'workspace_id'`).Scan(&hasOwner); err != nil {
		return fmt.Errorf("reconcile restored skill owners: probe schema: %w", err)
	}
	if hasOwner == 0 {
		return nil
	}
	const heldByRestored = `EXISTS (SELECT 1 FROM agent_skills h JOIN agents a ON a.id = h.agent_id
		 WHERE h.skill_id = skills.id AND a.deleted_at IS NULL
		   AND a.workspace_id IN (SELECT value FROM json_each(?1)))`
	const liveOwner = `EXISTS (SELECT 1 FROM workspaces w WHERE w.id = skills.workspace_id AND w.deleted_at IS NULL)`
	const holderWorkspaces = `(SELECT COUNT(DISTINCT a.workspace_id) FROM agent_skills h JOIN agents a ON a.id = h.agent_id
		 WHERE h.skill_id = skills.id AND a.deleted_at IS NULL)`
	const soleHolder = `(SELECT MIN(a.workspace_id) FROM agent_skills h JOIN agents a ON a.id = h.agent_id
		 WHERE h.skill_id = skills.id AND a.deleted_at IS NULL)`
	for i, stmt := range []string{
		`UPDATE skills SET workspace_id = NULL
		  WHERE source != 'BUNDLED' AND workspace_id IS NOT NULL
		    AND workspace_id NOT IN (SELECT value FROM json_each(?1))
		    AND ` + liveOwner + ` AND ` + heldByRestored,
		`UPDATE skills
		    SET workspace_id = CASE WHEN ` + holderWorkspaces + ` = 1
		                             AND ` + soleHolder + ` IN (SELECT value FROM json_each(?1))
		                            THEN ` + soleHolder + ` END
		  WHERE source != 'BUNDLED' AND workspace_id IS NOT NULL
		    AND NOT ` + liveOwner + ` AND ` + heldByRestored,
	} {
		if _, err := tx.ExecContext(ctx, stmt, scope); err != nil {
			return fmt.Errorf("reconcile restored skill owners, statement %d: %w", i+1, err)
		}
	}
	return nil
}
