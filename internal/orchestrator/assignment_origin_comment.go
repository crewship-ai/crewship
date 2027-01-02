package orchestrator

import (
	"context"
	"database/sql"
	"errors"

	"github.com/crewship-ai/crewship/internal/runauthority"
)

// WriteAssignmentResultComment publishes agent-authored result text only while
// its original requester can still comment. Lifecycle settlement itself remains
// independent: revoked work must still become terminal and release its slot.
func WriteAssignmentResultComment(ctx context.Context, db *sql.DB, assignmentID, workspaceID, missionID, agentID, commentID, body, stamp string) (bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	written, err := WriteAssignmentResultCommentTx(ctx, tx, assignmentID, workspaceID, missionID, agentID, commentID, body, stamp)
	if err != nil || !written {
		return written, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// WriteAssignmentResultCommentTx preserves requester authorization when lifecycle
// settlement and its deterministic comment share an existing transaction.
func WriteAssignmentResultCommentTx(ctx context.Context, tx *sql.Tx, assignmentID, workspaceID, missionID, agentID, commentID, body, stamp string) (bool, error) {
	if assignmentID != "" {
		var wrongTarget bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM assignments WHERE id=? AND (workspace_id<>? OR mission_id IS NOT ?))`, assignmentID, workspaceID, missionID).Scan(&wrongTarget); err != nil {
			return false, err
		}
		if wrongTarget {
			return false, nil
		}
	}
	var originID, requesterID string
	err := tx.QueryRowContext(ctx, `SELECT CASE WHEN a.id IS NOT NULL THEN COALESCE(a.chat_origin_id,'') ELSE COALESCE(m.chat_origin_id,'') END,COALESCE(a.created_by_user_id,'') FROM missions m LEFT JOIN assignments a ON a.id=? AND a.workspace_id=m.workspace_id AND a.mission_id=m.id WHERE m.id=? AND m.workspace_id=?`, assignmentID, missionID, workspaceID).Scan(&originID, &requesterID)
	if err != nil {
		return false, err
	}
	// A human-requested assignment without a verifiable root receipt may
	// finish, but must not publish automatic issue mutations as autonomous.
	if originID == "" && requesterID != "" {
		return false, nil
	}
	if originID != "" {
		authority, err := runauthority.ValidateOrigin(ctx, tx, originID, agentID, workspaceID)
		if err != nil {
			return false, err
		}
		// Same existing public issue-comment create gate (OWNER/ADMIN/MANAGER),
		// evaluated in the insert transaction rather than from the run snapshot.
		var allowed bool
		err = tx.QueryRowContext(ctx, `SELECT role IN ('OWNER','ADMIN','MANAGER') AND access_mode!='restricted' FROM workspace_members WHERE workspace_id=? AND user_id=?`, workspaceID, authority.HumanAuthority.UserID).Scan(&allowed)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !allowed) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	// The comment ID is derived from the assignment, so a settlement that
	// runs again (a mission task linked after the work finished, an outbox
	// replay) finds the comment already written and leaves it as it is.
	res, err := tx.ExecContext(ctx, `INSERT INTO mission_comments(id,mission_id,author_type,author_id,body,created_at,updated_at,chat_origin_id) VALUES(?,?,'agent',?,?,?,?,NULLIF(?,'')) ON CONFLICT(id) DO NOTHING`, commentID, missionID, agentID, body, stamp, stamp, originID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 1 {
		if err := runauthority.KeepIssueQuestion(ctx, tx, missionID, workspaceID, originID); err != nil {
			return false, err
		}
	}
	return n == 1, nil
}
