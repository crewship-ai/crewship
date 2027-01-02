package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

// Two people talk with agents of one crew. What one of them had handed on is
// read by the run that acts for them, as long as they may read the chat.
func TestAgentReadsHandedWorkWithTheRightsOfItsPerson(t *testing.T) {
	rig := newCrewBoundaryRig(t)
	const secret = "ANNA-ONLY-4410"
	start := func(run, chat string, payload map[string]any) {
		payload["chat_id"] = chat
		raw, _ := json.Marshal(payload)
		execOrFatal(t, rig.db, `INSERT INTO journal_entries(id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary,payload,ts) VALUES(?,?,'agent-b',?,'run.started','orchestrator','started',?,strftime('%Y-%m-%dT%H:%M:%SZ','now'))`, "st-"+run, rig.ws, run, string(raw))
	}
	for _, p := range []string{"anna", "boris"} {
		execOrFatal(t, rig.db, `INSERT INTO users(id,email) VALUES(?,?)`, p, p+"@example.com")
		execOrFatal(t, rig.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,?,?,'MEMBER')`, "m-"+p, rig.ws, p)
		execOrFatal(t, rig.db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility,origin,status) VALUES(?,?,'agent-b',?,'private','UI','ACTIVE')`, "chat-"+p, rig.ws, p)
		receipt, err := chataudience.CaptureTrusted(t.Context(), rig.db, "chat-"+p, p, nil)
		if err != nil || receipt == nil {
			t.Fatalf("receipt: %v", err)
		}
		start("run-"+p, "chat-"+p, map[string]any{"trigger_type": "USER", "trigger_message_id": "msg-" + p, "human_authority": receipt})
		if p == "anna" {
			raw, _ := json.Marshal(receipt)
			execOrFatal(t, rig.db, `INSERT INTO execution_origins(id,workspace_id,root_run_id,chat_id,trigger_message_id,human_authority,created_at) VALUES('origin-anna',?,'run-anna','chat-anna','msg-anna',?,datetime('now'))`, rig.ws, string(raw))
		}
	}
	// A routine whose run is not known to belong to the workspace.
	execOrFatal(t, rig.db, `INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('routine',?,'routine','Routine','{}','h')`, rig.ws)
	for _, c := range []string{"step", "other-step"} {
		execOrFatal(t, rig.db, `INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,pipeline_version,status,triggered_via,started_at) VALUES(?,?,'routine','routine',1,'running','automation',datetime('now'))`, "routine-of-"+c, rig.ws)
		execOrFatal(t, rig.db, `INSERT INTO chats(id,workspace_id,agent_id,origin,pipeline_run_id,pipeline_step_id,status) VALUES(?,?,'agent-b','ROUTINE',?,'s','ACTIVE')`, c, rig.ws, "routine-of-"+c)
		start("run-"+c, c, map[string]any{"trigger_type": "ROUTINE", "host_admitted": true})
	}
	start("run-cron", "chat-b", map[string]any{"trigger_type": "SCHEDULED", "host_admitted": true})

	work := func(id, chat, origin string) {
		execOrFatal(t, rig.db, `INSERT INTO assignments(id,workspace_id,chat_id,chat_origin_id,assigned_by_id,assigned_to_id,task,result_summary,error_message,status,created_at) VALUES(?,?,?,NULLIF(?,''),'agent-b','agent-b',?,?,?,'COMPLETED',strftime('%Y-%m-%dT%H:%M:%SZ','now','+2 seconds'))`,
			id, rig.ws, chat, origin, secret+" task", secret+" result", secret+" error")
	}
	work("work-anna", "chat-anna", "origin-anna")
	work("work-step", "step", "")
	work("work-gone", "chat-b", "origin-anna") // asked for by Anna, done in a shared chat
	mission := func(id, title, origin, chat, run string) {
		execOrFatal(t, rig.db, `INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,description,status,mission_type,authored_via,chat_origin_id,author_chat_id,author_run_id,created_at,updated_at) VALUES(?,?,'crew-b','agent-b',?,?,?,'PLANNING','orchestration','agent_tool_call',NULLIF(?,''),NULLIF(?,''),NULLIF(?,''),strftime('%Y-%m-%dT%H:%M:%SZ','now','+2 seconds'),datetime('now'))`,
			id, rig.ws, "tr-"+id, title, title+" brief", origin, chat, run)
	}
	mission("mission-anna", secret, "origin-anna", "", "")
	mission("mission-unknown", secret, "", "", "")
	mission("mission-step", secret, "", "step", "run-step")
	mission("mission-mixed", "Shared plan", "", "chat-b", "")
	for _, task := range [][3]string{{"t-shared", "mission-mixed", ""}, {"t-anna", "mission-mixed", "work-anna"}, {"t-own", "mission-anna", ""}} {
		text := secret
		if task[0] == "t-shared" {
			text = "shared text"
		}
		execOrFatal(t, rig.db, `INSERT INTO mission_tasks(id,mission_id,title,status,result_summary,error_message,task_order,depends_on,assignment_id,created_at,updated_at) VALUES(?,?,?,'COMPLETED',?,?,1,'[]',NULLIF(?,''),datetime('now'),datetime('now'))`,
			task[0], task[1], text, text, text, task[2])
	}

	check := func(when, run, path string, status int, sees bool) {
		t.Helper()
		proof := ""
		if run != "" {
			proof = rig.runToken("crew-b", "agent-b", run)
		}
		rr := rig.callAs("crew-b", proof, http.MethodGet, "/api/v1/internal/"+path+"?workspace_id="+rig.ws, "application/json", "")
		if rr.Code != status || strings.Contains(rr.Body.String(), secret) != sees {
			t.Errorf("%s: %q reads %s: %d %s", when, run, path, rr.Code, fenceTrim(rr.Body.String()))
		}
	}
	for _, c := range []struct {
		path  string
		reads map[string]bool // run -> may read
	}{
		{"assignments/work-anna", map[string]bool{"run-anna": true, "run-boris": false, "run-cron": false, "run-step": false, "": false, "made-up": false}},
		{"assignments/work-gone", map[string]bool{"run-anna": true, "run-boris": false, "run-cron": false, "": false}},
		{"assignments/work-step", map[string]bool{"run-step": true, "run-other-step": false, "run-cron": false, "run-anna": false, "": false}},
		{"missions/mission-anna", map[string]bool{"run-anna": true, "run-boris": false, "run-cron": false, "": false}},
		{"missions/mission-unknown", map[string]bool{"run-anna": false, "run-cron": false, "": false}},
		{"missions/mission-step", map[string]bool{"run-step": true, "run-other-step": false, "run-cron": false, "": false}},
	} {
		for run, may := range c.reads {
			status := http.StatusNotFound
			if may {
				status = http.StatusOK
			}
			check("now", run, c.path, status, may)
		}
	}
	// The shared mission is there for all; the task done in Anna's chat keeps its
	// words for her.
	for run, sees := range map[string]bool{"run-anna": true, "run-boris": false, "run-cron": false, "": false} {
		check("mixed", run, "missions/mission-mixed", http.StatusOK, sees)
		rr := rig.callAs("crew-b", rig.runToken("crew-b", "agent-b", run), http.MethodGet, "/api/v1/internal/missions/mission-mixed?workspace_id="+rig.ws, "application/json", "")
		if !strings.Contains(rr.Body.String(), "shared text") || !strings.Contains(rr.Body.String(), "t-anna") {
			t.Errorf("%q lost shared work: %s", run, rr.Body)
		}
	}
	// The run goes on after Anna left the workspace.
	execOrFatal(t, rig.db, `DELETE FROM workspace_members WHERE user_id='anna'`)
	for _, path := range []string{"assignments/work-anna", "missions/mission-anna"} {
		check("after Anna left", "run-anna", path, http.StatusNotFound, false)
	}
}
