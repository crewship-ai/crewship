package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// Everybody who opens an issue sees which runs worked on it and how they ended.
// What an agent wrote is read with the chat behind the run, and a reader who
// does not get it is told why.
func TestIssueResultReaders(t *testing.T) {
	m := newJournalReaders(t)
	managers := []string{"admin", "manager", "test-user-id"}
	author := append([]string{"author"}, managers...)
	theirs := append([]string{"participant"}, managers...)
	everybody := append([]string{"participant", "member", "viewer", "guest"}, author...)
	m.exec(`INSERT INTO chats(id,workspace_id,agent_id,mode) VALUES('jr-issue',?,'jr-agent','MISSION')`, m.ws)
	m.exec(`INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,status,identifier,chat_origin_id,authored_via,created_by_user_id) VALUES('jr-issue',?,'jr-crew','jr-agent','t1','Issue','PLANNING','JR-1',NULL,'user_api','admin'),('jr-asked',?,'jr-crew','jr-agent','t2','Asked','PLANNING','JR-2','from-private','user_api','admin')`, m.ws, m.ws)
	want := map[string][]string{"jr-issue": everybody, "cron": everybody, "private": author, "step-routine-event-theirs": theirs, "step-routine-called": managers, "step-routine-written-scheduled": everybody, "step-routine-private": author}
	order := 0
	task := func(id, mission, assignment string) {
		order++
		m.exec(`INSERT INTO mission_tasks(id,mission_id,title,status,task_order,depends_on,result_summary,error_message,handoff_context,evaluation_notes,assignment_id,created_at,updated_at) VALUES(?,?,'Task','COMPLETED',?,'[]',?,?,?,?,NULLIF(?,''),'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`,
			"mt-"+id, mission, order, journalMark+"-"+id, journalMark+"-"+id, journalMark+"-"+id, journalMark+"-"+id, assignment)
	}
	for chat := range want {
		m.exec(`INSERT INTO assignments(id,workspace_id,chat_id,mission_id,assigned_by_id,assigned_to_id,task,status,outcome,result_summary,error_message,created_at) VALUES(?,?,?,'jr-issue','jr-agent','jr-peer',?,'COMPLETED','SUCCEEDED',?,?,'2026-01-01T00:00:00Z')`,
			"run-"+chat, m.ws, chat, journalMark+"-"+chat, journalMark+"-"+chat, journalMark+"-"+chat)
		task(chat, "jr-issue", "run-"+chat)
	}
	task("planned", "jr-issue", "")
	task("asked", "jr-asked", "")
	tasks := map[string][]string{"planned": everybody}
	for chat, readers := range want {
		tasks[chat] = readers
	}
	issues, missions := NewIssueHandler(m.h.db, nil, nil, newTestLogger()), &MissionHandler{db: m.h.db, logger: newTestLogger()}
	for user := range m.roles {
		if user == "outsider" {
			continue
		}
		ask := func(serve http.HandlerFunc, mission, run string) string {
			req := m.request(t.Context(), user, "/?limit=100&include=tasks")
			for key, value := range map[string]string{"crewId": "jr-crew", "identifier": "JR-1", "missionId": mission, "runId": run} {
				req.SetPathValue(key, value)
			}
			rr := httptest.NewRecorder()
			serve(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("%s %s %s: %d %s", user, mission, run, rr.Code, rr.Body)
			}
			return rr.Body.String()
		}
		check := func(place, body, id string, readers []string) {
			reads := slices.Contains(readers, user)
			if strings.Contains(body, journalMark) != reads || strings.Contains(body, withheldResultText) == reads {
				t.Errorf("%s: %s of %s readable %v, want %v: %s", user, place, id, !reads, reads, body)
			}
		}
		var runs []json.RawMessage
		if json.Unmarshal([]byte(ask(issues.ListRuns, "", "")), &runs) != nil || len(runs) != len(want) {
			t.Fatalf("%s lists %d runs, want %d", user, len(runs), len(want))
		}
		for _, raw := range runs {
			var run struct {
				ID, Outcome string
			}
			if json.Unmarshal(raw, &run) != nil || run.Outcome != "SUCCEEDED" {
				t.Errorf("%s: a run lost its outcome: %s", user, raw)
			}
			chat := strings.TrimPrefix(run.ID, "run-")
			check("run", string(raw), chat, want[chat])
			check("result", ask(issues.RunResult, "", run.ID), chat, want[chat])
		}
		for mission, expected := range map[string]map[string][]string{"jr-issue": tasks, "jr-asked": {"asked": author}} {
			var detail struct {
				Tasks []json.RawMessage `json:"tasks"`
			}
			if json.Unmarshal([]byte(ask(missions.Get, mission, "")), &detail) != nil || len(detail.Tasks) != len(expected) {
				t.Fatalf("%s: %s has %d tasks, want %d", user, mission, len(detail.Tasks), len(expected))
			}
			for _, raw := range detail.Tasks {
				var task struct{ ID, Status string }
				if json.Unmarshal(raw, &task) != nil || task.Status != "COMPLETED" {
					t.Errorf("%s: a task lost its status: %s", user, raw)
				}
				id := strings.TrimPrefix(task.ID, "mt-")
				check("task", string(raw), id, expected[id])
			}
		}
		batch, err := missions.getBatchTasksForMissions(m.request(t.Context(), user, "/"), []string{"jr-issue", "jr-asked"})
		if err != nil || len(batch["jr-issue"]) != len(tasks) || len(batch["jr-asked"]) != 1 {
			t.Fatalf("%s: batch %v %v", user, batch, err)
		}
		for _, group := range batch {
			for _, one := range group {
				raw, _ := json.Marshal(one)
				id := strings.TrimPrefix(one.ID, "mt-")
				readers := tasks[id]
				if id == "asked" {
					readers = author
				}
				check("listed task", string(raw), id, readers)
			}
		}
	}
}

// A log line does not say which conversation it is from.
func TestAgentLogReaders(t *testing.T) {
	routes := map[string]any{"/agents/px-agent/logs": map[string]any{"logs": []any{map[string]any{"msg": journalMark}}}}
	h, userID, wsID, _, agentID := covProxyRig(t, covIPCJSON(t, routes))
	for role, reads := range map[string]bool{"OWNER": true, "ADMIN": true, "MANAGER": false, "MEMBER": false, "VIEWER": false} {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.SetPathValue("agentId", agentID)
		rr := httptest.NewRecorder()
		h.AgentLogs(rr, withWorkspaceUser(req, userID, wsID, role))
		if strings.Contains(rr.Body.String(), journalMark) != reads {
			t.Errorf("%s: %d %s", role, rr.Code, rr.Body)
		}
		if !reads && (rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), agentLogsForbidden)) {
			t.Errorf("%s is not told why: %d %s", role, rr.Code, rr.Body)
		}
	}
}
