package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/journal"
)

const journeyHost = "https://crew.example"

// journey is a server that listens, and the three who use it: the owner in a
// browser, the agent in its run, and clients on phones without an account.
type journey struct {
	t      *testing.T
	f      *artifactPrincipalFixture
	server *httptest.Server
	owner  *http.Client
	crew   string
	run    string
}

type journeyReply struct {
	code int
	body string
}

const journeyMaster, journeySecret = "synthetic-client-journey-master", "synthetic-client-journey-session-secret"

func newJourney(t *testing.T) *journey {
	t.Helper()
	t.Setenv("CREWSHIP_ARTIFACT_PROJECTS_ENABLED", "true")
	t.Setenv("CREWSHIP_ARTIFACT_DASHBOARD_DATA_ENABLED", "true")
	t.Setenv("CREWSHIP_PUBLIC_URL", journeyHost)
	f := artifactRefsFixture(t, true)
	db := f.rig.db
	mustExec(t, db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) SELECT 'clients-on',id,?,1 FROM feature_flags WHERE key='artifact_client_links'`, f.a.WorkspaceID)
	writer := journal.NewWriter(db, newTestLogger(), journal.WriterOptions{ChainKey: []byte(artifactRunChainKey), FlushSize: 1})
	t.Cleanup(func() { _ = writer.Close() })
	router, err := NewRouter(db, journeySecret, newTestLogger(), WithInternalToken(journeyMaster), WithJournal(writer))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(router.Shutdown)
	j := &journey{t: t, f: f, server: httptest.NewTLSServer(router), crew: internaltoken.DeriveCrewToken(journeyMaster, f.a.WorkspaceID, f.a.CrewID)}
	t.Cleanup(j.server.Close)

	session, err := sessions.NewDBStore(db).Create(t.Context(), f.a.HumanUserID, "test", "127.0.0.1", auth.RefreshTokenTTL)
	if err != nil {
		t.Fatal(err)
	}
	validator, err := auth.NewJWTValidator(journeySecret)
	if err != nil {
		t.Fatal(err)
	}
	access, err := validator.IssueAccessToken(f.a.HumanUserID, session.ID, "Owner", "owner@example.test")
	if err != nil {
		t.Fatal(err)
	}
	j.owner = j.browser()
	home, _ := url.Parse(journeyHost)
	j.owner.Jar.SetCookies(home, []*http.Cookie{{Name: "__Secure-authjs.session-token", Value: access, Path: "/", Secure: true}})
	return j
}

// browser keeps cookies of its own and reaches the server under its public name.
func (j *journey) browser() *http.Client {
	jar, err := cookiejar.New(nil)
	if err != nil {
		j.t.Fatal(err)
	}
	transport := j.server.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = "example.com" // the certificate of httptest
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, j.server.Listener.Addr().String())
	}
	j.t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Jar: jar, Transport: transport, Timeout: 30 * time.Second}
}

func (j *journey) call(who *http.Client, method, path, body string, header map[string]string) journeyReply {
	j.t.Helper()
	r, err := http.NewRequestWithContext(j.t.Context(), method, journeyHost+path, strings.NewReader(body))
	if err != nil {
		j.t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	for name, value := range header {
		r.Header.Set(name, value)
	}
	w, err := who.Do(r)
	if err != nil {
		j.t.Fatal(err)
	}
	defer w.Body.Close()
	raw, err := io.ReadAll(w.Body)
	if err != nil {
		j.t.Fatal(err)
	}
	return journeyReply{w.StatusCode, string(raw)}
}

func (j *journey) want(what string, got journeyReply, code int) string {
	j.t.Helper()
	if got.code != code {
		j.t.Fatalf("%s: %d, want %d: %s", what, got.code, code, got.body)
	}
	return got.body
}

// asOwner is a request of the owner signed in to the web.
func (j *journey) asOwner(what, method, slug, path, body string, code int) string {
	j.t.Helper()
	send := func(body string) journeyReply {
		return j.call(j.owner, method, "/api/v1/pages/"+slug+"/artifact/"+path, body, map[string]string{"Origin": journeyHost, "X-Workspace-ID": j.f.a.WorkspaceID})
	}
	if path == "share" {
		// The first share of a private page: read who gets in, then confirm that list.
		body = readArtifactShare(body, func(ask string) *httptest.ResponseRecorder {
			got, w := send(ask), httptest.NewRecorder()
			w.WriteHeader(got.code)
			_, _ = w.WriteString(got.body)
			return w
		})
	}
	return j.want(what, send(body), code)
}

// message starts the agent's run for one message of the owner.
func (j *journey) message(run, message string) {
	j.t.Helper()
	if code := artifactRefsStartRun(j.t, j.f, run, message); code != 201 {
		j.t.Fatalf("run %s: %d", run, code)
	}
	j.run = internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(journeyMaster, j.f.a.WorkspaceID, j.f.a.CrewID), j.f.a.WorkspaceID, j.f.a.AgentID, run)
}

// agent calls the tool of the agent in its run.
func (j *journey) agent(operation, slug, payload string, code int) string {
	j.t.Helper()
	return j.want(operation+" "+slug, j.call(&http.Client{Transport: j.owner.Transport}, "POST", "/api/v1/internal/pages/artifact-tool", fmt.Sprintf(`{"operation":%q,"slug":%q,"payload":%s}`, operation, slug, payload),
		map[string]string{"Authorization": "Bearer " + j.run, "X-Internal-Token": j.crew}), code)
}

// allow has the agent ask on a card in the chat, and the owner allow one page.
func (j *journey) allow(slug, collection string) {
	j.t.Helper()
	var asked struct {
		ID string `json:"request_id"`
	}
	if err := json.Unmarshal([]byte(j.agent(artifactContentRequest, "", `{}`, 200)), &asked); err != nil || asked.ID == "" {
		j.t.Fatalf("no card: %v", err)
	}
	var page string
	if err := j.f.rig.db.QueryRow(`SELECT id FROM pages WHERE slug=?`, slug).Scan(&page); err != nil {
		j.t.Fatal(err)
	}
	j.want("allow on the card", j.call(j.owner, "POST", "/api/v1/agents/"+j.f.a.AgentID+"/chats/"+j.f.a.ChatID+"/content-requests/"+asked.ID,
		fmt.Sprintf(`{"decision":"allow","page_id":%q,"collections":[%q]}`, page, collection), map[string]string{"Origin": journeyHost, "X-Workspace-ID": j.f.a.WorkspaceID}), 200)
}

// phone is a client without an account, who has only a link.
type phone struct {
	j         *journey
	browser   *http.Client
	id, token string
}

func (p *phone) call(method, id, path, body string) journeyReply {
	p.j.t.Helper()
	return p.j.call(p.browser, method, "/api/v1/client/"+id+path, body, map[string]string{"Origin": journeyHost, "X-Crewship-Client": "1"})
}

func (p *phone) do(what, method, path, body string) string {
	p.j.t.Helper()
	return p.j.want(what, p.call(method, p.id, path, body), 200)
}

// unavailable tries everything a client can do on the link id.
func (p *phone) unavailable(when, id string) {
	p.j.t.Helper()
	for _, try := range [][3]string{{"GET", "/app"}, {"GET", "/data"}, {"GET", "/forms/wishes"}, {"GET", "/messages"},
		{"PUT", "/forms/wishes", answers(1, 1, "", "TOO-LATE")}, {"POST", "/forms/wishes", answers(1, 1, "z", "TOO-LATE")},
		{"POST", "/messages", `{"key":"zzzzzzzzzzzzzzzz","body":"TOO-LATE"}`}} {
		if got := p.call(try[0], id, try[1], try[2]); got.code != 404 || !strings.Contains(got.body, `"client_link_unavailable"`) {
			p.j.t.Errorf("%s: %s %s: %d %s", when, try[0], try[1], got.code, got.body)
		}
	}
}

func (j *journey) invite(slug, email string) *phone {
	j.t.Helper()
	body := j.asOwner("invite", "POST", slug, "client-links", fmt.Sprintf(`{"clients":[{"email":%q,"name":"Client"}],"send_email":false}`, email), 201)
	link := clientLinkPattern.FindStringSubmatch(body)
	if link == nil {
		j.t.Fatalf("no link in %s", body)
	}
	p := &phone{j, j.browser(), link[1], link[2]}
	p.do("open the link", "POST", "/open", fmt.Sprintf(`{"token":%q}`, p.token))
	return p
}

func journeyApp(base int, name, note string) string {
	app := fmt.Sprintf(`{"schema_version":1,"title":%q,"screens":[{"id":"home","title":"Home","blocks":[
		{"id":"intro","type":"text","content":[{"paragraph":%q}]},
		{"id":"diary","type":"cards","title":"Progress","source":{"collection":"diary","sort":"-date"},"fields":{"title":"title","subtitle":"date"}},
		{"id":"wishes","type":"form","title":"Your wishes","answers":true,"fields":[{"name":"style","label":"Style","kind":"text","required":true}]}]}]}`, name, note)
	raw, _ := json.Marshal(map[string]any{"base_version": base, "entrypoint": "app.json", "files": []map[string]string{
		{"path": "app.json", "media_type": "application/json", "content": app},
		{"path": "dashboard.json", "media_type": "application/json", "content": `{"schema_version":1,"collections":["diary"]}`}}})
	return string(raw)
}

// The whole way of one job: the agent makes its page, the client answers on a
// phone without an account, the agent reads that and adds to the page, the
// client sees what the owner approved, and nothing once the link is revoked.
// Another job is made beside it and stays apart the whole time.
func TestClientJourneyFromTheAgentsPageToARevokedLink(t *testing.T) {
	j := newJourney(t)
	const choice = `"collections":{"diary":["title","date"]},"forms":["wishes"],"files":[]}`

	// 1. The agent makes a page for each job. The owner shares and approves it.
	j.message("journey-run-1", "principal-message")
	for _, job := range []string{"novak", "svoboda"} {
		j.agent("artifact_create", job, fmt.Sprintf(`{"name":%q,`, job)+strings.TrimPrefix(journeyApp(0, "Garden "+job, "WELCOME-"+job), "{"), 201)
		j.asOwner("no link before the approval", "POST", job, "client-links", `{"clients":[{"email":"early@example.com"}],"send_email":false}`, 409)
		j.asOwner("share", "POST", job, "share", `{"base_version":1,"version":1}`, 200)
		j.asOwner("approve", "PUT", job, "client-release", `{"base_release":0,"version":1,`+choice, 200)
	}

	// 2. The client opens the link and answers. An unfinished answer is theirs.
	jana, petr := j.invite("novak", "jana@example.com"), j.invite("svoboda", "petr@example.com")
	if app := jana.do("the App", "GET", "/app", ""); !strings.Contains(app, "WELCOME-novak") || strings.Contains(app, "svoboda") {
		t.Errorf("the client's App: %s", app)
	}
	jana.do("a draft", "PUT", "/forms/wishes", answers(1, 0, "", "HALF-WRITTEN"))
	j.message("journey-run-2", "principal-next-message")
	if got := j.agent("artifact_client_answers", "novak", `{}`, 200); strings.Contains(got, "HALF-WRITTEN") {
		t.Errorf("the agent reads a draft: %s", got)
	}
	jana.do("send", "POST", "/forms/wishes", answers(1, 1, "a", "NATURAL-GARDEN"))
	petr.do("send", "POST", "/forms/wishes", answers(1, 0, "b", "FORMAL-GARDEN"))
	if got := j.asOwner("the owner reads the answers", "GET", "novak", "answers", "", 200); !strings.Contains(got, "NATURAL-GARDEN") || strings.Contains(got, "FORMAL-GARDEN") {
		t.Errorf("answers for the owner: %s", got)
	}

	// 3. The agent reads the answers of this job and adds to the page. Nothing
	// of it reaches the client before the owner approves it.
	if got := j.agent("artifact_client_answers", "novak", `{}`, 200); !strings.Contains(got, "NATURAL-GARDEN") || strings.Contains(got, "FORMAL-GARDEN") {
		t.Fatalf("answers for the agent: %s", got)
	}
	const entry = `{"collection":"diary","date":"2026-12-23","values":{"title":"PLANTS-CHOSEN"},"version":0}`
	j.agent(artifactEntryAdd, "novak", entry, 403)
	j.allow("novak", "diary")
	j.agent(artifactEntryAdd, "svoboda", entry, 403)
	j.agent(artifactEntryAdd, "novak", entry, 200)
	j.agent("artifact_publish", "novak", journeyApp(1, "Garden novak", "NATURAL-PLAN"), 200)
	sees := func(when, note string, entry bool) {
		t.Helper()
		if app := jana.do(when, "GET", "/app", ""); !strings.Contains(app, note) {
			t.Errorf("%s: the App does not say %s: %s", when, note, app)
		}
		if data := jana.do(when, "GET", "/data", ""); strings.Contains(data, "PLANTS-CHOSEN") != entry {
			t.Errorf("%s: the entry is there: %t: %s", when, !entry, data)
		}
	}
	sees("before the owner decides", "WELCOME-novak", false)

	// 4. The owner approves both, one after the other, and the client sees them.
	var waiting artifactProposalsResponse
	if err := json.Unmarshal([]byte(j.asOwner("what waits", "GET", "novak", "proposals?version=2", "", 200)), &waiting); err != nil || !waiting.CanDecide || len(waiting.Proposals) != 1 {
		t.Fatalf("what waits for the owner: %+v %v", waiting, err)
	}
	j.asOwner("show the entry", "POST", "novak", "proposals/"+waiting.Proposals[0].ID, `{"decision":"show"}`, 200)
	sees("the entry shown", "WELCOME-novak", true)
	j.asOwner("share the new version", "POST", "novak", "share", `{"base_version":2,"version":2}`, 200)
	sees("shared but not approved", "WELCOME-novak", true)
	j.asOwner("approve the new version", "PUT", "novak", "client-release", `{"base_release":1,"version":2,`+choice, 200)
	sees("approved", "NATURAL-PLAN", true)
	if form := jana.do("the answers after the change", "GET", "/forms/wishes", ""); !strings.Contains(form, "NATURAL-GARDEN") {
		t.Errorf("the client lost the answers: %s", form)
	}

	// 5. The other job is out of reach, with the sign-in and with the link.
	jana.unavailable("another job", petr.id)
	if got := (&phone{j, j.browser(), petr.id, ""}).call("POST", petr.id, "/open", fmt.Sprintf(`{"token":%q}`, jana.token)); got.code == 200 {
		t.Errorf("a link opened another job: %s", got.body)
	}
	if data := petr.do("the other client", "GET", "/data", "") + petr.do("the other client", "GET", "/app", ""); strings.Contains(data, "PLANTS-CHOSEN") || strings.Contains(data, "NATURAL") {
		t.Errorf("the other client sees this job: %s", data)
	}

	// 6. Revoked: the next request of an open page gets nothing, and saves nothing.
	written := func() (out string) {
		t.Helper()
		if err := j.f.rig.db.QueryRow(`SELECT (SELECT group_concat(COALESCE(sent_json,'')||COALESCE(draft_json,'')||revision) FROM artifact_client_answers)||(SELECT count(*) FROM artifact_client_messages)`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := written()
	j.asOwner("revoke", "DELETE", "novak", "client-links/"+jana.id, "", 200)
	jana.unavailable("revoked", jana.id)
	if got := (&phone{j, j.browser(), jana.id, ""}).call("POST", jana.id, "/open", fmt.Sprintf(`{"token":%q}`, jana.token)); got.code == 200 {
		t.Errorf("a revoked link opened: %s", got.body)
	}
	if after := written(); after != before {
		t.Errorf("saved after the end: %s, before %s", after, before)
	}
	petr.do("the other client goes on", "GET", "/app", "")
	if got := j.asOwner("the answers stay with the owner", "GET", "novak", "answers", "", 200); !strings.Contains(got, "NATURAL-GARDEN") {
		t.Errorf("the owner lost the answers: %s", got)
	}
}

// lossy is a connection that breaks: before the request gets to the server, or
// after the server did it and before the phone reads the reply.
type lossy struct {
	http.RoundTripper
	arrives bool
}

func (l lossy) RoundTrip(r *http.Request) (*http.Response, error) {
	if l.arrives {
		if w, err := l.RoundTripper.RoundTrip(r); err == nil {
			_, _ = io.Copy(io.Discard, w.Body)
			w.Body.Close()
		}
	}
	return nil, io.ErrUnexpectedEOF
}

// breaks sends one request over a connection that breaks.
func (p *phone) breaks(arrives bool, method, path, body string) {
	p.j.t.Helper()
	r, err := http.NewRequestWithContext(p.j.t.Context(), method, journeyHost+"/api/v1/client/"+p.id+path, strings.NewReader(body))
	if err != nil {
		p.j.t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", journeyHost)
	r.Header.Set("X-Crewship-Client", "1")
	w, err := (&http.Client{Jar: p.browser.Jar, Transport: lossy{p.browser.Transport, arrives}}).Do(r)
	if err == nil {
		w.Body.Close()
		p.j.t.Fatal("the connection did not break")
	}
}

// Two tabs, a lost connection, a day between and a new version of the page: an
// unfinished answer of the client is there after each of them.
func TestClientJourneyKeepsUnfinishedAnswers(t *testing.T) {
	j := newJourney(t)
	const style = `{\"name\":\"style\",\"label\":\"Style\",\"kind\":\"text\",\"required\":true}`
	const budget = `{\"name\":\"budget\",\"label\":\"Budget\",\"kind\":\"number\"}`
	j.message("journey-run-1", "principal-message")
	j.agent("artifact_create", "novak", `{"name":"Garden",`+strings.TrimPrefix(journeyApp(0, "Garden", "ONE"), "{"), 201)
	release := func(version int) {
		t.Helper()
		j.asOwner("share", "POST", "novak", "share", fmt.Sprintf(`{"base_version":%d,"version":%[1]d}`, version), 200)
		j.asOwner("approve", "PUT", "novak", "client-release", fmt.Sprintf(`{"base_release":%d,"version":%d,"collections":{"diary":["title","date"]},"forms":["wishes"],"files":[]}`, version-1, version), 200)
	}
	publish := func(version int, note, questions string) {
		t.Helper()
		app := journeyApp(version-1, "Garden", note)
		if strings.Count(app, style) != 1 {
			t.Fatalf("no question to change in %s", app)
		}
		j.agent("artifact_publish", "novak", strings.Replace(app, style, questions, 1), 200)
		release(version)
	}
	release(1)
	tab := j.invite("novak", "jana@example.com")
	saved := func(when string, who *phone, revision int64, draft string) {
		t.Helper()
		var form clientFormResponse
		if err := json.Unmarshal([]byte(who.do(when, "GET", "/forms/wishes", "")), &form); err != nil || form.Revision != revision || string(form.Draft) != draft {
			t.Errorf("%s: revision %d, draft %s, want %d %s: %v", when, form.Revision, form.Draft, revision, draft, err)
		}
	}
	refused := func(what string, got journeyReply, code string) {
		t.Helper()
		if got.code != 409 || !strings.Contains(got.body, `"`+code+`"`) {
			t.Errorf("%s: %d %s, want 409 %s", what, got.code, got.body, code)
		}
	}

	// Two tabs of one browser. Tapping the link again does not sign the first
	// one out, and neither writes over the other without knowing.
	second := &phone{j, tab.browser, tab.id, tab.token}
	second.do("the link again", "POST", "/open", fmt.Sprintf(`{"token":%q}`, tab.token))
	tab.do("the first tab saves", "PUT", "/forms/wishes", answers(1, 0, "", "first tab"))
	refused("the second tab saves", second.call("PUT", second.id, "/forms/wishes", answers(1, 0, "", "second tab")), "client_answers_changed")
	refused("the second tab sends", second.call("POST", second.id, "/forms/wishes", answers(1, 0, "a", "second tab")), "client_answers_changed")
	saved("two tabs", second, 1, `{"style":"first tab"}`)
	second.do("the client keeps the second", "PUT", "/forms/wishes", answers(1, 1, "", "second tab"))

	// The connection breaks before the server has it, and then before the reply.
	tab.breaks(false, "PUT", "/forms/wishes", answers(1, 2, "", "on the train"))
	saved("nothing arrived", tab, 2, `{"style":"second tab"}`)
	tab.breaks(true, "PUT", "/forms/wishes", answers(1, 2, "", "on the train"))
	saved("the reply was lost", tab, 3, `{"style":"on the train"}`)
	if again := tab.do("the same again", "PUT", "/forms/wishes", answers(1, 2, "", "on the train")); !strings.Contains(again, `"repeated":true`) {
		t.Errorf("saved twice: %s", again)
	}
	saved("the same again", tab, 3, `{"style":"on the train"}`)

	// The next day, in the browser and on another phone.
	for _, table := range []string{"artifact_client_sessions", "artifact_client_recipients"} {
		rows, err := j.f.rig.db.Exec(`UPDATE ` + table + ` SET created_at=strftime('%Y-%m-%dT%H:%M:%fZ',created_at,'-26 hours'),expires_at=strftime('%Y-%m-%dT%H:%M:%fZ',expires_at,'-26 hours')`)
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := rows.RowsAffected(); n == 0 {
			t.Fatalf("no rows in %s", table)
		}
	}
	saved("the next day", tab, 3, `{"style":"on the train"}`)
	other := &phone{j, j.browser(), tab.id, tab.token}
	other.do("on another phone", "POST", "/open", fmt.Sprintf(`{"token":%q}`, tab.token))
	saved("on another phone", other, 3, `{"style":"on the train"}`)

	// The owner approves a version with one more question while the client writes.
	publish(2, "TWO", style+","+budget)
	refused("saving to the old page", tab.call("PUT", tab.id, "/forms/wishes", answers(1, 3, "", "longer")), "client_release_changed")
	refused("sending from the old page", tab.call("POST", tab.id, "/forms/wishes", answers(1, 3, "b", "longer")), "client_release_changed")
	saved("a new version", tab, 3, `{"style":"on the train"}`)
	tab.do("saving to the new page", "PUT", "/forms/wishes", answers(2, 3, "", "longer"))

	// Without the question the text is still there, for the page to offer.
	publish(3, "THREE", budget)
	saved("the question is gone", tab, 4, `{"style":"longer"}`)
	tab.do("send what is asked now", "POST", "/forms/wishes", `{"release":3,"revision":4,"key":"cccccccccccccccc","values":{"budget":5}}`)
	if got := j.asOwner("the owner reads the answers", "GET", "novak", "answers", "", 200); strings.Contains(got, "longer") || !strings.Contains(got, `"budget":5`) {
		t.Errorf("answers for the owner: %s", got)
	}
}
