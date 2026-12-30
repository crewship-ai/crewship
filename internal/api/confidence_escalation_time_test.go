package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// An auto-escalation from the confidence gate must store created_at in the
// same RFC 3339 form as every other escalation. The space form sorted below
// 'T' at position 10, so the standup's `created_at >= since` dropped every
// auto-escalation raised later on since's calendar day.
func TestConfidenceAutoEscalation_CreatedAtIsRFC3339AndInStandup(t *testing.T) {
	h, userID, wsID, crewID, leadID, workerID := newQueryHandler(t)
	missionID := generateCUID()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO chats(id,agent_id,workspace_id,mode,status) VALUES (?, ?, ?, 'MISSION', 'ACTIVE')`, []any{missionID, leadID, wsID}},
		{`UPDATE crews SET escalation_config='{"require_approval_below":0.5}' WHERE id=?`, []any{crewID}},
		{`INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,status,created_at,updated_at)
			VALUES (?, ?, ?, ?, ?, 'M', 'IN_PROGRESS', datetime('now'), datetime('now'))`, []any{missionID, wsID, crewID, leadID, "trace-" + missionID}},
		{`INSERT INTO mission_tasks(id,mission_id,assigned_agent_id,title,status,task_order,depends_on,created_at,updated_at)
			VALUES (?, ?, ?, 'T', 'IN_PROGRESS', 1, '[]', datetime('now'), datetime('now'))`, []any{generateCUID(), missionID, workerID}},
	} {
		if _, err := h.db.Exec(q.sql, q.args...); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}

	// A standup window that starts one second ago, on the same calendar day.
	since := time.Now().UTC().Add(-time.Second).Format(time.RFC3339)
	req := httptest.NewRequest("POST", "/", bytes.NewBufferString(`{"agent_id":"`+workerID+`","crew_id":"`+crewID+`","confidence":0.2,"reason":"low"}`))
	rr := httptest.NewRecorder()
	h.ReportConfidence(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}

	var createdAt string
	if err := h.db.QueryRow(`SELECT created_at FROM escalations WHERE crew_id = ?
		AND json_extract(metadata,'$.source') = 'auto_confidence_gate'`, crewID).Scan(&createdAt); err != nil {
		t.Fatalf("load auto-escalation: %v", err)
	}
	if _, err := time.Parse(time.RFC3339, createdAt); err != nil {
		t.Fatalf("created_at %q is not RFC 3339: %v", createdAt, err)
	}

	escs, err := h.fetchStandupEscalations(t.Context(), crewID, since, &userID)
	if err != nil {
		t.Fatal(err)
	}
	if len(escs) != 1 {
		t.Fatalf("standup since %s lists %d escalations, want the auto-escalation (created_at %s)", since, len(escs), createdAt)
	}
}
