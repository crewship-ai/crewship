package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// An assignment's text is what someone's chat asked for. A member who cannot
// read that chat cannot start a chain from it, and meets it without its text.
func TestChainAssignmentsFollowChatAudience(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	for _, u := range []string{"ca-author", "ca-other"} {
		execOrFatal(t, db, `INSERT INTO users(id,email) VALUES(?,?)`, u, u+"@example.com")
		execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,?,?,'MEMBER')`, "m-"+u, ws, u)
	}
	seedCrewRow(t, db, "ca-crew", ws, "Crew", "ca-crew")
	execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('ca-agent',?,'ca-crew','A','ca-agent')`, ws)
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by) VALUES('ca-person',?,'ca-agent','ca-author')`, ws)
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,origin) VALUES('ca-cron',?,'ca-agent','CRON')`, ws)
	// The open parent delegated the private child.
	execOrFatal(t, db, `INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status) VALUES('ca-parent',?,'ca-cron','ca-agent','ca-agent','zebra-open','COMPLETED')`, ws)
	execOrFatal(t, db, `INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status,parent_assignment_id) VALUES('ca-child',?,'ca-person','ca-agent','ca-agent','zebra-private','COMPLETED','ca-parent')`, ws)
	h := NewChainHandler(db, newTestLogger())
	for user, reads := range map[string]bool{owner: true, "ca-author": true, "ca-other": false} {
		get := func(anchor string) *httptest.ResponseRecorder {
			req := withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/", nil), user, ws, "MEMBER")
			req.SetPathValue("anchor", anchor)
			rr := httptest.NewRecorder()
			h.Get(rr, req)
			return rr
		}
		if rr := get("ca-child"); (rr.Code == http.StatusOK) != reads || (!reads && rr.Code != http.StatusNotFound) {
			t.Errorf("%s from the private work = %d", user, rr.Code)
		}
		rr := get("ca-parent")
		if body := rr.Body.String(); rr.Code != http.StatusOK || strings.Contains(body, "zebra-private") != reads || !strings.Contains(body, "zebra-open") || !strings.Contains(body, "assignment:ca-child") {
			t.Errorf("%s from the open work = %d %s", user, rr.Code, body)
		}
	}
}

// The index and the walk agree: a chain a person is offered is one they can open.
func TestChainsListOffersWhatTheReaderCanOpen(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	for _, u := range []string{"cl-author", "cl-other"} {
		execOrFatal(t, db, `INSERT INTO users(id,email) VALUES(?,?)`, u, u+"@example.com")
		execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,?,?,'MEMBER')`, "m-"+u, ws, u)
	}
	seedCrewRow(t, db, "cl-crew", ws, "Crew", "cl-crew")
	execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('cl-agent',?,'cl-crew','A','cl-agent')`, ws)
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by) VALUES('cl-person',?,'cl-agent','cl-author')`, ws)
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,origin) VALUES('cl-cron',?,'cl-agent','CRON')`, ws)
	for _, k := range []string{"person", "cron"} {
		execOrFatal(t, db, `INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status) VALUES(?,?,?,'cl-agent','cl-agent',?,'COMPLETED')`, "cl-root-"+k, ws, "cl-"+k, "zebra-"+k)
		execOrFatal(t, db, `INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status,depth,chain_origin,parent_assignment_id) VALUES(?,?,?,'cl-agent','cl-agent','next','COMPLETED',1,?,?)`, "cl-next-"+k, ws, "cl-"+k, "cl-root-"+k, "cl-root-"+k)
	}
	for user, want := range map[string]int{owner: 2, "cl-author": 1, "cl-other": 0} {
		rr := httptest.NewRecorder()
		NewChainsListHandler(db, newTestLogger()).List(rr, withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/", nil), user, ws, "MEMBER"))
		list := decodeChainsList(t, rr)
		if len(list.Chains) != want {
			t.Errorf("%s is offered %v, want %d", user, list.origins(), want)
		}
		if user == "cl-other" && strings.Contains(rr.Body.String(), "zebra-person") {
			t.Errorf("index repeats the task: %s", rr.Body)
		}
		for _, origin := range list.origins() {
			req := withWorkspaceUser(httptest.NewRequest(http.MethodGet, "/", nil), user, ws, "MEMBER")
			req.SetPathValue("anchor", origin)
			got := httptest.NewRecorder()
			NewChainHandler(db, newTestLogger()).Get(got, req)
			if got.Code != http.StatusOK {
				t.Errorf("%s opens %s = %d", user, origin, got.Code)
			}
		}
	}
}
