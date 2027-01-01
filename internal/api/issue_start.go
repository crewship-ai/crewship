package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

// issueWorkStart is one hand-over of an issue to its delegate. The caller has
// already settled who may start it and set the issue's origin.
type issueWorkStart struct {
	MissionID, Identifier, WorkspaceID, Title, Description string
	LeadAgentID, DelegateAgentID                           string
	// Set when an agent hands the work over; empty for a person.
	Scope                        delegationScope
	DelegatedBy, DelegatedChatID string
}

// issueStartRefusal says why the work was not started. The issue is unchanged.
type issueStartRefusal struct {
	status int
	text   string
}

func (e *issueStartRefusal) Error() string { return e.text }

func writeIssueStartError(w http.ResponseWriter, r *http.Request, logger *slog.Logger, err error) {
	var refusal *issueStartRefusal
	if errors.As(err, &refusal) {
		writeProblem(w, r, refusal.status, refusal.text)
		return
	}
	internalError(w, r, logger, "start issue", err)
}

// admitIssueWork writes one round of work on an issue: its chat, execution and
// task, and the move to IN_PROGRESS. A person's Start and an agent's
// start_issue both end here. The caller commits and wakes the mission engine.
func admitIssueWork(ctx context.Context, tx *sql.Tx, logger *slog.Logger, in issueWorkStart) error {
	// 3. Validate delegate (F62): pre-A10 this checked only that
	// assignee_id EXISTED, which passed for a user-owner with no agent
	// delegate at all, or for an assignee_id whose row had since been
	// hard-deleted or soft-deleted — the mission_task insert below then
	// carried a dangling assigned_agent_id, or the LEAD-planning branch
	// silently ran nothing. delegate_agent_id is a typed FK to agents(id)
	// (ON DELETE SET NULL), so "it exists" is now a real question about an
	// agent specifically, not about either half of the old polymorphic
	// assignee — and existence still isn't executability, so the row is
	// re-checked against deleted_at and PENDING_REVIEW below.
	if in.DelegateAgentID == "" {
		return &issueStartRefusal{http.StatusBadRequest, errIssueStartNoDelegate.Error()}
	}
	var delegateSlug, delegateStatus, assigneeRole string
	err := tx.QueryRowContext(ctx,
		`SELECT slug, COALESCE(status, ''), COALESCE(agent_role, '') FROM agents WHERE id = ? AND deleted_at IS NULL`,
		in.DelegateAgentID).Scan(&delegateSlug, &delegateStatus, &assigneeRole)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return &issueStartRefusal{http.StatusBadRequest, errIssueStartDelegateNotAgent.Error()}
		}
		return fmt.Errorf("start issue: validate delegate: %w", err)
	}
	// A HELD agent (PENDING_REVIEW — created or hired by another agent,
	// awaiting operator approval) is not executable either; refuseHeldAgent
	// is the same predicate DispatchMention uses to keep a held agent from
	// being woken by a mention (assignments.go).
	if hErr := refuseHeldAgent(delegateSlug, delegateStatus); hErr != nil {
		return &issueStartRefusal{http.StatusBadRequest, hErr.Error()}
	}

	// 3b. Create synthetic chat so assignments can reference it (FK on chat_id)
	var chatExists int
	_ = tx.QueryRowContext(ctx, `SELECT 1 FROM chats WHERE id = ?`, in.MissionID).Scan(&chatExists)
	if chatExists == 0 {
		chatNow := time.Now().UTC().Format(time.RFC3339)
		_, err = tx.ExecContext(ctx, `
			INSERT INTO chats (id, agent_id, workspace_id, title, mode, status, started_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'MISSION', 'ACTIVE', ?, ?, ?)`,
			in.MissionID, in.LeadAgentID, in.WorkspaceID, "Issue: "+in.Title, chatNow, chatNow, chatNow)
		if err != nil {
			logger.Error("start issue: create synthetic chat", "error", err)
			return &issueStartRefusal{http.StatusInternalServerError, "Failed to prepare issue execution"}
		}
	}

	// Each start owns a durable review round; historical runs cannot satisfy it.
	executionID := generateCUID()
	executionNow := time.Now().UTC().Format(time.RFC3339)
	_, err = tx.ExecContext(ctx, `INSERT INTO issue_executions(id,mission_id,work_revision,brief_revision,stage,reviewer_agent_id,created_at,updated_at,delegation_depth,delegated_by_agent_id,delegated_chat_id,delegated_parent_id)
 SELECT ?,mission_id,revision,brief_revision,'working',?,?,?,?,?,?,? FROM issue_work WHERE mission_id=?`, executionID, in.LeadAgentID, executionNow, executionNow,
		in.Scope.Depth, in.DelegatedBy, in.DelegatedChatID, in.Scope.ParentID, in.MissionID)
	if err != nil {
		return fmt.Errorf("start: execution: %w", err)
	}

	// 4. Reset existing tasks to PENDING or create new one
	var taskCount int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM mission_tasks WHERE mission_id = ?`, in.MissionID).Scan(&taskCount); err != nil {
		return fmt.Errorf("start: count tasks: %w", err)
	}
	if taskCount > 0 {
		// Reset existing tasks for re-run
		resetNow := time.Now().UTC().Format(time.RFC3339)
		// A start whose tasks were not reset would report success and do nothing.
		if _, err = tx.ExecContext(ctx, `
			UPDATE mission_tasks SET status = 'PENDING', started_at = NULL, completed_at = NULL,
			duration_ms = NULL, result_summary = NULL, error_message = NULL, assignment_id = NULL,
			iteration = COALESCE(iteration, 0) + 1, updated_at = ?
			WHERE mission_id = ? AND status NOT IN ('COMPLETED','SKIPPED')`, resetNow, in.MissionID); err != nil {
			return fmt.Errorf("start: reset tasks: %w", err)
		}
	} else {
		// If the delegate is a LEAD agent, skip creating a default task so
		// the mission engine triggers lead planning (with sidecar and crew
		// context for delegation). assigneeRole was already resolved by
		// the delegate validation above (step 3) — no second query needed.
		if assigneeRole == "LEAD" {
			logger.Info("start issue: LEAD delegate — skipping default task for lead planning",
				"issue", in.Identifier, "delegate", in.DelegateAgentID)
		} else {
			taskID := generateCUID()
			now := time.Now().UTC().Format(time.RFC3339)
			_, err = tx.ExecContext(ctx, `
				INSERT INTO mission_tasks (id, mission_id, assigned_agent_id, title, description, status, task_order, depends_on, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, 'PENDING', 1, '[]', ?, ?)`,
				taskID, in.MissionID, in.DelegateAgentID, in.Title, in.Description, now, now)
			if err != nil {
				logger.Error("start issue: create task", "error", err)
				return &issueStartRefusal{http.StatusInternalServerError, "Failed to create task"}
			}
		}
	}

	// Returning a previously completed issue creates an actual corrective step.
	var pendingTasks int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM mission_tasks WHERE mission_id=? AND status NOT IN ('COMPLETED','SKIPPED')`, in.MissionID).Scan(&pendingTasks); err != nil {
		return fmt.Errorf("start: pending tasks: %w", err)
	}
	if taskCount > 0 && pendingTasks == 0 {
		// Only a person who may direct the agent can say what to correct, and
		// only since the last start that finished: what was asked before it is
		// done. Every other comment still reaches the agent in the discussion.
		comment, err := latestDirectingComment(ctx, tx, in.MissionID, executionID, in.DelegateAgentID, in.WorkspaceID)
		if err != nil {
			return fmt.Errorf("start: last comment: %w", err)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO mission_tasks(id,mission_id,assigned_agent_id,title,description,status,task_order,depends_on,created_at,updated_at)
 SELECT ?,id,delegate_agent_id,title,COALESCE(description,'') || char(10) || ?,'PENDING',COALESCE((SELECT MAX(task_order)+1 FROM mission_tasks WHERE mission_id=missions.id),1),'[]',?,? FROM missions WHERE id=?`, generateCUID(), comment, executionNow, executionNow, in.MissionID)
		if err != nil {
			return fmt.Errorf("start: corrective task: %w", err)
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE mission_tasks SET issue_execution_id=? WHERE mission_id=? AND status NOT IN ('COMPLETED','SKIPPED')`, executionID, in.MissionID); err != nil {
		return fmt.Errorf("start: task execution: %w", err)
	}

	// 5. Update status → IN_PROGRESS (atomic CAS)
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := tx.ExecContext(ctx, `
		UPDATE missions SET status = 'IN_PROGRESS', updated_at = ? WHERE id = ? AND status IN ('BACKLOG', 'TODO')`,
		now, in.MissionID)
	if err != nil {
		return fmt.Errorf("start issue: update status: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return &issueStartRefusal{http.StatusConflict, "Issue was already started by another request"}
	}
	return nil
}
