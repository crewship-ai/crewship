package api

import (
	"context"
	"database/sql"
)

// releaseIssueExecutionRefsTx prepares tx to hard-delete the missions that
// missionIDs selects (a SQL subquery returning mission ids, bound by args).
//
// Deleting a mission cascades to its issue_executions, but three references
// into that cascade have no ON DELETE action: assignments.issue_execution_id,
// mission_tasks.issue_execution_id and issue_executions.review_task_id.
// Assignments outlive the mission (their mission_id is ON DELETE SET NULL),
// so their execution pointer is cleared here the same way. The other two
// point at rows deleted in the same transaction, so the checks are deferred
// to COMMIT. The issue delete routes do the same; without it, deleting any
// mission whose issue ever ran fails with "FOREIGN KEY constraint failed".
//
// The mentions go first. They belong to the mission, but the cascade may reach
// the mission's activity before them, and clearing their event_id then is an
// update of a mention whose mission is gone, which a trigger refuses. Without
// this, no issue that ever mentioned an agent could be deleted.
//
// Sub-issues outlive their parent, whatever crew they are in: they become
// issues of their own. missions.parent_issue_id has no ON DELETE action either.
func releaseIssueExecutionRefsTx(ctx context.Context, tx *sql.Tx, missionIDs string, args ...any) error {
	if _, err := tx.ExecContext(ctx, `PRAGMA defer_foreign_keys = ON`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM mission_comment_mentions WHERE mission_id IN (`+missionIDs+`)`, args...); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE missions SET parent_issue_id = NULL WHERE parent_issue_id IN (`+missionIDs+`)
		AND workspace_id = (SELECT p.workspace_id FROM missions p WHERE p.id = missions.parent_issue_id)`, args...); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE assignments SET issue_execution_id = NULL WHERE issue_execution_id IN (
			SELECT id FROM issue_executions WHERE mission_id IN (`+missionIDs+`))`, args...)
	return err
}
