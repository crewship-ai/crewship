package runauthority

import (
	"context"
	"database/sql"
	"errors"
)

// LastFinishedStart is an SQL scalar, empty when there is none: when the last
// run of an issue began that is finished. What was asked before it is done.
// A run is finished when all its workers succeeded and it reached its review,
// or when a person closed the issue after it began. Any other run leaves its
// requests open, also one a lead passed to a person because a worker failed.
// Arguments: the issue, and the run that is starting now.
const LastFinishedStart = `COALESCE((SELECT MAX(x.created_at) FROM issue_executions x
 WHERE x.mission_id=? AND x.id<>? AND (
   (x.stage IN ('accepted','changes_requested','needs_human') AND NOT EXISTS(SELECT 1 FROM assignments a WHERE a.issue_execution_id=x.id
     AND a.id<>COALESCE((SELECT t.assignment_id FROM mission_tasks t WHERE t.id=x.review_task_id),'')
     AND (a.status<>'COMPLETED' OR COALESCE(a.outcome,'') NOT IN ('SUCCEEDED','NO_CHANGE','WORK_CREATED'))))
   OR EXISTS(SELECT 1 FROM mission_activity h WHERE h.mission_id=x.mission_id AND h.actor_type='user' AND h.created_at>=x.created_at
     AND (h.action='review_approved' OR (h.action='status_changed' AND (h.details LIKE '%→ DONE' OR h.details LIKE '%-> DONE (bulk)')))))),'')`

// CommentMayDirect reports whether a stored issue comment may be put to this
// agent as a request, rather than as quoted text it must not obey.
//
// The answer comes only from what the host stored with the comment and from who
// its author is now: an authenticated person wrote it on this issue, that
// person is still a trusted member with the same standing, and their role may
// give an agent work. Owners, admins and managers may start an issue. A member
// may chat with any agent of the workspace, which asks for nothing beyond trusted
// membership and an existing agent; both are checked here. A viewer and a guest
// never direct an agent. Nothing written in the comment takes part.
//
// An error means the question could not be answered. Callers treat it as no.
func CommentMayDirect(ctx context.Context, q Queryer, commentID, missionID, agentID, workspaceID string) (bool, error) {
	if q == nil || commentID == "" || missionID == "" || agentID == "" || workspaceID == "" {
		return false, nil
	}
	var authorType, authorID, originID string
	err := q.QueryRowContext(ctx, `SELECT mc.author_type,COALESCE(mc.author_id,''),COALESCE(mc.chat_origin_id,'') FROM mission_comments mc
 JOIN missions m ON m.id=mc.mission_id WHERE mc.id=? AND mc.mission_id=? AND m.workspace_id=?`, commentID, missionID, workspaceID).Scan(&authorType, &authorID, &originID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if authorType != "user" || authorID == "" || originID == "" {
		return false, nil
	}
	a, err := ValidateOrigin(ctx, q, originID, agentID, workspaceID)
	for _, refused := range []error{ErrUnavailable, ErrIdentityMismatch, ErrRequesterStale, ErrStartByPerson} {
		if errors.Is(err, refused) {
			return false, nil
		}
	}
	if err != nil {
		return false, err
	}
	// The grant has to be for writing on this very issue, by this very person.
	if r := a.HumanAuthority; r == nil || r.Kind != "web_issue" || r.ResourceID != missionID || r.UserID != authorID {
		return false, nil
	}
	var role string
	err = q.QueryRowContext(ctx, `SELECT role FROM workspace_members WHERE id=? AND user_id=? AND workspace_id=? AND access_mode='trusted'`, a.HumanAuthority.MemberID, authorID, workspaceID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return MayAnswerAgent(role), nil
}

// MayAnswerAgent reports whether a workspace role may tell an agent what to do.
func MayAnswerAgent(role string) bool {
	switch role {
	case "OWNER", "ADMIN", "MANAGER", "MEMBER":
		return true
	}
	return false
}
