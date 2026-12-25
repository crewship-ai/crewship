package api

import (
	"encoding/json"
	"net/http"
	"slices"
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
	// Keep the creator and agent valid in ws-new so only the channel belongs elsewhere.
	mustExec(t, f.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('boss-new','ws-new','boss','ADMIN')`)
	type binding struct{ conversation, agent string }
	wantBindings := func(want ...binding) {
		t.Helper()
		rows, err := f.db.Query(`SELECT conversation_id, agent_id FROM workspace_conversation_agents ORDER BY conversation_id, agent_id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []binding
		for rows.Next() {
			var b binding
			if err := rows.Scan(&b.conversation, &b.agent); err != nil {
				t.Fatal(err)
			}
			got = append(got, b)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("conversation agents = %v, want %v", got, want)
		}
	}
	path := func(id, agent, ws string) string {
		p := "/api/v1/conversations/" + id + "/agents"
		if agent != "" {
			p += "/" + agent
		}
		return p + "?workspace_id=" + ws
	}
	const body = `{"agent_id":"agent-ws-old"}`
	const other = `{"agent_id":"agent-ws-new"}`
	for _, tc := range []struct {
		name, token, id, ws, payload string
		code                         int
	}{
		{"non-creator", f.wsAdmin, channel, "ws-old", body, http.StatusNotFound},
		{"foreign channel", f.boss, channel, "ws-new", other, http.StatusNotFound},
		{"outsider", carol, channel, "ws-old", body, http.StatusForbidden},
		{"foreign agent", f.boss, channel, "ws-old", other, http.StatusNotFound},
		{"group", f.boss, group, "ws-old", body, http.StatusBadRequest},
	} {
		wantCode(t, f.do(tc.token, http.MethodPost, path(tc.id, "", tc.ws), tc.payload), tc.code, "add: "+tc.name)
		wantBindings()
	}
	wantCode(t, f.do(f.boss, http.MethodPost, path(channel, "", "ws-old"), body), http.StatusNoContent, "add")
	member := binding{channel, "agent-ws-old"}
	wantBindings(member)
	for _, tc := range []struct {
		name, token, ws, agent string
		code                   int
	}{
		{"non-creator", f.wsAdmin, "ws-old", "agent-ws-old", http.StatusNotFound},
		{"foreign channel", f.boss, "ws-new", "agent-ws-new", http.StatusNotFound},
		{"outsider", carol, "ws-old", "agent-ws-old", http.StatusForbidden},
		{"foreign agent", f.boss, "ws-old", "agent-ws-new", http.StatusNotFound},
	} {
		wantCode(t, f.do(tc.token, http.MethodDelete, path(channel, tc.agent, tc.ws), ""), tc.code, "remove: "+tc.name)
		wantBindings(member)
	}
	wantCode(t, f.do(f.boss, http.MethodDelete, path(channel, "agent-ws-old", "ws-old"), ""), http.StatusNoContent, "remove")
	wantBindings()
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
