package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/chatnotify"
	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/ws"
)

// A client outside the web app, with an API token, hears on its person's own
// channel that an agent replied. Colleagues hear nothing, not on the workspace's
// channel either, and nobody may listen on somebody else's.
func TestAnExternalClientHearsAboutItsInbox(t *testing.T) {
	rig := newRunAudienceRig(t)
	validator, err := auth.NewJWTValidator("this-is-a-32-char-test-secret-pad")
	if err != nil {
		t.Fatal(err)
	}
	hub := ws.NewHub(newTestLogger(), nil, validator, sessions.NewDBStore(rig.h.db))
	hub.SetChannelAuthorizer(ws.NewDBChannelAuthorizer(rig.h.db))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go hub.Run(ctx)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws", hub.HandleUpgrade)
	mux.Handle("/", rig.router)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	connect := func(user string, channels ...string) chan cli.WSMessage {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/ws-token", nil)
		req.Header.Set("Authorization", "Bearer "+rig.tokens[user])
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var ticket struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&ticket); err != nil || ticket.Token == "" {
			t.Fatalf("%s gets no ticket: %d %v", user, resp.StatusCode, err)
		}
		client, err := cli.NewWSClient(srv.URL, ticket.Token)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		heard := make(chan cli.WSMessage, 32)
		go func() {
			for {
				m, err := client.ReadMessage()
				if err != nil {
					heard <- cli.WSMessage{Type: "closed: " + err.Error()}
					return
				}
				heard <- *m
			}
		}()
		for _, channel := range channels {
			if err := client.Subscribe(channel); err != nil {
				t.Fatal(err)
			}
		}
		// The server answers in order, so after the pong the subscriptions are decided.
		if err := client.Ping(); err != nil {
			t.Fatal(err)
		}
		for {
			select {
			case m := <-heard:
				if m.Type == "pong" {
					return heard
				}
				t.Logf("%s before the pong: %s %s %s", user, m.Type, m.Channel, m.Payload)
				if strings.HasPrefix(m.Type, "closed") {
					return heard
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s gets no pong", user)
			}
		}
	}
	own, shared := "user:"+rig.user, "workspace:"+rig.workspace
	author := connect("author", own)
	colleague := connect("ra-manager", shared)
	// The server ends a connection that asks for a channel it may not have.
	connect("ra-manager", own)
	if !hub.IsUserSubscribed(own, rig.user) || !hub.IsUserSubscribed(shared, "ra-manager") {
		t.Fatal("the clients are not subscribed")
	}

	var agent, slug string
	if err := rig.h.db.QueryRow(`SELECT a.id,a.slug FROM chats c JOIN agents a ON a.id=c.agent_id WHERE c.id=?`, rig.chat).Scan(&agent, &slug); err != nil {
		t.Fatal(err)
	}
	chatnotify.New(rig.h.db, hub, newTestLogger()).NotifyAssistantReply(ctx, chatbridge.ReplyNotification{
		ChatID: rig.chat, WorkspaceID: rig.workspace, AgentID: agent, AgentSlug: slug, Visibility: "private",
		AuthorUserID: rig.user, ReplyText: "Done.", RepliedAt: time.Now().UTC(),
	})
	// Everybody hears this one, so what came before it is all there was.
	hub.BroadcastChannel("user", rig.user, "test.end", nil)
	hub.BroadcastChannel("workspace", rig.workspace, "test.end", nil)
	inbox := func(who string, heard chan cli.WSMessage) (out []string) {
		for {
			select {
			case m := <-heard:
				if m.Type == "test.end" {
					return out
				}
				if m.Type == "inbox.updated" {
					out = append(out, m.Channel+" "+string(m.Payload))
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s never heard the end", who)
			}
		}
	}
	if got := inbox("the author", author); len(got) != 1 || got[0] != own+` {"source":"chat_reply"}` {
		t.Errorf("the author heard %q", got)
	}
	if got := inbox("the colleague", colleague); len(got) != 0 {
		t.Errorf("a colleague heard %q", got)
	}
	if hub.IsUserSubscribed(own, "ra-manager") {
		t.Error("a colleague listens on the author's channel")
	}
}
