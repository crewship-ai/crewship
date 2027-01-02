package orchestrator

// Mission task completion + dependency cascade — handles
// OnAssignmentCompleted, dep-task failure propagation, and the
// final mission-completion check. Extracted from mission_tasks.go
// for readability; no behavioral change.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/missionactivity"
	"github.com/crewship-ai/crewship/internal/runauthority"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

func (e *MissionEngine) OnAssignmentCompleted(ctx context.Context, assignmentID, status, resultSummary, errorMessage string) error {
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var taskID, missionID, workspaceID string
	var assignedAgentID sql.NullString
	err = tx.QueryRowContext(ctx,
		`SELECT t.id,t.mission_id,t.assigned_agent_id,m.workspace_id FROM mission_tasks t JOIN missions m ON m.id=t.mission_id WHERE t.assignment_id=?`,
		assignmentID).Scan(&taskID, &missionID, &assignedAgentID, &workspaceID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil // assignment not linked to a mission task
		}
		return fmt.Errorf("lookup task for assignment %s: %w", assignmentID, err)
	}

	var applied sql.NullString
	var currentStatus string
	if err = tx.QueryRowContext(ctx, `SELECT completion_assignment_id,status FROM mission_tasks WHERE id=?`, taskID).Scan(&applied, &currentStatus); err != nil {
		return err
	}
	if applied.Valid && applied.String == assignmentID {
		if err = tx.Commit(); err != nil {
			return err
		}
		if currentStatus == "COMPLETED" {
			return e.unblockDependentTasks(ctx, missionID, taskID)
		}
		return nil
	}
	if currentStatus == "CANCELLED" || currentStatus == "COMPLETED" || currentStatus == "FAILED" {
		if _, err = tx.ExecContext(ctx, `UPDATE mission_tasks SET completion_assignment_id=? WHERE id=?`, assignmentID, taskID); err != nil {
			return err
		}
		return tx.Commit()
	}
	now := time.Now().UTC().Format(time.RFC3339)
	taskStatus := "COMPLETED"
	if status == "FAILED" || status == "TIMEOUT" {
		taskStatus = "FAILED"
	}
	if status == "CANCELLED" {
		// Tier 1 cooperative stop: the assignment's own terminal write
		// already deferred to cancel_requested_at (assignments_run.go's
		// finishAssignment) — mirror that here rather than mapping an
		// operator-requested stop to COMPLETED. In the common case Stop
		// already moved this task to CANCELLED directly, and the guard
		// added to the UPDATE below makes this branch a no-op; it matters
		// for the rarer path where this callback is the first terminal
		// writer to see the cancellation.
		taskStatus = "CANCELLED"
	}

	// A clean process exit is not task success. Consume the persisted outcome;
	// nullable legacy rows retain their historical technical-status behaviour.
	var outcome sql.NullString
	outcomeErr := tx.QueryRowContext(ctx, `SELECT outcome FROM assignments WHERE id=?`, assignmentID).Scan(&outcome)
	if outcomeErr != nil && !errors.Is(outcomeErr, sql.ErrNoRows) {
		return fmt.Errorf("load assignment outcome: %w", outcomeErr)
	}
	if status == "COMPLETED" && outcome.Valid {
		switch outcome.String {
		case OutcomeNeedsHuman:
			taskStatus = "AWAITING_APPROVAL"
		case OutcomePartial, OutcomeFailed:
			taskStatus = "FAILED"
		case OutcomeCancelled:
			taskStatus = "CANCELLED"
		}
	}

	// Parse structured handoff from FULL output before truncation.
	handoff := parseHandoff(resultSummary)

	// Compress result summary to prevent DB bloat (after handoff parsing).
	if len(resultSummary) > maxResultSummaryLen {
		resultSummary = resultSummary[:maxResultSummaryLen] + "\n...(truncated)"
	}

	if handoff.Parsed {
		e.logger.Info("structured handoff received",
			"task_id", taskID,
			"mission_id", missionID,
			"confidence", handoff.Confidence,
			"summary_len", len(handoff.Summary),
			"artifacts", handoff.Artifacts,
		)
		// Map confidence to numeric value and persist handoff + needs_review in one UPDATE.
		var confVal *float64
		needsReview := 0
		switch strings.ToLower(handoff.Confidence) {
		case "high":
			v := 0.9
			confVal = &v
		case "medium":
			v := 0.7
			confVal = &v
		case "low":
			v := 0.4
			confVal = &v
			needsReview = 1
		}
		if confVal != nil {
			if _, err := tx.ExecContext(ctx,
				`UPDATE mission_tasks SET confidence = ?, handoff_context = ?, needs_review = ? WHERE id = ?`,
				*confVal, handoff.Summary, needsReview, taskID); err != nil {
				return fmt.Errorf("persist handoff: %w", err)
			}
		}
		if needsReview == 1 {
			e.logger.Warn("task flagged for human review (low confidence)",
				"task_id", taskID, "mission_id", missionID)
		}
	} else if taskStatus == "COMPLETED" {
		e.logger.Warn("task completed without structured handoff",
			"task_id", taskID,
			"mission_id", missionID,
		)
	}

	// Auto-post agent comment on the issue with completion summary
	// What a restart cut off is told by the projection that closes it, and only
	// a person starts it again: nobody knows what it has already done.
	interrupted := status == "FAILED" && errorMessage == work.ReasonAssignmentInterrupted
	if assignedAgentID.Valid && !interrupted {
		var agentName string
		_ = tx.QueryRowContext(ctx, `SELECT name FROM agents WHERE id = ?`, assignedAgentID.String).Scan(&agentName)

		var commentBody string
		if taskStatus == "AWAITING_APPROVAL" {
			commentBody = fmt.Sprintf("**%s needs your input.**\n\n%s", agentName, handoff.Summary)
		} else if handoff.Parsed && handoff.Summary != "" && taskStatus == "COMPLETED" {
			commentBody = fmt.Sprintf("**%s completed their work** (confidence: %s)\n\n%s", agentName, handoff.Confidence, handoff.Summary)
			if handoff.Artifacts != "" {
				commentBody += "\n\n**Artifacts:** " + handoff.Artifacts
			}
		} else if taskStatus == "COMPLETED" {
			fallback := resultSummary
			if len(fallback) > 500 {
				fallback = fallback[:500] + "..."
			}
			if fallback != "" {
				commentBody = fmt.Sprintf("**%s completed their work**\n\n%s", agentName, fallback)
			} else {
				commentBody = fmt.Sprintf("**%s completed their work.**", agentName)
			}
		} else if taskStatus == "FAILED" {
			commentBody = fmt.Sprintf("**%s encountered an issue.**", agentName)
			if errorMessage != "" {
				commentBody += " Error: " + errorMessage
			}
		}
		if commentBody != "" {
			commentID := "assignment-comment:" + assignmentID
			written, commentErr := WriteAssignmentResultCommentTx(ctx, tx, assignmentID, workspaceID, missionID, assignedAgentID.String, commentID, commentBody, now)
			if commentErr != nil {
				if errors.Is(commentErr, runauthority.ErrUnavailable) || errors.Is(commentErr, runauthority.ErrIdentityMismatch) || errors.Is(commentErr, runauthority.ErrRequesterStale) {
					e.logger.Warn("mission result comment withheld", "assignment_id", assignmentID, "error", commentErr)
				} else {
					return commentErr
				}
			}
			if written {
				// Activity log — through missionactivity.Emit, the one
				// seq-allocating helper every mission_activity writer now goes
				// through (PRD-ISSUES-AND-ROUTINES-2026 §9.1, #2332/B1), rather
				// than a bare INSERT. This package cannot call the internal/api
				// emitter directly (internal/api already imports
				// internal/orchestrator, so the reverse import would cycle), so
				// — unlike assignments_run.go's two sites, which moved onto that
				// emitter — this one keeps writing the row itself and does not
				// gain a journal entry or hub nudge; it only gains a race-free
				// seq.
				action := "task_completed"
				if taskStatus == "FAILED" {
					action = "task_failed"
				} else if taskStatus == "AWAITING_APPROVAL" {
					action = "commented"
				}
				if _, err := missionactivity.EmitTx(ctx, tx, missionactivity.Entry{
					ID:        "assignment-activity:" + assignmentID,
					MissionID: missionID,
					ActorType: "agent",
					ActorID:   assignedAgentID.String,
					Action:    action,
					Details:   commentBody,
				}); err != nil {
					return err
				}
			}
		}
	}

	// Approval gate: check if this task requires human approval before unblocking dependents.
	if taskStatus == "COMPLETED" {
		taskStatus, err = e.checkApprovalGateQuery(ctx, tx, taskID, missionID)
		if err != nil {
			return err
		}
	}

	// Calculate task duration
	var startedAt sql.NullString
	tx.QueryRowContext(ctx, `SELECT started_at FROM mission_tasks WHERE id = ?`, taskID).Scan(&startedAt)
	var durationMs int64
	if startedAt.Valid {
		if st, err := time.Parse(time.RFC3339, startedAt.String); err == nil {
			durationMs = time.Since(st).Milliseconds()
		}
	}

	updates := `status = ?, updated_at = ?, completed_at = ?`
	args := []interface{}{taskStatus, now, now}
	if resultSummary != "" {
		updates += `, result_summary = ?`
		args = append(args, resultSummary)
	}
	if errorMessage != "" {
		updates += `, error_message = ?`
		args = append(args, errorMessage)
	}
	if durationMs > 0 {
		updates += `, duration_ms = ?`
		args = append(args, durationMs)
	}
	args = append(args, taskID)

	// Terminal-state guard (mirrors the one finalizeMission already has on
	// missions, mission.go:497's `AND status = 'IN_PROGRESS'`): without it,
	// a late completion for a task Stop already moved to CANCELLED — the
	// run kept going because there is no kill primitive for a shared crew
	// container — silently resurrected it to COMPLETED. AWAITING_APPROVAL
	// is deliberately NOT in this list: it is not terminal, and ApproveTask
	// above transitions out of it through its own guarded UPDATE.
	res, err := tx.ExecContext(ctx,
		`UPDATE mission_tasks SET `+updates+` WHERE id = ? AND status NOT IN ('CANCELLED', 'COMPLETED', 'FAILED')`, args...)
	if err != nil {
		return fmt.Errorf("update task %s: %w", taskID, err)
	}
	if n, raErr := res.RowsAffected(); raErr == nil && n == 0 {
		// Lost the terminal race — a Stop (or an earlier completion) already
		// finished this task. Nothing after this point may run: no retry, no
		// dependent-unblocking, no mission-completion check driven by a
		// status this write did not actually apply.
		e.logger.Info("task already terminal — dropping late completion",
			"task_id", taskID, "mission_id", missionID, "late_status", taskStatus)
		return nil
	}

	// Persistent callback effects and loop retries commit with one receipt.
	retried := false
	if taskStatus == "FAILED" && e.lc != nil && !interrupted {
		lc := *e.lc
		lc.db = tx
		retried, err = lc.RetryLoopBack(ctx, taskID, missionID)
		if err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE mission_tasks SET completion_assignment_id=? WHERE id=?`, assignmentID, taskID); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	// Circuit breaker: track consecutive failures per agent
	if assignedAgentID.Valid && !interrupted {
		e.cbMu.Lock()
		if taskStatus == "FAILED" {
			e.failures[assignedAgentID.String]++
			e.logger.Warn("agent failure tracked",
				"agent_id", assignedAgentID.String,
				"consecutive_failures", e.failures[assignedAgentID.String],
			)
		} else {
			delete(e.failures, assignedAgentID.String) // reset on success
		}
		e.cbMu.Unlock()
	}

	if retried {
		return nil
	}

	// Unblock dependent tasks (only for completed tasks)
	if taskStatus == "COMPLETED" {
		if err = e.unblockDependentTasks(ctx, missionID, taskID); err != nil {
			return err
		}
	}

	// Get mission state for broadcasting
	e.mu.Lock()
	ms := e.active[missionID]
	e.mu.Unlock()

	if ms != nil {
		e.broadcastTaskStatus(ms, taskID, taskStatus)

		agentSlug := ""
		e.db.QueryRowContext(ctx, `SELECT a.slug FROM mission_tasks mt JOIN agents a ON a.id = mt.assigned_agent_id WHERE mt.id = ?`, taskID).Scan(&agentSlug)

		e.pw.WriteEvent(ms.TraceID, ms.CrewSlug, ProgressEvent{
			Type:      "task_" + taskStatus,
			TaskID:    taskID,
			AgentSlug: agentSlug,
			Summary:   resultSummary,
			Error:     errorMessage,
		})

		// Notify workspace about pending approval for dashboard badge.
		if taskStatus == "AWAITING_APPROVAL" && e.hub != nil {
			e.hub.Broadcast("workspace:"+ms.WorkspaceID, ws.ServerMessage{
				Type:    "approval.required",
				Channel: "workspace:" + ms.WorkspaceID,
				Payload: map[string]string{
					"task_id":    taskID,
					"mission_id": missionID,
				},
			})
		}
	}

	e.logger.Info("task updated from assignment",
		"task_id", taskID,
		"mission_id", missionID,
		"status", taskStatus,
	)

	return nil
}

// checkApprovalGate determines whether a completed task should be held for human approval.

func (e *MissionEngine) failDependentTasks(ctx context.Context, missionID, failedTaskID, reason string) {
	visited := make(map[string]bool)
	e.failDependentTasksRecurse(ctx, missionID, failedTaskID, reason, visited)
}

func (e *MissionEngine) failDependentTasksRecurse(ctx context.Context, missionID, failedTaskID, reason string, visited map[string]bool) {
	if visited[failedTaskID] {
		return
	}
	visited[failedTaskID] = true

	rows, err := e.db.QueryContext(ctx,
		`SELECT id, depends_on FROM mission_tasks WHERE mission_id = ? AND status = 'BLOCKED'`, missionID)
	if err != nil {
		e.logger.Error("query blocked tasks for cascade", "error", err)
		return
	}

	var toFail []string
	for rows.Next() {
		var id, depsJSON string
		if err := rows.Scan(&id, &depsJSON); err != nil {
			continue
		}
		deps, parseErr := parseDependsOn(depsJSON)
		if parseErr != nil || len(deps) == 0 {
			continue
		}
		for _, d := range deps {
			if d == failedTaskID {
				toFail = append(toFail, id)
				break
			}
		}
	}
	rows.Close()

	now := time.Now().UTC().Format(time.RFC3339)
	e.mu.Lock()
	ms := e.active[missionID]
	e.mu.Unlock()

	batch := make([]string, 0, len(toFail))
	for _, id := range toFail {
		if visited[id] {
			continue
		}
		batch = append(batch, id)
	}
	if len(batch) == 0 {
		return
	}

	// One transaction per cascade level instead of one per row: the rows all
	// take the identical FAILED stamp, and SQLite's single writer lock was
	// being acquired N times to write it. All-or-nothing is also the honest
	// semantics — a half-failed dependency frontier leaves tasks BLOCKED on
	// something that will never complete.
	if err := e.updateTasksBatch(ctx,
		`status = 'FAILED', error_message = ?, updated_at = ?, completed_at = ?`,
		[]any{reason, now, now}, batch); err != nil {
		e.logger.Error("cascade fail tasks", "mission_id", missionID, "count", len(batch), "error", err)
		return
	}

	// Broadcasts and the next level go outside the transaction — the level is
	// committed before recursing, so the recursive BLOCKED query sees it.
	for _, id := range batch {
		if ms != nil {
			e.broadcastTaskStatus(ms, id, "FAILED")
		}
		e.failDependentTasksRecurse(ctx, missionID, id, reason, visited)
	}
}

// taskBatchChunk caps how many ids go into a single `id IN (...)` list.
// SQLite's default host-parameter ceiling is 999 and the SET clause spends a
// few of those slots; 400 is the same conservative chunk
// internal/journal/verify.go settled on for exactly this reason.
const taskBatchChunk = 400

// updateTasksBatch applies one SET clause to every id in ids inside a SINGLE
// transaction, chunked at taskBatchChunk ids per statement.
//
// SQLite allows exactly one writer database-wide, so a loop of standalone
// UPDATEs re-acquires that lock once per row and — worse — can stop halfway,
// leaving the mission's dependency graph in a state no caller expects. The
// callers here all stamp identical values on every row, so collapsing them
// into one statement is behaviour-preserving.
func (e *MissionEngine) updateTasksBatch(ctx context.Context, setClause string, setArgs []any, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return database.WithTx(ctx, e.db, func(tx *sql.Tx) error {
		for start := 0; start < len(ids); start += taskBatchChunk {
			end := start + taskBatchChunk
			if end > len(ids) {
				end = len(ids)
			}
			chunk := ids[start:end]
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
			args := make([]any, 0, len(setArgs)+len(chunk))
			args = append(args, setArgs...)
			for _, id := range chunk {
				args = append(args, id)
			}
			if _, err := tx.ExecContext(ctx,
				fmt.Sprintf(`UPDATE mission_tasks SET %s WHERE id IN (%s)`, setClause, placeholders),
				args...); err != nil {
				return err
			}
		}
		return nil
	})
}

// checkMissionCompletion checks if all tasks are in a terminal state
// and transitions the mission to REVIEW or FAILED accordingly.

func (e *MissionEngine) checkMissionCompletion(ctx context.Context, ms *missionState) error {
	tasks, err := e.loadTasks(ctx, ms.ID)
	if err != nil {
		return err
	}
	return e.checkMissionCompletionWithTasks(ctx, ms, tasks)
}

// checkMissionCompletionWithTasks is checkMissionCompletion over an
// already-loaded task snapshot, so the tick loop can load mission_tasks
// once and share the slice with the deadlock check. It only mutates the
// missions table (never mission_tasks rows), which is what makes sharing
// that snapshot with the subsequent deadlock check safe.
func (e *MissionEngine) checkMissionCompletionWithTasks(ctx context.Context, ms *missionState, tasks []TaskInfo) error {
	if handled, err := e.checkIssueExecution(ctx, ms); handled {
		return err
	}
	if len(tasks) == 0 {
		// No mission_tasks — check if lead planning completed and all assignments are done.
		// This handles the case where lead used /assign (creates assignments, not mission_tasks).
		e.mu.Lock()
		planned := ms.planningDispatched
		e.mu.Unlock()
		if !planned {
			return nil // lead planning hasn't started yet
		}
		// Check if all assignments for this mission are in terminal state
		var pending int
		_ = e.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM assignments WHERE group_id = ? AND status NOT IN ('COMPLETED','FAILED')`,
			ms.ID).Scan(&pending)
		if pending > 0 {
			return nil // assignments still running
		}
		// All assignments done — check if any exist at all
		var total int
		_ = e.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM assignments WHERE group_id = ?`, ms.ID).Scan(&total)
		if total == 0 {
			return nil // no assignments yet — still waiting
		}
		// All assignments terminal, but did any actually succeed? When EVERY
		// assignment failed and no mission_tasks were produced, the mission did
		// no real work — most commonly lead planning itself failed (e.g. the
		// crew container couldn't be provisioned). Moving such a mission to
		// REVIEW silently masks the failure: the issue looks "done" with no
		// output. Surface it as FAILED instead so the operator (and the inbox)
		// see the real outcome. A partial success (some assignment completed)
		// still goes to REVIEW — work happened and is worth reviewing.
		var failed int
		if err := e.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM assignments WHERE group_id = ? AND (status IN ('FAILED','TIMEOUT','CANCELLED') OR (outcome IS NOT NULL AND outcome NOT IN ('SUCCEEDED','NO_CHANGE','WORK_CREATED')))`, ms.ID).Scan(&failed); err != nil {
			// This count decides FAILED vs REVIEW; a swallowed error would
			// leave failed=0 and silently send an all-failed mission to review.
			return fmt.Errorf("count failed assignments for mission %s: %w", ms.ID, err)
		}
		newStatus := "REVIEW"
		if failed == total {
			newStatus = "FAILED"
		}
		e.logger.Info("lead planning complete, all assignments finished",
			"mission_id", ms.ID, "total_assignments", total, "failed", failed, "status", newStatus)
		if err := e.finalizeMission(ctx, ms, newStatus, "mission_"+newStatus); err != nil {
			return fmt.Errorf("update mission to %s: %w", newStatus, err)
		}
		e.logger.Info("mission completed", "mission_id", ms.ID, "status", newStatus)
		if newStatus == "REVIEW" {
			e.fireIssueReviewInboxNotification(ctx, ms)
		}
		return nil
	}

	allTerminal := true
	anyFailed := false
	for _, t := range tasks {
		switch t.Status {
		case "COMPLETED", "FAILED", "SKIPPED":
			if t.Status == "FAILED" {
				anyFailed = true
			}
		default:
			allTerminal = false
		}
	}

	if !allTerminal {
		return nil
	}

	newStatus := "REVIEW"
	if anyFailed {
		newStatus = "FAILED"
	}

	// completed_at was previously bound as sql.NullString{String: now,
	// Valid: true}; the driver sends a valid NullString as its plain string,
	// so finalizeMission's string binding is value-identical.
	if err := e.finalizeMission(ctx, ms, newStatus, "mission_"+newStatus); err != nil {
		return fmt.Errorf("update mission status: %w", err)
	}

	e.logger.Info("mission completed", "mission_id", ms.ID, "status", newStatus)
	if newStatus == "REVIEW" {
		// allTerminal+REVIEW path also lands in the user's "I need
		// to look at this" set. Original implementation only fired
		// the inbox notification on the lead-planning fast path
		// above; missions reaching REVIEW through this branch were
		// silently skipped. Same helper now covers both.
		e.fireIssueReviewInboxNotification(ctx, ms)
	}
	return nil
}

// fireIssueReviewInboxNotification creates the kind=message inbox row
// when an issue mission transitions to REVIEW, so the user gets a
// single jump-off point next to waitpoints and escalations. Best-
// effort: a SQL failure is logged + swallowed (the missions row is
// already updated; the inbox is a projection). Skips for non-issue
// mission types and missions without an identifier — neither has a
// meaningful "open the issue page" path.
func (e *MissionEngine) fireIssueReviewInboxNotification(ctx context.Context, ms *missionState) {
	var (
		missionTitle, missionIdentifier sql.NullString
		missionType                     sql.NullString
	)
	if err := e.db.QueryRowContext(ctx,
		`SELECT title, identifier, mission_type FROM missions WHERE id = ?`,
		ms.ID).Scan(&missionTitle, &missionIdentifier, &missionType); err != nil {
		e.logger.Warn("review inbox: lookup mission", "mission_id", ms.ID, "error", err)
		return
	}
	if !missionType.Valid || missionType.String != "issue" || !missionIdentifier.Valid {
		return
	}
	title := fmt.Sprintf("%s ready for review", missionIdentifier.String)
	body := ""
	if missionTitle.Valid {
		body = missionTitle.String
	}
	inbox.Insert(ctx, e.db, e.logger, inbox.Item{
		WorkspaceID: ms.WorkspaceID,
		Kind:        inbox.KindMessage,
		SourceID:    "issue_review_" + ms.ID,
		TargetRole:  "MANAGER",
		Title:       title,
		BodyMD:      body,
		SenderType:  "system",
		SenderName:  "Mission engine",
		Priority:    "medium",
		Blocking:    false,
		Payload: map[string]interface{}{
			"mission_id":       ms.ID,
			"issue_identifier": missionIdentifier.String,
			"new_status":       "REVIEW",
		},
	})
}

// unblockDependentTasks transitions BLOCKED tasks to PENDING when all deps are done.

func (e *MissionEngine) unblockDependentTasks(ctx context.Context, missionID, completedTaskID string) error {
	// Load every task's status for this mission in one scan, so dep-readiness checks
	// below are O(1) map lookups instead of one QueryRowContext per dep (was N*K queries).
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	statusRows, err := tx.QueryContext(ctx,
		`SELECT id, status, depends_on FROM mission_tasks WHERE mission_id = ?`,
		missionID)
	if err != nil {
		e.logger.Error("query mission tasks", "error", err)
		return err
	}

	type blockedTask struct {
		id   string
		deps []string
	}
	statusByID := make(map[string]string)
	var candidates []blockedTask
	for statusRows.Next() {
		var id, status, depsJSON string
		if err := statusRows.Scan(&id, &status, &depsJSON); err != nil {
			continue
		}
		statusByID[id] = status
		if status != "BLOCKED" {
			continue
		}
		deps, err := parseDependsOn(depsJSON)
		if err != nil || len(deps) == 0 {
			continue
		}
		hasDep := false
		for _, d := range deps {
			if d == completedTaskID {
				hasDep = true
				break
			}
		}
		if hasDep {
			candidates = append(candidates, blockedTask{id: id, deps: deps})
		}
	}
	if err = statusRows.Err(); err != nil {
		statusRows.Close()
		return err
	}
	statusRows.Close()

	now := time.Now().UTC().Format(time.RFC3339)
	ready := make([]string, 0, len(candidates))
	for _, bt := range candidates {
		allDone := true
		for _, d := range bt.deps {
			if statusByID[d] != "COMPLETED" {
				allDone = false
				break
			}
		}
		if allDone {
			ready = append(ready, bt.id)
		}
	}
	if len(ready) == 0 {
		return tx.Commit()
	}

	// One transaction for the whole frontier: every row takes the identical
	// PENDING stamp, and a per-row loop both re-took SQLite's single writer
	// lock N times and could unblock half a frontier before failing.
	for _, id := range ready {
		if _, err = tx.ExecContext(ctx, `UPDATE mission_tasks SET status='PENDING',updated_at=? WHERE id=? AND status='BLOCKED'`, now, id); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}

	// Fan-out notification happens after the commit — never inside the write
	// window.
	e.mu.Lock()
	ms := e.active[missionID]
	e.mu.Unlock()
	if ms == nil {
		return nil
	}
	for _, id := range ready {
		e.broadcastTaskStatus(ms, id, "PENDING")
		e.pw.WriteEvent(ms.TraceID, ms.CrewSlug, ProgressEvent{
			Type:   "task_unblocked",
			TaskID: id,
		})
	}
	return nil
}

// dispatchLeadPlanning sends the mission to the lead agent for autonomous task planning.
// The lead runs with full LEAD privileges (sidecar, crew context) so they can:
// 1. Analyze the mission objective
// 2. Break it into tasks using /mission/create or /assign
// 3. Assign tasks to crew members based on their skills
// The engine then picks up the created tasks on the next loop iteration.
