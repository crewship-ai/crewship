package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/mailer"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

const (
	clientsPath  = "/api/v1/pages/matrix/artifact/client-links"
	releasePath  = "/api/v1/pages/matrix/artifact/client-release"
	clientSecret = "INTERNAL-NOTE"
)

type clientMatrix struct {
	*rbacMatrix
	mail *stubMailer
	logs *bytes.Buffer
	// shared is the version that clients see.
	shared int64
}

func clientApp(base int64, label string) string {
	app := fmt.Sprintf(`{"schema_version":1,"title":"Garden","screens":[{"id":"home","title":"Home","blocks":[
		{"id":"sales","type":"table","title":"Work","source":{"collection":"sales"},"columns":[{"field":"amount","label":"Amount"},{"field":"note","label":"Note"}]},
		{"id":"plan","type":"file","title":"Plan","file":"plan.pdf"},
		{"id":"wishes","type":"form","title":"Your wishes","answers":true,"fields":[{"name":"style","label":%q,"kind":"text","required":true},{"name":"people","label":"People","kind":"number"}]},
		{"id":"team","type":"form","title":"For the team","answers":true,"fields":[{"name":"x","label":"X","kind":"text"}]}]}]}`, label)
	raw, _ := json.Marshal(map[string]any{"base_version": base, "entrypoint": "app.json", "files": []map[string]string{
		{"path": "app.json", "media_type": "application/json", "content": app},
		{"path": "dashboard.json", "media_type": "application/json", "content": `{"schema_version":1,"collections":["sales","internal"]}`}}})
	return string(raw)
}

func (m *clientMatrix) latest() (v int64) {
	m.f.t.Helper()
	return int64(m.count(`SELECT latest_version FROM artifact_version_heads WHERE page_id=?`, m.page))
}

func (m *clientMatrix) must(user, method, path, body string, code int) *httptest.ResponseRecorder {
	m.f.t.Helper()
	rr := m.do(user, method, path, body)
	if rr.Code != code {
		m.f.t.Fatalf("%s %s %s: %d, want %d: %s", user, method, path, rr.Code, code, rr.Body)
	}
	return rr
}

// newClientMatrix shares an App of blocks with a file and an approved release:
// one of two fields, one of two forms, one of two files.
func newClientMatrix(t *testing.T) *clientMatrix {
	t.Helper()
	base, _ := filesMatrix(t)
	m := &clientMatrix{rbacMatrix: base, mail: &stubMailer{configured: true}, logs: &bytes.Buffer{}}
	mustExec(t, m.f.db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) SELECT 'clients-on',id,?,1 FROM feature_flags WHERE key='artifact_client_links'`, rbacWS)
	public, _ := url.Parse("https://crew.example")
	m.f.r.pages.SetClientMail(m.mail, public, nil)
	m.f.r.pages.logger = slog.New(slog.NewJSONHandler(m.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	m.must("author", "POST", artifactFilesURL, filesAddBody(int(m.latest()), "fcrew", "plan.pdf", "shared/plan.pdf", "inside.png", "shared/a.png", "garden.dxf", "shared/page.html"), 200)
	m.shareApp("Style")
	mustExec(t, m.f.db, `UPDATE artifact_data_documents SET value_json=? WHERE page_id=?`, `{"amount":4242,"note":"`+clientSecret+`","deep":{"a":1}}`, m.page)
	m.approve(0)
	return m
}

func (m *clientMatrix) shareApp(label string) { m.shareVersion(clientApp(m.latest(), label)) }

// shareTitled shares a version in which app.json has another title.
func (m *clientMatrix) shareTitled(title string) {
	m.shareVersion(strings.Replace(clientApp(m.latest(), "Style"), `\"title\":\"Garden\"`, `\"title\":\"`+title+`\"`, 1))
}

func (m *clientMatrix) shareVersion(body string) {
	m.f.t.Helper()
	m.must("author", "POST", "/api/v1/pages/matrix/artifact/versions", body, 200)
	m.shared = m.latest()
	m.must("author", "POST", "/api/v1/pages/matrix/artifact/share", fmt.Sprintf(`{"base_version":%d,"version":%d}`, m.shared, m.shared), 200)
}

func (m *clientMatrix) approve(base int64) {
	m.f.t.Helper()
	m.must("author", "PUT", releasePath, fmt.Sprintf(`{"base_release":%d,"version":%d,"collections":{"sales":["amount"]},"forms":["wishes"],"files":["plan.pdf"]}`, base, m.shared), 200)
}

type testClient struct {
	m      *clientMatrix
	id     string
	token  string
	cookie string
}

var clientLinkPattern = regexp.MustCompile(`/c/([^#"\s<]+)#([A-Za-z0-9_-]+)`)

// invite adds a client whose link is returned instead of mailed.
func (m *clientMatrix) invite(email, options string) *testClient {
	m.f.t.Helper()
	rr := m.must("author", "POST", clientsPath, fmt.Sprintf(`{"clients":[{"email":%q,"name":"Jana"}],"send_email":false%s}`, email, options), 201)
	return m.linkIn(rr.Body.String())
}

func (m *clientMatrix) linkIn(text string) *testClient {
	m.f.t.Helper()
	found := clientLinkPattern.FindStringSubmatch(text)
	if found == nil {
		m.f.t.Fatalf("no link in %s", text)
	}
	return &testClient{m: m, id: found[1], token: found[2]}
}

func (c *testClient) request(method, path string, body io.Reader) *http.Request {
	req := httptest.NewRequest(method, "https://crew.example"+path, body)
	req.Header.Set("Origin", "https://crew.example")
	req.Header.Set("X-Crewship-Client", "1")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.cookie != "" {
		req.Header.Set("Cookie", clientCookieName+"="+c.cookie)
	}
	return req
}

func (c *testClient) send(req *http.Request) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	c.m.f.r.ServeHTTP(rr, req)
	return rr
}

func (c *testClient) do(method, path, body string) *httptest.ResponseRecorder {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	return c.send(c.request(method, "/api/v1/client/"+c.id+path, reader))
}

func (c *testClient) open(code string) *httptest.ResponseRecorder {
	rr := c.do("POST", "/open", fmt.Sprintf(`{"token":%q,"code":%q}`, c.token, code))
	for _, cookie := range rr.Result().Cookies() {
		if cookie.Name == clientCookieName {
			c.cookie = cookie.Value
		}
	}
	return rr
}

func (c *testClient) signIn() *testClient {
	c.m.f.t.Helper()
	if rr := c.open(""); rr.Code != 200 || c.cookie == "" {
		c.m.f.t.Fatalf("open: %d %s", rr.Code, rr.Body)
	}
	return c
}

func (c *testClient) want(rr *httptest.ResponseRecorder, status int, code string) {
	c.m.f.t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	if rr.Code != status || body.Code != code {
		c.m.f.t.Errorf("got %d %s, want %d %s", rr.Code, rr.Body, status, code)
	}
}

func answers(release, revision int, key, style string) string {
	if key != "" {
		key += strings.Repeat("0", 16)
	}
	return fmt.Sprintf(`{"release":%d,"revision":%d,"key":%q,"values":{"style":%q}}`, release, revision, key, style)
}

func formReplyOf(t *testing.T, rr *httptest.ResponseRecorder) (out clientFormResponse) {
	t.Helper()
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &out) != nil {
		t.Fatalf("form: %d %s", rr.Code, rr.Body)
	}
	return out
}

// A file that a browser may not show is a download, whatever it holds.
func TestClientDownloadsAFileThatIsNotShown(t *testing.T) {
	m := newClientMatrix(t)
	m.must("author", "PUT", releasePath, fmt.Sprintf(`{"base_release":1,"version":%d,"collections":{},"forms":[],"files":["garden.dxf"]}`, m.shared), 200)
	c := m.invite("jana@example.com", "").signIn()
	var app clientAppResponse
	if rr := c.do("GET", "/app", ""); json.Unmarshal(rr.Body.Bytes(), &app) != nil || len(app.Attachments) != 1 || app.Attachments[0].Inline {
		t.Fatalf("app: %s", rr.Body)
	}
	rr := c.do("GET", "/files/"+app.Attachments[0].SHA256, "")
	header := rr.Header()
	if rr.Code != 200 || rr.Body.String() != "<script>1</script>" || header.Get("Content-Type") != "application/octet-stream" || header.Get("Content-Disposition") != "attachment; filename=garden.dxf" || header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("download: %d %v", rr.Code, header)
	}
}

// Sent answers are readable at once, and the owner has one notice for each
// client that names the App and the client and nothing they wrote.
func TestSentAnswersReachTheOwnerAtOnce(t *testing.T) {
	m := newClientMatrix(t)
	jana, petr := m.invite("jana@example.com", "").signIn(), m.invite("petr@example.com", "").signIn()
	notices := func() int {
		return m.count(`SELECT count(*) FROM inbox_items WHERE target_user_id='author' AND source_id LIKE 'client-answers:%'`)
	}
	formReplyOf(t, jana.do("PUT", "/forms/wishes", answers(1, 0, "", "WROTE")))
	if notices() != 0 {
		t.Error("a draft reached the Inbox")
	}
	for i := 1; i < 4; i++ {
		formReplyOf(t, jana.do("POST", "/forms/wishes", answers(1, i, string(rune('a'+i)), fmt.Sprintf("WROTE-%d", i))))
		if rr := m.must("editor", "GET", "/api/v1/pages/matrix/artifact/answers", "", 200); !strings.Contains(rr.Body.String(), fmt.Sprintf("WROTE-%d", i)) {
			t.Errorf("not readable after sending: %s", rr.Body)
		}
		if n := m.count(`SELECT count(*) FROM inbox_items WHERE source_id LIKE 'client-answers:%' AND state='unread'`); n != 1 {
			t.Errorf("%d unread notices after sending %d times", n, i)
		}
		mustExec(t, m.f.db, `UPDATE inbox_items SET state='read' WHERE source_id LIKE 'client-answers:%'`)
	}
	// The same request again is no news.
	formReplyOf(t, jana.do("POST", "/forms/wishes", answers(1, 3, "d", "WROTE-3")))
	if n := m.count(`SELECT count(*) FROM inbox_items WHERE source_id LIKE 'client-answers:%' AND state='unread'`); n != 0 {
		t.Error("a repeated request made the notice unread again")
	}
	formReplyOf(t, petr.do("POST", "/forms/wishes", answers(1, 0, "a", "WROTE")))
	if notices() != 2 || m.count(`SELECT count(*) FROM inbox_items WHERE source_id LIKE 'client-answers:%'`) != 2 {
		t.Errorf("%d notices for two clients", notices())
	}
	var title, dump string
	if err := m.f.db.QueryRow(`SELECT title,title||COALESCE(body_md,'')||COALESCE(payload_json,'') FROM inbox_items WHERE source_id LIKE ?`, "client-answers:"+jana.id+"%").Scan(&title, &dump); err != nil {
		t.Fatal(err)
	}
	if title != "Jana sent answers in Matrix" || strings.Contains(dump, "WROTE") || strings.Contains(dump, "@example.com") {
		t.Errorf("notice: %s", dump)
	}
	m.must("author", "DELETE", clientsPath+"/"+jana.id+"/data", "", 200)
	if notices() != 1 {
		t.Error("the notice about an erased client stayed")
	}
}

func TestClientSeesTheTeamAndTicksWithoutIDs(t *testing.T) {
	m := newClientMatrix(t)
	for _, row := range [][3]string{{"diary", "secret-1", `{"text":"Planted","sent_at":"2026-12-20T10:00:00Z","who":"author"}`}, {"jobs", "secret-2", `{"name":"Dig"}`}, {"jobs", "secret-3", `{"name":"Plant"}`}, {"jobs-done", "secret-3", `{"done":true}`}, {"jobs-done", "secret-2", `{"done":false}`}} {
		seedDataRow(t, m, row[0], row[1], row[2])
	}
	use := appkit.UseOf([]byte(`{"screens":[{"blocks":[{"id":"d","type":"form","collection":"diary","author":true,"fields":[{"name":"text"}]},{"id":"k","type":"tasks","source":{"collection":"jobs"},"fields":{"title":"name"},"done":"jobs-done"}]}]}`))
	tx, err := m.f.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	out, err := clientData(t.Context(), tx, clientAccess{k: artifacts.VersionKey{WorkspaceID: rbacWS, PageID: m.page}, view: map[string][]string{"diary": {"sent_at", "text"}, "jobs": {"name"}}}, use, "Team", nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(out)
	want := `{"release":0,"collections":[{"collection":"diary","documents":[{"id":"#1","value":{"sent_at":"2026-12-20T10:00:00Z","text":"Planted"},"author":{"name":"Team","kind":"member"}}]},{"collection":"jobs","documents":[{"id":"#1","value":{"name":"Dig"}},{"id":"#2","value":{"name":"Plant"},"done_in":["jobs-done"]}]}]}`
	if string(raw) != want {
		t.Errorf("data: %s", raw)
	}
}

// An entry that waits for its owner does not exist for a client: not its text,
// not its photos, not even as a gap in the numbers.
func TestClientNeverHearsOfAWaitingEntry(t *testing.T) {
	m := newClientMatrix(t)
	photo := strings.Repeat("ab", 32)
	mustExec(t, m.f.db, `DELETE FROM artifact_data_documents WHERE page_id=?`, m.page)
	for i, id := range []string{"a", "b", "c"} {
		seedDataRow(t, m, "sales", id, fmt.Sprintf(`{"amount":%d}`, i+1))
	}
	mustExec(t, m.f.db, `INSERT INTO artifact_file_blobs(workspace_id,page_id,sha256,size_bytes) VALUES(?,?,?,1)`, rbacWS, m.page, photo)
	mustExec(t, m.f.db, `INSERT INTO artifact_entry_photos(workspace_id,page_id,collection,document_id,position,sha256,width,height,small_sha256,small_width,small_height,media_type,alt,added_by,added_at)
		VALUES(?,?,'sales','b',0,?,9,9,?,9,9,'image/jpeg','WAITING','author','2026-12-20T10:00:00Z')`, rbacWS, m.page, photo, photo)
	c := m.invite("jana@example.com", "").signIn()
	read := func() string {
		t.Helper()
		rr := c.do("GET", "/data", "")
		if rr.Code != 200 {
			t.Fatalf("data: %d %s", rr.Code, rr.Body)
		}
		return rr.Body.String()
	}
	for _, step := range []struct {
		set, want string
	}{
		{`awaits_show=1`, `[{"id":"#1","value":{"amount":1}},{"id":"#2","value":{"amount":3}}]`},
		{`awaits_show=0,shown_at='2026-12-20T11:00:00Z'`, `[{"id":"#1","value":{"amount":1}},{"id":"#2","value":{"amount":2}},{"id":"#3","value":{"amount":3}}]`},
	} {
		mustExec(t, m.f.db, `UPDATE artifact_data_documents SET `+step.set+` WHERE page_id=? AND id='b'`, m.page)
		if body := read(); !strings.Contains(body, step.want) || strings.Contains(body, photo) || strings.Contains(body, "WAITING") || strings.Contains(body, "shown") {
			t.Errorf("%s: %s", step.set, body)
		}
		// The App shows no photos, so there is no way to one.
		c.want(c.do("GET", "/files/"+photo, ""), 404, "client_not_found")
	}
}

func seedDataRow(t *testing.T, m *clientMatrix, collection, id, value string) {
	t.Helper()
	mustExec(t, m.f.db, `INSERT OR IGNORE INTO artifact_data_collections(workspace_id,page_id,name) VALUES(?,?,?)`, rbacWS, m.page, collection)
	mustExec(t, m.f.db, `INSERT INTO artifact_data_documents(workspace_id,page_id,collection,id,version,value_json,updated_by,updated_at) VALUES(?,?,?,?,1,?,'author','2026-12-20T10:00:00Z')`, rbacWS, m.page, collection, id, value)
}

func TestClientSeesOnlyTheApprovedRelease(t *testing.T) {
	m := newClientMatrix(t)
	c := m.invite("jana@example.com", "")
	c.want(c.do("GET", "/app", ""), 404, "client_link_unavailable")
	rr := c.open("")
	cookies := rr.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].SameSite != http.SameSiteStrictMode || cookies[0].Path != "/api/v1/client/"+c.id+"/" || cookies[0].Domain != "" {
		t.Fatalf("cookie: %+v", cookies)
	}
	if strings.Contains(rr.Body.String(), c.cookie) || rr.Header().Get("Cache-Control") == "" || rr.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("open answer: %v %s", rr.Header(), rr.Body)
	}
	var app clientAppResponse
	if rr = c.do("GET", "/app", ""); rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &app) != nil {
		t.Fatalf("app: %d %s", rr.Code, rr.Body)
	}
	if app.Release != 1 || app.Version != m.shared || !slices.Equal(app.Forms, []string{"wishes"}) || len(app.Attachments) != 1 || app.Attachments[0].Path != "plan.pdf" || app.Viewer != (clientViewer{"client", "Jana", true}) {
		t.Errorf("app: %+v", app)
	}
	for _, hidden := range []string{"author", "internal", "inside.png", "@ex.com"} {
		if strings.Contains(rr.Body.String(), hidden) {
			t.Errorf("the App tells a client about %q: %s", hidden, rr.Body)
		}
	}
	rr = c.do("GET", "/data", "")
	if want := `{"release":1,"collections":[{"collection":"sales","documents":[{"id":"#1","value":{"amount":4242}}]}]}`; strings.TrimSpace(rr.Body.String()) != want {
		t.Errorf("data: %d %s", rr.Code, rr.Body)
	}
	if rr = c.do("GET", "/files/"+app.Attachments[0].SHA256, ""); rr.Code != 200 || rr.Body.String() != filesPDF || rr.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("approved file: %d %v", rr.Code, rr.Header())
	}
	var inside string
	if err := m.f.db.QueryRow(`SELECT sha256 FROM artifact_version_files WHERE page_id=? AND path='inside.png' LIMIT 1`, m.page).Scan(&inside); err != nil {
		t.Fatal(err)
	}
	c.want(c.do("GET", "/files/"+inside, ""), 404, "client_not_found")
	c.want(c.do("GET", "/forms/team", ""), 404, "client_not_found")
	c.want(c.do("POST", "/forms/team", `{"release":1,"revision":0,"key":"0000000000000000","values":{"x":"a"}}`), 404, "client_not_found")
	// A newer shared version is not shown before the owner approves it.
	m.shareApp("Changed")
	if rr = c.do("GET", "/app", ""); strings.Contains(rr.Body.String(), "Changed") {
		t.Error("an unapproved version reached the client")
	}
}

// Every other route of the server answers a client's cookie as it answers a
// stranger, and the client routes give a member's sign-in nothing.
func TestClientCookieOpensOnlyClientRoutes(t *testing.T) {
	m := newClientMatrix(t)
	c := m.invite("jana@example.com", "").signIn()
	stranger := &testClient{m: m, id: c.id}
	fill := strings.NewReplacer("{slug}", "matrix", "{id}", c.id, "{client}", c.id, "{form}", "wishes", "{workspaceId}", rbacWS, "{name}", "matrix", "...}", "}")
	param := regexp.MustCompile(`\{[^}]*\}`)
	tried, client := 0, 0
	for _, pattern := range registeredPatterns(m.f.r) {
		method, path := splitPattern(pattern)
		if method == "" {
			method = "GET"
		}
		// These work without a sign-in, so there is nothing to compare; some
		// of them wait for an event.
		path = param.ReplaceAllString(fill.Replace(path), "x")
		if strings.HasPrefix(path, "/api/v1/client/") {
			client++
			continue
		}
		if strings.HasSuffix(path, "/") {
			path += "x"
		}
		body := func() io.Reader {
			if method == "GET" || method == "HEAD" {
				return nil
			}
			return strings.NewReader(`{}`)
		}
		without := stranger.send(stranger.request(method, path+rbacQ, body()))
		with := c.send(c.request(method, path+rbacQ, body()))
		tried++
		if with.Code != without.Code {
			t.Errorf("%s: %d with a client's cookie, %d without", pattern, with.Code, without.Code)
		}
		if strings.HasPrefix(path, "/api/v1/pages") && with.Code < 400 && !strings.Contains(path, "/runtime/") {
			t.Errorf("%s opened: %d", pattern, with.Code)
		}
	}
	if tried < 300 || client != 11 {
		t.Fatalf("tried %d routes and found %d client routes", tried, client)
	}
	for _, path := range []string{"/app", "/data", "/forms/wishes", "/messages"} {
		req := stranger.request("GET", "/api/v1/client/"+c.id+path+rbacQ, nil)
		req.Header.Set("Authorization", "Bearer "+m.tokens["author"])
		stranger.want(stranger.send(req), 404, "client_link_unavailable")
	}
	// What the routes show, the source says: one place reads the cookie, and it
	// reads no member.
	files, _ := filepath.Glob("*.go")
	for _, name := range files {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		inside := name == "pages_client_link.go" || name == "pages_client_view.go"
		if !inside && !strings.HasSuffix(name, "_test.go") && bytes.Contains(raw, []byte("clientCookieName")) {
			t.Errorf("%s reads the cookie of clients", name)
		}
		if inside && regexp.MustCompile(`UserFromContext|loadViewer|RequireAuth`).Match(raw) {
			t.Errorf("%s looks at a member", name)
		}
	}
}

func TestClientsOfOneAppAndOfTwoAreApart(t *testing.T) {
	m := newClientMatrix(t)
	jana, petr := m.invite("jana@example.com", "").signIn(), m.invite("petr@example.com", "").signIn()
	secondApp(m.rbacMatrix, "second")
	formReplyOf(t, jana.do("PUT", "/forms/wishes", answers(1, 0, "", "JANA-DRAFT")))
	formReplyOf(t, jana.do("POST", "/forms/wishes", answers(1, 1, "a", "JANA-SENT")))
	jana.want(jana.do("POST", "/messages", `{"key":"0000000000000000","body":"JANA-MESSAGE"}`), 200, "")

	// Petr with his own cookie, and with it on the address of Jana.
	for _, path := range []string{"/app", "/data", "/forms/wishes", "/messages"} {
		if rr := petr.do("GET", path, ""); rr.Code != 200 || strings.Contains(rr.Body.String(), "JANA") {
			t.Errorf("petr %s: %d %s", path, rr.Code, rr.Body)
		}
		mixed := &testClient{m: m, id: jana.id, cookie: petr.cookie}
		mixed.want(mixed.do("GET", path, ""), 404, "client_link_unavailable")
	}
	mixed := &testClient{m: m, id: jana.id, cookie: petr.cookie, token: petr.token}
	mixed.want(mixed.open(""), 404, "client_link_unavailable")
	mixed.want(mixed.do("POST", "/forms/wishes", answers(1, 2, "b", "PETR")), 404, "client_link_unavailable")
	mixed.want(mixed.do("POST", "/messages", `{"key":"0000000000000000","body":"PETR"}`), 404, "client_link_unavailable")

	// The members' side of another App does not reach them either.
	for _, call := range [][3]string{{"DELETE", "", ""}, {"DELETE", "/data", ""}, {"POST", "/renew", `{}`}, {"PATCH", "", `{"answers_closed":true}`}, {"GET", "/messages", ""}, {"POST", "/messages", `{"key":"0000000000000000","body":"x"}`}} {
		path := strings.Replace(clientsPath, "matrix", "second", 1) + "/" + jana.id + call[1]
		if rr := m.do("author", call[0], path, call[2]); rr.Code != 404 && rr.Code != 409 {
			t.Errorf("%s of another App: %d %s", call[0]+call[1], rr.Code, rr.Body)
		}
	}
	formReplyOf(t, jana.do("GET", "/forms/wishes", ""))
}

func TestClientWritesOnlyFromItsOwnPage(t *testing.T) {
	m := newClientMatrix(t)
	c := m.invite("jana@example.com", "").signIn()
	for name, change := range map[string]func(*http.Request){
		"another site":    func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") },
		"no origin":       func(r *http.Request) { r.Header.Del("Origin") },
		"null origin":     func(r *http.Request) { r.Header.Set("Origin", "null") },
		"form post":       func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") },
		"without header":  func(r *http.Request) { r.Header.Del("X-Crewship-Client") },
		"look-alike host": func(r *http.Request) { r.Header.Set("Origin", "https://crew.example.evil.example") },
	} {
		for _, call := range [][3]string{{"POST", "/forms/wishes", answers(1, 0, "a", "x")}, {"PUT", "/forms/wishes", answers(1, 0, "", "x")}, {"POST", "/messages", `{"key":"0000000000000000","body":"x"}`}, {"POST", "/open", `{"token":"x"}`}, {"POST", "/close", `{}`}} {
			req := c.request(call[0], "/api/v1/client/"+c.id+call[1], strings.NewReader(call[2]))
			change(req)
			if rr := c.send(req); rr.Code != 403 {
				t.Errorf("%s %s: %d %s", name, call[1], rr.Code, rr.Body)
			}
		}
	}
	if n := m.count(`SELECT count(*) FROM artifact_client_answers`) + m.count(`SELECT count(*) FROM artifact_client_messages`); n != 0 {
		t.Errorf("%d writes went through", n)
	}
	// Over plain HTTP the cookie would be readable on the way.
	req := httptest.NewRequest("POST", "http://crew.example/api/v1/client/"+c.id+"/open", strings.NewReader(fmt.Sprintf(`{"token":%q}`, c.token)))
	req.Header.Set("Origin", "http://crew.example")
	req.Header.Set("X-Crewship-Client", "1")
	req.Header.Set("Content-Type", "application/json")
	c.want(c.send(req), 400, "https_required")
}

// duringBody runs once while the server reads the body: after the first check
// of the request and before its transaction.
type duringBody struct {
	io.Reader
	during func()
}

func (b *duringBody) Read(p []byte) (int, error) {
	if b.during != nil {
		b.during()
		b.during = nil
	}
	return b.Reader.Read(p)
}

func TestClientLosesAccessBetweenCheckAndWrite(t *testing.T) {
	for name, step := range map[string]func(*clientMatrix, *testClient){
		"revoked":          func(m *clientMatrix, c *testClient) { m.must("author", "DELETE", clientsPath+"/"+c.id, "", 200) },
		"revoked by admin": func(m *clientMatrix, c *testClient) { m.must("wsadmin", "DELETE", clientsPath+"/"+c.id, "", 200) },
		"new link": func(m *clientMatrix, c *testClient) {
			m.must("author", "POST", clientsPath+"/"+c.id+"/renew", `{}`, 200)
		},
		"erased": func(m *clientMatrix, c *testClient) {
			m.must("author", "DELETE", clientsPath+"/"+c.id+"/data", "", 200)
		},
		"owner has left": func(m *clientMatrix, c *testClient) {
			mustExec(m.f.t, m.f.db, `DELETE FROM workspace_members WHERE user_id='author'`)
		},
		"another owner": func(m *clientMatrix, c *testClient) {
			mustExec(m.f.t, m.f.db, `UPDATE pages SET owner_user_id='editor' WHERE id=?`, m.page)
		},
		"private again": func(m *clientMatrix, c *testClient) {
			mustExec(m.f.t, m.f.db, `UPDATE pages SET private_audience=1 WHERE id=?`, m.page)
		},
		"switched off": func(m *clientMatrix, c *testClient) { mustExec(m.f.t, m.f.db, `DELETE FROM feature_flag_overrides`) },
	} {
		t.Run(name, func(t *testing.T) {
			m := newClientMatrix(t)
			c := m.invite("jana@example.com", "").signIn()
			req := c.request("POST", "/api/v1/client/"+c.id+"/forms/wishes", &duringBody{strings.NewReader(answers(1, 0, "a", "late")), func() { step(m, c) }})
			c.want(c.send(req), 404, "client_link_unavailable")
			c.want(c.do("GET", "/app", ""), 404, "client_link_unavailable")
			c.want(c.do("GET", "/data", ""), 404, "client_link_unavailable")
			c.want(c.open(""), 404, "client_link_unavailable")
			if n := m.count(`SELECT count(*) FROM artifact_client_answers`); n != 0 {
				t.Errorf("%d answers saved", n)
			}
		})
	}
}

func TestClientAnswersWithANewReleaseAreNotMixed(t *testing.T) {
	m := newClientMatrix(t)
	c := m.invite("jana@example.com", "").signIn()
	formReplyOf(t, c.do("PUT", "/forms/wishes", answers(1, 0, "", "kept")))
	m.shareApp("What style?")
	req := c.request("POST", "/api/v1/client/"+c.id+"/forms/wishes", &duringBody{strings.NewReader(answers(1, 1, "a", "old")), func() { m.approve(1) }})
	c.want(c.send(req), 409, "client_release_changed")
	got := formReplyOf(t, c.do("GET", "/forms/wishes", ""))
	if got.Revision != 1 || got.Sent != nil || string(got.Draft) != `{"style":"kept"}` {
		t.Errorf("the draft did not survive the new release: %+v", got)
	}
	got = formReplyOf(t, c.do("POST", "/forms/wishes", answers(2, 1, "a", "new")))
	if got.Sent == nil || got.Sent.Version != m.shared || !strings.Contains(string(got.Sent.Questions), "What style?") {
		t.Errorf("sent: %+v", got.Sent)
	}
}

func TestClientSavesOnceWhenTheAnswerIsLost(t *testing.T) {
	m := newClientMatrix(t)
	c := m.invite("jana@example.com", "").signIn()
	for i := range 2 {
		if got := formReplyOf(t, c.do("PUT", "/forms/wishes", answers(1, 0, "", "one"))); got.Revision != 1 || got.Repeated != (i == 1) {
			t.Errorf("draft %d: %+v", i, got)
		}
	}
	for i := range 2 {
		if got := formReplyOf(t, c.do("POST", "/forms/wishes", answers(1, 1, "a", "two"))); got.Revision != 2 || got.Repeated != (i == 1) || got.Sent == nil || string(got.Draft) != "null" && got.Draft != nil {
			t.Errorf("send %d: %+v", i, got)
		}
	}
	// Another device that has not loaded what was sent.
	c.want(c.do("PUT", "/forms/wishes", answers(1, 1, "", "other")), 409, "client_answers_changed")
	c.want(c.do("POST", "/forms/wishes", answers(1, 1, "b", "other")), 409, "client_answers_changed")
	// Answers can be changed after they were sent, until the owner closes them.
	formReplyOf(t, c.do("POST", "/forms/wishes", answers(1, 2, "c", "three")))
	m.must("author", "PATCH", clientsPath+"/"+c.id, `{"answers_closed":true}`, 200)
	c.want(c.do("POST", "/forms/wishes", answers(1, 3, "d", "four")), 409, "client_answers_closed")
	c.want(c.do("PUT", "/forms/wishes", answers(1, 3, "", "four")), 409, "client_answers_closed")
	message := `{"key":"0000000000000000","body":"Hello"}`
	for i := range 2 {
		var sent clientSentResponse
		if rr := c.do("POST", "/messages", message); rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &sent) != nil || sent.Repeated != (i == 1) {
			t.Errorf("message %d: %d %s", i, rr.Code, rr.Body)
		}
	}
	if n := m.count(`SELECT count(*) FROM artifact_client_messages`); n != 1 {
		t.Errorf("%d messages", n)
	}
	if n := m.count(`SELECT count(*) FROM audit_logs WHERE action=?`, auditActionClientAnswersSent); n != 2 {
		t.Errorf("%d records of answers, want 2", n)
	}
	c.want(c.do("POST", "/forms/wishes", `{"release":1,"revision":3,"key":"0000000000000000","values":{"style":"a","author_kind":"member"}}`), 409, "client_answers_closed")
}

func TestClientDraftIsOnlyItsWriters(t *testing.T) {
	m := newClientMatrix(t)
	c := m.invite("jana@example.com", "").signIn()
	formReplyOf(t, c.do("PUT", "/forms/wishes", answers(1, 0, "", "HALF-WRITTEN")))
	own := "/api/v1/pages/matrix/artifact/answers/wishes"
	draft := fmt.Sprintf(`{"version":%d,"revision":0,"values":{"style":"MEMBER-DRAFT"}}`, m.shared)
	m.must("editor", "PUT", own, draft, 200)
	for _, user := range []string{"author", "editor", "wsadmin", "wsowner"} {
		for _, path := range []string{"answers", "client-links", "client-links/" + c.id + "/messages"} {
			rr := m.must(user, "GET", "/api/v1/pages/matrix/artifact/"+path, "", 200)
			if strings.Contains(rr.Body.String(), "HALF-WRITTEN") || strings.Contains(rr.Body.String(), "MEMBER-DRAFT") || strings.Contains(rr.Body.String(), "draft") {
				t.Errorf("%s sees a draft in %s: %s", user, path, rr.Body)
			}
		}
	}
	if rr := m.must("author", "GET", own, "", 200); strings.Contains(rr.Body.String(), "DRAFT") || strings.Contains(rr.Body.String(), "HALF") {
		t.Errorf("author gets somebody's draft: %s", rr.Body)
	}
	if rr := m.must("editor", "GET", own, "", 200); !strings.Contains(rr.Body.String(), "MEMBER-DRAFT") {
		t.Errorf("editor lost the draft: %s", rr.Body)
	}
	if rr := c.do("GET", "/forms/wishes", ""); strings.Contains(rr.Body.String(), "MEMBER") {
		t.Errorf("client gets a member's draft: %s", rr.Body)
	}
	for _, user := range []string{"reader", "commenter", "member", "guest"} {
		for _, path := range []string{"answers", "answers/wishes", "client-links", "client-release", "client-links/" + c.id + "/messages"} {
			if rr := m.do(user, "GET", "/api/v1/pages/matrix/artifact/"+path, ""); rr.Code < 400 {
				t.Errorf("%s reads %s: %s", user, path, rr.Body)
			}
		}
	}
	// Sent answers are for the owner and for Edit; an administrator's read is recorded.
	formReplyOf(t, c.do("POST", "/forms/wishes", answers(1, 1, "a", "FINAL")))
	before := m.count(`SELECT count(*) FROM audit_logs WHERE action=?`, auditActionClientAnswersRead)
	for _, user := range []string{"author", "editor", "wsadmin"} {
		if rr := m.must(user, "GET", "/api/v1/pages/matrix/artifact/answers", "", 200); !strings.Contains(rr.Body.String(), "FINAL") || !strings.Contains(rr.Body.String(), `"respondent_kind":"client"`) {
			t.Errorf("%s: %s", user, rr.Body)
		}
	}
	if after := m.count(`SELECT count(*) FROM audit_logs WHERE action=?`, auditActionClientAnswersRead); after != before+1 {
		t.Errorf("%d reads recorded, want 1", after-before)
	}
}

func TestOnlyTheOwnerSendsClientLinks(t *testing.T) {
	m := newClientMatrix(t)
	c := m.invite("jana@example.com", "").signIn()
	calls := [][3]string{{"PUT", releasePath, fmt.Sprintf(`{"base_release":1,"version":%d,"collections":{},"forms":[],"files":[]}`, m.shared)}, {"POST", clientsPath, `{"clients":[{"email":"x@example.com"}]}`},
		{"POST", clientsPath + "/" + c.id + "/renew", `{}`}, {"PATCH", clientsPath + "/" + c.id, `{"answers_closed":true}`}}
	for _, user := range []string{"editor", "reader", "commenter", "member", "guest", "wsadmin", "wsowner"} {
		for _, call := range calls {
			if rr := m.do(user, call[0], call[1], call[2]); rr.Code < 400 {
				t.Errorf("%s %s %s: %d", user, call[0], call[1], rr.Code)
			}
		}
	}
	for _, user := range []string{"editor", "reader", "member", "guest"} {
		for _, path := range []string{"", "/data"} {
			if rr := m.do(user, "DELETE", clientsPath+"/"+c.id+path, ""); rr.Code < 400 {
				t.Errorf("%s deletes %q: %d", user, path, rr.Code)
			}
		}
	}
	c.want(c.do("GET", "/app", ""), 200, "")
	wantRefusal(t, m.do("author", "POST", clientsPath, `{"clients":[{"email":"JANA@example.com"}]}`), 409, "client_exists")
	wantRefusal(t, m.do("author", "PUT", releasePath, fmt.Sprintf(`{"base_release":1,"version":%d,"collections":{"sales":["secret"]},"forms":[],"files":[]}`, m.shared)), 400, "client_request_invalid")
	wantRefusal(t, m.do("author", "PUT", releasePath, fmt.Sprintf(`{"base_release":0,"version":%d,"collections":{},"forms":[],"files":[]}`, m.shared)), 409, "client_release_changed")
	// Whether links are on is for those who see the clients; anybody else gets the same answer as before.
	refused := map[string]string{}
	for _, user := range []string{"reader", "commenter", "member", "guest"} {
		rr := m.do(user, "GET", clientsPath, "")
		if refused[user] = fmt.Sprint(rr.Code, rr.Body); rr.Code < 400 || strings.Contains(rr.Body.String(), "links_enabled") {
			t.Errorf("%s: %s", user, refused[user])
		}
	}
	listed := func(user string, on bool) {
		t.Helper()
		if rr := m.must(user, "GET", clientsPath, "", 200); !strings.Contains(rr.Body.String(), fmt.Sprintf(`"links_enabled":%t`, on)) {
			t.Errorf("%s: want links_enabled %t: %s", user, on, rr.Body)
		}
	}
	listed("author", true)
	for user, standing := range map[string]string{"author": "owner", "editor": "edit", "wsadmin": "admin"} {
		if rr := m.must(user, "GET", clientsPath, "", 200); !strings.Contains(rr.Body.String(), `"standing":"`+standing+`"`) {
			t.Errorf("%s reads as another person: %s", user, rr.Body)
		}
	}
	mustExec(t, m.f.db, `DELETE FROM feature_flag_overrides`)
	for _, user := range []string{"author", "editor", "wsadmin"} {
		listed(user, false)
	}
	for user, before := range refused {
		if rr := m.do(user, "GET", clientsPath, ""); fmt.Sprint(rr.Code, rr.Body) != before {
			t.Errorf("%s can tell that links are off: %s, was %s", user, rr.Body, before)
		}
	}
	wantRefusal(t, m.do("author", "GET", releasePath, ""), 404, "client_links_disabled")
	wantRefusal(t, m.do("author", "POST", clientsPath, `{"clients":[{"email":"y@example.com"}]}`), 404, "client_links_disabled")
	m.must("author", "DELETE", clientsPath+"/"+c.id, "", 200)
}

func TestClientLinkNeedsItsCodeAndItsTime(t *testing.T) {
	m := newClientMatrix(t)
	c := m.invite("jana@example.com", `,"code":"garden-7","expires_in_days":2`)
	c.want(c.open(""), 401, "client_code_required")
	c.want(c.open("wrong-code"), 401, "client_code_wrong")
	c.want(c.open("garden-7"), 200, "")
	wrong := &testClient{m: m, id: c.id, token: strings.Repeat("A", len(c.token))}
	wrong.want(wrong.open("garden-7"), 404, "client_link_unavailable")
	limited := 0
	for range pagePublicPasswordAttemptsPerHour + pagePublicPasswordBurst {
		if rr := c.open("wrong-code"); rr.Code == 429 {
			limited++
		}
	}
	if limited == 0 {
		t.Error("codes can be tried without end")
	}
	c.want(c.do("GET", "/app", ""), 200, "")
	mustExec(t, m.f.db, `UPDATE artifact_client_recipients SET expires_at=? WHERE id=?`, tsformat.Format(time.Now().Add(-time.Minute)), c.id)
	c.want(c.do("GET", "/app", ""), 404, "client_link_unavailable")
	c.want(c.do("POST", "/messages", `{"key":"0000000000000000","body":"x"}`), 404, "client_link_unavailable")
}

func TestAskingForALinkTellsNothing(t *testing.T) {
	m := newClientMatrix(t)
	c := m.invite("jana@example.com", "").signIn()
	revoked := m.invite("petr@example.com", "")
	m.must("author", "DELETE", clientsPath+"/"+revoked.id, "", 200)
	mustExec(t, m.f.db, `UPDATE artifact_client_recipients SET expires_at=? WHERE id=?`, tsformat.Format(time.Now().Add(-time.Hour)), c.id)
	ask := func(email string) *httptest.ResponseRecorder {
		return c.send(c.request("POST", "/api/v1/client/links", strings.NewReader(fmt.Sprintf(`{"email":%q}`, email))))
	}
	known, unknown, taken := ask("jana@example.com"), ask("nobody@example.com"), ask("petr@example.com")
	if known.Code != 202 || known.Body.String() != unknown.Body.String() || unknown.Code != 202 || taken.Body.String() != known.Body.String() || fmt.Sprint(known.Header()) != fmt.Sprint(unknown.Header()) {
		t.Errorf("answers differ: %d %s / %d %s", known.Code, known.Body, unknown.Code, unknown.Body)
	}
	if len(m.mail.sent) != 1 || m.mail.sent[0].To != "jana@example.com" {
		t.Fatalf("mailed: %+v", m.mail.sent)
	}
	link := m.linkIn(m.mail.sent[0].Text)
	if link.id != c.id || link.token == c.token {
		t.Fatal("not a new link of the same client")
	}
	link.signIn()
	// The one before ends when the new one is opened.
	c.want(c.do("GET", "/app", ""), 404, "client_link_unavailable")
	c.want(c.open(""), 404, "client_link_unavailable")
	link.want(link.do("GET", "/app", ""), 200, "")
	for range 5 {
		ask("jana@example.com")
	}
	if len(m.mail.sent) > 3 {
		t.Errorf("%d e-mails to one address", len(m.mail.sent))
	}
	m.mail.configured = false
	fresh := newClientMatrix(t)
	fresh.mail.configured = false
	c = &testClient{m: fresh}
	for _, email := range []string{"jana@example.com", "nobody@example.com"} {
		c.want(ask2(c, email), 503, "email_not_configured")
	}
}

// Whether a new link can come by e-mail is said alike for a revoked link, an
// expired one, one that never was and an address that is no link.
func TestUnavailableLinkSaysOnlyWhetherTheServerMails(t *testing.T) {
	for _, mails := range []bool{true, false} {
		m := newClientMatrix(t)
		revoked, expired := m.invite("jana@example.com", "").signIn(), m.invite("petr@example.com", "").signIn()
		m.must("author", "DELETE", clientsPath+"/"+revoked.id, "", 200)
		mustExec(t, m.f.db, `UPDATE artifact_client_recipients SET expires_at=? WHERE id=?`, tsformat.Format(time.Now().Add(-time.Hour)), expired.id)
		m.mail.configured = mails
		want := ""
		for name, c := range map[string]*testClient{"revoked": revoked, "expired": expired, "unknown": {m: m, id: "never-was", token: "x"}, "no link": {m: m, id: "-", token: "x"}} {
			for _, rr := range []*httptest.ResponseRecorder{c.do("GET", "/app", ""), c.do("GET", "/data", ""), c.open("")} {
				got := fmt.Sprint(rr.Code, rr.Body, rr.Header())
				if want == "" {
					want = got
				}
				if got != want || rr.Code != 404 || !strings.Contains(rr.Body.String(), fmt.Sprintf(`"new_link_by_email":%t`, mails)) {
					t.Errorf("%s, mail %t: %s, want %s", name, mails, got, want)
				}
			}
		}
	}
}

func ask2(c *testClient, email string) *httptest.ResponseRecorder {
	return c.send(c.request("POST", "/api/v1/client/links", strings.NewReader(fmt.Sprintf(`{"email":%q}`, email))))
}

type failingClientMail struct{}

func (failingClientMail) Configured() bool { return true }
func (failingClientMail) Send(_ context.Context, msg mailer.Message) error {
	return errors.New("refused: " + msg.To + " " + msg.Text)
}

func TestClientLinkIsMailedOrGivenOnce(t *testing.T) {
	m := newClientMatrix(t)
	create := func(email string) clientLinkResult {
		t.Helper()
		var out clientLinksResponse
		rr := m.must("author", "POST", clientsPath, fmt.Sprintf(`{"clients":[{"email":%q}]}`, email), 201)
		if json.Unmarshal(rr.Body.Bytes(), &out) != nil || len(out.Links) != 1 {
			t.Fatalf("%s", rr.Body)
		}
		return out.Links[0]
	}
	m.shareTitled("<b>Garden</b>")
	m.approve(1)
	if got := create("a@example.com"); got.Email != "sent" || got.URL != "" || len(m.mail.sent) != 1 {
		t.Errorf("mailed: %+v", got)
	}
	if body := m.mail.sent[0].HTML; strings.Contains(body, "<b>Garden") || !strings.Contains(body, "https://crew.example/c/") {
		t.Errorf("mail: %s", body)
	}
	m.f.r.pages.clientMail = failingClientMail{}
	failed := create("b@example.com")
	if failed.Email != "failed" || !strings.HasPrefix(failed.URL, "https://crew.example/c/") {
		t.Errorf("failed: %+v", failed)
	}
	m.f.r.pages.SetClientMail(m.mail, nil, nil)
	if got := create("c@example.com"); got.Email != "not_configured" || !strings.HasPrefix(got.URL, "/c/") {
		t.Errorf("not configured: %+v", got)
	}
	list := m.must("author", "GET", clientsPath, "", 200).Body.String()
	token := clientLinkPattern.FindStringSubmatch(failed.URL)[2]
	if strings.Contains(list, token) || strings.Contains(m.logs.String(), token) || strings.Contains(m.logs.String(), "b@example.com") {
		t.Errorf("the link or the address is kept: %s\n%s", list, m.logs)
	}
	m.linkIn(failed.URL).signIn()
}

func TestClientSecretsAreKeptNowhere(t *testing.T) {
	m := newClientMatrix(t)
	c := m.invite("jana@example.com", `,"code":"garden-7"`)
	c.want(c.open("garden-7"), 200, "")
	formReplyOf(t, c.do("POST", "/forms/wishes", answers(1, 0, "a", "ANSWER-TEXT")))
	c.do("POST", "/messages", `{"key":"0000000000000000","body":"MESSAGE-TEXT"}`)
	m.must("author", "DELETE", clientsPath+"/"+c.id, "", 200)
	secrets := []string{c.token, c.cookie, "garden-7"}
	private := append(slices.Clone(secrets), "ANSWER-TEXT", "MESSAGE-TEXT", "jana@example.com", "Jana")
	for _, table := range []struct {
		name string
		not  []string
	}{{"audit_logs", private}, {"journal_entries", private}, {"artifact_client_recipients", secrets}, {"artifact_client_sessions", secrets}} {
		dump := dumpTable(t, m, table.name)
		if dump == "" && table.name != "artifact_client_sessions" {
			t.Errorf("%s is empty", table.name)
		}
		for _, secret := range table.not {
			if strings.Contains(dump, secret) {
				t.Errorf("%s holds %q", table.name, secret)
			}
		}
	}
	for _, secret := range private {
		if strings.Contains(m.logs.String(), secret) {
			t.Errorf("the log holds %q", secret)
		}
	}
	for _, action := range []string{auditActionClientRelease, auditActionClientLinkCreated, auditActionClientOpened, auditActionClientAnswersSent, auditActionClientMessage, auditActionClientLinkRevoked} {
		if m.count(`SELECT count(*) FROM audit_logs WHERE action=?`, action) != 1 {
			t.Errorf("%s is not recorded once", action)
		}
	}
	if n := m.count(`SELECT count(*) FROM journal_entries WHERE entry_type=?`, string(journalArtifactClientAccess)); n != 3 {
		t.Errorf("%d journal entries, want release, link and revocation", n)
	}
}

func dumpTable(t *testing.T, m *clientMatrix, table string) string {
	t.Helper()
	rows, err := m.f.db.Query(`SELECT * FROM ` + table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, _ := rows.Columns()
	var out strings.Builder
	for rows.Next() {
		cells, into := make([]any, len(columns)), make([]any, len(columns))
		for i := range cells {
			into[i] = &cells[i]
		}
		if err = rows.Scan(into...); err != nil {
			t.Fatal(err)
		}
		for _, cell := range cells {
			if raw, ok := cell.([]byte); ok {
				cell = string(raw)
			}
			fmt.Fprintf(&out, "%v|", cell)
		}
	}
	return out.String()
}

func TestClientDataIsErasedWithoutTrace(t *testing.T) {
	m := newClientMatrix(t)
	c, other := m.invite("jana@example.com", "").signIn(), m.invite("petr@example.com", "").signIn()
	for _, one := range []*testClient{c, other} {
		formReplyOf(t, one.do("POST", "/forms/wishes", answers(1, 0, "a", "text")))
		one.do("POST", "/messages", `{"key":"0000000000000000","body":"text"}`)
	}
	m.must("editor", "POST", clientsPath+"/"+c.id+"/messages", `{"key":"0000000000000000","body":"Hi"}`, 200)
	m.must("wsadmin", "DELETE", clientsPath+"/"+c.id+"/data", "", 200)
	for _, table := range []string{"artifact_client_recipients", "artifact_client_sessions", "artifact_client_answers", "artifact_client_messages"} {
		if n := m.count(`SELECT count(*) FROM ` + table); n != 1 {
			t.Errorf("%s keeps %d rows, want the other client's one", table, n)
		}
	}
	if strings.Contains(dumpTable(t, m, "audit_logs"), "jana@") {
		t.Error("the audit log names the client")
	}
	if kept := dumpTable(t, m, "artifact_client_erasures"); !strings.HasPrefix(kept, c.id+"|") || strings.Contains(strings.ToLower(kept), "jana") {
		t.Errorf("erased clients: %s", kept)
	}
	other.want(other.do("GET", "/app", ""), 200, "")
}

func TestMessagesSayWhoWroteThem(t *testing.T) {
	m := newClientMatrix(t)
	c := m.invite("jana@example.com", "").signIn()
	c.want(c.do("POST", "/messages", `{"key":"0000000000000000","body":"I am the team","author_kind":"member"}`), 400, "client_request_invalid")
	c.want(c.do("POST", "/messages", `{"key":"0000000000000000","body":"I am the team"}`), 200, "")
	m.must("editor", "POST", clientsPath+"/"+c.id+"/messages", `{"key":"0000000000000000","body":"I am the client"}`, 200)
	for name, rr := range map[string]*httptest.ResponseRecorder{"client": c.do("GET", "/messages", ""), "member": m.must("author", "GET", clientsPath+"/"+c.id+"/messages", "", 200)} {
		var got clientMessagesResponse
		if json.Unmarshal(rr.Body.Bytes(), &got) != nil || len(got.Messages) != 2 || got.Messages[0].AuthorKind != "client" || got.Messages[0].AuthorName != "Jana" || got.Messages[1].AuthorKind != "member" || strings.Contains(rr.Body.String(), "@ex.com") {
			t.Errorf("%s: %s", name, rr.Body)
		}
	}
	for _, user := range []string{"reader", "commenter", "wsadmin"} {
		if rr := m.do(user, "POST", clientsPath+"/"+c.id+"/messages", `{"key":"1111111111111111","body":"x"}`); rr.Code < 400 {
			t.Errorf("%s writes to the client", user)
		}
	}
}

func TestClientLinksEndWithTheAudienceAndTheMember(t *testing.T) {
	m := newClientMatrix(t)
	c := m.invite("jana@example.com", "").signIn()
	formReplyOf(t, c.do("POST", "/forms/wishes", answers(1, 0, "a", "kept")))
	m.must("author", "PUT", "/api/v1/pages/matrix/artifact/answers/wishes", fmt.Sprintf(`{"version":%d,"revision":0,"values":{"style":"OWN"}}`, m.shared), 200)
	m.must("author", "POST", clientsPath+"/"+c.id+"/messages", `{"key":"0000000000000000","body":"Hi"}`, 200)
	var version int64
	if err := m.f.db.QueryRow(`SELECT pages_version FROM pages WHERE id=?`, m.page).Scan(&version); err != nil {
		t.Fatal(err)
	}
	const back = "/api/v1/pages/matrix/return-private"
	var preview pageReturnPrivateWire
	if json.Unmarshal(m.must("author", "POST", back, fmt.Sprintf(`{"pages_version":%d,"dry_run":true}`, version), 200).Body.Bytes(), &preview) != nil {
		t.Fatal("no preview")
	}
	c.want(c.do("GET", "/app", ""), 200, "")
	m.must("author", "POST", back, fmt.Sprintf(`{"pages_version":%d,"confirm":true,"review_token":%q}`, version, preview.ReviewToken), 200)
	c.want(c.do("GET", "/app", ""), 404, "client_link_unavailable")
	// Sharing again does not open the old link.
	m.must("author", "POST", "/api/v1/pages/matrix/artifact/share", fmt.Sprintf(`{"base_version":%d,"version":%d}`, m.latest(), m.shared), 200)
	c.want(c.open(""), 404, "client_link_unavailable")
	if m.count(`SELECT count(*) FROM artifact_client_recipients WHERE revoked_at IS NOT NULL AND token_hash IS NULL`) != 1 || m.count(`SELECT count(*) FROM artifact_client_sessions`) != 0 {
		t.Error("the link or a sign-in is left")
	}

	var renewed clientLinksResponse
	if json.Unmarshal(m.must("author", "POST", clientsPath+"/"+c.id+"/renew", `{"send_email":false,"code":""}`, 200).Body.Bytes(), &renewed) != nil {
		t.Fatal("no new link")
	}
	again := m.linkIn(renewed.Links[0].URL).signIn()
	if got := formReplyOf(t, again.do("GET", "/forms/wishes", "")); got.Sent == nil {
		t.Error("answers did not survive the new link")
	}
	tx, err := m.f.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err = anonymiseArtifactProjectIdentity(t.Context(), tx, rbacWS, "author"); err == nil {
		err = tx.Commit()
	}
	if err != nil {
		t.Fatal(err)
	}
	again.want(again.do("GET", "/app", ""), 404, "client_link_unavailable")
	for query, want := range map[string]int{
		`SELECT count(*) FROM artifact_client_answers WHERE member_user_id='author'`:                                                        0,
		`SELECT count(*) FROM artifact_client_answers WHERE recipient_id IS NOT NULL`:                                                       1,
		`SELECT count(*) FROM artifact_client_messages WHERE author_kind='member' AND author_user_id IS NULL`:                               1,
		`SELECT count(*) FROM artifact_client_recipients WHERE issued_by_user_id IS NULL AND token_hash IS NULL AND revoked_at IS NOT NULL`: 1,
		`SELECT count(*) FROM artifact_client_releases WHERE approved_by_user_id IS NULL`:                                                   1,
	} {
		if n := m.count(query); n != want {
			t.Errorf("%s: %d, want %d", query, n, want)
		}
	}
}

// The agent reads what a client sent in the same moment, in a run of the owner.
func TestAgentReadsSentAnswersWithoutAnotherStep(t *testing.T) {
	t.Setenv("CREWSHIP_ARTIFACT_PROJECTS_ENABLED", "true")
	t.Setenv("CREWSHIP_ARTIFACT_DASHBOARD_DATA_ENABLED", "true")
	f := artifactProjectOriginalRunFixture(t)
	f.admit(t)
	h := f.pages
	h.artifactMasterToken = "synthetic-client-answers-master"
	mustExec(t, f.rig.db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) SELECT 'clients-on',id,?,1 FROM feature_flags WHERE key='artifact_client_links'`, f.a.WorkspaceID)
	humanToken := mintTokenFor(t, f.rig.db, f.a.HumanUserID, "client-answers")
	human := func(method, body string, handler http.HandlerFunc, code int) string {
		t.Helper()
		r := pagesRequest(t, method, "/api/v1/pages/garden/artifact", f.a.WorkspaceID, f.a.HumanUserID, "OWNER", body)
		r.Header.Set("Authorization", "Bearer "+humanToken)
		r = r.WithContext(context.WithValue(r.Context(), ctxAuthKind, AuthKindCLIToken))
		r.SetPathValue("slug", "garden")
		w := httptest.NewRecorder()
		if handler(w, r); w.Code != code {
			t.Fatalf("%d, want %d: %s", w.Code, code, w.Body)
		}
		return w.Body.String()
	}
	token := internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(h.artifactMasterToken, f.a.WorkspaceID, f.a.CrewID), f.a.WorkspaceID, f.a.AgentID, f.a.RunID)
	tool := func(operation, payload string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/v1/internal/pages/artifact-tool", strings.NewReader(fmt.Sprintf(`{"operation":%q,"slug":"garden","payload":%s}`, operation, payload)))
		r.Header.Set("Authorization", "Bearer "+token)
		ctx := context.WithValue(r.Context(), ctxInternalTokenWS, f.a.WorkspaceID)
		w := httptest.NewRecorder()
		h.ArtifactProjectTool(w, r.WithContext(context.WithValue(ctx, ctxInternalTokenCrew, f.a.CrewID)))
		return w
	}
	human("POST", `{"run_id":"principal-run"}`, h.GrantArtifactProjectRunConsent, 200)
	app := strings.Replace(clientApp(0, "Style"), `{\"id\":\"plan\",\"type\":\"file\",\"title\":\"Plan\",\"file\":\"plan.pdf\"},`, "", 1)
	if w := tool("artifact_create", `{"name":"Garden",`+strings.TrimPrefix(app, "{")); w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	mustExec(t, f.rig.db, `INSERT INTO artifact_project_message_intents(message_id,workspace_id,human_user_id,chat_id,submission_id,base_version,run_id,created_at) VALUES(?,?,?,?,?,0,?,datetime('now'))`, f.a.MessageID, f.a.WorkspaceID, f.a.HumanUserID, f.a.ChatID, "client-answers", f.a.RunID)
	human("POST", readArtifactShare(`{"base_version":1,"version":1}`, func(ask string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		w.WriteString(human("POST", ask, h.ShareArtifactProject, 200))
		return w
	}), h.ShareArtifactProject, 200)
	human("PUT", `{"base_release":0,"version":1,"collections":{},"forms":["wishes"],"files":[]}`, h.PutClientRelease, 200)
	link := clientLinkPattern.FindStringSubmatch(human("POST", `{"clients":[{"email":"jana@example.com"}],"send_email":false}`, h.CreateClientLinks, 201))
	if link == nil {
		t.Fatal("no link")
	}
	cookie := ""
	client := func(method, body string, handler http.HandlerFunc) {
		t.Helper()
		r := (&testClient{id: link[1], cookie: cookie}).request(method, "/api/v1/client/"+link[1]+"/x", strings.NewReader(body))
		r.SetPathValue("id", link[1])
		r.SetPathValue("form", "wishes")
		w := httptest.NewRecorder()
		if handler(w, r); w.Code != 200 {
			t.Fatalf("client: %d %s", w.Code, w.Body)
		}
		for _, c := range w.Result().Cookies() {
			cookie = c.Value
		}
	}
	client("POST", fmt.Sprintf(`{"token":%q}`, link[2]), h.OpenClientLink)
	client("PUT", answers(1, 0, "", "HALF-WRITTEN"), h.SaveClientDraft)
	if w := tool("artifact_client_answers", `{}`); w.Code != 200 || strings.Contains(w.Body.String(), "HALF-WRITTEN") || !strings.Contains(w.Body.String(), `"answers":[]`) {
		t.Fatalf("before sending: %d %s", w.Code, w.Body)
	}
	client("POST", answers(1, 1, "a", "Natural"), h.SendClientForm)
	client("POST", `{"key":"0000000000000000","body":"Hello"}`, h.SendClientMessage)
	w := tool("artifact_client_answers", `{}`)
	var got clientAgentAnswersResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || len(got.Answers) != 1 || string(got.Answers[0].Sent.Values) != `{"style":"Natural"}` || len(got.Messages) != 1 || got.Notice == "" {
		t.Fatalf("after sending: %d %s", w.Code, w.Body)
	}
	var recorded int
	if err := f.rig.db.QueryRow(`SELECT count(*) FROM audit_logs WHERE action=?`, auditActionClientAnswersRead).Scan(&recorded); err != nil || recorded != 2 {
		t.Errorf("%d reads of the agent recorded, %v", recorded, err)
	}
	mustExec(t, f.rig.db, `UPDATE pages SET owner_user_id=NULL,owner_crew_id=? WHERE slug='garden'`, f.a.CrewID)
	if w := tool("artifact_client_answers", `{}`); w.Code == 200 {
		t.Errorf("read after the person lost the App: %s", w.Body)
	}
}

// The sample page of one garden, as its client sees it: the real blocks, their
// data and their files.
func TestClientOpensTheGardenTemplate(t *testing.T) {
	m := newClientMatrix(t)
	m.must("wsowner", "POST", templateURL, `{"slug":"garden","name":"Novák","template":"garden","language":"cs","time_zone":"Europe/Prague"}`, 201)
	const app = "/api/v1/pages/garden/artifact"
	m.must("wsowner", "POST", app+"/share", `{"base_version":1,"version":1}`, 200)
	var page string
	if err := m.f.db.QueryRow(`SELECT id FROM pages WHERE slug='garden'`).Scan(&page); err != nil {
		t.Fatal(err)
	}
	mustExec(t, m.f.db, `UPDATE pages SET private_audience=0 WHERE id=?`, page)
	mustExec(t, m.f.db, `UPDATE artifact_data_documents SET value_json=json_set(value_json,'$.show_author',json('true')) WHERE page_id=? AND collection='diary'`, page)
	var release clientReleaseResponse
	if json.Unmarshal(m.must("wsowner", "GET", app+"/client-release", "", 200).Body.Bytes(), &release) != nil {
		t.Fatal("no release")
	}
	offer := release.Shared
	if len(offer.Forms) != 1 || offer.Forms[0] != (clientFormName{"wishes", "Než objednáme rostliny"}) || len(offer.Collections) != 2 || len(offer.Files) != 9 {
		t.Fatalf("offer: %+v", offer)
	}
	approve := map[string]any{"base_release": 0, "version": 1, "collections": offer.Collections, "forms": []string{"wishes"}}
	files := []string{}
	for _, file := range offer.Files {
		files = append(files, file.Path)
	}
	approve["files"] = files
	raw, _ := json.Marshal(approve)
	delete(approve, "base_release")
	choice, _ := json.Marshal(approve)
	const traces = `SELECT (SELECT count(*) FROM artifact_client_releases)+(SELECT count(*) FROM artifact_client_recipients)+(SELECT count(*) FROM artifact_client_sessions)+(SELECT count(*) FROM audit_logs WHERE action LIKE 'artifact.client%')`
	untouched := m.count(traces)
	var preview struct{ App, Data json.RawMessage }
	if json.Unmarshal(m.must("wsowner", "POST", app+"/client-preview", string(choice), 200).Body.Bytes(), &preview) != nil {
		t.Fatal("no preview")
	}
	if n := m.count(traces); n != untouched {
		t.Errorf("the preview left %d rows", n-untouched)
	}
	m.must("wsowner", "PUT", app+"/client-release", string(raw), 200)
	c := m.linkIn(m.must("wsowner", "POST", app+"/client-links", `{"clients":[{"email":"jana@example.com","name":"Jana"}],"send_email":false}`, 201).Body.String()).signIn()

	var data clientDataResponse
	if rr := c.do("GET", "/data", ""); rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &data) != nil || len(data.Collections) != 2 {
		t.Fatalf("data: %d %s", rr.Code, rr.Body)
	}
	done := 0
	for _, collection := range data.Collections {
		for _, document := range collection.Documents {
			switch collection.Collection {
			case "diary":
				if document.Author == nil || *document.Author != (clientAuthor{"Tým", "member"}) || document.Value["sent_at"] == nil || document.Value["show_author"] != nil {
					t.Errorf("diary: %+v", document)
				}
			case "tasks":
				if slices.Equal(document.DoneIn, []string{"tasks-done"}) {
					done++
				} else if document.DoneIn != nil {
					t.Errorf("task: %+v", document)
				}
			}
		}
	}
	if done != 2 {
		t.Errorf("%d tasks are done, want 2", done)
	}

	appBody, dataBody := c.do("GET", "/app", "").Body.Bytes(), c.do("GET", "/data", "").Body.Bytes()
	var got, before clientAppResponse
	if json.Unmarshal(appBody, &got) != nil || json.Unmarshal(preview.App, &before) != nil {
		t.Fatal("no App")
	}
	if strings.TrimSpace(string(preview.Data)) != strings.TrimSpace(string(dataBody)) {
		t.Errorf("preview of the data:\n%s\nthe client:\n%s", preview.Data, dataBody)
	}
	// The same App but for who reads it, until when, and where the files are.
	compared := got
	compared.Viewer.Name, compared.ExpiresAt, compared.Attachments = before.Viewer.Name, before.ExpiresAt, slices.Clone(got.Attachments)
	for i := range compared.Attachments {
		file := &compared.Attachments[i]
		if file.URL != "/api/v1/client/"+c.id+"/files/"+file.SHA256 {
			t.Errorf("address for the client: %s", file.URL)
		}
		file.URL = before.Attachments[i].URL
		if rr := m.do("wsowner", "GET", file.URL, ""); rr.Code != 200 || !bytes.Equal(rr.Body.Bytes(), c.do("GET", "/files/"+file.SHA256, "").Body.Bytes()) {
			t.Errorf("%s in the preview: %d", file.Path, rr.Code)
		}
	}
	if !reflect.DeepEqual(before, compared) || before.Viewer != (clientViewer{"client", "Client", true}) {
		t.Errorf("preview of the App:\n%s\nthe client:\n%s", preview.App, appBody)
	}
	models := 0
	for _, file := range got.Attachments {
		rr := c.do("GET", "/files/"+file.SHA256, "")
		if rr.Code != 200 || rr.Header().Get("Content-Type") != file.MediaType || rr.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: %d %v", file.Path, rr.Code, rr.Header())
		}
		if file.Path == "models/garden.glb" {
			models++
			if file.MediaType != "model/gltf-binary" || !strings.HasPrefix(rr.Header().Get("Content-Disposition"), "attachment") {
				t.Errorf("model: %v", rr.Header())
			}
		}
	}
	if models != 1 {
		t.Error("the model is not there")
	}
	saved := formReplyOf(t, c.do("POST", "/forms/wishes", `{"release":1,"revision":0,"key":"0000000000000000","values":{"colours":"Bílá a modrá","time":"1 až 3 hodiny týdně","children":true}}`))
	if saved.Sent == nil || !strings.Contains(string(saved.Sent.Questions), "Které barvy máte rádi") {
		t.Errorf("answers: %+v", saved)
	}
}

func TestClientMailSpeaksTheLanguageOfTheApp(t *testing.T) {
	m := newClientMatrix(t)
	m.f.r.pages.clock = fixedClientClock{time.Date(2027, 1, 5, 12, 0, 0, 0, time.UTC)}
	mustExec(t, m.f.db, `UPDATE workspaces SET name='Zahrady Jezero' WHERE id=?`, rbacWS)
	m.must("author", "POST", clientsPath, `{"clients":[{"email":"en@example.com"}],"expires_in_days":30}`, 201)
	english := m.mail.sent[0]
	if english.Subject != "Zahrady Jezero shared “Garden” with you" || !strings.Contains(english.Text, "works until 4 February 2027") || !strings.Contains(english.HTML, `<html lang="en">`) {
		t.Errorf("English: %s\n%s", english.Subject, english.Text)
	}
	czech := strings.Replace(clientApp(m.latest(), "Styl"), `\"title\":\"Garden\"`, `\"title\":\"Zahrada\",\"lang\":\"cs\"`, 1)
	m.must("author", "POST", "/api/v1/pages/matrix/artifact/versions", czech, 200)
	m.shared = m.latest()
	m.must("author", "POST", "/api/v1/pages/matrix/artifact/share", fmt.Sprintf(`{"base_version":%d,"version":%d}`, m.shared, m.shared), 200)
	m.approve(1)
	m.must("author", "POST", clientsPath, `{"clients":[{"email":"cs@example.com"}],"expires_in_days":30,"code":"zahrada"}`, 201)
	c := m.invite("jana@example.com", "")
	c.want(c.do("POST", "/open", `{"token":"x"}`), 404, "client_link_unavailable")
	ask := c.request("POST", "/api/v1/client/links", strings.NewReader(`{"email":"cs@example.com"}`))
	c.want(c.send(ask), 202, "")
	if len(m.mail.sent) != 3 {
		t.Fatalf("%d e-mails", len(m.mail.sent))
	}
	for _, mail := range m.mail.sent[1:] {
		if mail.Subject != "Zahrady Jezero s vámi sdílí „Zahrada“" || !strings.Contains(mail.Text, "platí do 4. února 2027") || !strings.Contains(mail.Text, "přístupový kód") || !strings.Contains(mail.HTML, `<html lang="cs">`) {
			t.Errorf("Czech: %s\n%s", mail.Subject, mail.Text)
		}
		for _, word := range []string{"shared", "account", "Open", "Anyone", "February"} {
			if strings.Contains(mail.Subject+mail.Text, word) || strings.Contains(mail.HTML, ">"+word) {
				t.Errorf("an English word in a Czech e-mail: %s", word)
			}
		}
	}
	mustExec(t, m.f.db, `UPDATE users SET full_name='' WHERE id='editor'`)
	m.must("editor", "POST", clientsPath+"/"+c.id+"/messages", `{"key":"0000000000000000","body":"Hi"}`, 200)
	c.signIn()
	if rr := c.do("GET", "/messages", ""); !strings.Contains(rr.Body.String(), `"author_name":"Tým"`) {
		t.Errorf("messages: %s", rr.Body)
	}
}

type fixedClientClock struct{ at time.Time }

func (c fixedClientClock) Now() time.Time { return c.at }

func TestClientMessageReachesTheOwnersInbox(t *testing.T) {
	m := newClientMatrix(t)
	jana, petr := m.invite("jana@example.com", "").signIn(), m.invite("petr@example.com", "").signIn()
	const notices = `SELECT count(*) FROM inbox_items WHERE target_user_id='author' AND source_id LIKE 'client-message:%'`
	write := func(c *testClient, key string) {
		t.Helper()
		c.want(c.do("POST", "/messages", fmt.Sprintf(`{"key":%q,"body":"WROTE"}`, strings.Repeat(key, 16))), 200, "")
	}
	write(jana, "a")
	write(jana, "b")
	write(petr, "a")
	if n := m.count(notices); n != 2 || m.count(`SELECT count(*) FROM inbox_items WHERE source_id LIKE 'client-message:%'`) != 2 {
		t.Errorf("%d notices for two clients", n)
	}
	mustExec(t, m.f.db, `UPDATE inbox_items SET state='read'`)
	write(jana, "b")
	if n := m.count(notices + ` AND state='unread'`); n != 0 {
		t.Error("a repeated message made the notice unread again")
	}
	m.must("editor", "POST", clientsPath+"/"+jana.id+"/messages", `{"key":"0000000000000000","body":"Hi"}`, 200)
	if n := m.count(notices + ` AND state='unread'`); n != 0 {
		t.Error("a message of the team is news to the team")
	}
	write(jana, "c")
	if n := m.count(notices + ` AND state='unread'`); n != 1 {
		t.Error("a new message is not in the Inbox")
	}
	formReplyOf(t, jana.do("POST", "/forms/wishes", answers(1, 0, "a", "WROTE")))
	var dump string
	if err := m.f.db.QueryRow(`SELECT title||COALESCE(body_md,'')||COALESCE(payload_json,'') FROM inbox_items WHERE source_id LIKE ?`, "client-message:"+jana.id+"%").Scan(&dump); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dump, "Jana sent a message in Matrix") || !strings.Contains(dump, `\u0026clients=1"`) && !strings.Contains(dump, `&clients=1"`) || strings.Contains(dump, "WROTE") || strings.Contains(dump, "@example.com") {
		t.Errorf("notice: %s", dump)
	}
	m.must("author", "DELETE", clientsPath+"/"+jana.id+"/data", "", 200)
	if n := m.count(`SELECT count(*) FROM inbox_items WHERE source_id LIKE '%`+"'||?||'"+`%'`, jana.id); n != 0 || m.count(notices) != 1 {
		t.Error("a notice about an erased client stayed")
	}
}

func TestStrangerDoesNotUseUpTheTriesOfAClient(t *testing.T) {
	m := newClientMatrix(t)
	c := m.invite("jana@example.com", "")
	from := func(host int, req *http.Request) *httptest.ResponseRecorder {
		req.RemoteAddr = fmt.Sprintf("203.0.113.%d:1000", host)
		return c.send(req)
	}
	for i := range 60 {
		wrong := c.request("POST", "/api/v1/client/"+c.id+"/open", strings.NewReader(`{"token":"wrong"}`))
		c.want(from(i, wrong), 404, "client_link_unavailable")
	}
	c.want(c.open(""), 200, "")
	// The address of the network has its own limit.
	limited := false
	for range 60 {
		wrong := c.request("POST", "/api/v1/client/"+c.id+"/open", strings.NewReader(`{"token":"wrong"}`))
		limited = limited || from(200, wrong).Code == 429
	}
	if !limited {
		t.Error("tokens can be tried without end from one address")
	}

	// Asking with a made-up ID sends nothing and costs the client nothing.
	ask := func(host int, id string) {
		t.Helper()
		c.want(from(host, c.request("POST", "/api/v1/client/links", strings.NewReader(fmt.Sprintf(`{"id":%q,"email":"jana@example.com"}`, id)))), 202, "")
	}
	for i := range 20 {
		ask(100+i, "made-up")
	}
	if len(m.mail.sent) != 0 {
		t.Fatalf("%d e-mails for a made-up ID", len(m.mail.sent))
	}
	ask(1, c.id)
	if len(m.mail.sent) != 1 {
		t.Error("the client got no new link")
	}
	for i := range 20 {
		ask(130+i, c.id)
	}
	if n := len(m.mail.sent); n > 5 {
		t.Errorf("%d e-mails to one client", n)
	}
}

func TestArchivedAppIsClosedToClientsUntilItIsRestored(t *testing.T) {
	m := newClientMatrix(t)
	c := m.invite("jana@example.com", "").signIn()
	gone := m.invite("petr@example.com", "")
	m.must("author", "DELETE", clientsPath+"/"+gone.id, "", 200)
	review := func(op string) pageArchiveWire {
		t.Helper()
		version := m.count(`SELECT pages_version FROM pages WHERE id=?`, m.page)
		var preview pageArchiveWire
		if json.Unmarshal(m.must("author", "POST", "/api/v1/pages/matrix/"+op, fmt.Sprintf(`{"dry_run":true,"pages_version":%d}`, version), 200).Body.Bytes(), &preview) != nil {
			t.Fatal("no preview")
		}
		m.must("author", "POST", "/api/v1/pages/matrix/"+op, fmt.Sprintf(`{"confirm":true,"pages_version":%d,"review_token":%q}`, version, preview.ReviewToken), 200)
		return preview
	}
	if got := review("archive").Impact; got.ClientLinks != 1 || !got.AccessChanged {
		t.Errorf("archive: %+v", got)
	}
	for _, path := range []string{"/app", "/data", "/forms/wishes", "/messages"} {
		c.want(c.do("GET", path, ""), 404, "client_link_unavailable")
	}
	c.want(c.do("POST", "/forms/wishes", answers(1, 0, "a", "x")), 404, "client_link_unavailable")
	c.want(c.open(""), 404, "client_link_unavailable")
	if list := m.must("author", "GET", clientsPath, "", 200).Body.String(); !strings.Contains(list, `"state":"paused"`) {
		t.Errorf("list: %s", list)
	}
	c.want(m.do("author", "POST", clientsPath+"/"+c.id+"/renew", `{}`), 409, "client_app_archived")
	// The archive's deletion says how many links it would end, and its preview ends none.
	var gonePreview pageDeletePreviewWire
	if json.Unmarshal(m.must("author", "POST", "/api/v1/pages/matrix/archive/delete", `{"dry_run":true}`, 200).Body.Bytes(), &gonePreview) != nil || gonePreview.ClientLinks != 1 {
		t.Errorf("deletion preview: %+v", gonePreview)
	}
	if got := review("unarchive").Impact; got.ClientLinks != 1 {
		t.Errorf("unarchive: %+v", got)
	}
	c.want(c.do("GET", "/app", ""), 200, "")
}

func TestRevokedClientGetsNoLinkWithoutAWordAboutTheCode(t *testing.T) {
	m := newClientMatrix(t)
	c := m.invite("jana@example.com", `,"code":"garden-7"`)
	renew := func(body string) *httptest.ResponseRecorder {
		return m.do("author", "POST", clientsPath+"/"+c.id+"/renew", body)
	}
	// A link in use keeps its code.
	next := m.linkIn(m.must("author", "POST", clientsPath+"/"+c.id+"/renew", `{"send_email":false}`, 200).Body.String())
	next.want(next.open(""), 401, "client_code_required")
	m.must("author", "DELETE", clientsPath+"/"+c.id, "", 200)
	c.want(renew(`{"send_email":false}`), 409, "client_code_choice")
	if m.count(`SELECT count(*) FROM artifact_client_recipients WHERE revoked_at IS NOT NULL AND token_hash IS NULL`) != 1 {
		t.Error("the refused request brought the link back")
	}
	next = m.linkIn(renew(`{"send_email":false,"code":"garden-8"}`).Body.String())
	next.want(next.open(""), 401, "client_code_required")
	next.want(next.open("garden-8"), 200, "")
	m.must("author", "DELETE", clientsPath+"/"+c.id, "", 200)
	m.linkIn(renew(`{"send_email":false,"code":""}`).Body.String()).signIn()
}

func TestAddressOfAClientIsForTheOwner(t *testing.T) {
	m := newClientMatrix(t)
	named := m.invite("jana@example.com", "").signIn()
	bare := m.linkIn(m.must("author", "POST", clientsPath, `{"clients":[{"email":"petr@example.com"}],"send_email":false}`, 201).Body.String()).signIn()
	for _, c := range []*testClient{named, bare} {
		formReplyOf(t, c.do("POST", "/forms/wishes", answers(1, 0, "a", "x")))
		c.want(c.do("POST", "/messages", `{"key":"0000000000000000","body":"x"}`), 200, "")
	}
	paths := []string{clientsPath, "/api/v1/pages/matrix/artifact/answers", clientsPath + "/" + named.id + "/messages", clientsPath + "/" + bare.id + "/messages"}
	for _, user := range []string{"editor", "wsadmin"} {
		for _, path := range paths {
			if text := m.must(user, "GET", path, "", 200).Body.String(); strings.Contains(text, "@example.com") || !strings.Contains(text, "Jana") && !strings.Contains(text, `"Client"`) {
				t.Errorf("%s reads %s: %s", user, path, text)
			}
		}
	}
	list := m.must("editor", "GET", clientsPath, "", 200).Body.String()
	if !strings.Contains(list, `"name":"Jana"`) || !strings.Contains(list, `"name":"Client"`) || !strings.Contains(list, `"state":"active"`) {
		t.Errorf("an editor: %s", list)
	}
	if list = m.must("author", "GET", clientsPath, "", 200).Body.String(); !strings.Contains(list, `"email":"jana@example.com"`) {
		t.Errorf("the owner: %s", list)
	}
	if text := m.must("wsadmin", "DELETE", clientsPath+"/"+bare.id, "", 200).Body.String(); strings.Contains(text, "@example.com") {
		t.Errorf("an administrator who revokes: %s", text)
	}
}

func TestRepeatedSendIsFoundWhateverChangedSince(t *testing.T) {
	m := newClientMatrix(t)
	c := m.invite("jana@example.com", "").signIn()
	// The server trims the text; the key is of what the client sent.
	first := answers(1, 0, "a", " spaces ")
	formReplyOf(t, c.do("POST", "/forms/wishes", first))
	repeated := func(when string) {
		t.Helper()
		if got := formReplyOf(t, c.do("POST", "/forms/wishes", first)); !got.Repeated || got.Sent == nil || string(got.Sent.Values) != `{"style":"spaces"}` {
			t.Errorf("%s: %+v", when, got)
		}
	}
	repeated("at once")
	m.shareApp("Changed")
	m.must("author", "PUT", releasePath, fmt.Sprintf(`{"base_release":1,"version":%d,"collections":{},"forms":["team"],"files":[]}`, m.shared), 200)
	repeated("after a new release without the form")
	m.must("author", "PATCH", clientsPath+"/"+c.id, `{"answers_closed":true}`, 200)
	repeated("after the answers were closed")
	c.want(c.do("POST", "/forms/wishes", answers(1, 1, "b", "new")), 409, "client_release_changed")
	c.want(c.do("POST", "/forms/team", `{"release":2,"revision":0,"key":"bbbbbbbbbbbbbbbb","values":{"x":"a"}}`), 409, "client_answers_closed")
	if n := m.count(`SELECT count(*) FROM audit_logs WHERE action=?`, auditActionClientAnswersSent); n != 1 {
		t.Errorf("sent %d times", n)
	}

	// The same for a member.
	const own = "/api/v1/pages/matrix/artifact/answers/wishes"
	body := fmt.Sprintf(`{"version":%d,"revision":0,"key":"cccccccccccccccc","values":{"style":" own "}}`, m.shared)
	m.must("editor", "POST", own, body, 200)
	m.shareApp("Again")
	m.shareApp("And again")
	if got := formReplyOf(t, m.do("editor", "POST", own, body)); !got.Repeated {
		t.Errorf("a member: %+v", got)
	}
}

func TestAuditKeepsTheNetworkBehindAProxy(t *testing.T) {
	m := newClientMatrix(t)
	t.Setenv("CREWSHIP_TRUSTED_PROXIES", "")
	c := m.invite("jana@example.com", "")
	req := c.request("POST", "/api/v1/client/"+c.id+"/open", strings.NewReader(fmt.Sprintf(`{"token":%q}`, c.token)))
	req.RemoteAddr = "127.0.0.1:4000"
	req.Header.Set("X-Forwarded-For", "198.51.100.77")
	want := networkHint(clientIP(req))
	c.want(c.send(req), 200, "")
	if want != "198.51.100.0/24" {
		t.Fatalf("the proxy is not trusted here: %s", want)
	}
	if n := m.count(`SELECT count(*) FROM audit_logs WHERE action=? AND metadata LIKE '%198.51.100.0/24%' AND metadata NOT LIKE '%198.51.100.77%'`, auditActionClientOpened); n != 1 {
		t.Error("the audit log holds another network or the whole address")
	}
}

func TestTeamCanAnswerAClientWhoWroteTooMuch(t *testing.T) {
	m := newClientMatrix(t)
	c := m.invite("jana@example.com", "").signIn()
	mustExec(t, m.f.db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?) INSERT INTO artifact_client_messages(id,workspace_id,page_id,recipient_id,author_kind,body,created_at) SELECT 'full-'||i,?,?,?,'client','x','2026-12-22T00:00:00Z' FROM n`, clientOwnMessages, rbacWS, m.page, c.id)
	c.want(c.do("POST", "/messages", `{"key":"0000000000000000","body":"one more"}`), 409, "client_messages_full")
	m.must("editor", "POST", clientsPath+"/"+c.id+"/messages", `{"key":"0000000000000000","body":"Please call us"}`, 200)
	if rr := c.do("GET", "/messages", ""); !strings.Contains(rr.Body.String(), "Please call us") {
		t.Error("the client does not see the answer")
	}
}

func TestOnlyTheOwnerPreviewsTheClient(t *testing.T) {
	m := newClientMatrix(t)
	const path = "/api/v1/pages/matrix/artifact/client-preview"
	choice := fmt.Sprintf(`{"version":%d,"collections":{"sales":["amount"]},"forms":["wishes"],"files":[]}`, m.shared)
	for _, user := range []string{"wsowner", "wsadmin", "editor", "reader"} {
		if rr := m.do(user, "POST", path, choice); rr.Code != 403 && rr.Code != 404 {
			t.Errorf("%s: %d %s", user, rr.Code, rr.Body)
		}
	}
	var out clientPreviewResponse
	if json.Unmarshal(m.must("author", "POST", path, choice, 200).Body.Bytes(), &out) != nil || out.App.Release != 2 || !slices.Equal(out.App.Forms, []string{"wishes"}) || len(out.Data.Collections) != 1 {
		t.Errorf("preview: %+v", out)
	}
	// The owner is told what this choice keeps from clients.
	seen := func(choice, want string) {
		t.Helper()
		var out struct {
			NotSeen json.RawMessage `json:"not_seen"`
		}
		_ = json.Unmarshal(m.must("author", "POST", path, choice, 200).Body.Bytes(), &out)
		if string(out.NotSeen) != want {
			t.Errorf("not seen: %s\nwant %s", out.NotSeen, want)
		}
	}
	const team = `{"title":"For the team","type":"form","screen":"Home","reason":"form_not_approved"}`
	seen(choice, `{"blocks":[`+team+`],"files":["plan.pdf"]}`)
	seen(fmt.Sprintf(`{"version":%d,"collections":{},"forms":["wishes","team"],"files":["plan.pdf"]}`, m.shared), `{"blocks":[{"title":"Work","type":"table","screen":"Home","reason":"no_approved_field"}],"files":[]}`)
	for _, wrong := range []string{
		strings.Replace(choice, `"amount"`, `"note2"`, 1), strings.Replace(choice, `"wishes"`, `"nothing"`, 1), strings.Replace(choice, `"files":[]`, `"files":["x"]`, 1), `{"version":0,"collections":{},"forms":[],"files":[]}`,
	} {
		m.must("author", "POST", path, wrong, 400)
	}
	m.must("author", "POST", path, `{"version":999,"collections":{},"forms":[],"files":[]}`, 404)
	// A version that nobody but the owner has seen yet.
	m.must("author", "POST", "/api/v1/pages/matrix/artifact/versions", clientApp(m.latest(), "Draft"), 200)
	for forms, there := range map[string]bool{`"wishes"`: true, "": false} {
		text := m.must("author", "POST", path, fmt.Sprintf(`{"version":%d,"collections":{},"forms":[%s],"files":[]}`, m.latest(), forms), 200).Body.String()
		if strings.Contains(text, "Draft") != there || !strings.Contains(text, "Plan") {
			t.Errorf("draft with the forms [%s]: %s", forms, text)
		}
	}

	sha := ""
	if err := m.f.db.QueryRow(`SELECT sha256 FROM artifact_version_files WHERE page_id=? ORDER BY version DESC LIMIT 1`, m.page).Scan(&sha); err != nil {
		t.Fatal(err)
	}
	file := fmt.Sprintf("%s/files/%s?version=%d", path, sha, m.latest())
	m.must("author", "GET", file, "", 200)
	for _, user := range []string{"wsowner", "wsadmin", "editor", "reader"} {
		if rr := m.do(user, "GET", file, ""); rr.Code != 403 && rr.Code != 404 {
			t.Errorf("%s reads the file: %d", user, rr.Code)
		}
	}
	m.must("author", "GET", path+"/files/"+sha, "", 400)
	m.must("author", "GET", strings.Replace(file, sha, strings.Repeat("0", 64), 1), "", 404)
}

func TestTappingTheLinkAgainIsTheSameDevice(t *testing.T) {
	m := newClientMatrix(t)
	jana, petr := m.invite("jana@example.com", "").signIn(), m.invite("petr@example.com", "").signIn()
	devices := func(c *testClient) int {
		return m.count(`SELECT count(*) FROM artifact_client_sessions WHERE recipient_id=?`, c.id)
	}
	phone := *jana
	phone.cookie = ""
	phone.signIn()
	old := jana.cookie
	for range 3 {
		jana.signIn()
	}
	if n := devices(jana); n != 2 {
		t.Errorf("%d devices, want 2", n)
	}
	if jana.cookie == old {
		t.Error("the sign-in is the old one")
	}
	jana.want(phone.do("GET", "/app", ""), 200, "")
	stale := *jana
	stale.cookie = old
	jana.want(stale.do("GET", "/app", ""), 404, "client_link_unavailable")
	// The cookie of another client neither ends nor tells anything.
	stranger := *petr
	stranger.cookie = jana.cookie
	if body := stranger.open("").Body.String(); strings.Contains(body, jana.id) {
		t.Errorf("open: %s", body)
	}
	if devices(jana) != 2 || devices(petr) != 2 {
		t.Errorf("devices: %d and %d", devices(jana), devices(petr))
	}
	jana.want(jana.do("GET", "/app", ""), 200, "")
	// A wrong token ends nothing.
	jana.want(jana.do("POST", "/open", `{"token":"wrong"}`), 404, "client_link_unavailable")
	jana.want(jana.do("GET", "/app", ""), 200, "")
}

// Clients read the name in the version approved for them. Another name of the
// App, and one in a version that is only shared, stay with the team.
func TestClientsReadTheApprovedNameOfTheApp(t *testing.T) {
	m := newPublicMatrix(t)
	m.f.r.pages.clock = fixedClientClock{time.Date(2027, 1, 5, 12, 0, 0, 0, time.UTC)}
	jana, anyone := m.invite("jana@example.com", "").signIn(), m.anyone()
	names := func(want string) {
		t.Helper()
		for who, c := range map[string]*testClient{"a client": jana, "anyone": anyone} {
			if app, raw := c.app(); app.Name != want || strings.Contains(raw, "Working") {
				t.Errorf("%s reads %s, want the name %q", who, raw, want)
			}
		}
		m.mail.sent = nil
		m.must("author", "POST", clientsPath, fmt.Sprintf(`{"clients":[{"email":"%d@example.com"}]}`, m.release()), 201)
		jana.want(ask2(jana, "jana@example.com"), 202, "")
		if len(m.mail.sent) != 2 {
			t.Fatalf("%d e-mails", len(m.mail.sent))
		}
		for _, mail := range m.mail.sent {
			if !strings.Contains(mail.Subject, want) || strings.Contains(mail.Subject+mail.Text+mail.HTML, "Working") {
				t.Errorf("mail: %s", mail.Subject)
			}
		}
	}
	mustExec(t, m.f.db, `UPDATE pages SET name='Working name' WHERE id=?`, m.page)
	names("Garden")
	m.shareTitled("Orchard")
	unapproved := jana.do("GET", "/app", "").Body.String()
	if strings.Contains(unapproved, "Orchard") {
		t.Errorf("a version that is not approved names the App: %s", unapproved)
	}
	if preview := m.must("author", "POST", previewPath, fmt.Sprintf(`{"version":%d,"collections":{"sales":["amount"]},"forms":[],"files":[]}`, m.shared), 200).Body.String(); !strings.Contains(preview, `"name":"Orchard"`) {
		t.Errorf("preview: %s", preview)
	}
	if rr := m.signedIn("author", fmt.Sprintf(`{"base_release":1,"version":%d,"collections":{"sales":["amount"]},"forms":["wishes"],"files":["plan.pdf"]}`, m.shared), m.f.r.pages.PutClientRelease); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body)
	}
	names("Orchard")
}
