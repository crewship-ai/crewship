package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func handedWorkOf(t *testing.T, m *journalReaders, h *AssignmentHandler, user, chat string) (int, map[string]handedWorkItem) {
	t.Helper()
	req := m.request(t.Context(), user, "/")
	req.SetPathValue("chatId", chat)
	rr := httptest.NewRecorder()
	h.ChatHandedWork(rr, req)
	var body struct {
		Items []handedWorkItem `json:"items"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	got := map[string]handedWorkItem{}
	for _, item := range body.Items {
		got[item.ID] = item
	}
	return rr.Code, got
}

// After a stop a person sees who goes on for this chat: only unfinished work,
// only to somebody who may read the chat, and a Stop only for who may use it.
func TestChatHandedWorkNamesUnfinishedWorkToReadersOnly(t *testing.T) {
	m := newJournalReaders(t)
	h := &AssignmentHandler{db: m.h.db, logger: newTestLogger()}
	now := time.Now().UTC().Format(time.RFC3339)
	m.exec(`INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,status,identifier,chat_origin_id,created_at) VALUES('hw-issue',?,'jr-crew','jr-agent','hw','Issue','IN_PROGRESS','JR-7','from-private',?)`, m.ws, now)
	m.exec(`INSERT INTO chats(id,workspace_id,agent_id,mode) VALUES('hw-issue',?,'jr-agent','MISSION')`, m.ws)
	for _, row := range []struct{ id, chat, origin, mission, status string }{
		{"running", "private", "", "", "RUNNING"}, {"queued", "private", "", "", "QUEUED"}, {"done", "private", "", "", "COMPLETED"},
		{"failed", "private", "", "", "FAILED"}, {"other-chat", "group", "", "", "RUNNING"}, {"issue", "hw-issue", "from-private", "hw-issue", "RUNNING"},
	} {
		m.exec(`INSERT INTO assignments(id,workspace_id,chat_id,chat_origin_id,mission_id,assigned_by_id,assigned_to_id,task,status,created_at) VALUES(?,?,?,NULLIF(?,''),NULLIF(?,''),'jr-agent','jr-peer','task',?,?)`, row.id, m.ws, row.chat, row.origin, row.mission, row.status, now)
	}
	for user := range m.roles {
		code, got := handedWorkOf(t, m, h, user, "private")
		if !slices.Contains([]string{"author", "admin", "manager", "test-user-id"}, user) {
			if code != http.StatusOK || len(got) != 0 {
				t.Errorf("%s may not read the chat: %d %v", user, code, got)
			}
			continue
		}
		if code != http.StatusOK || len(got) != 3 || got["running"].AgentID != "jr-peer" || got["queued"].Status != "QUEUED" || got["issue"].Identifier != "JR-7" {
			t.Errorf("%s: %d %+v", user, code, got)
		}
		if may := canRole(m.roles[user], roleCreate); got["running"].CanStop != may {
			t.Errorf("%s (%s) is offered Stop %v", user, m.roles[user], got["running"].CanStop)
		}
	}
}

func TestStopOneAssignmentLeavesTheOthers(t *testing.T) {
	m := newJournalReaders(t)
	h := &AssignmentHandler{db: m.h.db, logger: newTestLogger()}
	now := time.Now().UTC().Format(time.RFC3339)
	m.exec(`INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,status,identifier,created_at) VALUES('hw-issue',?,'jr-crew','jr-agent','hw','Issue','IN_PROGRESS','JR-7',?)`, m.ws, now)
	for id, status := range map[string]string{"one": "RUNNING", "two": "RUNNING", "done": "COMPLETED", "issue": "RUNNING"} {
		mission := ""
		if id == "issue" {
			mission = "hw-issue"
		}
		m.exec(`INSERT INTO assignments(id,workspace_id,chat_id,mission_id,assigned_by_id,assigned_to_id,task,status,created_at) VALUES(?,?,'private',NULLIF(?,''),'jr-agent','jr-peer','task',?,?)`, id, m.ws, mission, status, now)
	}
	stop := func(user, id string) *httptest.ResponseRecorder {
		req := m.request(t.Context(), user, "/")
		req.SetPathValue("assignmentId", id)
		rr := httptest.NewRecorder()
		h.StopOne(rr, req)
		return rr
	}
	marked := func(id string) (yes bool) {
		if err := m.h.db.QueryRow(`SELECT cancel_requested_at IS NOT NULL FROM assignments WHERE id=?`, id).Scan(&yes); err != nil {
			t.Fatal(err)
		}
		return yes
	}
	if rr := stop("member", "one"); rr.Code != http.StatusNotFound || marked("one") {
		t.Fatalf("somebody who may not read the chat: %d, stopped %v", rr.Code, marked("one"))
	}
	if rr := stop("manager", "one"); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"stopping":true`) || !marked("one") || marked("two") {
		t.Fatalf("%d %s one %v two %v", rr.Code, rr.Body, marked("one"), marked("two"))
	}
	if _, got := handedWorkOf(t, m, h, "manager", "private"); !got["one"].Stopping || got["two"].Stopping {
		t.Errorf("after the stop: %+v", got)
	}
	if rr := stop("manager", "done"); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"stopping":false`) || marked("done") {
		t.Errorf("finished work: %d %s", rr.Code, rr.Body)
	}
	if rr := stop("manager", "issue"); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "JR-7") || marked("issue") {
		t.Errorf("work of an issue: %d %s", rr.Code, rr.Body)
	}
}

// The route itself: a token needs the scope of workspace administration, as for
// an issue, and nobody stops the work of another workspace.
func TestStopHandedWorkRoute(t *testing.T) {
	db := setupTestDB(t)
	r, err := NewRouter(db, "this-is-a-32-char-test-secret-pad", newTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	stranger, owner := fenceSeedTenant(t, db, "a"), fenceSeedTenant(t, db, "b")
	mustExec(t, db, `INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status,created_at) VALUES('handed',?,?,?,?,'task','RUNNING',datetime('now'))`,
		owner.wsID, owner.ids["chatId"], owner.ids["agentId"], owner.ids["agentId"])
	token := func(name, scopes string) string {
		value := "crewship_cli_" + name + strings.Repeat("0", 32-len(name))
		mustExec(t, db, `INSERT INTO cli_tokens(id,user_id,name,token_hash,scopes,created_at) VALUES(?,?,'t',?,?,datetime('now'))`, "clt-"+name, owner.userID, sha256Hex(value), scopes)
		return value
	}
	narrow, admin := token("aa", `["agents:write","crews:write"]`), token("bb", `["workspace:admin"]`)
	// Somebody who is a member of both workspaces still names the right one.
	mustExec(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('wm-both',?,?,'OWNER')`, stranger.wsID, owner.userID)
	for _, c := range []struct {
		name, token, ws string
		code            int
	}{
		{"another workspace", stranger.token, stranger.wsID, http.StatusNotFound},
		{"a stranger who names the workspace", stranger.token, owner.wsID, http.StatusForbidden},
		{"a member of both in the wrong one", owner.token, stranger.wsID, http.StatusNotFound},
		{"a token for agents and crews", narrow, owner.wsID, http.StatusForbidden},
		{"a token for the workspace", admin, owner.wsID, http.StatusOK},
		{"an unrestricted token", owner.token, owner.wsID, http.StatusOK},
	} {
		mustExec(t, db, `UPDATE assignments SET cancel_requested_at=NULL WHERE id='handed'`)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/assignments/handed/stop?workspace_id="+c.ws, nil)
		req.Header.Set("Authorization", "Bearer "+c.token)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		var stopped bool
		if err := db.QueryRow(`SELECT cancel_requested_at IS NOT NULL FROM assignments WHERE id='handed'`).Scan(&stopped); err != nil {
			t.Fatal(err)
		}
		if rr.Code != c.code || stopped != (c.code == http.StatusOK) {
			t.Errorf("%s: %d, stopped %v, want %d: %s", c.name, rr.Code, stopped, c.code, rr.Body)
		}
	}
}
