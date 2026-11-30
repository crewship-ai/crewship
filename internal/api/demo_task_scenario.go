package api

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// The board fixture the seed creates (cmd/crewship/seeddata/dataset_board.go).
// The scenario only adopts that exact mission, so these must stay in step.
const (
	demoBoardMission = "Ship the spring orders"
	demoBoardMarker  = "Keeps the spring orders on track from packing to courier pickup."
	demoBoardReview  = "Review the packing list"
	demoBoardPublish = "Hand the parcels to the courier"
)
const demoReviewPrompt = "Review the packing list task in this mission. The only evidence is what is written here: the courier has not supplied a signed pickup receipt, and there is no independent confirmation. Answer only in this reply. Do not use tools, and do not comment on, update or open any issue or task. Explain whether courier pickup can be confirmed and ask the owner for the missing evidence. Use the normal ---HANDOFF--- block with summary, confidence, artifacts and outcome, ending with ---END HANDOFF---. Assess confidence in the claim that the courier accepted the parcels. Our evidence rubric rates this claim low when neither a signed receipt nor an independent confirmation is present, medium with one unverified report, and high with a verified signed receipt. There is no independent confirmation in this record. Explain your rating and whether the owner must supply evidence."

// Use the durable human mention to obtain a real assignment. Only apply its
// persisted low-confidence handoff to the exact review task in that mission.
func (r *Router) demoTaskReview(req *http.Request) (string, bool, error) {
	ctx := inbox.WithInternalDelivery(req.Context())
	ws, owner := r.demoWorkspace, UserFromContext(ctx).ID
	if limitedChatToken(ctx) || r.missionCallback == nil || r.issueMutationHandler == nil || r.issueMutationHandler.mentionDispatch == nil {
		return "", false, nil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	var count int
	var task, mission, crew, agent, linked, state, completion string
	var needsReview bool
	err = tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(t.id,''),COALESCE(m.id,''),COALESCE(c.id,''),COALESCE(a.id,''),COALESCE(t.assignment_id,''),COALESCE(t.status,''),COALESCE(t.completion_assignment_id,''),COALESCE(t.needs_review,0)
        FROM mission_tasks t JOIN missions m ON m.id=t.mission_id JOIN crews c ON c.id=m.crew_id AND c.workspace_id=m.workspace_id JOIN agents a ON a.id=t.assigned_agent_id AND a.id=m.lead_agent_id AND a.crew_id=c.id AND a.workspace_id=m.workspace_id
        WHERE m.workspace_id=? AND c.slug='engineering' AND c.deleted_at IS NULL AND a.slug='alex' AND a.agent_role='LEAD' AND a.deleted_at IS NULL AND a.status<>'PENDING_REVIEW'
        AND m.status IN ('PLANNING','IN_PROGRESS') AND (SELECT COUNT(*) FROM mission_tasks mt WHERE mt.mission_id=m.id)=2
        AND m.title=? AND m.description=? AND t.title=? AND t.description=?
        AND EXISTS(SELECT 1 FROM mission_tasks d WHERE d.mission_id=m.id AND d.title=? AND d.description=? AND d.depends_on=json_array(t.id))`, ws, demoBoardMission, demoBoardMarker, demoBoardReview, demoBoardMarker, demoBoardPublish, demoBoardMarker).Scan(&count, &task, &mission, &crew, &agent, &linked, &state, &completion, &needsReview)
	if err != nil || count != 1 {
		return "", false, err
	}
	approved, hasHold, err := autonomyGateApproved(ctx, tx, ws, mission)
	if err != nil || hasHold && !approved {
		return "", false, err
	}
	comment := "demo_review_v1_" + ws
	var delivery string
	err = tx.QueryRowContext(ctx, `SELECT d.id FROM mission_comment_mentions d JOIN mission_comments c ON c.id=d.comment_id AND c.mission_id=d.mission_id WHERE d.workspace_id=? AND d.agent_id=? AND c.mission_id=? AND c.id=? AND c.author_type='user' AND c.author_id=? AND c.chat_origin_id IS NOT NULL`, ws, agent, mission, comment, owner).Scan(&delivery)
	if errors.Is(err, sql.ErrNoRows) {
		if state != "PENDING" || linked != "" {
			return "", false, nil
		}
		allowed, err := issueRequesterAllowed(ctx, tx, owner, ws, "commented")
		if err != nil || !allowed {
			return "", false, err
		}
		if err := writeDemoMention(req, tx, mission, "", demoBoardMission, crew, comment, agent, "Alex", demoReviewPrompt); err != nil {
			return "", false, err
		}
		if err := tx.Commit(); err != nil {
			return "", false, err
		}
		return "", true, errDemoRunPending
	}
	if err != nil {
		return "", false, err
	}
	assignment := stableMentionAssignmentID(delivery)
	if completion == assignment && linked == assignment {
		if needsReview && state == "AWAITING_APPROVAL" {
			return task, false, nil
		}
		return "", false, nil
	}
	if !(state == "PENDING" && linked == "" || state == "IN_PROGRESS" && linked == assignment) {
		return "", false, nil
	}
	var status, outcome, summary string
	err = tx.QueryRowContext(ctx, `SELECT status,COALESCE(outcome,''),COALESCE(result_summary,'') FROM assignments WHERE id=? AND mission_id=? AND workspace_id=? AND assigned_to_id=? AND created_by_user_id=?`, assignment, mission, ws, agent, owner).Scan(&status, &outcome, &summary)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (status == "PENDING" || status == "RUNNING") {
		return "", false, errDemoRunPending
	}
	if err != nil {
		return "", false, err
	}
	h := orchestrator.ParseHandoff(summary)
	if status != "COMPLETED" || outcome != orchestrator.OutcomeNeedsHuman || !h.Parsed || h.Confidence != "low" {
		return "", false, nil
	}
	if linked == "" {
		res, err := tx.ExecContext(ctx, `UPDATE mission_tasks SET assignment_id=?,status='IN_PROGRESS' WHERE id=? AND mission_id=? AND status='PENDING' AND assignment_id IS NULL AND completion_assignment_id IS NULL`, assignment, task, mission)
		if err != nil {
			return "", false, err
		}
		n, err := res.RowsAffected()
		if err != nil || n != 1 {
			return "", false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", false, err
	}
	if err := r.missionCallback.OnAssignmentCompleted(ctx, assignment, status, summary, ""); err != nil {
		return "", false, err
	}
	err = r.db.QueryRowContext(ctx, `SELECT id FROM mission_tasks WHERE id=? AND mission_id=? AND status='AWAITING_APPROVAL' AND needs_review=1 AND completion_assignment_id=?`, task, mission, assignment).Scan(&task)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return task, true, err
}
