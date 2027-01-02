package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A card of the Keeper says who asked for what and how risky it was judged. What
// the Keeper or the agent wrote about it can repeat any chat, so nobody gets it,
// not even an owner, and it cannot be searched for. Everything that has to be
// decided can be decided from the card.
func TestKeeperCardsCarryFactsOnly(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	const crew = "night-crew"
	execOrFatal(t, db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES(?,?,'Night','night')`, crew, ws)
	execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('atlas',?,?,'Atlas','atlas')`, ws, crew)
	for id, c := range map[string]struct{ kind, source, sender, title, payload string }{
		"access":   {"escalation", "kr-1", "keeper", "Keeper escalation: Atlas requested DEPLOY_KEY (risk 7)", `{"request_id":"kr-1","request_type":"access","agent_id":"atlas","agent_name":"Atlas","credential_id":"cr","credential_name":"DEPLOY_KEY","security_level":3,"intent":"MARK","reason":"MARK","risk_score":7}`},
		"command":  {"escalation", "kr-7", "keeper", "Keeper escalation: Atlas wants to run a command with DEPLOY_KEY (risk 7)", `{"request_id":"kr-7","request_type":"execute","agent_id":"atlas","agent_name":"Atlas","credential_id":"cr","credential_name":"DEPLOY_KEY","security_level":3,"command":"MARK","intent":"MARK","risk_score":7}`},
		"behavior": {"escalation", "kr-2", "keeper_behavior", "Behavior monitor: Atlas on mcp__MARK (WARN)", `{"request_id":"kr-2","request_type":"behavior","agent_id":"atlas","tool_name":"mcp__MARK","decision":"WARN","args":"MARK"}`},
		"tool":     {"escalation", "kr-3", "keeper_behavior", "Behavior monitor: MARK", `{"request_id":"kr-3","request_type":"behavior","agent_id":"atlas","tool_name":"Bash","decision":"DENY"}`},
		"skill":    {"escalation", "kr-4", "keeper_skill_review", "Skill review: MARK", `{"request_id":"kr-4","skill_id":"gone","reason":"MARK"}`},
		"routine":  {"escalation", "skill_review_x", "keeper_skill_review_routine", "Skill review: MARK", `{"skill_id":"gone","raw_reason":"MARK"}`},
		"lesson":   {"escalation", "kr-5", "keeper_negative_learning", "Lesson proposal: MARK", `{"request_id":"kr-5","agent_id":"atlas","lesson_rule":"MARK","lesson_context":"MARK","agent_memory_dir":"/MARK","trigger":"MARK"}`},
		"memory":   {"message", "memory_health_advisory_x", "keeper_memory_health_routine", "Memory health advisory MARK", `{"crew_id":"` + crew + `","reason":"MARK"}`},
		"suggest":  {"memory_consolidation", "memory_health_x", "keeper_memory_health_routine", "MARK", `{"crew_id":"` + crew + `","reason":"MARK"}`},
		"broken":   {"escalation", "kr-6", "keeper", "MARK", `{`},
		"test":     {"escalation", "keepertest_x", "keeper", "Keeper test finding", `{"test":true}`},
		"health":   {"escalation", "keeperhealth_x", "keeper", "Keeper health: slow", `{"alarm":"slow"}`},
	} {
		body := "MARK body"
		if id == "test" || id == "health" {
			body = "about the Keeper itself"
		}
		execOrFatal(t, db, `INSERT INTO inbox_items(id,workspace_id,kind,source_id,title,body_md,sender_type,sender_id,sender_name,state,blocking,payload_json) VALUES(?,?,?,?,?,?,'system',?,'Keeper','unread',1,?)`,
			id, ws, c.kind, c.source, c.title, body, c.sender, c.payload)
	}
	h := NewInboxHandler(db, newTestLogger(), nil)
	call := func(f http.HandlerFunc, method, path, id, body string) *httptest.ResponseRecorder {
		req := withWorkspaceUser(httptest.NewRequest(method, path, strings.NewReader(body)), owner, ws, "OWNER")
		req.SetPathValue("id", id)
		rec := httptest.NewRecorder()
		f(rec, req)
		return rec
	}
	if list := call(h.List, "GET", "/api/v1/inbox", "", ""); strings.Contains(list.Body.String(), "MARK") {
		t.Errorf("list: %s", list.Body)
	}
	if found := call(h.List, "GET", "/api/v1/inbox?q=mark", "", ""); !strings.Contains(found.Body.String(), `"rows":[]`) {
		t.Errorf("search: %s", found.Body)
	}
	for id, title := range map[string]string{
		"access": "Keeper escalation: Atlas requested DEPLOY_KEY (risk 7)", "command": "Keeper escalation: Atlas wants to run a command with DEPLOY_KEY (risk 7)", "behavior": "Behavior monitor: Atlas on a tool (WARN)", "tool": "Behavior monitor: Atlas on Bash (DENY)",
		"skill": "Skill review: a skill", "routine": "Skill review: a skill", "lesson": "Negative learning: Atlas", "memory": "Memory health: Night", "suggest": "Memory health: Night",
		"broken": "The Keeper needs your attention", "test": "Keeper test finding", "health": "Keeper health: slow",
	} {
		rec := call(h.Get, "GET", "/api/v1/inbox/"+id, id, "")
		var got inboxItemResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Title != title || got.BodyMD == "" || strings.Contains(rec.Body.String(), "MARK") {
			t.Errorf("%s: %d %s", id, rec.Code, rec.Body)
		}
		if id == "lesson" && !strings.Contains(got.BodyMD, "There is nothing to approve") {
			t.Errorf("the card of a lesson does not say that it cannot be read or approved: %s", got.BodyMD)
		}
		if id == "access" || id == "command" {
			for _, fact := range []string{"request_id", "request_type", "agent_name", "credential_name", "security_level", "risk_score"} {
				if got.Payload[fact] == nil {
					t.Errorf("the request for a credential does not say %s", fact)
				}
			}
			if got.SourceID != map[string]string{"access": "kr-1", "command": "kr-7"}[id] {
				t.Errorf("the request cannot be decided: %s", rec.Body)
			}
			continue
		}
		// None of the others has anything to approve; they are closed here.
		if rec := call(h.PatchState, "PATCH", "/api/v1/inbox/"+id, id, `{"state":"resolved","resolved_action":"dismissed"}`); rec.Code != http.StatusOK {
			t.Errorf("%s cannot be closed: %d %s", id, rec.Code, rec.Body)
		}
	}
}
