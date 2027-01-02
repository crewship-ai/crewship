package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWorkspaceOverviewCountsOnlyOpenIssues(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	crewID := seedTestCrew(t, db, wsID)
	const agentID = "overview-lead"
	execOrFatal(t, db, `INSERT INTO agents (id, workspace_id, crew_id, name, slug) VALUES (?, ?, ?, 'Lead', 'overview-lead')`, agentID, wsID, crewID)
	add := func(id, kind, status string) {
		execOrFatal(t, db, `INSERT INTO missions (id, workspace_id, crew_id, lead_agent_id, trace_id, title, status, mission_type)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, id, wsID, crewID, agentID, "trace-"+id, id, status, kind)
	}
	for _, status := range []string{"BACKLOG", "IN_PROGRESS", "FAILED", "DONE", "CANCELLED", "DUPLICATE", "COMPLETED"} {
		add("issue-"+status, "issue", status)
	}
	add("orchestration", "orchestration", "IN_PROGRESS")

	rr := httptest.NewRecorder()
	(&InternalHandler{db: db, logger: newTestLogger()}).WorkspaceOverview(rr,
		httptest.NewRequest("GET", "/api/v1/internal/workspace/overview?workspace_id="+wsID, nil))
	var got struct {
		OpenIssues int `json:"open_issues"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil || rr.Code != http.StatusOK {
		t.Fatalf("overview = %d %v %s", rr.Code, err, rr.Body.String())
	}
	if got.OpenIssues != 3 {
		t.Fatalf("open issues = %d, want 3 (backlog, in progress, failed)", got.OpenIssues)
	}
}
