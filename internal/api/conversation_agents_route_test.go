package api

import (
	"encoding/json"
	"net/http"
	"testing"
)

// newConversation creates a conversation through the API and returns its id.
func newConversation(t *testing.T, f *instanceFixture, token, body string) string {
	t.Helper()
	w := f.do(token, http.MethodPost, "/api/v1/conversations?workspace_id=ws-old", body)
	wantCode(t, w, http.StatusCreated, "create conversation")
	var c struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &c); err != nil || c.ID == "" {
		t.Fatalf("conversation: %v %s", err, w.Body)
	}
	return c.ID
}

// The creator of a public channel adds and removes its agents. Nobody else
// does, an owner of another workspace included.
func TestConversationAgentsRoutes(t *testing.T) {
	f := newInstanceFixture(t) // boss: OWNER of ws-old; wsadmin: ADMIN of ws-old; carol: OWNER of ws-new
	carol := mintTokenFor(t, f.db, "carol", "convagentscarol000000000000")
	for _, ws := range []string{"ws-old", "ws-new"} {
		mustExec(t, f.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES(?,?,?,?)`, "crew-"+ws, ws, ws, ws)
		mustExec(t, f.db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES(?,?,?,?,?)`, "agent-"+ws, ws, "crew-"+ws, "Agent "+ws, "agent-"+ws)
	}
	channel := newConversation(t, f, f.boss, `{"title":"Planning","kind":"channel"}`)
	group := newConversation(t, f, f.boss, `{"title":"Few","kind":"group","member_ids":["wsadmin"]}`)
	agents := func(id string) (n int) {
		t.Helper()
		if err := f.db.QueryRow(`SELECT COUNT(*) FROM workspace_conversation_agents WHERE conversation_id=? AND agent_id='agent-ws-old'`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	path := func(id, agent, ws string) string {
		p := "/api/v1/conversations/" + id + "/agents"
		if agent != "" {
			p += "/" + agent
		}
		return p + "?workspace_id=" + ws
	}
	const body = `{"agent_id":"agent-ws-old"}`

	wantCode(t, f.do(f.wsAdmin, http.MethodPost, path(channel, "", "ws-old"), body), http.StatusNotFound, "add by someone who did not create the channel")
	wantCode(t, f.do(carol, http.MethodPost, path(channel, "", "ws-new"), body), http.StatusNotFound, "add from another workspace")
	wantCode(t, f.do(carol, http.MethodPost, path(channel, "", "ws-old"), body), http.StatusForbidden, "add as an outsider of the workspace")
	wantCode(t, f.do(f.boss, http.MethodPost, path(channel, "", "ws-old"), `{"agent_id":"agent-ws-new"}`), http.StatusNotFound, "add an agent of another workspace")
	wantCode(t, f.do(f.boss, http.MethodPost, path(group, "", "ws-old"), body), http.StatusBadRequest, "add to a group")
	if n := agents(channel) + agents(group); n != 0 {
		t.Fatalf("a refused request added %d agents", n)
	}
	wantCode(t, f.do(f.boss, http.MethodPost, path(channel, "", "ws-old"), body), http.StatusNoContent, "add")
	if n := agents(channel); n != 1 {
		t.Fatalf("agents after add = %d", n)
	}

	wantCode(t, f.do(f.wsAdmin, http.MethodDelete, path(channel, "agent-ws-old", "ws-old"), ""), http.StatusNotFound, "remove by someone who did not create the channel")
	wantCode(t, f.do(carol, http.MethodDelete, path(channel, "agent-ws-old", "ws-new"), ""), http.StatusNotFound, "remove from another workspace")
	wantCode(t, f.do(carol, http.MethodDelete, path(channel, "agent-ws-old", "ws-old"), ""), http.StatusForbidden, "remove as an outsider of the workspace")
	if n := agents(channel); n != 1 {
		t.Fatal("a refused request removed the agent")
	}
	wantCode(t, f.do(f.boss, http.MethodDelete, path(channel, "agent-ws-old", "ws-old"), ""), http.StatusNoContent, "remove")
	if n := agents(channel); n != 0 {
		t.Fatalf("agents after remove = %d", n)
	}
}

// Muting is each person's own setting, on a conversation they can open.
func TestConversationMuteRoute(t *testing.T) {
	f := newInstanceFixture(t)
	carol := mintTokenFor(t, f.db, "carol", "convmutecarol00000000000000")
	seedInstanceUser(t, f.db, "mem", "mem@ex.com", "ws-old", "MEMBER")
	member := mintTokenFor(t, f.db, "mem", "convmutemember0000000000000")
	id := newConversation(t, f, f.boss, `{"title":"Few","kind":"group","member_ids":["wsadmin"]}`)
	path := "/api/v1/conversations/" + id + "/mute?workspace_id="
	muted := func(user string) (n int) {
		t.Helper()
		if err := f.db.QueryRow(`SELECT COUNT(*) FROM workspace_conversation_members WHERE conversation_id=? AND user_id=? AND muted=1`, id, user).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	wantCode(t, f.do(member, http.MethodPost, path+"ws-old", `{"muted":true}`), http.StatusNotFound, "mute a group the caller is not in")
	wantCode(t, f.do(carol, http.MethodPost, path+"ws-new", `{"muted":true}`), http.StatusNotFound, "mute from another workspace")
	wantCode(t, f.do(carol, http.MethodPost, path+"ws-old", `{"muted":true}`), http.StatusForbidden, "mute as an outsider of the workspace")
	wantCode(t, f.do(f.wsAdmin, http.MethodPost, path+"ws-old", `{}`), http.StatusBadRequest, "mute without a value")
	if muted("mem")+muted("carol")+muted("wsadmin") != 0 {
		t.Fatal("a refused request muted the conversation")
	}
	wantCode(t, f.do(f.wsAdmin, http.MethodPost, path+"ws-old", `{"muted":true}`), http.StatusNoContent, "mute")
	if muted("wsadmin") != 1 || muted("boss") != 0 {
		t.Fatal("mute did not stay with the person who asked for it")
	}
	wantCode(t, f.do(f.wsAdmin, http.MethodPost, path+"ws-old", `{"muted":false}`), http.StatusNoContent, "unmute")
	if muted("wsadmin") != 0 {
		t.Fatal("the conversation is still muted")
	}
}
