package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
)

// fileRouteHarness drives the production router against a fake crewshipd that
// lists a fixed tree and accepts every write, counting what reached it.
type fileRouteHarness struct {
	t       *testing.T
	router  http.Handler
	tokenOf func(string) string
	mu      sync.Mutex
	reached []string
	// links maps a path to the storage key crewshipd names for it.
	links map[string]string
	ws    string
	crew  string
	agent string
	owner string
	db    *sql.DB
}

func newFileRouteHarness(t *testing.T) *fileRouteHarness {
	t.Helper()
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	crew := seedCrewRow(t, db, "crew-fa", ws, "Sales", "sales")
	agent := seedAgentRow(t, db, "agent-fa", ws, crew, "Alex", "alex", "AGENT")
	for _, u := range []struct{ id, role string }{
		{"u-member", "MEMBER"}, {"u-viewer", "VIEWER"}, {"u-out", "MEMBER"}, {"u-guest", "MEMBER"}, {"u-vguest", "VIEWER"},
	} {
		execOrFatal(t, db, `INSERT INTO users (id, email, full_name) VALUES (?, ?, ?)`, u.id, u.id+"@x", u.id)
		execOrFatal(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES (?, ?, ?, ?)`, "m-"+u.id, ws, u.id, u.role)
	}
	execOrFatal(t, db, `INSERT INTO crew_members (id, crew_id, user_id) VALUES ('cm-m', ?, 'u-member'), ('cm-v', ?, 'u-viewer')`, crew, crew)
	h := &fileRouteHarness{t: t, ws: ws, crew: crew, agent: agent, db: db}
	sock := newUnixIPCServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.reached = append(h.reached, r.Method+" "+r.URL.Path+" "+r.URL.Query().Get("path"))
		target, linked := h.links[r.URL.Query().Get("path")]
		h.mu.Unlock()
		if linked && strings.HasSuffix(r.URL.Path, "/files/download") {
			if target != "" {
				w.Header().Set(LinkTargetHeader, url.PathEscape(target))
			}
			w.Header().Set("Content-Disposition", `attachment; filename="latest.md"`)
			http.Error(w, "links are not served", http.StatusUnprocessableEntity)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.HasSuffix(r.URL.Path, "/files") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"files": []map[string]any{
				{"path": crew + "/alex", "name": "alex", "is_dir": true},
				{"path": crew + "/alex/reports", "name": "reports", "is_dir": true},
				{"path": crew + "/alex/reports/q1.md", "name": "q1.md"},
				{"path": crew + "/alex/private", "name": "private", "is_dir": true},
				{"path": crew + "/alex/private/plan.md", "name": "plan.md"},
				{"path": crew + "/alex/runs", "name": "runs", "is_dir": true},
				{"path": "crews/" + crew + "/shared/brief.md", "name": "brief.md"},
			}})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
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
	h.router = router
	h.tokenOf = func(user string) string {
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
	h.owner = owner
	return h
}

func (h *fileRouteHarness) call(user, method, path, body string) (*httptest.ResponseRecorder, int) {
	h.t.Helper()
	h.mu.Lock()
	before := len(h.reached)
	h.mu.Unlock()
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	req := httptest.NewRequest(method, path+sep+"workspace_id="+h.ws, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+h.tokenOf(user))
	if body != "" && method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	rr := httptest.NewRecorder()
	h.router.ServeHTTP(rr, req)
	h.mu.Lock()
	defer h.mu.Unlock()
	return rr, len(h.reached) - before
}

func (h *fileRouteHarness) listing(user string) map[string][]string {
	h.t.Helper()
	rr, _ := h.call(user, http.MethodGet, "/api/v1/crews/"+h.crew+"/files?recursive=true", "")
	if rr.Code != http.StatusOK {
		h.t.Fatalf("%s lists: %d %s", user, rr.Code, rr.Body.String())
	}
	var items []struct {
		Path    string   `json:"path"`
		ID      string   `json:"id"`
		Place   string   `json:"place"`
		Actions []string `json:"actions"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &items); err != nil {
		h.t.Fatal(err)
	}
	out := map[string][]string{}
	for _, it := range items {
		if it.ID == "" || it.Place == "" {
			h.t.Errorf("%s: item %s without id or place", user, it.Path)
		}
		out[it.Path] = it.Actions
	}
	return out
}

func TestCrewFileRoutes_MemberEditsViewerReadsOutsiderNothing(t *testing.T) {
	h := newFileRouteHarness(t)
	save := func(user, p string) (int, int) {
		rr, n := h.call(user, http.MethodPut, "/api/v1/crews/"+h.crew+"/files/save?path="+url.QueryEscape(p), "x")
		return rr.Code, n
	}
	// A crew member is an Editor whatever the workspace MEMBER role used to allow.
	for _, p := range []string{h.crew + "/alex/inputs/a.csv", "shared/inbox/b.csv"} {
		if code, n := save("u-member", p); code != http.StatusOK || n != 1 {
			t.Errorf("member saves %s: %d (%d calls)", p, code, n)
		}
	}
	rr, n := h.call("u-member", http.MethodPut, "/api/v1/agents/"+h.agent+"/files/save?path=notes.md", "x")
	if rr.Code != http.StatusOK || n != 1 {
		t.Errorf("member saves through the agent door: %d (%d calls) %s", rr.Code, n, rr.Body.String())
	}
	// Run records stay the runtime's, for the owner too.
	if code, n := save(h.owner, h.crew+"/alex/runs/r1/x.txt"); code != http.StatusForbidden || n != 0 {
		t.Errorf("owner writes a run record: %d (%d calls)", code, n)
	}
	// A workspace VIEWER in the crew reads and never writes.
	rr, n = h.call("u-viewer", http.MethodPut, "/api/v1/crews/"+h.crew+"/files/save?path="+url.QueryEscape(h.crew+"/alex/x.md"), "x")
	if rr.Code != http.StatusForbidden || n != 0 {
		t.Errorf("viewer saves: %d (%d calls) %s", rr.Code, n, rr.Body.String())
	}
	// Deleting is for good here, so it is a manager's.
	rr, n = h.call("u-member", http.MethodDelete, "/api/v1/crews/"+h.crew+"/files/delete?path="+url.QueryEscape(h.crew+"/alex/reports/q1.md"), "")
	if rr.Code != http.StatusForbidden || n != 0 || !strings.Contains(rr.Body.String(), "manager_only") {
		t.Errorf("member deletes: %d (%d calls) %s", rr.Code, n, rr.Body.String())
	}
	if rr, n := h.call(h.owner, http.MethodDelete, "/api/v1/crews/"+h.crew+"/files/delete?path="+url.QueryEscape(h.crew+"/alex/reports/q1.md"), ""); rr.Code != http.StatusOK || n != 1 {
		t.Errorf("owner deletes: %d (%d calls)", rr.Code, n)
	}
	// Outside the crew: refused, and no names.
	rr, n = h.call("u-out", http.MethodGet, "/api/v1/crews/"+h.crew+"/files", "")
	if rr.Code != http.StatusForbidden || n != 0 || strings.Contains(rr.Body.String(), "q1.md") {
		t.Errorf("outsider lists: %d (%d calls) %s", rr.Code, n, rr.Body.String())
	}

	member := h.listing("u-member")
	if got := strings.Join(member[h.crew+"/alex/reports/q1.md"], ","); got != "read,write,organize,restore" {
		t.Errorf("member's actions on a working file = %q", got)
	}
	if got := strings.Join(member[h.crew+"/alex/runs"], ","); got != "read" {
		t.Errorf("member's actions on runs = %q", got)
	}
	if got := strings.Join(h.listing("u-viewer")[h.crew+"/alex/reports/q1.md"], ","); got != "read" {
		t.Errorf("viewer's actions = %q", got)
	}
	if got := strings.Join(h.listing(h.owner)["crews/"+h.crew+"/shared/brief.md"], ","); got != "read,write,organize,restore,share,purge" {
		t.Errorf("owner's actions on a shared file = %q", got)
	}
}

// A link is served to exactly the people who may read what it leads to. To
// everyone else it looks like a file that is not there.
func TestCrewFileRoutes_LinkNeedsAccessToItsTarget(t *testing.T) {
	h := newFileRouteHarness(t)
	link := h.crew + "/alex/reports/latest.md"
	body := `{"path":"` + h.crew + `/alex/reports","user_id":"u-guest","level":"viewer"}`
	if rr, _ := h.call(h.owner, http.MethodPost, "/api/v1/crews/"+h.crew+"/files/grants", body); rr.Code != http.StatusCreated {
		t.Fatalf("grant: %d %s", rr.Code, rr.Body)
	}
	crewDoor, agentDoor := "/api/v1/crews/"+h.crew+"/files/download?path=", "/api/v1/agents/"+h.agent+"/files/download?path="
	get := func(user, door, p string) *httptest.ResponseRecorder {
		rr, _ := h.call(user, http.MethodGet, door+url.QueryEscape(p), "")
		return rr
	}
	missing := get(h.owner, crewDoor, link)
	h.links = map[string]string{link: ""}
	if missing.Code != http.StatusOK {
		t.Fatalf("the link's own path: %d", missing.Code)
	}
	if missing = get(h.owner, crewDoor, link); missing.Code != http.StatusNotFound {
		t.Fatalf("a link that leads nowhere: %d %s", missing.Code, missing.Body)
	}
	served := map[string]int{}
	for _, target := range []string{
		h.crew + "/alex/reports/q1.md",
		h.crew + "/alex/private/plán 1.md",
		h.crew + "/alex/attachments/chat-private/a1/secret.pdf",
		h.crew + "/alex/runs/r1/out.txt",
		h.crew + "/alex/.mcp.json",
		"crews/" + h.crew + "/shared/brief.md",
		"another-crew/alex/x.md",
	} {
		for _, user := range []string{h.owner, "u-member", "u-viewer", "u-guest"} {
			p := target
			if rest, ok := strings.CutPrefix(target, "crews/"+h.crew+"/"); ok {
				p = rest
			}
			h.links = nil
			may := get(user, crewDoor, p).Code == http.StatusOK
			h.links = map[string]string{link: target}
			for _, door := range []string{crewDoor, agentDoor} {
				rr := get(user, door, link)
				if len(rr.Result().Header.Values(LinkTargetHeader)) != 0 || strings.Contains(rr.Body.String(), "secret") {
					t.Errorf("%s learns where the link to %s leads", user, target)
				}
				if may {
					served[user]++
					if rr.Code != http.StatusOK || rr.Header().Get("Content-Disposition") != `attachment; filename="latest.md"` {
						t.Errorf("%s through a link to %s: %d %v", user, target, rr.Code, rr.Header())
					}
				} else if rr.Code != http.StatusNotFound || rr.Body.String() != missing.Body.String() {
					t.Errorf("%s through a link to %s: %d %s, want the 404 of a missing file", user, target, rr.Code, rr.Body)
				}
			}
		}
	}
	if served["u-member"] == 0 || served["u-guest"] != 2 {
		t.Errorf("served %v, want some for the member and only the granted folder for the guest", served)
	}
	// The target is asked for by its own name once; another link ends there.
	h.links = map[string]string{link: h.crew + "/alex/reports/q1.md", h.crew + "/alex/reports/q1.md": h.crew + "/alex/reports/q2.md"}
	if rr, n := h.call(h.owner, http.MethodGet, crewDoor+url.QueryEscape(link), ""); rr.Code != http.StatusNotFound || n != 2 {
		t.Errorf("a link to a link: %d after %d requests, want 404 after 2", rr.Code, n)
	}
}

func TestCrewFileRoutes_GrantOpensOneItemOnly(t *testing.T) {
	h := newFileRouteHarness(t)
	grant := func(by, user, p, level string) *httptest.ResponseRecorder {
		body := `{"path":"` + p + `","user_id":"` + user + `","level":"` + level + `"}`
		rr, _ := h.call(by, http.MethodPost, "/api/v1/crews/"+h.crew+"/files/grants", body)
		return rr
	}
	// Granting is a manager's: a crew Editor may not.
	if rr := grant("u-member", "u-guest", h.crew+"/alex/reports", "editor"); rr.Code != http.StatusForbidden {
		t.Fatalf("member grants: %d %s", rr.Code, rr.Body.String())
	}
	if rr := grant(h.owner, "u-guest", h.crew+"/alex/reports", "editor"); rr.Code != http.StatusCreated {
		t.Fatalf("owner grants: %d %s", rr.Code, rr.Body.String())
	}
	// An Editor grant does not lift a workspace VIEWER over the ceiling.
	rr := grant(h.owner, "u-vguest", h.crew+"/alex/reports", "editor")
	if rr.Code != http.StatusCreated || !strings.Contains(rr.Body.String(), `"effective_level":"viewer"`) {
		t.Fatalf("owner grants a viewer: %d %s", rr.Code, rr.Body.String())
	}
	// A grant on run records or someone's chat would cross a boundary: the
	// grant row may exist, but it opens nothing the boundary closes.
	guest := h.listing("u-guest")
	var paths []string
	for p := range guest {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	if strings.Join(paths, " ") != h.crew+"/alex/reports "+h.crew+"/alex/reports/q1.md" {
		t.Errorf("guest sees %v, want only the granted folder and what is in it", paths)
	}
	if got := strings.Join(guest[h.crew+"/alex/reports/q1.md"], ","); got != "read,write,organize,restore" {
		t.Errorf("guest editor's actions = %q", got)
	}
	if got := strings.Join(h.listing("u-vguest")[h.crew+"/alex/reports/q1.md"], ","); got != "read" {
		t.Errorf("viewer guest's actions = %q", got)
	}
	dl := func(user, p string) int {
		rr, _ := h.call(user, http.MethodGet, "/api/v1/crews/"+h.crew+"/files/download?path="+url.QueryEscape(p), "")
		return rr.Code
	}
	if code := dl("u-guest", h.crew+"/alex/reports/q1.md"); code != http.StatusOK {
		t.Errorf("guest downloads the granted file: %d", code)
	}
	for _, p := range []string{h.crew + "/alex/private/plan.md", "shared/brief.md"} {
		if code := dl("u-guest", p); code != http.StatusNotFound {
			t.Errorf("guest downloads %s outside the grant: %d, want 404", p, code)
		}
	}
	if rr, n := h.call("u-guest", http.MethodPut, "/api/v1/crews/"+h.crew+"/files/save?path="+url.QueryEscape(h.crew+"/alex/reports/q2.md"), "x"); rr.Code != http.StatusOK || n != 1 {
		t.Errorf("guest editor saves inside the grant: %d (%d)", rr.Code, n)
	}
	if rr, n := h.call("u-vguest", http.MethodPut, "/api/v1/crews/"+h.crew+"/files/save?path="+url.QueryEscape(h.crew+"/alex/reports/q2.md"), "x"); rr.Code != http.StatusForbidden || n != 0 {
		t.Errorf("viewer guest saves: %d (%d)", rr.Code, n)
	}
	rr, _ = h.call("u-guest", http.MethodGet, "/api/v1/crews/"+h.crew+"/files/shared-with-me", "")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"name":"reports"`) || strings.Contains(rr.Body.String(), "private") {
		t.Errorf("shared-with-me: %d %s", rr.Code, rr.Body.String())
	}

	// Revoking closes it again.
	rr, _ = h.call(h.owner, http.MethodGet, "/api/v1/crews/"+h.crew+"/files/grants?path="+url.QueryEscape(h.crew+"/alex/reports"), "")
	var grants []struct {
		ID     string `json:"id"`
		UserID string `json:"user_id"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &grants); err != nil || len(grants) != 2 {
		t.Fatalf("grants list: %d %s", rr.Code, rr.Body.String())
	}
	for _, g := range grants {
		if g.UserID != "u-guest" {
			continue
		}
		if rr, _ := h.call(h.owner, http.MethodDelete, "/api/v1/crews/"+h.crew+"/files/grants/"+g.ID, ""); rr.Code != http.StatusNoContent {
			t.Fatalf("revoke: %d %s", rr.Code, rr.Body.String())
		}
	}
	if rr, _ := h.call("u-guest", http.MethodGet, "/api/v1/crews/"+h.crew+"/files", ""); rr.Code != http.StatusForbidden {
		t.Errorf("after revoke the guest lists: %d", rr.Code)
	}
}

func TestCrewFileRoutes_TrashActivityAndRetries(t *testing.T) {
	h := newFileRouteHarness(t)
	post := func(user, p, body string, headers ...string) (*httptest.ResponseRecorder, int) {
		h.mu.Lock()
		before := len(h.reached)
		h.mu.Unlock()
		req := httptest.NewRequest(http.MethodPost, p+"?workspace_id="+h.ws, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+h.tokenOf(user))
		req.Header.Set("Content-Type", "application/json")
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		rr := httptest.NewRecorder()
		h.router.ServeHTTP(rr, req)
		h.mu.Lock()
		defer h.mu.Unlock()
		return rr, len(h.reached) - before
	}
	base := "/api/v1/crews/" + h.crew + "/files/"
	file := h.crew + "/alex/reports/q1.md"

	// A viewer neither moves nor trashes.
	if rr, n := post("u-viewer", base+"trash", `{"path":"`+file+`"}`); rr.Code != http.StatusForbidden || n != 0 {
		t.Errorf("viewer trashes: %d (%d)", rr.Code, n)
	}
	if rr, n := post("u-viewer", base+"move", `{"from":"`+file+`","to":"`+h.crew+`/alex/q1.md"}`); rr.Code != http.StatusForbidden || n != 0 {
		t.Errorf("viewer moves: %d (%d)", rr.Code, n)
	}
	// Run records do not move, and nothing moves into them.
	if rr, n := post(h.owner, base+"move", `{"from":"`+file+`","to":"`+h.crew+`/alex/runs/r1/q1.md"}`); rr.Code != http.StatusForbidden || n != 0 {
		t.Errorf("move into runs: %d (%d)", rr.Code, n)
	}
	// The member trashes; a retry with the same key does it once.
	rr, n := post("u-member", base+"trash", `{"path":"`+file+`"}`, "Idempotency-Key", "k-1")
	if rr.Code != http.StatusOK || n != 2 { // stat + move
		t.Fatalf("member trashes: %d (%d) %s", rr.Code, n, rr.Body.String())
	}
	first := rr.Body.String()
	rr, n = post("u-member", base+"trash", `{"path":"`+file+`"}`, "Idempotency-Key", "k-1")
	if rr.Code != http.StatusOK || n != 0 || rr.Body.String() != first || rr.Header().Get("Idempotent-Replayed") != "true" {
		t.Errorf("retry: %d (%d) %s", rr.Code, n, rr.Body.String())
	}
	var trashed struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal([]byte(first), &trashed)

	list := func(user string) string {
		rr, _ := h.call(user, http.MethodGet, base+"trash", "")
		return rr.Body.String()
	}
	if got := list("u-member"); !strings.Contains(got, `"actions":["read","restore"]`) {
		t.Errorf("member's trash: %s", got)
	}
	if got := list("u-out"); strings.Contains(got, "q1.md") {
		t.Errorf("outsider sees the trash: %s", got)
	}
	// Purging is a manager's.
	rr, _ = h.call("u-member", http.MethodDelete, base+"trash/"+trashed.ID, "")
	if rr.Code != http.StatusForbidden {
		t.Errorf("member purges: %d", rr.Code)
	}
	// Restore needs today's right to write where it lands.
	if rr, _ := post("u-viewer", base+"trash/"+trashed.ID+"/restore", ""); rr.Code != http.StatusForbidden {
		t.Errorf("viewer restores: %d", rr.Code)
	}
	if rr, n := post("u-member", base+"trash/"+trashed.ID+"/restore", ""); rr.Code != http.StatusOK || n != 1 {
		t.Errorf("member restores: %d (%d) %s", rr.Code, n, rr.Body.String())
	}
	if got := list("u-member"); strings.Contains(got, trashed.ID) {
		t.Errorf("restored item still in the trash: %s", got)
	}

	// Activity: the member's trash and restore, shown to crew readers only.
	rr, _ = h.call("u-viewer", http.MethodGet, base+"activity", "")
	if rr.Code != http.StatusOK || strings.Count(rr.Body.String(), `"action":"trash"`) != 1 || !strings.Contains(rr.Body.String(), `"action":"restore"`) || !strings.Contains(rr.Body.String(), `"source":"web"`) {
		t.Errorf("activity: %d %s", rr.Code, rr.Body.String())
	}
	if rr, _ := h.call("u-out", http.MethodGet, base+"activity", ""); rr.Code != http.StatusForbidden {
		t.Errorf("outsider reads activity: %d", rr.Code)
	}
}

// Activity names an event only to someone who may read every item in it: a
// move across a grant's edge is hidden from the grantee on either side, and a
// removed generated file or chat attachment stays hidden after it is gone.
func TestCrewFileActivity_HidesEventsAcrossABoundary(t *testing.T) {
	h := newFileRouteHarness(t)
	rr, _ := h.call(h.owner, http.MethodPost, "/api/v1/crews/"+h.crew+"/files/grants", `{"path":"`+h.crew+`/alex/reports","user_id":"u-guest","level":"editor"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("grant: %d %s", rr.Code, rr.Body.String())
	}
	c := h.crew
	for _, e := range []struct{ id, action, path, to string }{
		{"ev-in", "move", c + "/alex/private/plan.md", c + "/alex/reports/plan.md"},
		{"ev-out", "move", c + "/alex/reports/q1.md", c + "/alex/private/q1.md"},
		{"ev-copy-out", "copy", c + "/alex/reports/q2.md", "crews/" + c + "/shared/q2.md"},
		{"ev-protected", "trash", c + "/alex/.codex/auth.json", ""},
		{"ev-chat", "delete", c + "/alex/attachments/someone-elses-chat/a1/pay.csv", ""},
		{"ev-inside", "delete", c + "/alex/reports/old.md", ""},
	} {
		var to any
		if e.to != "" {
			to = e.to
		}
		execOrFatal(t, h.db, `INSERT INTO crew_file_events (id, workspace_id, crew_id, action, path, to_path, actor_user_id, source) VALUES (?, ?, ?, ?, ?, ?, ?, 'web')`,
			e.id, h.ws, c, e.action, e.path, to, h.owner)
	}
	ids := func(user string) []string {
		rr, _ := h.call(user, http.MethodGet, "/api/v1/crews/"+h.crew+"/files/activity", "")
		if rr.Code != http.StatusOK {
			t.Fatalf("%s activity: %d %s", user, rr.Code, rr.Body.String())
		}
		var evs []struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &evs)
		var out []string
		for _, e := range evs {
			if strings.HasPrefix(e.ID, "ev-") {
				out = append(out, e.ID)
			}
		}
		sort.Strings(out)
		return out
	}
	if got := strings.Join(ids("u-guest"), " "); got != "ev-inside" {
		t.Errorf("grantee sees %q, want only ev-inside", got)
	}
	if got := strings.Join(ids("u-member"), " "); got != "ev-copy-out ev-in ev-inside ev-out" {
		t.Errorf("crew member sees %q", got)
	}
	if got := strings.Join(ids(h.owner), " "); strings.Contains(got, "ev-protected") {
		t.Errorf("owner sees a removed generated file: %q", got)
	}
}

// A folder that encloses another audience or generated configuration never
// travels as a whole: a copy, move or trash decided on the folder alone would
// carry out every chat's attachments, every run record or the agent's logins.
// Nothing lands in a configuration folder either. A plain folder still copies.
func TestCrewFileRoutes_FoldersEnclosingOtherAudiencesStay(t *testing.T) {
	h := newFileRouteHarness(t)
	base := "/api/v1/crews/" + h.crew + "/files/"
	refused := func(user, op, body string) {
		t.Helper()
		rr, n := h.call(user, http.MethodPost, base+op, body)
		if rr.Code != http.StatusForbidden || n != 0 || !strings.Contains(rr.Body.String(), "encloses_guarded") {
			t.Errorf("%s %s %s: %d (%d reached) %s", user, op, body, rr.Code, n, rr.Body.String())
		}
	}
	for _, from := range []string{
		h.crew + "/alex/attachments",
		h.crew + "/alex/ATTACHMENTS",
		h.crew + "/alex/runs",
		h.crew + "/alex/.codex",
		h.crew + "/alex/.Gemini",
		h.crew + "/alex",
		h.crew,
	} {
		refused("u-member", "move", `{"from":"`+from+`","to":"shared/loot","copy":true}`)
		refused(h.owner, "move", `{"from":"`+from+`","to":"shared/loot","copy":true}`)
		refused("u-member", "move", `{"from":"`+from+`","to":"`+h.crew+`/alex/loot"}`)
		refused(h.owner, "trash", `{"path":"`+from+`"}`)
	}
	refused("u-member", "move", `{"from":"`+h.crew+`/alex/reports","to":"`+h.crew+`/alex/.codex"}`)
	refused("u-member", "move", `{"from":"`+h.crew+`/alex/reports/q1.md","to":"`+h.crew+`/alex/.codex/q1.md","copy":true}`)

	if rr, n := h.call("u-member", http.MethodPost, base+"move", `{"from":"`+h.crew+`/alex/reports","to":"shared/reports","copy":true}`); rr.Code != http.StatusOK || n != 1 {
		t.Errorf("plain folder copy: %d (%d) %s", rr.Code, n, rr.Body.String())
	}
}

// Restore needs today's right to write where the item lands, and a trashed
// attachment of a chat the caller can't see is not theirs to list or restore.
func TestCrewFileRoutes_RestoreChecksWhereItLandsAndWhoSaw(t *testing.T) {
	h := newFileRouteHarness(t)
	base := "/api/v1/crews/" + h.crew + "/files/"
	rr, _ := h.call("u-member", http.MethodPost, base+"trash", `{"path":"`+h.crew+`/alex/reports/q1.md"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("member trashes: %d %s", rr.Code, rr.Body.String())
	}
	var trashed struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &trashed)
	for _, to := range []string{
		h.crew + "/alex/attachments/chat-private/q1.md", // a chat the member is not in
		h.crew + "/alex/runs/r1/q1.md",
	} {
		if rr, n := h.call("u-member", http.MethodPost, base+"trash/"+trashed.ID+"/restore", `{"to":"`+to+`"}`); rr.Code == http.StatusOK || n != 0 {
			t.Errorf("restore to %s: %d (%d reached)", to, rr.Code, n)
		}
	}

	// A configuration folder trashed before folders were guarded does not
	// come back whole to another place.
	execOrFatal(t, h.db, `INSERT INTO crew_file_trash (id, workspace_id, crew_id, original_path, trash_path, name, is_dir, deleted_by)
		VALUES ('t-codex', ?, ?, ?, ?, '.codex', 1, ?)`, h.ws, h.crew,
		h.crew+"/alex/.codex", h.crew+"/.trash/t-codex/.codex", h.owner)
	if rr, n := h.call(h.owner, http.MethodPost, base+"trash/t-codex/restore", `{"to":"shared/x"}`); rr.Code != http.StatusForbidden || n != 0 {
		t.Errorf("restore of a trashed .codex folder to shared: %d (%d reached) %s", rr.Code, n, rr.Body.String())
	}

	// Someone else's private chat attachment in the trash.
	execOrFatal(t, h.db, `INSERT INTO crew_file_trash (id, workspace_id, crew_id, original_path, trash_path, name, deleted_by)
		VALUES ('t-private', ?, ?, ?, ?, 'secret.pdf', ?)`, h.ws, h.crew,
		h.crew+"/alex/attachments/chat-private/a1/secret.pdf", h.crew+"/.trash/t-private/secret.pdf", h.owner)
	if rr, _ := h.call("u-member", http.MethodGet, base+"trash", ""); strings.Contains(rr.Body.String(), "secret.pdf") || strings.Contains(rr.Body.String(), "chat-private") {
		t.Errorf("member lists another chat's trashed attachment: %s", rr.Body.String())
	}
	if rr, n := h.call("u-member", http.MethodPost, base+"trash/t-private/restore", `{"to":"shared/secret.pdf"}`); rr.Code == http.StatusOK || n != 0 {
		t.Errorf("member restores another chat's attachment: %d (%d reached)", rr.Code, n)
	}
}
