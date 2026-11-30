package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// This is a real human-authored issue mention. Its durable outbox owns the
// assignment, the agent session and completion. Retrying the scenario only
// inspects the same comment and assignment, including after a server restart.
var errDemoRunPending = errors.New("demo assignment awaiting its original run")

const demoInputTitle = "Demo · Confirm dispatch receipt"
const demoInputQuestion = "The dispatch record is missing the recipient's acceptance. Ask the owner which receipt to use before proceeding. End your response with the normal CHECKPOINT block and outcome NEEDS_HUMAN. Use no tools and change no records."

func (r *Router) demoInputRun(req *http.Request) (string, bool, error) {
	ctx := req.Context()
	ws, owner := r.demoWorkspace, UserFromContext(ctx).ID
	if limitedChatToken(ctx) || r.issueMutationHandler == nil || r.issueMutationHandler.mentionDispatch == nil {
		return "", false, nil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	var crew, agent string
	err = tx.QueryRowContext(ctx, `SELECT c.id,a.id FROM crews c JOIN agents a ON a.crew_id=c.id AND a.workspace_id=c.workspace_id WHERE c.workspace_id=? AND c.slug='engineering' AND c.deleted_at IS NULL AND a.slug='sam' AND a.deleted_at IS NULL AND a.status<>'PENDING_REVIEW'`, ws).Scan(&crew, &agent)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	comment := "demo_input_v1_" + ws
	var mission string
	err = tx.QueryRowContext(ctx, `SELECT m.id FROM mission_comments c JOIN missions m ON m.id=c.mission_id WHERE c.id=? AND c.author_id=? AND m.workspace_id=? AND m.crew_id=? AND m.owner_user_id=? AND m.delegate_agent_id=?`, comment, owner, ws, crew, owner, agent).Scan(&mission)
	if err == nil {
		if err := tx.Commit(); err != nil {
			return "", false, err
		}
		return r.demoInputReceipt(ctx, ws, mission, comment, agent, owner)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	allowed, err := issueRequesterAllowed(ctx, tx, owner, ws, "commented")
	if err != nil || !allowed {
		return "", false, err
	}
	agentType := "agent"
	desc := "The dispatch receipt for this demo needs an owner's decision."
	mission, ident, err := insertIssueTx(ctx, tx, r.logger, issueSpec{WorkspaceID: ws, CrewID: crew, Title: demoInputTitle, Description: &desc, AssigneeType: &agentType, AssigneeID: &agent, CreatedByUserID: owner, AuthoredVia: "user_api"})
	if err != nil {
		return "", false, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE missions SET owner_user_id=? WHERE id=? AND workspace_id=?`, owner, mission, ws); err != nil {
		return "", false, err
	}
	origin, err := captureHumanIssueOrigin(ctx, tx, req, mission)
	if err != nil || origin == "" {
		return "", false, err
	}
	body := fmt.Sprintf("[@Sam](crewship:agent/%s) %s", agent, demoInputQuestion)
	stamp := tsformat.Format(time.Now())
	if _, err = tx.ExecContext(ctx, `INSERT INTO mission_comments(id,mission_id,author_type,author_id,body,created_at,updated_at,chat_origin_id) VALUES(?,?,'user',?,?,?,?,?)`, comment, mission, owner, body, stamp, stamp, origin); err != nil {
		return "", false, err
	}
	if _, err = persistIssueActivityTx(ctx, tx, issueEvent{MissionID: mission, ActorType: "user", ActorID: owner, Action: actionCommented, Details: "Comment added"}); err != nil {
		return "", false, err
	}
	if err = persistCommentMentionsTx(ctx, tx, mentionContext{WorkspaceID: ws, MissionID: mission, Identifier: ident, IssueTitle: demoInputTitle, IssueCrewID: crew, CommentID: comment, CommentBody: body, AuthorType: "user", AuthorID: owner, AuthorName: UserFromContext(ctx).Name}); err != nil {
		return "", false, err
	}
	if err := tx.Commit(); err != nil {
		return "", false, err
	}
	return "", false, errDemoRunPending
}

func (r *Router) demoInputReceipt(ctx context.Context, ws, mission, comment, agent, owner string) (string, bool, error) {
	var delivery, dispatch string
	err := r.db.QueryRowContext(ctx, `SELECT id,dispatch_state FROM mission_comment_mentions WHERE workspace_id=? AND mission_id=? AND comment_id=? AND agent_id=?`, ws, mission, comment, agent).Scan(&delivery, &dispatch)
	if err != nil {
		return "", false, err
	}
	assignment := stableMentionAssignmentID(delivery)
	var status, outcome, sessionState string
	err = r.db.QueryRowContext(ctx, `SELECT a.status,COALESCE(a.outcome,''),s.state FROM assignments a JOIN issue_agent_sessions s ON s.id=a.session_id AND s.agent_id=a.assigned_to_id AND s.mission_id=a.mission_id AND s.workspace_id=a.workspace_id WHERE a.id=? AND a.workspace_id=? AND a.mission_id=? AND a.assigned_to_id=? AND a.created_by_user_id=?`, assignment, ws, mission, agent, owner).Scan(&status, &outcome, &sessionState)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (status == "RUNNING" || status == "PENDING") {
		return "", false, errDemoRunPending
	}
	if err != nil {
		return "", false, err
	}
	if status != "COMPLETED" || outcome != "NEEDS_HUMAN" {
		return "", false, nil
	}
	var card, state string
	err = r.db.QueryRowContext(ctx, `SELECT id,state FROM inbox_items WHERE workspace_id=? AND kind='run_needs_human' AND source_id=? AND target_user_id=?`, ws, assignment, owner).Scan(&card, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, errDemoRunPending
	}
	if err == nil && state != "resolved" && sessionState != "awaiting_input" {
		return "", false, nil
	}
	return card, false, err
}
