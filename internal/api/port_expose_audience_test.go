package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/ws"
)

// The address of an exposed port reaches the readers of the chat it was opened
// from. The rest of the workspace learns only that a port is open.
func TestExposedPortAddressFollowsItsChat(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, owner)
	for _, u := range []string{"pa-author", "pa-other"} {
		execOrFatal(t, db, `INSERT INTO users(id,email) VALUES(?,?)`, u, u+"@example.com")
		execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,?,?,'MEMBER')`, "m-"+u, wsID, u)
	}
	seedCrewRow(t, db, "pa-crew", wsID, "Crew", "pa-crew")
	execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('pa-agent',?,'pa-crew','A','pa-agent')`, wsID)
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('pa-chat',?,'pa-agent','pa-author','private')`, wsID)

	hub := ws.NewHub(newTestLogger(), nil, ws.NopValidatorForTests, ws.NopSessionsForTests)
	hub.SetChannelAuthorizer(ws.NewDBChannelAuthorizer(db))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { hub.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	for user, want := range map[string]bool{owner: true, "pa-author": true, "pa-other": false} {
		if ok, err := hub.CanSubscribeChannel(ctx, user, "session:pa-chat"); err != nil || ok != want {
			t.Errorf("%s subscribes to the chat = %v %v, want %v", user, ok, err, want)
		}
	}
	everyone := hub.AddObserver("workspace:"+wsID, "pa-other", 4)
	defer hub.RemoveObserver("workspace:"+wsID, everyone)
	chat := hub.AddObserver("session:pa-chat", "pa-author", 4)
	defer hub.RemoveObserver("session:pa-chat", chat)

	cfg := DefaultPortExposeConfig()
	cfg.PublicBaseURL = "http://crewship.test"
	h := NewPortExposeHandler(db, NewPortExposeRegistry(db, newTestLogger()), &fakeDockerInspector{ip: "10.0.0.2"}, AllowAllPolicy{}, hub, cfg, newTestLogger())
	rr := postJSON(t, h.RequestExpose, map[string]any{"workspace_id": wsID, "crew_id": "pa-crew", "agent_id": "pa-agent", "chat_id": "pa-chat", "container_id": "c1", "port": 3000, "description": "preview"})
	var resp requestResponse
	if rr.Code != http.StatusCreated || json.Unmarshal(rr.Body.Bytes(), &resp) != nil || resp.Token == "" {
		t.Fatalf("expose = %d %s", rr.Code, rr.Body)
	}
	frame := func(name string, from *ws.Observer) string {
		t.Helper()
		select {
		case raw := <-from.Frames():
			return string(raw)
		case <-time.After(2 * time.Second):
			t.Fatalf("no event on the %s channel", name)
			return ""
		}
	}
	if got := frame("workspace", everyone); strings.Contains(got, resp.Token) || !strings.Contains(got, resp.ID) || !strings.Contains(got, "preview") {
		t.Errorf("workspace event = %s", got)
	}
	if got := frame("chat", chat); !strings.Contains(got, resp.Token) {
		t.Errorf("chat event = %s", got)
	}
}
