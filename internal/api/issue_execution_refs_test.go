package api

import (
	"bytes"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
)

// seedRanIssueMission writes a mission shaped like an issue that ran and went
// through review: an issue_executions row whose review_task_id points at one
// of its mission_tasks, and a finished assignment whose issue_execution_id
// still points at that execution (assignments outlive the mission).
func seedRanIssueMission(t *testing.T, db *sql.DB, wsID, crewID, agentID, missionID, status string) {
	t.Helper()
	const ts = "2026-12-01T00:00:00Z"
	execOrFatal(t, db, `INSERT INTO missions (id, workspace_id, crew_id, lead_agent_id, trace_id, title, status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, 'Ran issue', ?, ?, ?)`, missionID, wsID, crewID, agentID, "trace-"+missionID, status, ts, ts)
	execOrFatal(t, db, `INSERT INTO mission_tasks (id, mission_id, assigned_agent_id, title, description, status, task_order, depends_on, created_at, updated_at)
		VALUES (?, ?, ?, 'Review', '', 'COMPLETED', 1, '[]', ?, ?)`, "task-"+missionID, missionID, agentID, ts, ts)
	execOrFatal(t, db, `INSERT INTO issue_executions (id, mission_id, work_revision, brief_revision, stage, reviewer_agent_id, review_task_id, created_at, updated_at)
		VALUES (?, ?, 0, 0, 'accepted', ?, ?, ?, ?)`, "exec-"+missionID, missionID, agentID, "task-"+missionID, ts, ts)
	execOrFatal(t, db, `INSERT INTO chats (id, agent_id, workspace_id, title, mode, status, started_at, created_at, updated_at)
		VALUES (?, ?, ?, 'Mission', 'MISSION', 'ACTIVE', ?, ?, ?)`, "chat-"+missionID, agentID, wsID, ts, ts, ts)
	execOrFatal(t, db, `INSERT INTO assignments (id, workspace_id, chat_id, assigned_by_id, assigned_to_id, task, status, mission_id, issue_execution_id, created_at)
		VALUES (?, ?, ?, ?, ?, 'work', 'COMPLETED', ?, ?, ?)`, "asg-"+missionID, wsID, "chat-"+missionID, agentID, agentID, missionID, "exec-"+missionID, ts)
}

func countExecRefRows(t *testing.T, db *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// Deleting a crew whose issue ran used to answer 500: the missions cascade
// removed an issue execution that a surviving assignment still pointed at.
func TestCrewDelete_CrewWithRanIssue(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	h := NewCrewHandler(db, newTestLogger())
	seedCrewRow(t, db, "crew-ran", wsID, "Ran", "ran")
	agentID := seedAgentRow(t, db, "agent-ran", wsID, "crew-ran", "Lead", "lead-ran", "LEAD")
	seedRanIssueMission(t, db, wsID, "crew-ran", agentID, "m-ran", "DONE")

	req := httptest.NewRequest("DELETE", "/api/v1/crews/crew-ran", nil)
	req.SetPathValue("crewId", "crew-ran")
	req = withWorkspaceUser(req, userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.Delete(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("delete status = %d, body: %s", rr.Code, rr.Body.String())
	}
	if n := countExecRefRows(t, db, `SELECT COUNT(*) FROM missions WHERE crew_id = 'crew-ran'`); n != 0 {
		t.Errorf("missions left = %d, want 0", n)
	}
	if n := countExecRefRows(t, db, `SELECT COUNT(*) FROM assignments WHERE id = 'asg-m-ran' AND issue_execution_id IS NULL`); n != 1 {
		t.Errorf("assignment must survive with its execution pointer cleared")
	}
}

// Re-creating a crew over a soft-deleted one with the same slug cascades the
// old crew's missions. A failed step used to be logged and committed, which
// kept the old crew's issue in place.
func TestCrewCreate_ReplacesSoftDeletedCrewWithRanIssue(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	h := NewCrewHandler(db, newTestLogger())
	seedCrewRow(t, db, "crew-old", wsID, "Old", "phoenix")
	agentID := seedAgentRow(t, db, "agent-old", wsID, "crew-old", "Lead", "lead-old", "LEAD")
	seedRanIssueMission(t, db, wsID, "crew-old", agentID, "m-old", "DONE")
	execOrFatal(t, db, `UPDATE crews SET deleted_at = '2026-12-02T00:00:00Z' WHERE id = 'crew-old'`)

	req := httptest.NewRequest("POST", "/api/v1/crews",
		bytes.NewBufferString(`{"name":"Phoenix","slug":"phoenix"}`))
	req = withWorkspaceUser(req, userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.Create(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body: %s", rr.Code, rr.Body.String())
	}
	if n := countExecRefRows(t, db, `SELECT COUNT(*) FROM missions WHERE id = 'm-old'`); n != 0 {
		t.Errorf("old crew's mission left behind")
	}
	if n := countExecRefRows(t, db, `SELECT COUNT(*) FROM mission_tasks WHERE mission_id = 'm-old'`); n != 0 {
		t.Errorf("old crew's tasks left behind")
	}
}

// Re-creating "ops" must not touch another deleted crew whose slug only
// looks like a renamed "ops" to LIKE, where "_" matches any character.
func TestCrewCreate_KeepsLookalikeDeletedCrew(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	h := NewCrewHandler(db, newTestLogger())
	seedCrewRow(t, db, "crew-other", wsID, "Other", "ops-deleted-archive")
	agentID := seedAgentRow(t, db, "agent-other", wsID, "crew-other", "Lead", "lead-other", "LEAD")
	seedRanIssueMission(t, db, wsID, "crew-other", agentID, "m-other", "DONE")
	execOrFatal(t, db, `UPDATE crews SET deleted_at = '2026-12-02T00:00:00Z' WHERE id = 'crew-other'`)

	req := httptest.NewRequest("POST", "/api/v1/crews",
		bytes.NewBufferString(`{"name":"Ops","slug":"ops"}`))
	req = withWorkspaceUser(req, userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.Create(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body: %s", rr.Code, rr.Body.String())
	}
	if n := countExecRefRows(t, db, `SELECT COUNT(*) FROM missions WHERE id = 'm-other'`); n != 1 {
		t.Errorf("another deleted crew's mission was removed")
	}
	if n := countExecRefRows(t, db, `SELECT COUNT(*) FROM mission_tasks WHERE mission_id = 'm-other'`); n == 0 {
		t.Errorf("another deleted crew's tasks were removed")
	}
	if n := countExecRefRows(t, db, `SELECT COUNT(*) FROM assignments WHERE issue_execution_id IS NOT NULL AND mission_id = 'm-other'`); n == 0 {
		t.Errorf("another deleted crew's execution pointers were cleared")
	}
}

// A cancelled issue that ran can be deleted through the mission route.
func TestMissionDelete_CancelledIssueThatRan(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	crewID := seedMissionCrew(t, db, wsID)
	leadID := seedMissionAgent(t, db, wsID, crewID, "lead-del", "LEAD")
	seedRanIssueMission(t, db, wsID, crewID, leadID, "m-cancelled", "CANCELLED")

	handler := NewMissionHandler(db, nil, nil, newTestLogger())
	req := httptest.NewRequest("DELETE", "/api/v1/crews/"+crewID+"/missions/m-cancelled", nil)
	req.SetPathValue("crewId", crewID)
	req.SetPathValue("missionId", "m-cancelled")
	req = req.WithContext(withWorkspace(withUser(req.Context(), &AuthUser{ID: userID}), wsID, "MANAGER"))
	rr := httptest.NewRecorder()
	handler.Delete(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body: %s", rr.Code, rr.Body.String())
	}
	if n := countExecRefRows(t, db, `SELECT COUNT(*) FROM missions WHERE id = 'm-cancelled'`); n != 0 {
		t.Errorf("mission still exists after delete")
	}
}
