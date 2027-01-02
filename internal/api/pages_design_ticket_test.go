package api

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/gorilla/websocket"
)

// The real router, middleware and upgrade: a page that still belongs to one
// session must not join the canvas under the cookie of another.
func TestDesignWebsocketBelongsToTheSessionOfItsPage(t *testing.T) {
	const secret = "synthetic-design-ticket-secret-long-enough"
	f := newDesignAuthorityFixture(t)
	f.addUser(t, "bob")
	if w := f.grant(t, "bob", "write"); w.Code != 200 {
		t.Fatalf("grant %d %s", w.Code, w.Body)
	}
	var log bytes.Buffer
	router, err := NewRouter(f.h.db, secret, slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})), WithInternalToken("synthetic-design-ticket-internal-master-long-enough"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { router.Shutdown() })
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	v, err := auth.NewJWTValidator(secret)
	if err != nil {
		t.Fatal(err)
	}
	cookie := func(user, sid string) string {
		mustExec(t, f.h.db, `INSERT INTO user_sessions(id,user_id,expires_at) VALUES(?,?,?)`, sid, user, time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano))
		access, err := v.IssueAccessToken(user, sid, user, user+"@example.test")
		if err != nil {
			t.Fatal(err)
		}
		return sessionCookieName(httptest.NewRequest("GET", server.URL, nil)) + "=" + access
	}
	owner, again, bob := cookie(f.owner, "design-owner"), cookie(f.owner, "design-owner-again"), cookie("bob", "design-bob")
	request, _ := http.NewRequest("GET", server.URL+"/api/v1/ws-token", nil)
	request.Header.Set("Cookie", owner)
	answer, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer answer.Body.Close()
	var minted struct{ Token string }
	if json.NewDecoder(answer.Body).Decode(&minted) != nil || minted.Token == "" {
		t.Fatalf("no ticket: %d", answer.StatusCode)
	}
	expired, err := auth.NewJWTValidator(secret)
	if err != nil {
		t.Fatal(err)
	}
	expired.SetClock(func() time.Time { return time.Now().Add(-time.Hour) })
	old, err := expired.IssueWSTicket(f.owner, "design-owner", "", "")
	if err != nil {
		t.Fatal(err)
	}
	ticket := designTicketProtocol + minted.Token
	for _, c := range []struct {
		name, cookie string
		offered      []string
		status       int
	}{
		{"its own session", owner, []string{designProtocol, ticket}, 101},
		{"another person", bob, []string{designProtocol, ticket}, 409},
		{"another session of the same person", again, []string{designProtocol, ticket}, 409},
		{"an expired ticket", owner, []string{designProtocol, designTicketProtocol + old}, 401},
		{"two tickets", owner, []string{designProtocol, ticket, ticket}, 401},
		{"a broken ticket", owner, []string{designProtocol, designTicketProtocol + "x"}, 401},
		{"no ticket", owner, nil, 409},
		{"only the public name", owner, []string{designProtocol}, 409},
	} {
		t.Run(c.name, func(t *testing.T) {
			log.Reset()
			dialer := websocket.Dialer{Subprotocols: c.offered, HandshakeTimeout: 10 * time.Second}
			conn, response, err := dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/api/v1/pages/board/design/ws?workspace_id="+f.workspace,
				http.Header{"Cookie": {c.cookie}, "Origin": {server.URL}})
			if response == nil {
				t.Fatal(err)
			}
			if conn != nil {
				defer conn.Close()
			}
			if response.StatusCode != c.status {
				t.Fatalf("status %d, want %d", response.StatusCode, c.status)
			}
			body, _ := io.ReadAll(response.Body)
			bare := len(c.offered) < 2
			reason, header := reasonSessionChanged, "changed"
			if bare {
				reason, header = reasonTicketRequired, ""
			}
			if c.status == 409 && (!strings.Contains(string(body), reason) || response.Header.Get(sessionTagHeader) != header) {
				t.Errorf("answer %v %s", response.Header, body)
			}
			want := ""
			if c.status == 101 {
				want = designProtocol
			}
			if got := response.Header.Get("Sec-WebSocket-Protocol"); got != want {
				t.Errorf("selected protocol %q, want %q", got, want)
			}
			if said := string(body) + log.String(); strings.Contains(said, minted.Token) || strings.Contains(said, old) {
				t.Error("the ticket is repeated in the answer or the log")
			}
			if got := strings.Contains(log.String(), "brought no session ticket"); got != bare {
				t.Errorf("missing ticket logged: %v\n%s", got, log.String())
			}
		})
	}
	// A page from before tickets keeps reading, or it would drop its canvas.
	for _, header := range []http.Header{{}, {"Sec-Fetch-Mode": {"cors"}, "Referer": {server.URL + "/artifacts/board"}}} {
		r, _ := http.NewRequest("GET", server.URL+"/api/v1/pages/board/design?workspace_id="+f.workspace, nil)
		r.Header = header
		r.Header.Set("Cookie", owner)
		answer, err := server.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		answer.Body.Close()
		if answer.StatusCode != 200 {
			t.Errorf("reading with %v: %d", header, answer.StatusCode)
		}
	}

	// Reconnecting asks for a ticket each time, every two seconds at most. A
	// minute of it, from five tabs, stays within the request limit.
	for i := range 5 * 30 {
		r, _ := http.NewRequest("GET", server.URL+"/api/v1/ws-token", nil)
		r.Header.Set("Cookie", owner)
		answer, err := server.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, answer.Body)
		answer.Body.Close()
		if answer.StatusCode != 200 {
			t.Fatalf("ticket %d: %d", i, answer.StatusCode)
		}
	}
}
