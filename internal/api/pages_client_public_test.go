package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	stdmaps "maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
)

const publicPath = "/api/v1/pages/matrix/artifact/public-link"

// newPublicMatrix is newClientMatrix in a workspace that allows public links.
func newPublicMatrix(t *testing.T) *clientMatrix {
	t.Helper()
	m := newClientMatrix(t)
	allowPublicLinks(m)
	return m
}

func allowPublicLinks(m *clientMatrix) {
	mustExec(m.f.t, m.f.db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) SELECT 'public-on',id,?,1 FROM feature_flags WHERE key='artifact_public_links'`, rbacWS)
}

func publicLinkOf(t *testing.T, rr *httptest.ResponseRecorder) (out publicLinkResponse) {
	t.Helper()
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil || rr.Code != 200 {
		t.Fatalf("public link: %d %s", rr.Code, rr.Body)
	}
	return out
}

func (m *clientMatrix) release() int { return m.count(`SELECT release FROM artifact_client_releases`) }

// signedIn sends a PUT of a person in the web, where m.do sends it with a token.
func (m *clientMatrix) signedIn(user, body string, handler http.HandlerFunc) *httptest.ResponseRecorder {
	m.f.t.Helper()
	user = rbacUserID(user)
	id := "session-" + user
	mustExec(m.f.t, m.f.db, `INSERT OR IGNORE INTO user_sessions(id,user_id,expires_at) VALUES(?,?,'2099-01-01T00:00:00Z')`, id, user)
	r := pagesRequest(m.f.t, "PUT", publicPath, rbacWS, user, "MEMBER", body)
	r.SetPathValue("slug", "matrix")
	r = r.WithContext(context.WithValue(withUser(r.Context(), &AuthUser{ID: user, SessionID: id}), ctxAuthKind, AuthKindSession))
	rr := httptest.NewRecorder()
	handler(rr, r)
	return rr
}

// anyone turns the link on as the owner and returns somebody who has only that.
func (m *clientMatrix) anyone() *testClient {
	m.f.t.Helper()
	link := publicLinkOf(m.f.t, m.signedIn("author", fmt.Sprintf(`{"release":%d}`, m.release()), m.f.r.pages.TurnOnPublicLink))
	id, ok := strings.CutPrefix(link.URL, "https://crew.example/c/")
	if link.State != "on" || !ok || !regexp.MustCompile(`^[a-z2-7]{26,}$`).MatchString(id) {
		m.f.t.Fatalf("link: %+v", link)
	}
	return &testClient{m: m, id: id}
}

func (c *testClient) app() (out clientAppResponse, raw string) {
	c.m.f.t.Helper()
	rr := c.do("GET", "/app", "")
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &out) != nil {
		c.m.f.t.Fatalf("app: %d %s", rr.Code, rr.Body)
	}
	return out, clientAppBodyForChecks(rr.Body.String(), c.id)
}

// The random link ID can contain "note" or "walk". Keep every other byte
// for the disclosure checks, including text inside URLs and file contents.
func clientAppBodyForChecks(body, id string) string {
	return strings.ReplaceAll(body, "/api/v1/client/"+id+"/", "/api/v1/client/ID/")
}

func TestClientAppBodyForChecks(t *testing.T) {
	const body = `{"url":"/api/v1/client/inotewalk/files/a","other":"/x/inotewalk/y","title":"x Note y"}`
	const want = `{"url":"/api/v1/client/ID/files/a","other":"/x/inotewalk/y","title":"x Note y"}`
	if got := clientAppBodyForChecks(body, "inotewalk"); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// dead checks that every address of a link answers like one that never existed.
func (c *testClient) dead(what, sha string) {
	c.m.f.t.Helper()
	never := &testClient{m: c.m, id: strings.Repeat("a", 26)}
	for _, path := range []string{"/app", "/data", "/files/" + sha} {
		got, want := c.do("GET", path, ""), never.do("GET", path, "")
		if got.Code != 404 || got.Body.String() != want.Body.String() || !strings.Contains(got.Body.String(), "client_link_unavailable") {
			c.m.f.t.Errorf("%s: %s answers %d %s, an unknown one %s", what, path, got.Code, got.Body, want.Body)
		}
	}
}

func TestPublicLinkShowsTheReleaseWithoutFormsAndNames(t *testing.T) {
	m := newPublicMatrix(t)
	jana := m.invite("jana@example.com", "").signIn()
	formReplyOf(t, jana.do("POST", "/forms/wishes", answers(1, 0, "a", "ANSWER")))
	seedDataRow(t, m, "sales", "waiting", `{"amount":99887}`)
	mustExec(t, m.f.db, `UPDATE artifact_data_documents SET awaits_show=1 WHERE id='waiting'`)
	c := m.anyone()

	app, raw := c.app()
	data := c.do("GET", "/data", "")
	if data.Code != 200 || !strings.Contains(data.Body.String(), "4242") {
		t.Fatalf("data: %d %s", data.Code, data.Body)
	}
	var workspace string
	if err := m.f.db.QueryRow(`SELECT name FROM workspaces WHERE id=?`, rbacWS).Scan(&workspace); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{`"form"`, "wishes", "Style", "For the team", "People", "Jana", "jana@", "ANSWER", "99887", clientSecret, "internal", "author", "shared_by", "expires_at"} {
		if strings.Contains(raw+data.Body.String(), secret) {
			t.Errorf("anyone with the link reads %q: %s %s", secret, raw, data.Body)
		}
	}
	if workspace == "" || strings.Contains(raw, `"`+workspace+`"`) {
		t.Errorf("the workspace %q is named: %s", workspace, raw)
	}
	if app.Name == "" || app.Viewer != (clientViewer{Kind: "public"}) || len(app.Forms) != 0 || len(app.Attachments) != 1 {
		t.Errorf("app: %+v", app)
	}
	file := c.send(c.request("GET", app.Attachments[0].URL, nil))
	if file.Code != 200 || file.Header().Get("X-Robots-Tag") == "" || !strings.Contains(file.Header().Get("X-Robots-Tag"), "noindex") {
		t.Errorf("file: %d %v", file.Code, file.Header())
	}
	if rr := c.do("GET", "/app", ""); !strings.Contains(rr.Header().Get("X-Robots-Tag"), "noindex") || rr.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("headers: %v", rr.Header())
	}

	// A person with a link of their own goes on as before.
	if app, _ := jana.app(); app.Viewer.Name != "Jana" || app.SharedBy != workspace || len(app.Forms) != 1 || app.ExpiresAt == "" {
		t.Errorf("a client: %+v", app)
	}
	// The address of a client opens nothing without the sign-in.
	(&testClient{m: m, id: jana.id}).dead("the address of a client", app.Attachments[0].SHA256)
	// Reading leaves no trace of who read.
	if n := m.count(`SELECT count(*) FROM audit_logs WHERE action=? AND metadata NOT LIKE ?`, auditActionClientOpened, "%"+jana.id+"%"); n != 0 {
		t.Errorf("%d visits of the public are recorded", n)
	}
}

func TestPublicLinkTakesNothing(t *testing.T) {
	m := newPublicMatrix(t)
	c := m.anyone()
	rows := func() int {
		return m.count(`SELECT (SELECT count(*) FROM artifact_client_answers)+(SELECT count(*) FROM artifact_client_messages)+(SELECT count(*) FROM artifact_client_sessions)`)
	}
	for _, call := range [][3]string{
		{"GET", "/forms/wishes", ""}, {"GET", "/messages", ""},
		{"PUT", "/forms/wishes", answers(1, 0, "", "x")}, {"POST", "/forms/wishes", answers(1, 0, "a", "x")},
		{"POST", "/messages", `{"key":"0000000000000000","body":"Hello"}`}, {"POST", "/open", `{"token":"x"}`},
	} {
		c.want(c.do(call[0], call[1], call[2]), 404, "client_link_unavailable")
	}
	// A made-up sign-in does not help either.
	c.cookie = "x"
	c.want(c.do("POST", "/forms/wishes", answers(1, 0, "a", "x")), 404, "client_link_unavailable")
	if rows() != 0 {
		t.Error("something was written")
	}
}

func TestPublicLinkEndsAtOnce(t *testing.T) {
	flag := func(key string, on int) string {
		return fmt.Sprintf(`UPDATE feature_flag_overrides SET enabled=%d WHERE flag_id=(SELECT id FROM feature_flags WHERE key='%s')`, on, key)
	}
	review := func(m *clientMatrix, op string) {
		version := m.count(`SELECT pages_version FROM pages WHERE id=?`, m.page)
		var preview struct {
			Token  string `json:"review_token"`
			Impact struct {
				Links int `json:"client_links"`
			} `json:"impact"`
		}
		if json.Unmarshal(m.must("author", "POST", "/api/v1/pages/matrix/"+op, fmt.Sprintf(`{"dry_run":true,"pages_version":%d}`, version), 200).Body.Bytes(), &preview) != nil {
			m.f.t.Fatal("no preview")
		}
		if op != "return-private" && preview.Impact.Links != 1 {
			m.f.t.Errorf("%s says %d links", op, preview.Impact.Links)
		}
		m.must("author", "POST", "/api/v1/pages/matrix/"+op, fmt.Sprintf(`{"confirm":true,"pages_version":%d,"review_token":%q}`, version, preview.Token), 200)
	}
	exec := func(queries ...string) func(*clientMatrix) {
		return func(m *clientMatrix) {
			for _, q := range queries {
				mustExec(m.f.t, m.f.db, q)
			}
		}
	}
	for name, test := range map[string]struct {
		end, back func(*clientMatrix)
		// lasting: the address never works again.
		lasting bool
	}{
		"turned off":                 {end: func(m *clientMatrix) { m.must("author", "DELETE", publicPath, "", 200) }, lasting: true},
		"turned off by an admin":     {end: func(m *clientMatrix) { m.must("wsadmin", "DELETE", publicPath, "", 200) }, lasting: true},
		"archived":                   {end: func(m *clientMatrix) { review(m, "archive") }, back: func(m *clientMatrix) { review(m, "unarchive") }},
		"the switch of public links": {end: exec(flag("artifact_public_links", 0)), back: exec(flag("artifact_public_links", 1))},
		"the switch of client links": {end: exec(flag("artifact_client_links", 0)), back: exec(flag("artifact_client_links", 1))},
		"returned to private": {end: func(m *clientMatrix) { review(m, "return-private") }, lasting: true, back: func(m *clientMatrix) {
			m.must("author", "POST", "/api/v1/pages/matrix/artifact/share", fmt.Sprintf(`{"base_version":%d,"version":%d}`, m.latest(), m.shared), 200)
		}},
		"another owner": {end: exec(`UPDATE pages SET owner_user_id='editor' WHERE slug='matrix'`), back: exec(`UPDATE pages SET owner_user_id='author' WHERE slug='matrix'`), lasting: true},
		"the owner erased": {end: func(m *clientMatrix) {
			tx, err := m.f.db.Begin()
			if err == nil {
				err = anonymiseArtifactProjectIdentity(m.f.t.Context(), tx, rbacWS, "author")
			}
			if err == nil {
				err = tx.Commit()
			}
			if err != nil {
				m.f.t.Fatal(err)
			}
		}, lasting: true},
		"the workspace deleted": {end: func(m *clientMatrix) {
			tx, err := m.f.db.Begin()
			if err == nil {
				_, err = softDeleteWorkspaceTx(m.f.t.Context(), tx, rbacWS, "2026-12-22T00:00:00Z")
			}
			if err == nil {
				err = tx.Commit()
			}
			if err != nil {
				m.f.t.Fatal(err)
			}
		}, lasting: true},
	} {
		t.Run(name, func(t *testing.T) {
			m := newPublicMatrix(t)
			m.f.t = t
			c := m.anyone()
			app, _ := c.app()
			sha := app.Attachments[0].SHA256
			test.end(m)
			c.dead(name, sha)
			if gone := m.count(`SELECT count(*) FROM artifact_client_releases WHERE public_id IS NULL AND public_at IS NULL`) == 1; gone != test.lasting {
				t.Errorf("the address is forgotten: %t", gone)
			}
			if test.back == nil {
				return
			}
			test.back(m)
			if test.lasting {
				c.dead(name+", undone", sha)
			} else {
				c.app()
			}
		})
	}
}

func TestPublicLinkIsTurnedOnByItsOwnerOnly(t *testing.T) {
	m := newPublicMatrix(t)
	on := func(user, body string) *httptest.ResponseRecorder {
		return m.signedIn(user, body, m.f.r.pages.TurnOnPublicLink)
	}
	for _, user := range []string{"wsowner", "wsadmin", "editor", "reader", "member"} {
		if rr := on(user, `{"release":1}`); rr.Code != 403 && rr.Code != 404 {
			t.Errorf("%s: %d %s", user, rr.Code, rr.Body)
		}
	}
	// An agent that acts for the owner.
	r := pagesRequest(t, "PUT", publicPath, rbacWS, "author", "MEMBER", `{"release":1}`)
	r.SetPathValue("slug", "matrix")
	rr := httptest.NewRecorder()
	m.f.r.pages.TurnOnPublicLink(rr, r.WithContext(context.WithValue(r.Context(), artifactRunKey{}, &artifactRunAuthority{RunID: "run", WorkspaceID: rbacWS, HumanUserID: "author"})))
	if rr.Code != 403 && rr.Code != 404 {
		t.Errorf("an agent of the owner: %d %s", rr.Code, rr.Body)
	}
	client := &testClient{m: m}
	// An agent may hold a token of the owner.
	client.want(m.do("author", "PUT", publicPath, `{"release":1}`), 403, "public_link_sign_in")
	client.want(on("author", `{"release":7}`), 409, "public_link_changed")
	client.want(on("author", `{}`), 409, "public_link_changed")
	if n := m.count(`SELECT count(*) FROM artifact_client_releases WHERE public_id IS NOT NULL`); n != 0 {
		t.Fatal("a refused call made the App public")
	}

	before := publicLinkOf(t, m.must("author", "GET", publicPath, "", 200))
	if before.State != "off" || !before.Enabled || before.URL != "" || before.Shows == nil || before.Shows.Lists != 1 || strings.Join(before.Shows.Documents, ",") != "plan.pdf" {
		t.Errorf("before: %+v %+v", before, before.Shows)
	}
	first := m.anyone()
	if again := m.anyone(); again.id != first.id {
		t.Error("turning on twice makes another address")
	}
	if n := m.count(`SELECT count(*) FROM audit_logs WHERE action=? AND user_id='author' AND metadata NOT LIKE ?`, auditActionPublicLinkOn, "%"+first.id+"%"); n != 1 {
		t.Errorf("%d audit entries without the address", n)
	}
	if n := m.count(`SELECT count(*) FROM journal_entries WHERE entry_type=? AND payload LIKE '%artifact.public_link_on%'`, string(journalArtifactClientAccess)); n != 1 {
		t.Errorf("%d journal entries", n)
	}
	// Approving again keeps the address and changes what it shows.
	m.shareApp("Colour")
	again := fmt.Sprintf(`{"base_release":1,"version":%d,"collections":{"sales":["note"]},"forms":[],"files":[]}`, m.shared)
	client.want(m.do("author", "PUT", releasePath, again), 403, "public_link_sign_in")
	if app, _ := first.app(); app.Release != 1 {
		t.Error("a token changed what anyone reads")
	}
	client.want(m.signedIn("author", again, m.f.r.pages.PutClientRelease), 200, "")
	if app, _ := first.app(); app.Release != 2 || len(app.Attachments) != 0 {
		t.Errorf("after an approval: %+v", app)
	}
	for _, user := range []string{"editor", "reader"} {
		if rr := m.do(user, "DELETE", publicPath, ""); rr.Code != 403 && rr.Code != 404 {
			t.Errorf("%s turns it off: %d", user, rr.Code)
		}
	}
	// Taking it back works while the switch is off.
	mustExec(t, m.f.db, `DELETE FROM feature_flag_overrides WHERE id='public-on'`)
	if got := publicLinkOf(t, m.must("author", "GET", publicPath, "", 200)); got.State != "paused" || got.Enabled {
		t.Errorf("switched off: %+v", got)
	}
	client.want(on("author", `{"release":2}`), 404, "public_links_disabled")
	if off := publicLinkOf(t, m.must("wsadmin", "DELETE", publicPath, "", 200)); off.State != "off" || off.URL != "" {
		t.Errorf("off: %+v", off)
	}
	mustExec(t, m.f.db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) SELECT 'public-on',id,?,1 FROM feature_flags WHERE key='artifact_public_links'`, rbacWS)
	if second := m.anyone(); second.id == first.id {
		t.Error("the same address came back")
	}
	first.dead("the address before", strings.Repeat("b", 64))
}

func TestPublicLinkNeedsSomethingToShow(t *testing.T) {
	m := newPublicMatrix(t)
	m.must("author", "POST", "/api/v1/pages/matrix/artifact/versions", fmt.Sprintf(`{"base_version":%d,"entrypoint":"app.json","files":[{"path":"app.json","media_type":"application/json","content":%q}]}`, m.latest(),
		`{"schema_version":1,"title":"G","screens":[{"id":"s","title":"S","blocks":[{"id":"wishes","type":"form","title":"W","answers":true,"fields":[{"name":"style","label":"S","kind":"text"}]}]}]}`), 200)
	m.shared = m.latest()
	m.must("author", "POST", "/api/v1/pages/matrix/artifact/share", fmt.Sprintf(`{"base_version":%d,"version":%d}`, m.shared, m.shared), 200)
	m.must("author", "PUT", releasePath, fmt.Sprintf(`{"base_release":1,"version":%d,"collections":{},"forms":["wishes"],"files":[]}`, m.shared), 200)
	(&testClient{m: m}).want(m.signedIn("author", `{"release":2}`, m.f.r.pages.TurnOnPublicLink), 409, "public_link_nothing")
}

// A file can be kept from the public while clients still get it.
func TestPublicLinkLeavesOutADocument(t *testing.T) {
	m := newPublicMatrix(t)
	jana, c := m.invite("jana@example.com", "").signIn(), m.anyone()
	app, _ := c.app()
	mustExec(t, m.f.db, `UPDATE artifact_client_releases SET public_without_json='["plan.pdf"]'`)
	if app, raw := c.app(); len(app.Attachments) != 0 || strings.Contains(raw, "plan") {
		t.Errorf("the document is named: %s", raw)
	}
	c.want(c.do("GET", "/files/"+app.Attachments[0].SHA256, ""), 404, "client_not_found")
	if rr := jana.do("GET", "/files/"+app.Attachments[0].SHA256, ""); rr.Code != 200 {
		t.Errorf("a client: %d", rr.Code)
	}
}

func TestPublicVisitorsDoNotUseUpEachOthersLimit(t *testing.T) {
	m := newPublicMatrix(t)
	c := m.anyone()
	few := func(n int) *pagePublicLimiter { return newPagePublicLimiter(func() int { return n }, n) }
	m.f.r.pages.clients.publicRead = publicLimits{few(3), few(100), few(5)}
	from := func(ip string, id string) *httptest.ResponseRecorder {
		req := c.request("GET", "/api/v1/client/"+id+"/data", nil)
		req.RemoteAddr = ip + ":4000"
		return c.send(req)
	}
	for range 3 {
		c.want(from("198.51.100.1", c.id), 200, "")
	}
	c.want(from("198.51.100.1", c.id), 429, "client_limit")
	c.want(from("198.51.100.2", c.id), 200, "")
	// Guessing counts as well, and not against the link.
	for range 3 {
		c.want(from("198.51.100.3", "guess"), 404, "client_link_unavailable")
	}
	c.want(from("198.51.100.3", c.id), 429, "client_limit")
	c.want(from("198.51.100.4", c.id), 200, "")
	// All together have a limit too.
	c.want(from("198.51.100.5", c.id), 429, "client_limit")

	// Behind a proxy the server trusts, the visitor counts and not the proxy.
	m.f.r.pages.clients.publicRead = publicLimits{few(1), few(100), few(100)}
	for _, visitor := range []string{"203.0.113.1", "203.0.113.2"} {
		req := c.request("GET", "/api/v1/client/"+c.id+"/data", nil)
		req.RemoteAddr = "127.0.0.1:4000"
		req.Header.Set("X-Forwarded-For", visitor)
		c.want(c.send(req), 200, "")
	}
}

// While anyone can read the App, all an agent writes waits for the owner.
func TestAgentEntriesWaitWhileTheLinkIsPublic(t *testing.T) {
	m := newPublicMatrix(t)
	k := artifacts.VersionKey{WorkspaceID: rbacWS, PageID: m.page}
	var held []string
	heldBack := func(_ context.Context, _ *sql.Tx, actor, _, document string) error {
		held = append(held, actor+" "+document)
		return nil
	}
	const agent = "agent:a1:run"
	mustExec(t, m.f.db, `INSERT INTO agents(id,workspace_id,name,slug) VALUES('public-agent',?,'Agent','public-agent')`, rbacWS)
	mustExec(t, m.f.db, `INSERT INTO chats(id,agent_id,workspace_id) VALUES('public-chat','public-agent',?)`, rbacWS)
	store := artifacts.NewDataStore(m.f.db, artifacts.DataOptions{Enabled: true, HeldBack: heldBack})
	write := func(actor, id string, version, amount int) {
		t.Helper()
		r := httptest.NewRequest("POST", "/", nil)
		if actor == agent {
			r = r.WithContext(context.WithValue(r.Context(), artifactRunKey{}, &artifactRunAuthority{WorkspaceID: rbacWS, ChatID: "public-chat"}))
		}
		store := artifacts.NewDataStore(m.f.db, artifacts.DataOptions{Enabled: true, Waits: m.f.r.pages.agentRowsWait(r, k), HeldBack: heldBack})
		if _, err := store.Batch(t.Context(), k, "sales", []artifacts.DataWrite{{ID: id, IfVersion: int64(version), Value: json.RawMessage(fmt.Sprintf(`{"amount":%d}`, amount))}},
			func(context.Context, *sql.Tx) (string, error) { return actor, nil }); err != nil {
			t.Fatal(err)
		}
	}
	write(agent, "before", 0, 11111)
	c := m.anyone()
	sees := func(what string, amount int, want bool) {
		t.Helper()
		if got := strings.Contains(c.do("GET", "/data", "").Body.String(), fmt.Sprint(amount)); got != want {
			t.Errorf("%s: seen %t, want %t", what, got, want)
		}
	}
	sees("written before", 11111, true)
	write(agent, "new", 0, 22222)
	write(agent, "before", 1, 33333)
	write("editor", "person", 0, 44444)
	sees("a new row of an agent", 22222, false)
	sees("a row an agent changed", 33333, false)
	sees("a row of a person", 44444, true)
	// A row that comes again after it was deleted goes on from its version, and
	// clients have never seen it as it is now.
	mustExec(t, m.f.db, `DELETE FROM artifact_data_documents WHERE id='new'`)
	write(agent, "new", 0, 22222)
	if strings.Join(held, ",") != agent+" before" {
		t.Errorf("recorded as hidden: %v", held)
	}

	// The owner is asked, though the App has no client, and shows a row
	// without a photo.
	read := fmt.Sprintf("/api/v1/pages/matrix/artifact/data/sales?version=%d", m.shared)
	if body := m.must("author", "GET", read, "", 200).Body.String(); !strings.Contains(body, `"has_clients":true`) || strings.Count(body, `"photos_shown":false`) != 2 {
		t.Errorf("the owner reads %s", body)
	}
	if _, err := store.ShowEntry(t.Context(), k, "sales", "new", 2, true, func(context.Context, *sql.Tx) (string, error) { return "author", nil },
		func(context.Context, *sql.Tx, string, int) error { return nil }); err != nil {
		t.Fatal(err)
	}
	sees("a row the owner showed", 22222, true)

	// With the link off an agent writes as before; what waits goes on waiting.
	m.must("author", "DELETE", publicPath, "", 200)
	write(agent, "after", 0, 55555)
	if n := m.count(`SELECT count(*) FROM artifact_data_documents WHERE awaits_show=1`); n != 1 {
		t.Errorf("%d rows wait", n)
	}
}

func TestEntryOfAnAgentWaitsWhileTheLinkIsPublic(t *testing.T) {
	g := newPageContentRig(t)
	g.allow(t)
	mustExec(t, g.f.rig.db, `UPDATE feature_flags SET enabled=1 WHERE key IN ('artifact_client_links','artifact_public_links')`)
	mustExec(t, g.f.rig.db, `UPDATE pages SET private_audience=0 WHERE id=?`, g.page)
	mustExec(t, g.f.rig.db, `INSERT INTO artifact_client_releases(page_id,workspace_id,release,version,view_json,forms_json,files_json,approved_by_user_id,approved_at,public_id,public_at)
		VALUES(?,?,1,1,'{"diary":["title"]}','[]','[]',?,'2026-12-22T00:00:00Z',?,'2026-12-22T00:00:00Z')`, g.page, g.f.a.WorkspaceID, g.f.a.HumanUserID, strings.Repeat("a", 26))
	mustExec(t, g.f.rig.db, `UPDATE artifact_version_heads SET shared_version=1 WHERE page_id=?`, g.page)
	public := func() string {
		t.Helper()
		w := httptest.NewRecorder()
		g.router.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/client/"+strings.Repeat("a", 26)+"/data", nil))
		if w.Code != 200 {
			t.Fatalf("the public link: %d %s", w.Code, w.Body)
		}
		return w.Body.String()
	}
	const day = "2026-12-22"
	if out := g.entry(t, day, `{"title":"Beds","note":"Dug"}`, 0, 200, "added"); !strings.Contains(fmt.Sprint(out["next"]), "Not on the page yet") {
		t.Errorf("the agent is told %v", out)
	}
	// It waits as a proposal, and neither the App's data nor the link has it.
	var id string
	if err := g.f.rig.db.QueryRow(`SELECT id FROM artifact_entry_proposals WHERE page_id=? AND document_id=? AND kind='text' AND value_json LIKE '%Beds%'`, g.page, day).Scan(&id); err != nil {
		t.Fatalf("the entry does not wait: %v", err)
	}
	if n := g.count(t, `SELECT count(*) FROM artifact_data_documents WHERE id=?`, day); n != 0 {
		t.Error("the App has the entry already")
	}
	if body := public(); strings.Contains(body, "Beds") || !strings.Contains(body, `"documents":[]`) {
		t.Errorf("anyone reads %s", body)
	}
	// The same link gives it as soon as the owner shows it.
	if w := g.person(g.f.a.HumanUserID, "POST", "/api/v1/pages/garden/artifact/proposals/"+id, `{"decision":"show"}`, true, func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("proposal", id)
		g.router.pages.DecideArtifactProposal(w, r)
	}); w.Code != 200 {
		t.Fatalf("show: %d %s", w.Code, w.Body)
	}
	if body := public(); !strings.Contains(body, "Beds") {
		t.Errorf("shown, anyone reads %s", body)
	}
}

// What the owner agreed to for clients says nothing about everyone: a file that
// can show where it was made is confirmed again, by its name.
func TestPublicLinkAsksAgainAboutFilesWithALocation(t *testing.T) {
	g := newPictureRig(t)
	allowPublicLinks(g.clientMatrix)
	put := func(more string) *httptest.ResponseRecorder {
		return g.signedIn("author", fmt.Sprintf(`{"release":%d%s}`, g.release(), more), g.f.r.pages.TurnOnPublicLink)
	}
	stopped := func(rr *httptest.ResponseRecorder, want string) {
		t.Helper()
		var body struct {
			Code     string          `json:"code"`
			Pictures []clientPicture `json:"pictures"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &body)
		var got []string
		for _, p := range body.Pictures {
			got = append(got, fmt.Sprintf("%s:%t", p.Path, p.CanAccept))
		}
		if rr.Code != 409 || body.Code != "public_link_pictures" || strings.Join(got, " ") != want {
			t.Errorf("%d %s, want %s", rr.Code, rr.Body, want)
		}
	}
	approve := func() {
		t.Helper()
		body := fmt.Sprintf(`{"base_release":%d,"version":%d,"collections":{"sales":["amount"]},"forms":["wishes"],"files":["report.pdf","text.pdf","walk.mp4"],"accept_location":["report.pdf","walk.mp4"]}`, g.release(), g.shared)
		if rr := g.signedIn("author", body, g.f.r.pages.PutClientRelease); rr.Code != 200 {
			t.Fatal(rr.Code, rr.Body)
		}
	}
	last := func(table, column, action string) (out string) {
		t.Helper()
		if err := g.f.db.QueryRow(`SELECT `+column+` FROM `+table+` WHERE `+column+` LIKE '%location_accepted%' AND (?='' OR `+column+` LIKE ?) ORDER BY rowid DESC LIMIT 1`, action, "%"+action+"%").Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	approve()
	stopped(put(""), "report.pdf:true walk.mp4:true")
	stopped(put(`,"accept_location":["walk.mp4","text.pdf"]`), "report.pdf:true")
	if g.count(`SELECT count(*) FROM artifact_client_releases WHERE public_id IS NOT NULL`) != 0 {
		t.Fatal("a refusal turned the link on")
	}
	link := publicLinkOf(t, put(`,"accept_location":["walk.mp4","report.pdf","text.pdf","other.mp4"]`))
	if link.State != "on" || len(link.Unconfirmed) != 0 {
		t.Fatalf("%+v", link)
	}
	audited, noted := last("audit_logs", "metadata", ""), last("journal_entries", "payload", auditActionPublicLinkOn)
	if !strings.Contains(audited, `"location_accepted":["report.pdf","walk.mp4"]`) || !strings.Contains(noted, `"location_accepted":2`) || strings.Contains(noted, "walk") {
		t.Errorf("audit %s, journal %s", audited, noted)
	}

	// A later approval for clients keeps the link, but not for these files.
	c := &testClient{m: g.clientMatrix, id: strings.TrimPrefix(link.URL, "https://crew.example/c/")}
	app, _ := c.app()
	var walk string
	for _, file := range app.Attachments {
		if file.Path == "walk.mp4" {
			walk = file.SHA256
		}
	}
	c.want(c.do("GET", "/files/"+walk, ""), 200, "")
	approve()
	c.want(c.do("GET", "/files/"+walk, ""), 404, "client_not_found")
	if app, raw := c.app(); len(app.Attachments) != 1 || strings.Contains(raw, "walk") {
		t.Errorf("the public gets %+v", app.Attachments)
	}
	link = publicLinkOf(t, g.must("author", "GET", publicPath, "", 200))
	if link.State != "on" || strings.Join(link.Unconfirmed, " ") != "report.pdf walk.mp4" || strings.Contains(strings.Join(link.Shows.Documents, " "), "walk") {
		t.Errorf("%+v", link)
	}
	stopped(put(`,"accept_location":["walk.mp4"]`), "report.pdf:true")
	again := publicLinkOf(t, put(`,"accept_location":["report.pdf","walk.mp4"]`))
	if again.URL != link.URL || len(again.Unconfirmed) != 0 {
		t.Errorf("confirmed: %+v", again)
	}
	c.want(c.do("GET", "/files/"+walk, ""), 200, "")
	if noted := last("journal_entries", "payload", auditActionPublicLinkFiles); !strings.Contains(noted, `"location_accepted":2`) || strings.Contains(noted, "walk") {
		t.Errorf("journal %s", noted)
	}
	// Nothing waits, so a repeated request asks nothing and writes nothing.
	n := g.count(`SELECT count(*) FROM audit_logs`)
	if publicLinkOf(t, put("")).URL != link.URL || g.count(`SELECT count(*) FROM audit_logs`) != n {
		t.Error("a repeated request changed something")
	}

	// Off forgets the confirmation too.
	g.must("author", "DELETE", publicPath, "", 200)
	stopped(put(""), "report.pdf:true walk.mp4:true")
}

func TestAnotherOwnerEndsThePublicLink(t *testing.T) {
	m := newPublicMatrix(t)
	c := m.anyone()
	app, _ := c.app()
	m.must("wsadmin", "POST", "/api/v1/workspaces/"+rbacWS+"/page-ownership/"+m.page, `{"expected_owner_user_id":"author","successor_user_id":"editor"}`, 200)
	c.dead("another owner", app.Attachments[0].SHA256)
	if n := m.count(`SELECT count(*) FROM audit_logs WHERE action=? AND user_id='wsadmin' AND metadata LIKE '%owner_changed%'`, auditActionPublicLinkOff); n != 1 {
		t.Errorf("%d audit records name who did it", n)
	}
	if n := m.count(`SELECT count(*) FROM audit_logs WHERE action=?`, auditActionPublicLinkOff); n != 1 {
		t.Errorf("%d audit records", n)
	}
	if n := m.count(`SELECT count(*) FROM journal_entries WHERE entry_type=? AND payload LIKE '%artifact.public_link_off%' AND payload LIKE '%owner_changed%'`, string(journalArtifactClientAccess)); n != 1 {
		t.Errorf("%d journal entries", n)
	}
	mustExec(t, m.f.db, `UPDATE pages SET owner_user_id='author' WHERE id=?`, m.page)
	c.dead("back at the first owner", app.Attachments[0].SHA256)
	if link := publicLinkOf(t, m.must("author", "GET", publicPath, "", 200)); link.State != "off" || link.URL != "" {
		t.Errorf("%+v", link)
	}
}

// When the transfer fails, the link is neither ended nor reported as ended.
func TestAFailedTransferKeepsThePublicLink(t *testing.T) {
	m := newPublicMatrix(t)
	c := m.anyone()
	mustExec(t, m.f.db, `CREATE TRIGGER no_notice BEFORE INSERT ON inbox_items BEGIN SELECT RAISE(ABORT,'no'); END`)
	m.must("wsadmin", "POST", "/api/v1/workspaces/"+rbacWS+"/page-ownership/"+m.page, `{"expected_owner_user_id":"author","successor_user_id":"editor"}`, 500)
	c.want(c.do("GET", "/app", ""), 200, "")
	if n := m.count(`SELECT count(*) FROM audit_logs WHERE action=?`, auditActionPublicLinkOff); n != 0 {
		t.Errorf("%d audit records", n)
	}
}

func TestPublicDrawingsLeavePlacesForOthers(t *testing.T) {
	rig := newClientDrawingRig(t)
	allowPublicLinks(rig.clientMatrix)
	rig.release()
	rig.work()
	if rr := rig.approveWith(1, `"plan.pdf"`); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body)
	}
	jana, c := rig.invite("jana@example.com", "").signIn(), rig.anyone()
	app, _ := c.app()
	drawing, plan := app.Drawings[0].SHA256, app.Attachments[0].SHA256
	pages := rig.f.r.pages
	from := func(ip, sha string) *httptest.ResponseRecorder {
		req := c.request("GET", "/api/v1/client/"+c.id+"/files/"+sha, nil)
		req.RemoteAddr = ip + ":4000"
		return c.send(req)
	}
	for _, sha := range []string{drawing, plan} {
		if rr := from("198.51.100.1", sha); rr.Code != 200 || rr.Header().Get("Cache-Control") != "private, no-store" {
			t.Errorf("%d %v", rr.Code, rr.Header())
		}
	}

	// One visitor takes a few places, one link a part of them, and all links
	// together leave the rest to signed-in clients.
	var release []func()
	take := func(link, ip string, n int) {
		t.Helper()
		for range n {
			done, ok := pages.acquireClientDrawing(clientAccess{id: link, public: true}, ip)
			if !ok {
				t.Fatalf("no place for %s at %s", ip, link)
			}
			release = append(release, done)
		}
	}
	take(c.id, "198.51.100.1", clientDrawingsPerClient)
	rr := from("198.51.100.1", drawing)
	c.want(rr, 429, "client_limit")
	if rr.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
	c.want(from("198.51.100.1", plan), 200, "")
	c.want(from("198.51.100.2", drawing), 200, "")
	for i := clientDrawingsPerClient; i < publicDrawingsPerLink; i++ {
		take(c.id, fmt.Sprint("203.0.113.", i), 1)
	}
	c.want(from("198.51.100.2", drawing), 429, "client_limit")
	for i := publicDrawingsPerLink; i < publicDrawingsAtOnce; i++ {
		take("another link", fmt.Sprint("203.0.113.", i), 1)
	}
	if _, ok := pages.acquireClientDrawing(clientAccess{id: "third link", public: true}, "198.51.100.9"); ok {
		t.Error("public links take the places of clients")
	}
	jana.want(jana.do("GET", "/files/"+drawing, ""), 200, "")
	for _, done := range release {
		done()
	}
	c.want(from("198.51.100.1", drawing), 200, "")
	if pages.clientPDFs.active != 0 || pages.publicPDFs.active != 0 {
		t.Errorf("places left taken: %d, %d", pages.clientPDFs.active, pages.publicPDFs.active)
	}
}

// What is not approved is not named either, to a client or to the public.
func TestNobodyOutsideReadsNamesOfWhatIsNotApproved(t *testing.T) {
	m := newPublicMatrix(t)
	jana, c := m.invite("jana@example.com", "").signIn(), m.anyone()
	for who, reader := range map[string]*testClient{"a client": jana, "anyone": c} {
		app, raw := reader.app()
		for _, name := range []string{"note", "Note", "For the team", "internal"} {
			if strings.Contains(raw, name) {
				t.Errorf("%s reads %q: %s", who, name, raw)
			}
		}
		if !strings.Contains(raw, "amount") || !strings.Contains(raw, "Amount") {
			t.Errorf("%s does not read what is approved: %s", who, raw)
		}
		if strings.Contains(raw, "Your wishes") != (who == "a client") || app.Release != 1 {
			t.Errorf("%s: %s", who, raw)
		}
	}
}

// The owner is told how many entries of agents become public.
func TestPublicLinkCountsEntriesOfAgents(t *testing.T) {
	m := newPublicMatrix(t)
	for id, by := range map[string]string{"one": "agent:a:1", "two": "agent:a:2", "waits": "agent:a:2", "person": "author"} {
		seedDataRow(t, m, "sales", id, `{"amount":1}`)
		mustExec(t, m.f.db, `UPDATE artifact_data_documents SET updated_by=?,awaits_show=? WHERE id=?`, by, id == "waits", id)
	}
	seedDataRow(t, m, "internal", "hidden", `{"amount":1}`)
	mustExec(t, m.f.db, `UPDATE artifact_data_documents SET updated_by='agent:a:1' WHERE id='hidden'`)
	if link := publicLinkOf(t, m.must("author", "GET", publicPath, "", 200)); link.Shows.AgentEntries != 2 {
		t.Errorf("%d entries of agents, want 2", link.Shows.AgentEntries)
	}
}

func TestVisitorsCountByTheirNetwork(t *testing.T) {
	m := newPublicMatrix(t)
	c := m.anyone()
	few := newPagePublicLimiter(func() int { return 2 }, 2)
	m.f.r.pages.clients.publicRead.ip = few
	from := func(ip string) *httptest.ResponseRecorder {
		req := c.request("GET", "/api/v1/client/"+c.id+"/data", nil)
		req.RemoteAddr = "[" + ip + "]:4000"
		return c.send(req)
	}
	c.want(from("2001:db8:1:2::1"), 200, "")
	c.want(from("2001:db8:1:2:ffff::2"), 200, "")
	c.want(from("2001:db8:1:2:aaaa::3"), 429, "client_limit")
	c.want(from("2001:db8:1:3::1"), 200, "")
	c.want(from("::ffff:198.51.100.1"), 200, "")
	c.want(from("::ffff:198.51.100.2"), 200, "")
	if few.buckets["198.51.100.1"] == nil || few.buckets["2001:db8:1:2::/64"] == nil {
		t.Errorf("counted as %v", slices.Collect(stdmaps.Keys(few.buckets)))
	}

	// Made-up addresses take no more memory than that, and somebody who keeps
	// asking stays counted.
	limits := newClientLimits()
	for name, l := range map[string]*pagePublicLimiter{"open": limits.openIP, "ask": limits.ask, "read": limits.publicRead.ip, "files": limits.publicFiles.ip, "read of a site": limits.publicRead.site, "files of a site": limits.publicFiles.site} {
		if l.most != clientNetworksKept {
			t.Errorf("%s keeps %d", name, l.most)
		}
	}
	few.most = 50
	now := time.Now()
	for i := range 500 {
		few.Allow(now.Add(time.Duration(i)*time.Millisecond), fmt.Sprint("made up ", i))
	}
	if len(few.buckets) != 50 {
		t.Errorf("%d are kept", len(few.buckets))
	}
}

// One connection with many networks does not use up the limit of a link, and an
// office behind one address has room for everybody in it.
func TestOneSiteLeavesALinkToOthers(t *testing.T) {
	m := newPublicMatrix(t)
	c := m.anyone()
	few := func(n int) *pagePublicLimiter { return newPagePublicLimiter(func() int { return n }, n) }
	m.f.r.pages.clients.publicRead = publicLimits{few(2), few(4), few(6)}
	from := func(ip string) *httptest.ResponseRecorder {
		req := c.request("GET", "/api/v1/client/"+c.id+"/data", nil)
		req.RemoteAddr = "[" + ip + "]:4000"
		return c.send(req)
	}
	for i := range 6 {
		code := 200
		if i >= 4 {
			code = 429
		}
		if rr := from(fmt.Sprintf("2001:db8:1:%x::1", i)); rr.Code != code {
			t.Errorf("network %d of one site: %d", i, rr.Code)
		}
	}
	c.want(from("2001:db8:2::1"), 200, "")
	c.want(from("198.51.100.1"), 200, "")

	limits, now := newClientLimits(), time.Now()
	allowed := func(limit *pagePublicLimiter) (n int) {
		for n = 0; n < 100000; n++ {
			if ok, _ := limit.Allow(now, "x"); !ok {
				break
			}
		}
		return n
	}
	// An open page reads at most 40 times an hour; 100 of them, with room for
	// opening the App again.
	if office := allowed(limits.publicRead.ip); office < 5000 {
		t.Errorf("an office may read %d times an hour", office)
	}
	for name, l := range map[string]publicLimits{"reads": limits.publicRead, "files": limits.publicFiles} {
		site, link := allowed(l.site), allowed(l.link)
		if site*5 > link || allowed(l.ip) > site {
			t.Errorf("%s: a site %d of %d", name, site, link)
		}
	}
}
