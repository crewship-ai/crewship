package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
)

// A colleague in the same crew may use the crew's files, but not the
// attachments of someone else's private chat, which are stored among them.
// Drives the production router (middleware, auth, route table) against a fake
// crewshipd, for listing, download, save and delete on both the agent and the
// crew door.
func TestCrewColleagueCannotReachAnotherPrivateChatsAttachment(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	crew := seedCrewRow(t, db, "crew-att", ws, "Finance", "finance")
	agent := seedAgentRow(t, db, "agent-att", ws, crew, "Alex", "alex", "AGENT")
	for _, u := range []struct{ id, email, role string }{
		{"u-alice", "alice@x", "MEMBER"}, {"u-bob", "bob@x", "MANAGER"}, {"u-out", "out@x", "MEMBER"},
	} {
		execOrFatal(t, db, `INSERT INTO users (id, email, full_name) VALUES (?, ?, ?)`, u.id, u.email, u.email)
		execOrFatal(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES (?, ?, ?, ?)`, "m-"+u.id, ws, u.id, u.role)
	}
	execOrFatal(t, db, `INSERT INTO crew_members (id, crew_id, user_id) VALUES ('cm-a', ?, 'u-alice'), ('cm-b', ?, 'u-bob')`, crew, crew)
	execOrFatal(t, db, `INSERT INTO chats (id, workspace_id, agent_id, created_by, visibility) VALUES ('chat-alice', ?, ?, 'u-alice', 'private')`, ws, agent)

	attachment := crew + "/alex/attachments/chat-alice/att-1/offer.xlsx"
	report := crew + "/alex/report.md"
	// Bytes left behind by a chat that no longer exists.
	orphan := crew + "/alex/attachments/chat-gone/att-9/old.xlsx"
	var mu sync.Mutex
	var reached []string
	sock := newUnixIPCServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reached = append(reached, r.Method+" "+r.URL.Path+" "+r.URL.Query().Get("path"))
		mu.Unlock()
		_, _ = io.Copy(io.Discard, r.Body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/files"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"files": []map[string]any{
				{"path": crew + "/alex/attachments", "name": "attachments", "is_dir": true},
				{"path": crew + "/alex/attachments/chat-alice", "name": "chat-alice", "is_dir": true},
				{"path": attachment, "name": "offer.xlsx"},
				{"path": orphan, "name": "old.xlsx"},
				{"path": report, "name": "report.md"},
			}})
		default:
			_, _ = w.Write([]byte("bytes"))
		}
	}))

	const secret = "test-secret-for-jwt-signing-32chars!!"
	router, err := NewRouter(db, secret, newTestLogger(), WithSocketPath(sock))
	if err != nil {
		t.Fatal(err)
	}
	v, err := auth.NewJWTValidator(secret)
	if err != nil {
		t.Fatal(err)
	}
	tokenFor := func(user string) string {
		sess, err := sessions.NewDBStore(db).Create(context.Background(), user, "test", "127.0.0.1", auth.RefreshTokenTTL)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := v.IssueAccessToken(user, sess.ID, user, user+"@x")
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	call := func(user, method, path string) (*httptest.ResponseRecorder, int) {
		mu.Lock()
		before := len(reached)
		mu.Unlock()
		req := httptest.NewRequest(method, path, strings.NewReader("new"))
		req.Header.Set("Authorization", "Bearer "+tokenFor(user))
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		mu.Lock()
		defer mu.Unlock()
		return rr, len(reached) - before
	}
	q := "?workspace_id=" + ws + "&path="
	agentDownload := "/api/v1/agents/" + agent + "/files/download" + q + url.QueryEscape("attachments/chat-alice/att-1/offer.xlsx")
	crewDownload := "/api/v1/crews/" + crew + "/files/download" + q + url.QueryEscape(attachment)
	crewSave := "/api/v1/crews/" + crew + "/files/save" + q + url.QueryEscape(attachment)
	crewDelete := "/api/v1/crews/" + crew + "/files/delete" + q + url.QueryEscape(attachment)
	agentSave := "/api/v1/agents/" + agent + "/files/save" + q + url.QueryEscape("attachments/chat-alice/att-1/offer.xlsx")
	listings := []string{
		"/api/v1/agents/" + agent + "/files?workspace_id=" + ws + "&recursive=true",
		"/api/v1/crews/" + crew + "/files?workspace_id=" + ws + "&recursive=true",
	}

	// Bob (a MANAGER, so he may write crew files) is in the crew but not in
	// Alice's private chat.
	for _, l := range listings {
		rr, _ := call("u-bob", http.MethodGet, l)
		if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "chat-alice") || !strings.Contains(rr.Body.String(), "report.md") {
			t.Fatalf("bob lists %s: %d %s", l, rr.Code, rr.Body.String())
		}
	}
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, agentDownload}, {http.MethodGet, crewDownload},
		{http.MethodPut, crewSave}, {http.MethodPut, agentSave}, {http.MethodDelete, crewDelete},
	} {
		rr, n := call("u-bob", c.method, c.path)
		if rr.Code != http.StatusNotFound || n != 0 {
			t.Fatalf("bob %s %s: %d after %d crewshipd calls, want 404 and none; body=%s", c.method, c.path, rr.Code, n, rr.Body.String())
		}
	}
	// A deleted chat's leftover attachment is not anybody's to read.
	if rr, n := call("u-bob", http.MethodGet, "/api/v1/crews/"+crew+"/files/download"+q+url.QueryEscape(orphan)); rr.Code != http.StatusNotFound || n != 0 {
		t.Fatalf("bob downloads an orphaned attachment: %d (%d calls)", rr.Code, n)
	}
	for _, l := range listings {
		if rr, _ := call("u-bob", http.MethodGet, l); strings.Contains(rr.Body.String(), "chat-gone") {
			t.Fatalf("bob sees an orphaned attachment in %s: %s", l, rr.Body.String())
		}
	}
	// crewshipd deletes folders recursively: no folder that holds attachments.
	for _, folder := range []string{crew + "/alex/attachments", crew + "/alex", crew, "alex/attachments"} {
		rr, n := call("u-bob", http.MethodDelete, "/api/v1/crews/"+crew+"/files/delete"+q+url.QueryEscape(folder))
		if rr.Code != http.StatusForbidden || n != 0 {
			t.Fatalf("bob deletes %s: %d after %d crewshipd calls, want 403 and none; body=%s", folder, rr.Code, n, rr.Body.String())
		}
	}
	// Hosts that ignore letter case (macOS, Windows) resolve these to the same folders.
	for _, p := range []string{crew + "/alex/ATTACHMENTS/chat-alice/att-1/offer.xlsx", crew + "/alex/Attachments/chat-alice/att-1/offer.xlsx"} {
		if rr, n := call("u-bob", http.MethodGet, "/api/v1/crews/"+crew+"/files/download"+q+url.QueryEscape(p)); rr.Code != http.StatusNotFound || n != 0 {
			t.Fatalf("bob downloads %s: %d (%d calls)", p, rr.Code, n)
		}
	}
	// Any top-level folder may hold attachments (an agent's, or one a renamed,
	// deleted or moved agent left behind): only OWNER/ADMIN delete it.
	for _, folder := range []string{crew + "/old-agent", crew + "/ALEX/Attachments"} {
		if rr, n := call("u-bob", http.MethodDelete, "/api/v1/crews/"+crew+"/files/delete"+q+url.QueryEscape(folder)); rr.Code != http.StatusForbidden || n != 0 {
			t.Fatalf("bob deletes %s: %d (%d calls)", folder, rr.Code, n)
		}
	}
	// The crew's git diff carries file contents: an outsider gets nothing.
	if rr, n := call("u-out", http.MethodGet, "/api/v1/crews/"+crew+"/git-diff?workspace_id="+ws); rr.Code != http.StatusForbidden || n != 0 {
		t.Fatalf("outsider reads the crew diff: %d (%d calls)", rr.Code, n)
	}
	if rr, n := call("u-bob", http.MethodDelete, "/api/v1/crews/"+crew+"/files/delete"+q+url.QueryEscape(report)); n != 1 {
		t.Fatalf("bob deletes an ordinary crew file: %d (%d calls)", rr.Code, n)
	}
	if rr, n := call("u-bob", http.MethodGet, "/api/v1/crews/"+crew+"/files/download"+q+url.QueryEscape(report)); rr.Code != http.StatusOK || n != 1 {
		t.Fatalf("bob downloads the crew's own file: %d (%d calls)", rr.Code, n)
	}

	// Alice reads her own attachment through the same doors.
	for _, l := range listings {
		if rr, _ := call("u-alice", http.MethodGet, l); !strings.Contains(rr.Body.String(), "offer.xlsx") {
			t.Fatalf("alice lists %s without her attachment: %s", l, rr.Body.String())
		}
	}
	for _, p := range []string{agentDownload, crewDownload} {
		if rr, n := call("u-alice", http.MethodGet, p); rr.Code != http.StatusOK || n != 1 {
			t.Fatalf("alice downloads %s: %d (%d calls)", p, rr.Code, n)
		}
	}

	// The workspace OWNER reads every chat, so nothing is withheld from them.
	if rr, n := call(owner, http.MethodGet, "/api/v1/crews/"+crew+"/files/download"+q+url.QueryEscape(orphan)); rr.Code != http.StatusOK || n != 1 {
		t.Fatalf("owner downloads an orphaned attachment: %d (%d calls)", rr.Code, n)
	}
	if rr, n := call(owner, http.MethodDelete, "/api/v1/crews/"+crew+"/files/delete"+q+url.QueryEscape(crew+"/alex/attachments")); n != 1 {
		t.Fatalf("owner deletes the attachments folder: %d (%d calls)", rr.Code, n)
	}

	// Someone outside the crew gets nothing at all.
	for _, l := range append(listings, crewDownload) {
		if rr, n := call("u-out", http.MethodGet, l); rr.Code != http.StatusForbidden || n != 0 {
			t.Fatalf("outsider %s: %d (%d calls)", l, rr.Code, n)
		}
	}
}
