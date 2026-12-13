package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A held agent-created mission and its approval hold commit together. The
// mission used to commit first; when the hold write then failed and the
// compensating delete could not land either (a cancelled request context, or
// a crash), a PLANNING mission with no approvals_queue row was left behind,
// and the gate reads "no hold" as "may start".
func TestAutonomyGate_MissionCreate_HoldFailureLeavesNoMission(t *testing.T) {
	db, wsID, crewID, _, res := autonomyRig(t, "strict")
	leadID := seedAgentRow(t, db, "lead-atomic", wsID, crewID, "Lead", "lead-atomic", "LEAD")
	h := NewInternalMissionHandler(db, nil, nil, testLogger())
	h.SetAutonomyGate(res, nil)

	execOrFatal(t, db, `CREATE TRIGGER hold_block_enqueue BEFORE INSERT ON approvals_queue
		BEGIN SELECT RAISE(ABORT, 'enqueue fails'); END`)
	execOrFatal(t, db, `CREATE TRIGGER hold_block_compensation BEFORE DELETE ON missions
		BEGIN SELECT RAISE(ABORT, 'compensation cannot land'); END`)

	createBody := `{"title":"Atomic hold","lead_agent_id":"` + leadID +
		`","crew_id":"` + crewID + `","workspace_id":"` + wsID + `"}`
	rr := httptest.NewRecorder()
	h.Create(rr, boundInternalReq(http.MethodPost, "/", createBody, wsID, crewID))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("create status = %d, want 500; body=%s", rr.Code, rr.Body.String())
	}
	if n := gateCountRows(t, db, `SELECT COUNT(*) FROM missions WHERE title = 'Atomic hold'`); n != 0 {
		t.Fatalf("%d ungated mission(s) left without an approval hold", n)
	}
}
