package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// An agent's reason for low confidence can repeat a chat. Every member hears
// that something happened; the people who decide read the reason in the
// escalation.
func TestConfidenceBroadcastLeavesTheReasonOut(t *testing.T) {
	for _, tc := range []struct{ config, event string }{
		{`{"notify_threshold":0.5}`, "confidence.low"},
		{`{"require_approval_below":0.5}`, "escalation.created"},
	} {
		t.Run(tc.event, func(t *testing.T) {
			h, owner, wsID, crewID, leadID, workerID := newQueryHandler(t)
			h.hub = startedTestHub(t)
			execOrFatal(t, h.db, `UPDATE crews SET escalation_config=? WHERE id=?`, tc.config, crewID)
			execOrFatal(t, h.db, `INSERT INTO users(id,email) VALUES('cb-manager','cb-manager@example.com')`)
			execOrFatal(t, h.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-cb-manager',?,'cb-manager','MANAGER')`, wsID)
			execOrFatal(t, h.db, `INSERT INTO chats(id,agent_id,workspace_id,mode,status) VALUES('cb-mission',?,?,'MISSION','ACTIVE')`, leadID, wsID)
			execOrFatal(t, h.db, `INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,status) VALUES('cb-mission',?,?,?,'cb-trace','M','IN_PROGRESS')`, wsID, crewID, leadID)
			execOrFatal(t, h.db, `INSERT INTO mission_tasks(id,mission_id,assigned_agent_id,title,status,task_order,depends_on) VALUES('cb-task','cb-mission',?,'T','IN_PROGRESS',1,'[]')`, workerID)
			workspace := h.hub.AddObserver("workspace:"+wsID, "cb-viewer", 16)
			defer h.hub.RemoveObserver("workspace:"+wsID, workspace)

			rr := httptest.NewRecorder()
			h.ReportConfidence(rr, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"agent_id":"`+workerID+`","crew_id":"`+crewID+`","confidence":0.2,"reason":"zebra"}`)))
			if rr.Code != http.StatusOK {
				t.Fatalf("report = %d %s", rr.Code, rr.Body)
			}
			deadline := time.After(5 * time.Second)
			for seen := false; !seen; {
				select {
				case raw := <-workspace.Frames():
					if strings.Contains(string(raw), "zebra") {
						t.Fatalf("workspace frame = %s", raw)
					}
					seen = strings.Contains(string(raw), tc.event) && strings.Contains(string(raw), "cb-task")
				case <-deadline:
					t.Fatalf("no %s frame", tc.event)
				}
			}
			if tc.event != "escalation.created" {
				return
			}
			for user, role := range map[string]string{owner: "OWNER", "cb-manager": "MANAGER"} {
				list := httptest.NewRecorder()
				req := withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/", nil), user, wsID, role)
				req.SetPathValue("crewId", crewID)
				h.ListEscalations(list, req)
				if !strings.Contains(list.Body.String(), "zebra") {
					t.Errorf("%s lost the reason: %d %s", role, list.Code, list.Body)
				}
			}
		})
	}
}
