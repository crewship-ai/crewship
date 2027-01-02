package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

// Restart resets a FAILED/CANCELLED/REVIEW/DONE mission: resets non-completed tasks,
// increments their iteration, and re-starts. Completed tasks stay completed (no re-run).
// DONE, not COMPLETED — B13 (#2370) retired COMPLETED from missions.status;
// see internal/statuses/transitions.go.
func (h *MissionHandler) Restart(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "create") {
		return
	}

	crewID := r.PathValue("crewId")
	missionID := r.PathValue("missionId")
	wsID := WorkspaceIDFromContext(r.Context())

	now := time.Now().UTC().Format(time.RFC3339)

	// Atomic CAS: only restart from terminal states (prevents restarting transient states like RESUMING)
	res, err := h.db.ExecContext(r.Context(),
		`UPDATE missions SET status = 'PLANNING', updated_at = ?, completed_at = NULL
		 WHERE id = ? AND crew_id = ? AND workspace_id = ? AND status IN ('DONE', 'FAILED', 'CANCELLED')`,
		now, missionID, crewID, wsID)
	if err != nil {
		internalError(w, r, h.logger, "restart: claim mission", err)
		return
	}
	claimed, err := res.RowsAffected()
	if err != nil {
		internalError(w, r, h.logger, "restart: check rows affected", err)
		return
	}
	if claimed == 0 {
		var currentStatus string
		qErr := h.db.QueryRowContext(r.Context(),
			`SELECT status FROM missions WHERE id = ? AND crew_id = ? AND workspace_id = ?`,
			missionID, crewID, wsID).Scan(&currentStatus)
		if qErr != nil {
			writeProblem(w, r, http.StatusNotFound, "Mission not found")
			return
		}
		writeProblem(w, r, http.StatusConflict,
			fmt.Sprintf("cannot restart mission in %s state", currentStatus))
		return
	}

	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "Internal server error")
		return
	}
	defer tx.Rollback() //nolint:errcheck

	// Reset FAILED/PENDING/BLOCKED/SKIPPED tasks; increment iteration; clear errors
	// (mission status already set to PLANNING by atomic CAS above)
	if _, err = tx.ExecContext(r.Context(),
		`UPDATE mission_tasks SET
			status = CASE WHEN depends_on = '[]' OR depends_on IS NULL THEN 'PENDING' ELSE 'BLOCKED' END,
			iteration = COALESCE(iteration, 0) + 1,
			error_message = NULL,
			result_summary = CASE WHEN status = 'COMPLETED' THEN result_summary ELSE NULL END,
			started_at = NULL,
			completed_at = NULL,
			duration_ms = NULL,
			assignment_id = NULL,
			approval_status = NULL,
			approved_by = NULL,
			approved_at = NULL,
			updated_at = ?
		WHERE mission_id = ? AND status != 'COMPLETED'`,
		now, missionID); err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "Failed to reset tasks")
		return
	}

	if err = tx.Commit(); err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "Internal server error")
		return
	}

	// Post-reset: unblock tasks whose dependencies are all COMPLETED.
	// The SQL above blindly sets tasks with deps to BLOCKED, but some deps
	// may already be COMPLETED (they were not reset). Unblock those now.
	h.unblockCompletedDeps(r, missionID)

	broadcastWorkspaceEvent(h.hub, wsID, "mission.updated",
		map[string]interface{}{"id": missionID, "crew_id": crewID, "status": "PLANNING"})

	writeJSON(w, http.StatusOK, map[string]string{"id": missionID, "status": "PLANNING"})
}

// Resume restarts a FAILED mission from the point of failure. Only the FAILED
// task(s) and their downstream dependents are reset; COMPLETED tasks stay.
// The DAG engine is started automatically — no separate Start call needed.
func (h *MissionHandler) Resume(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "create") {
		return
	}

	crewID := r.PathValue("crewId")
	missionID := r.PathValue("missionId")
	wsID := WorkspaceIDFromContext(r.Context())

	// Answer 404/409 before taking the writer lock. The claim below
	// re-checks the status.
	var preStatus string
	if err := h.db.QueryRowContext(r.Context(),
		`SELECT status FROM missions WHERE id = ? AND crew_id = ? AND workspace_id = ?`,
		missionID, crewID, wsID).Scan(&preStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeProblem(w, r, http.StatusNotFound, "Mission not found")
			return
		}
		internalError(w, r, h.logger, "resume: load mission", err)
		return
	}
	if preStatus != "FAILED" {
		writeProblem(w, r, http.StatusConflict,
			fmt.Sprintf("can only resume FAILED missions, current status: %s", preStatus))
		return
	}

	// One write transaction claims the FAILED mission, reads its tasks and
	// resets them. The claim is a compare-and-swap on status = 'FAILED', so
	// two concurrent Resume requests cannot both reset the same tasks, and
	// nothing is committed until the whole reset is: a crash part-way
	// leaves the mission FAILED and resumable, never in a half-claimed state.
	now := time.Now().UTC().Format(time.RFC3339)
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "Internal server error")
		return
	}
	defer tx.Rollback() //nolint:errcheck

	res, err := tx.ExecContext(r.Context(),
		`UPDATE missions SET status = 'IN_PROGRESS', updated_at = ?, completed_at = NULL
		WHERE id = ? AND crew_id = ? AND workspace_id = ? AND status = 'FAILED'`,
		now, missionID, crewID, wsID)
	if err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "Failed to update mission")
		return
	}
	claimed, err := res.RowsAffected()
	if err != nil {
		internalError(w, r, h.logger, "resume: check rows affected", err)
		return
	}
	if claimed == 0 {
		// Either not found or not in FAILED state — check which
		var currentStatus string
		qErr := tx.QueryRowContext(r.Context(),
			`SELECT status FROM missions WHERE id = ? AND crew_id = ? AND workspace_id = ?`,
			missionID, crewID, wsID).Scan(&currentStatus)
		if qErr != nil {
			writeProblem(w, r, http.StatusNotFound, "Mission not found")
			return
		}
		writeProblem(w, r, http.StatusConflict,
			fmt.Sprintf("can only resume FAILED missions, current status: %s", currentStatus))
		return
	}

	// Collect all tasks to build dependency graph
	type taskRow struct {
		ID        string
		Status    string
		DependsOn string
	}
	rows, err := tx.QueryContext(r.Context(),
		`SELECT id, status, COALESCE(depends_on, '[]') FROM mission_tasks WHERE mission_id = ?`, missionID)
	if err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "Internal server error")
		return
	}
	var tasks []taskRow
	for rows.Next() {
		var t taskRow
		if err := rows.Scan(&t.ID, &t.Status, &t.DependsOn); err != nil {
			rows.Close()
			writeProblem(w, r, http.StatusInternalServerError, "Internal server error")
			return
		}
		tasks = append(tasks, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "Internal server error")
		return
	}

	// Validate the graph read in this transaction (deps may have been
	// modified while FAILED), so the check and the reset see the same tasks.
	if h.missionEngine != nil {
		graph := make([]resumeDAGTask, len(tasks))
		for i, t := range tasks {
			graph[i] = resumeDAGTask{ID: t.ID, DependsOn: t.DependsOn}
		}
		if dagErr := validateResumeDAG(graph); dagErr != nil {
			h.logger.Error("resume: invalid DAG", "error", dagErr, "mission_id", missionID)
			writeProblem(w, r, http.StatusBadRequest, "Invalid task DAG: "+dagErr.Error())
			return
		}
	}

	// Build reverse dependency map: taskID -> list of tasks that depend on it
	reverseDeps := make(map[string][]string)
	for _, t := range tasks {
		deps := parseDependencyJSON(t.DependsOn)
		for _, dep := range deps {
			reverseDeps[dep] = append(reverseDeps[dep], t.ID)
		}
	}

	// Find FAILED and AWAITING_APPROVAL tasks and cascade downstream via BFS
	toReset := make(map[string]bool)
	queue := []string{}
	for _, t := range tasks {
		if t.Status == "FAILED" || t.Status == "AWAITING_APPROVAL" {
			toReset[t.ID] = true
			queue = append(queue, t.ID)
		}
	}
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		for _, child := range reverseDeps[curr] {
			if !toReset[child] {
				toReset[child] = true
				queue = append(queue, child)
			}
		}
	}

	if len(toReset) == 0 {
		writeProblem(w, r, http.StatusBadRequest, "No failed tasks to resume from")
		return
	}

	// Reset the identified tasks
	resetIDs := make([]string, 0, len(toReset))
	for id := range toReset {
		resetIDs = append(resetIDs, id)
	}

	// Build task status map for checking deps
	statusMap := make(map[string]string)
	for _, t := range tasks {
		if toReset[t.ID] {
			statusMap[t.ID] = "RESET"
		} else {
			statusMap[t.ID] = t.Status
		}
	}

	// Parse deps map
	depsMap := make(map[string][]string)
	for _, t := range tasks {
		depsMap[t.ID] = parseDependencyJSON(t.DependsOn)
	}

	resetStatusMap := make(map[string]string, len(resetIDs))
	priorRows := make(map[string][]any, len(resetIDs))
	for _, id := range resetIDs {
		// Kept so a failed engine start can put back exactly what this
		// reset clears.
		prior := make([]any, len(resumeResetColumns))
		ptrs := make([]any, len(prior))
		for i := range prior {
			ptrs[i] = &prior[i]
		}
		if err = tx.QueryRowContext(r.Context(),
			`SELECT `+strings.Join(resumeResetColumns, ", ")+` FROM mission_tasks WHERE id = ?`, id).Scan(ptrs...); err != nil {
			writeProblem(w, r, http.StatusInternalServerError, "Failed to reset task")
			return
		}
		priorRows[id] = prior
		// Determine correct initial status: PENDING if all deps are COMPLETED, BLOCKED otherwise
		newStatus := "PENDING"
		for _, dep := range depsMap[id] {
			if statusMap[dep] != "COMPLETED" {
				newStatus = "BLOCKED"
				break
			}
		}
		resetStatusMap[id] = newStatus
		if _, err = tx.ExecContext(r.Context(),
			`UPDATE mission_tasks SET
				status = ?,
				iteration = COALESCE(iteration, 0) + 1,
				error_message = NULL,
				result_summary = NULL,
				started_at = NULL,
				completed_at = NULL,
				duration_ms = NULL,
				assignment_id = NULL,
				approval_status = NULL,
				approved_by = NULL,
				approved_at = NULL,
				updated_at = ?
			WHERE id = ?`,
			newStatus, now, id); err != nil {
			writeProblem(w, r, http.StatusInternalServerError, "Failed to reset task")
			return
		}
	}

	if err = tx.Commit(); err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "Internal server error")
		return
	}

	// Start DAG engine immediately. If this fails, roll back to FAILED.
	if h.missionEngine != nil {
		if err := h.missionEngine.StartMission(context.Background(), missionID); err != nil {
			h.logger.Error("resume: mission engine start failed, rolling back", "error", err, "mission_id", missionID)
			// Restore FAILED and the reset tasks' prior states, but only over
			// what this handler committed, never over a newer state. Without
			// the task half a FAILED mission is left with no FAILED task and
			// every later Resume is refused.
			if rbErr := h.rollbackResume(missionID, now, resetStatusMap, priorRows); rbErr != nil {
				h.logger.Error("resume: rollback after engine failure", "error", rbErr, "mission_id", missionID)
			}
			writeProblem(w, r, http.StatusInternalServerError, "Failed to start mission engine")
			return
		}
	}

	broadcastWorkspaceEvent(h.hub, wsID, "mission.updated",
		map[string]interface{}{"id": missionID, "crew_id": crewID, "status": "IN_PROGRESS"})
	for _, id := range resetIDs {
		broadcastWorkspaceEvent(h.hub, wsID, "task.updated",
			map[string]string{"id": id, "mission_id": missionID, "status": resetStatusMap[id]})
	}

	h.logger.Info("mission resumed from failure",
		"mission_id", missionID,
		"reset_tasks", len(toReset),
	)

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"id":          missionID,
		"status":      "IN_PROGRESS",
		"reset_tasks": len(toReset),
	})
}

// Clone creates a deep copy of a mission with all its tasks, assigning new IDs.
func (h *MissionHandler) Clone(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "create") {
		return
	}

	crewID := r.PathValue("crewId")
	missionID := r.PathValue("missionId")
	wsID := WorkspaceIDFromContext(r.Context())

	// Read original mission
	var m struct {
		Title       string
		Description sql.NullString
		LeadAgentID string
		Template    sql.NullString
	}
	err := h.db.QueryRowContext(r.Context(),
		`SELECT title, description, lead_agent_id, workflow_template
		 FROM missions WHERE id = ? AND crew_id = ? AND workspace_id = ?`,
		missionID, crewID, wsID).Scan(&m.Title, &m.Description, &m.LeadAgentID, &m.Template)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeProblem(w, r, http.StatusNotFound, "Mission not found")
			return
		}
		writeProblem(w, r, http.StatusInternalServerError, "Internal server error")
		return
	}

	// Read original tasks
	type taskRow struct {
		ID          string
		AgentID     sql.NullString
		Title       string
		Description sql.NullString
		TaskOrder   int
		DependsOn   string
		MaxIter     sql.NullInt64
	}
	rows, err := h.db.QueryContext(r.Context(),
		`SELECT id, assigned_agent_id, title, description, task_order, COALESCE(depends_on, '[]'), max_iterations
		 FROM mission_tasks WHERE mission_id = ? ORDER BY task_order`, missionID)
	if err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "Internal server error")
		return
	}
	var origTasks []taskRow
	for rows.Next() {
		var t taskRow
		if err := rows.Scan(&t.ID, &t.AgentID, &t.Title, &t.Description, &t.TaskOrder, &t.DependsOn, &t.MaxIter); err != nil {
			rows.Close()
			writeProblem(w, r, http.StatusInternalServerError, "Internal server error")
			return
		}
		origTasks = append(origTasks, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "Internal server error")
		return
	}

	// Create new IDs and remap dependencies
	newMissionID := generateCUID()
	idMap := make(map[string]string) // oldID -> newID
	for _, t := range origTasks {
		idMap[t.ID] = generateCUID()
	}

	now := time.Now().UTC().Format(time.RFC3339)

	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "Internal server error")
		return
	}
	defer tx.Rollback() //nolint:errcheck

	// Create synthetic chat (same pattern as Create)
	if _, err = tx.ExecContext(r.Context(),
		`INSERT INTO chats (id, agent_id, workspace_id, title, mode, status, started_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, 'MISSION', 'ACTIVE', ?, ?, ?)`,
		newMissionID, m.LeadAgentID, wsID, "Mission: "+m.Title+" (clone)", now, now, now); err != nil {
		h.logger.Error("create synthetic chat for clone", "error", err)
		writeProblem(w, r, http.StatusInternalServerError, "Failed to create mission")
		return
	}

	// Insert new mission
	traceID := "mission-" + generateCUID()
	if _, err = tx.ExecContext(r.Context(),
		`INSERT INTO missions (id, workspace_id, crew_id, lead_agent_id, trace_id, title, description,
		 status, workflow_template, created_by_user_id, authored_via, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 'PLANNING', ?, NULLIF(?,''),
		 (SELECT 'user_api' FROM missions m WHERE m.id=? AND m.workspace_id=? AND `+chataudience.MissionSharedSQL("m")+`), ?, ?)`,
		newMissionID, wsID, crewID, m.LeadAgentID, traceID,
		m.Title+" (copy)", m.Description, m.Template, runViewer(r), missionID, wsID, now, now); err != nil {
		h.logger.Error("clone mission insert", "error", err)
		writeProblem(w, r, http.StatusInternalServerError, "Failed to clone mission")
		return
	}

	// Insert cloned tasks with remapped dependencies
	for _, t := range origTasks {
		newTaskID := idMap[t.ID]
		newDeps := remapDependencies(t.DependsOn, idMap)
		status := "PENDING"
		if newDeps != "[]" {
			status = "BLOCKED"
		}
		if _, err = tx.ExecContext(r.Context(),
			`INSERT INTO mission_tasks (id, mission_id, assigned_agent_id, title, description,
			 status, task_order, depends_on, max_iterations, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			newTaskID, newMissionID, t.AgentID, t.Title, t.Description,
			status, t.TaskOrder, newDeps, t.MaxIter, now, now); err != nil {
			h.logger.Error("clone task insert", "error", err)
			writeProblem(w, r, http.StatusInternalServerError, "Failed to clone task")
			return
		}
	}

	if err = tx.Commit(); err != nil {
		writeProblem(w, r, http.StatusInternalServerError, "Internal server error")
		return
	}

	broadcastWorkspaceEvent(h.hub, wsID, "mission.created",
		map[string]interface{}{"id": newMissionID, "crew_id": crewID, "status": "PLANNING"})

	writeJSON(w, http.StatusCreated, map[string]string{"id": newMissionID, "status": "PLANNING"})
}

// resumeResetColumns are the mission_tasks columns Resume clears or bumps.
// status must stay first: the rollback matches on it.
var resumeResetColumns = []string{
	"status", "iteration", "error_message", "result_summary", "started_at", "completed_at",
	"duration_ms", "assignment_id", "approval_status", "approved_by", "approved_at", "updated_at",
}

// rollbackResume undoes a committed Resume whose engine start failed. The
// mission returns to FAILED only from the IN_PROGRESS Resume set. Each task
// gets back every column the reset changed, only while it still holds the
// status Resume gave it and the iteration Resume bumped it to.
func (h *MissionHandler) rollbackResume(missionID, now string, resetStatus map[string]string, priorRows map[string][]any) error {
	ctx := context.Background()
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx,
		`UPDATE missions SET status = 'FAILED', updated_at = ? WHERE id = ? AND status = 'IN_PROGRESS'`,
		now, missionID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	sets := make([]string, len(resumeResetColumns))
	for i, c := range resumeResetColumns {
		sets[i] = c + " = ?"
	}
	update := `UPDATE mission_tasks SET ` + strings.Join(sets, ", ") +
		` WHERE id = ? AND mission_id = ? AND status = ? AND iteration = COALESCE(?, 0) + 1`
	for id, reset := range resetStatus {
		prior := priorRows[id]
		args := append(append([]any{}, prior...), id, missionID, reset, prior[1])
		if _, err := tx.ExecContext(ctx, update, args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}
