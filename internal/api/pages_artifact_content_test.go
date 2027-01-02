package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/journal"
)

const contentRigMaster = "synthetic-artifact-content-master"

// pageContentRig is a default installation: no workspace flag, no saved policy and
// no environment switch. The person owns the App "garden" with a diary.
type pageContentRig struct {
	*runScopeRig
	page string
	t    *testing.T
}

const diaryApp = `{"schema_version":1,"title":"Garden","screens":[{"id":"home","title":"Home","blocks":[{"id":"diary","type":"cards","source":{"collection":"diary","sort":"-date"},"fields":{"title":"title","subtitle":"date","text":"note"}}]}]}`

func diaryBody(slug string) string {
	return fmt.Sprintf(`{"slug":%q,"name":"Novak %s","entrypoint":"app.json","files":[{"path":"app.json","media_type":"application/json","content":%q},{"path":"dashboard.json","media_type":"application/json","content":"{\"schema_version\":1,\"collections\":[\"diary\",\"other\"]}"}]}`, slug, slug, diaryApp)
}

func newPageContentRig(t *testing.T) *pageContentRig {
	t.Helper()
	f := artifactRefsFixture(t, false)
	mustExec(t, f.rig.db, `DELETE FROM workspace_artifact_creation_crews`)
	mustExec(t, f.rig.db, `DELETE FROM workspace_artifact_creation_policy`)
	const master = contentRigMaster
	// One chain for the runs and for what people do in the App.
	writer := journal.NewWriter(f.rig.db, newTestLogger(), journal.WriterOptions{ChainKey: []byte(artifactRunChainKey), FlushSize: 1})
	t.Cleanup(func() { _ = writer.Close() })
	router, err := NewRouter(f.rig.db, "synthetic-artifact-content-secret", newTestLogger(), WithInternalToken(master), WithJournal(writer))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(router.Shutdown)
	g := &pageContentRig{t: t, runScopeRig: &runScopeRig{f: f, router: router, crewTok: internaltoken.DeriveCrewToken(master, f.a.WorkspaceID, f.a.CrewID), tokens: map[string]string{}}}
	router.pages.formSends = newPagePublicLimiter(func() int { return 3600 }, 1000)
	g.page = g.app(t, f.a.HumanUserID, "garden")
	g.run(t, "content-run-1", f.a.MessageID)
	return g
}

func (g *pageContentRig) app(t *testing.T, owner, slug string) string {
	t.Helper()
	if w := g.person(owner, "POST", "/api/v1/pages/artifacts", diaryBody(slug), true, g.router.pages.CreateArtifactProject); w.Code != 201 {
		t.Fatalf("create %s: %d %s", slug, w.Code, w.Body)
	}
	var id string
	if err := g.f.rig.db.QueryRow(`SELECT id FROM pages WHERE slug=?`, slug).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// run starts a run for one ordinary message, through the host's real admission.
func (g *pageContentRig) run(t *testing.T, run, message string) {
	t.Helper()
	g.f.a.RunID, g.f.a.MessageID = run, message
	if code := artifactRefsStartRun(t, g.f, run, message); code != 201 {
		t.Fatalf("run start: %d", code)
	}
	g.runToken = internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(contentRigMaster, g.f.a.WorkspaceID, g.f.a.CrewID), g.f.a.WorkspaceID, g.f.a.AgentID, run)
}

// person calls a handler signed in to the web, or with an API token.
func (g *pageContentRig) person(user, method, path, body string, session bool, handler http.HandlerFunc) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	for _, pattern := range []string{"/api/v1/pages/artifacts", "/api/v1/pages/{slug}/artifact/versions", "/api/v1/pages/{slug}/artifact/content-access", "/api/v1/pages/{slug}/artifact/files/{sha256}",
		"/api/v1/pages/{slug}/artifact/data/{collection}", "/api/v1/pages/{slug}/artifact/data/{collection}/{document}", "/api/v1/pages/{slug}/artifact/data/{collection}/{document}/photos/add", "/api/v1/pages/{slug}/artifact/data/{collection}/{document}/photos/{sha256}", "/api/v1/pages/{slug}/artifact/data/{collection}/{document}/photos/show",
		"/api/v1/pages/{slug}/artifact/proposals", "/api/v1/pages/{slug}/artifact/proposals/{proposal}", "/api/v1/pages/{slug}/artifact/proposals/{proposal}/photos/{sha256}",
		"/api/v1/agents/{agentId}/chats/{chatId}/content-requests/{requestId}"} {
		mux.HandleFunc(pattern, handler)
	}
	t := g.t
	r := pagesRequest(t, method, path, g.f.a.WorkspaceID, user, "", body)
	kind := AuthKindCLIToken
	if session {
		kind = AuthKindSession
		id := "session-" + user
		mustExec(t, g.f.rig.db, `INSERT OR IGNORE INTO user_sessions(id,user_id,expires_at) VALUES(?,?,'2099-01-01T00:00:00Z')`, id, user)
		r = r.WithContext(withUser(r.Context(), &AuthUser{ID: user, SessionID: id}))
	} else {
		if g.tokens[user] == "" {
			g.tokens[user] = mintTokenFor(t, g.f.rig.db, user, "content-token-"+user+"-000000000000")
		}
		r.Header.Set("Authorization", "Bearer "+g.tokens[user])
	}
	r = r.WithContext(context.WithValue(r.Context(), ctxAuthKind, kind))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

func (g *pageContentRig) card(id, body string, session bool) *httptest.ResponseRecorder {
	method := "GET"
	if body != "" {
		method = "POST"
	}
	return g.person(g.f.a.HumanUserID, method, "/api/v1/agents/"+g.f.a.AgentID+"/chats/"+g.f.a.ChatID+"/content-requests/"+id, body, session, g.router.pages.ArtifactContentRequest)
}

func (g *pageContentRig) access(user, method, body string, session bool) *httptest.ResponseRecorder {
	p, path := g.router.pages, "/api/v1/pages/garden/artifact/content-access"
	handler := map[string]http.HandlerFunc{"GET": p.GetArtifactContentAccess, "PUT": p.PutArtifactContentAccess, "DELETE": p.DeleteArtifactContentAccess}[method]
	if method == "DELETE" {
		path, body = path+"?agent_id="+g.f.a.AgentID, ""
	}
	return g.person(user, method, path, body, session, handler)
}

func (g *pageContentRig) allow(t *testing.T) {
	t.Helper()
	if w := g.access(g.f.a.HumanUserID, "PUT", `{"agent_id":"`+g.f.a.AgentID+`"}`, true); w.Code != 200 {
		t.Fatalf("allow: %d %s", w.Code, w.Body)
	}
}

func contentReply(t *testing.T, w *httptest.ResponseRecorder, code int) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != code {
		t.Fatalf("got %d, want %d: %s", w.Code, code, w.Body)
	}
	return out
}

func (g *pageContentRig) entry(t *testing.T, date, values string, version int, code int, want string) map[string]any {
	t.Helper()
	out := contentReply(t, g.tool(artifactEntryAdd, "garden", fmt.Sprintf(`{"collection":"diary","date":%q,"values":%s,"version":%d}`, date, values, version)), code)
	if out["state"] != want && out["code"] != want {
		t.Fatalf("got %v, want %s", out, want)
	}
	return out
}

func (g *pageContentRig) row(t *testing.T, date string) (value, by string) {
	t.Helper()
	if err := g.f.rig.db.QueryRow(`SELECT value_json,updated_by FROM artifact_data_documents WHERE page_id=? AND collection='diary' AND id=?`, g.page, date).Scan(&value, &by); err != nil {
		t.Fatal(err)
	}
	return
}

func (g *pageContentRig) count(t *testing.T, query string, args ...any) (n int) {
	t.Helper()
	if err := g.f.rig.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return
}

// fakeContentFollowup stands for the bridge. Delivering nothing, it is also a
// host that stopped between the permission and the agent's next turn.
type fakeContentFollowup struct {
	mu        sync.Mutex
	sent      []chatqueue.AskFollowup
	authority string
}

func (f *fakeContentFollowup) AskAnswered(context.Context, string, string, string, string, string, string, *auth.OriginalCredential, bool) error {
	return nil
}
func (f *fakeContentFollowup) ContentAuthority(context.Context, string, string, *auth.OriginalCredential) string {
	return f.authority
}
func (f *fakeContentFollowup) ContentAllowed(_ context.Context, followup chatqueue.AskFollowup) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, followup)
}

func (g *pageContentRig) allowBody(page string) string {
	return `{"decision":"allow","page_id":"` + page + `","collections":["diary"]}`
}

func (g *pageContentRig) ask(t *testing.T) string {
	t.Helper()
	id, _ := contentReply(t, g.tool(artifactContentRequest, "", `{}`), 200)["request_id"].(string)
	if id == "" {
		t.Fatal("nothing asked")
	}
	return id
}

// The whole way in a default installation: an ordinary message, the card, the
// person's click, and the entry in the turn that follows by itself.
func TestArtifactContentFromMessageToEntry(t *testing.T) {
	g := newPageContentRig(t)
	next := &fakeContentFollowup{authority: "receipt"}
	g.router.SetAskFollowup(next)

	if out := contentReply(t, g.tool(artifactContentTargets, "", `{}`), 200); len(out["apps"].([]any)) != 0 || !strings.Contains(out["next"].(string), "artifact_content_request") {
		t.Fatalf("targets before: %v", out)
	}
	g.entry(t, "2026-01-05", `{"title":"Planting"}`, 0, 403, "content_not_allowed")
	asked := contentReply(t, g.tool(artifactContentRequest, "", `{}`), 200)
	id, _ := asked["request_id"].(string)
	if id == "" || asked["end_turn"] != true {
		t.Fatalf("asked: %v", asked)
	}
	if again := contentReply(t, g.tool(artifactContentRequest, "", `{}`), 200); again["request_id"] != id {
		t.Fatalf("one run asked twice: %v", again)
	}
	g.entry(t, "2026-01-05", `{"title":"Planting"}`, 0, 403, "content_not_allowed") // asking is not being allowed

	view := contentReply(t, g.card(id, "", true), 200)
	if view["state"] != "pending" || view["title"] != "Let Agent add content to a page?" || fmt.Sprint(view["pages"]) != fmt.Sprintf("[map[collections:[map[collection:diary label:Home]] id:%s name:Novak garden]]", g.page) {
		t.Fatalf("card: %v", view)
	}
	allow := g.allowBody(g.page)
	if out := contentReply(t, g.card(id, allow, false), 403); out["code"] != "content_needs_session" {
		t.Fatalf("an API token pressed Allow: %v", out)
	}
	for range 2 { // a double click is one permission
		if out := contentReply(t, g.card(id, allow, true), 200); out["state"] != "allowed" || out["continues"] != true {
			t.Fatalf("allow: %v", out)
		}
	}
	contentReply(t, g.card(id, `{"decision":"decline"}`, true), 409)
	if want := (chatqueue.AskFollowup{EscalationID: id, ChatID: g.f.a.ChatID, UserID: g.f.a.HumanUserID, Content: "Let Agent add content to a page? — Allow: Novak garden", Authority: "receipt"}); len(next.sent) != 1 || next.sent[0] != want {
		t.Fatalf("the agent was not continued: %v", next.sent)
	}
	if n := g.count(t, `SELECT count(*) FROM audit_logs WHERE action='artifact.content_access_granted' AND user_id=?`, g.f.a.HumanUserID); n != 1 {
		t.Fatalf("%d grants audited", n)
	}

	g.run(t, "content-run-2", "principal-next-message")
	targets := contentReply(t, g.tool(artifactContentTargets, "", `{}`), 200)
	if got := fmt.Sprint(targets["apps"]); got != "[map[collections:[map[collection:diary date_field:date fields:[map[kind:text name:title required:true] map[kind:long_text name:note]]]] name:Novak garden slug:garden]]" {
		t.Fatalf("targets: %s", got)
	}
	g.entry(t, "2026-01-05", `{"title":"Planting","note":"Two birches"}`, 0, 200, "added")
	g.entry(t, "2026-01-05", `{"title":"Planting","note":"Two birches"}`, 0, 200, "unchanged")
	value, by := g.row(t, "2026-01-05")
	if value != `{"date":"2026-01-05","note":"Two birches","title":"Planting"}` || by != "agent:"+g.f.a.AgentID+":content-run-2" {
		t.Fatalf("stored %s by %s", value, by)
	}
	var meta string
	if err := g.f.rig.db.QueryRow(`SELECT metadata FROM audit_logs WHERE action='artifact.entry_added'`).Scan(&meta); err != nil || strings.Contains(meta, "birches") || !strings.Contains(meta, "content-run-2") {
		t.Fatalf("audit %s %v", meta, err)
	}
	// Nothing else opened: the flag stays off for every other tool.
	for _, operation := range []string{"artifact_create", "artifact_publish", "artifact_data_batch", "artifact_versions"} {
		if w := g.tool(operation, "garden", `{}`); w.Code != 403 {
			t.Errorf("%s: %d %s", operation, w.Code, w.Body)
		}
	}
}

func TestArtifactEntryChangesOnlyItsOwn(t *testing.T) {
	g := newPageContentRig(t)
	g.allow(t)
	g.entry(t, "2026-01-05", `{"title":"Morning"}`, 0, 200, "added")
	// An evening note does not silently replace the morning one.
	exists := g.entry(t, "2026-01-05", `{"title":"Evening"}`, 0, 409, "entry_exists")
	if exists["version"] != 1.0 || fmt.Sprint(exists["entry"]) != "map[date:2026-01-05 title:Morning]" {
		t.Fatalf("own entry: %v", exists)
	}
	g.run(t, "content-run-2", "principal-next-message") // the same agent another day
	g.entry(t, "2026-01-05", `{"title":"Morning and evening"}`, 1, 200, "changed")
	g.entry(t, "2026-01-06", `{"title":"Gone"}`, 3, 409, "entry_gone")

	mustExec(t, g.f.rig.db, `UPDATE artifact_data_documents SET value_json='{"title":"Mine","note":"secret of a client"}',version=3,updated_by=?`, g.f.a.HumanUserID)
	for _, version := range []int{0, 2, 3} {
		if out := g.entry(t, "2026-01-05", `{"title":"Agent"}`, version, 409, "entry_of_others"); strings.Contains(fmt.Sprint(out), "secret") {
			t.Fatalf("somebody else's text was returned: %v", out)
		}
	}
	mustExec(t, g.f.rig.db, `UPDATE artifact_data_documents SET updated_by='agent:another-agent:run'`)
	g.entry(t, "2026-01-05", `{"title":"Agent"}`, 3, 409, "entry_of_others")
	if value, _ := g.row(t, "2026-01-05"); !strings.Contains(value, "Mine") {
		t.Fatalf("overwritten: %s", value)
	}
	for body, code := range map[string]string{
		`{"collection":"diary","date":"2099-01-01","values":{"title":"a"}}`:                  "entry_date",
		`{"collection":"diary","date":"today","values":{"title":"a"}}`:                       "entry_date",
		`{"collection":"diary","date":"2026-01-07","values":{"title":"a","owner":"me"}}`:     "entry_invalid",
		`{"collection":"diary","date":"2026-01-07","values":{"note":"no title"}}`:            "entry_invalid",
		`{"collection":"other","date":"2026-01-07","values":{"title":"not shown anywhere"}}`: "content_not_allowed",
	} {
		w := g.tool(artifactEntryAdd, "garden", body)
		if !strings.Contains(w.Body.String(), `"code":"`+code+`"`) {
			t.Errorf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	if w := g.tool(artifactEntryAdd, "garden", `{"collection":"diary","date":"2026-01-07","values":{"title":"a"},"page_id":"x"}`); w.Code != 400 {
		t.Errorf("an unknown argument: %d", w.Code)
	}
	if n := g.count(t, `SELECT count(*) FROM artifact_data_documents`); n != 1 {
		t.Errorf("%d rows", n)
	}
}

// Whatever takes the right away, the next write is refused, and coming back
// does not bring a permission back.
func TestArtifactContentEndsWithItsReasons(t *testing.T) {
	type step struct{ do, undo, reason string }
	for name, tc := range map[string]step{
		"handed over":     {`UPDATE pages SET owner_user_id=? WHERE slug='garden'`, `UPDATE pages SET owner_user_id=? WHERE slug='garden'`, "owner_changed"},
		"other's consent": {`UPDATE chats SET visibility='group' WHERE ?<>''`, `UPDATE chats SET visibility='private' WHERE ?<>''`, ""},
		"moved to a crew": {`UPDATE agents SET crew_id='principal-crew-2' WHERE id='principal-agent' AND ?<>''`, `UPDATE agents SET crew_id='principal-crew' WHERE id='principal-agent' AND ?<>''`, "agent_moved"},
		"archived":        {`UPDATE pages SET archived_at='2026-01-01T00:00:00Z' WHERE slug='garden' AND ?<>''`, `UPDATE pages SET archived_at=NULL WHERE slug='garden' AND ?<>''`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			g := newPageContentRig(t)
			mustExec(t, g.f.rig.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('principal-crew-2',?,'Other','other-crew')`, g.f.a.WorkspaceID)
			g.allow(t)
			g.entry(t, "2026-01-05", `{"title":"a"}`, 0, 200, "added")
			mustExec(t, g.f.rig.db, tc.do, g.f.rig.adminID)
			if w := g.tool(artifactEntryAdd, "garden", `{"collection":"diary","date":"2026-01-06","values":{"title":"b"}}`); w.Code != 403 {
				t.Fatalf("still writes: %d %s", w.Code, w.Body)
			}
			mustExec(t, g.f.rig.db, tc.undo, g.f.a.HumanUserID)
			if tc.reason == "" {
				return
			}
			if w := g.tool(artifactEntryAdd, "garden", `{"collection":"diary","date":"2026-01-06","values":{"title":"b"}}`); w.Code != 403 {
				t.Fatalf("came back: %d %s", w.Code, w.Body)
			}
			out := contentReply(t, g.access(g.f.a.HumanUserID, "GET", "", true), 200)
			if len(out["agents"].([]any)) != 0 || out["ended"].([]any)[0].(map[string]any)["reason"] != tc.reason {
				t.Fatalf("list: %v", out)
			}
		})
	}
}

func TestArtifactContentAccessIsTheOwners(t *testing.T) {
	g := newPageContentRig(t)
	owner, admin := g.f.a.HumanUserID, g.f.rig.adminID
	body := `{"agent_id":"` + g.f.a.AgentID + `"}`
	if w := g.access(admin, "PUT", body, true); w.Code != 403 && w.Code != 404 {
		t.Fatalf("an administrator allowed an agent: %d %s", w.Code, w.Body)
	}
	if out := contentReply(t, g.access(owner, "PUT", body, false), 403); out["code"] != "content_needs_session" {
		t.Fatalf("a token allowed an agent: %v", out)
	}
	contentReply(t, g.access(owner, "PUT", `{"agent_id":"nobody"}`, true), 404)
	if n := g.count(t, `SELECT count(*) FROM artifact_content_consents`); n != 0 {
		t.Fatalf("%d permissions", n)
	}
	g.allow(t)
	g.allow(t)
	out := contentReply(t, g.access(owner, "GET", "", true), 200)
	if agents := out["agents"].([]any); len(agents) != 1 || agents[0].(map[string]any)["name"] != "Agent" || agents[0].(map[string]any)["blocked"] != false || out["can_allow"] != true {
		t.Fatalf("list: %v", out)
	}
	mustExec(t, g.f.rig.db, `INSERT INTO users(id,email) VALUES('stranger','stranger@example.test')`)
	if w := g.access("stranger", "GET", "", true); w.Code == 200 {
		t.Fatalf("a stranger reads the list: %s", w.Body)
	}
	if w := g.person(owner, "DELETE", "/api/v1/pages/garden/artifact/content-access", "", true, g.router.pages.DeleteArtifactContentAccess); w.Code != 400 {
		t.Fatalf("withdrawal without an agent: %d %s", w.Code, w.Body)
	}
	// The run has no way to the member's routes.
	mustExec(t, g.f.rig.db, `UPDATE workspace_members SET role='ADMIN' WHERE user_id=?`, admin)
	if out := contentReply(t, g.access(admin, "GET", "", true), 200); out["can_allow"] != false {
		t.Fatalf("an administrator's list: %v", out)
	}
	if w := g.person(admin, "DELETE", "/api/v1/pages/garden/artifact/content-access", "", true, g.router.pages.DeleteArtifactContentAccess); w.Code != 400 {
		t.Fatalf("withdrawal from nobody: %d %s", w.Code, w.Body)
	}
	if out := contentReply(t, g.access(admin, "DELETE", "", true), 200); len(out["agents"].([]any)) != 0 {
		t.Fatalf("after withdrawal: %v", out)
	}
	if n := g.count(t, `SELECT count(*) FROM audit_logs WHERE action='artifact.content_access_ended' AND user_id=? AND json_extract(metadata,'$.reason')='withdrawn'`, admin); n != 1 {
		t.Fatalf("%d withdrawals audited", n)
	}
	g.entry(t, "2026-01-05", `{"title":"a"}`, 0, 403, "content_not_allowed")
}

// A saved policy decides as everywhere else, also when it is turned off.
func TestArtifactContentFollowsTheWorkspacePolicy(t *testing.T) {
	for name, tc := range map[string]struct {
		enabled, crew, off, allowed bool
	}{
		"turned off":            {},
		"turned off with crew":  {crew: true},
		"on without the crew":   {enabled: true},
		"on with the crew":      {enabled: true, crew: true, allowed: true},
		"switch explicitly off": {enabled: true, crew: true, off: true},
	} {
		t.Run(name, func(t *testing.T) {
			g := newPageContentRig(t)
			ws := g.f.a.WorkspaceID
			g.allow(t)
			mustExec(t, g.f.rig.db, `INSERT INTO workspace_artifact_creation_policy(workspace_id,enabled,version,updated_at) VALUES(?,?,1,'2026-10-27T00:00:00Z')`, ws, tc.enabled)
			if tc.crew {
				mustExec(t, g.f.rig.db, `INSERT INTO workspace_artifact_creation_crews(workspace_id,crew_id) VALUES(?,?)`, ws, g.f.a.CrewID)
			}
			if tc.off {
				mustExec(t, g.f.rig.db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('content-off','ff_artifact_agent_access_modes',?,0)`, ws)
			}
			if tc.allowed {
				g.entry(t, "2026-01-05", `{"title":"a"}`, 0, 200, "added")
				return
			}
			g.entry(t, "2026-01-05", `{"title":"a"}`, 0, 403, "content_policy")
			for _, operation := range []string{artifactContentTargets, artifactContentRequest} {
				if out := contentReply(t, g.tool(operation, "", `{}`), 403); out["error"] != artifactContentPolicyText {
					t.Errorf("%s: %v", operation, out)
				}
			}
			contentReply(t, g.access(g.f.a.HumanUserID, "PUT", `{"agent_id":"`+g.f.a.AgentID+`"}`, true), 403)
		})
	}
}

func TestArtifactContentRequestBelongsToOnePerson(t *testing.T) {
	g := newPageContentRig(t)
	theirs := g.app(t, g.f.rig.adminID, "theirs")
	id, _ := contentReply(t, g.tool(artifactContentRequest, "", `{}`), 200)["request_id"].(string)
	path := "/api/v1/agents/" + g.f.a.AgentID + "/chats/" + g.f.a.ChatID + "/content-requests/" + id
	if w := g.person(g.f.rig.adminID, "GET", path, "", true, g.router.pages.ArtifactContentRequest); w.Code != 404 {
		t.Fatalf("another member reads the card: %d %s", w.Code, w.Body)
	}
	if out := contentReply(t, g.card(id, g.allowBody(theirs), true), 409); out["code"] != "content_request_choice" {
		t.Fatalf("somebody else's App: %v", out)
	}
	if out := contentReply(t, g.card(id, `{"decision":"decline"}`, true), 200); out["state"] != "declined" {
		t.Fatalf("declined: %v", out)
	}
	contentReply(t, g.card(id, g.allowBody(g.page), true), 409)
	if n := g.count(t, `SELECT count(*) FROM artifact_content_consents`); n != 0 {
		t.Fatalf("%d permissions", n)
	}
	g.entry(t, "2026-01-05", `{"title":"a"}`, 0, 403, "content_not_allowed")
	if w := g.tool(artifactEntryAdd, "theirs", `{"collection":"diary","date":"2026-01-05","values":{"title":"a"}}`); w.Code != 403 || !strings.Contains(w.Body.String(), "content_not_allowed") {
		t.Fatalf("somebody else's App: %d %s", w.Code, w.Body)
	}
}

// Every message a person writes in their own private chat records them; it
// grants nothing. A group chat, a routine or a workspace that turned agent
// access off records nobody.
func TestPlainRunRecordsItsHumanForContent(t *testing.T) {
	for name, tc := range map[string]struct {
		setup string
		kind  string
		want  bool
	}{
		"own private chat": {kind: "USER", want: true},
		"routine":          {kind: "ROUTINE"},
		"group chat":       {kind: "USER", setup: `UPDATE chats SET visibility='group'`},
		"turned off":       {kind: "USER", setup: `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) SELECT 'content-off','ff_artifact_agent_access_modes',id,0 FROM workspaces`},
		"Apps off":         {kind: "USER", setup: `UPDATE feature_flags SET enabled=0 WHERE key='artifact_projects'`},
	} {
		t.Run(name, func(t *testing.T) {
			g := newPageContentRig(t)
			if tc.setup != "" {
				mustExec(t, g.f.rig.db, strings.Replace(tc.setup, "FROM workspaces", "FROM workspaces WHERE id='"+g.f.a.WorkspaceID+"'", 1))
			}
			h := NewInternalHandler(g.f.rig.db, "synthetic-content-master", newTestLogger())
			got, err := h.plainChatRunRecordsHuman(t.Context(), tc.kind, "", g.f.receipt, g.f.a.WorkspaceID, "principal-next-message")
			if err != nil || got != tc.want {
				t.Fatalf("recorded %v %v", got, err)
			}
		})
	}
}

// The host stops right after the permission was committed: the follow-up is
// already there for the sweep, and the card says the agent goes on.
func TestArtifactContentContinuesAfterACrash(t *testing.T) {
	g := newPageContentRig(t)
	crashed := &fakeContentFollowup{authority: "receipt"}
	g.router.SetAskFollowup(crashed)
	id := g.ask(t)
	contentReply(t, g.card(id, g.allowBody(g.page), true), 200)
	due, err := chatqueue.NewStore(g.f.rig.db).DueAskFollowups(t.Context(), time.Now().Add(time.Hour), 10)
	if err != nil || len(due) != 1 || due[0].EscalationID != id || due[0].Authority != "receipt" {
		t.Fatalf("left for the sweep: %+v %v", due, err)
	}
	if view := contentReply(t, g.card(id, "", true), 200); view["active"] != true || view["continues"] != true {
		t.Fatalf("after the restart: %v", view)
	}
	// Queued, but it waits for the person's own "Send now".
	store := chatqueue.NewStore(g.f.rig.db)
	if _, queued, err := store.QueueAskFollowup(t.Context(), due[0]); err != nil || !queued {
		t.Fatal(queued, err)
	}
	if view := contentReply(t, g.card(id, "", true), 200); view["continues"] != true {
		t.Fatalf("queued: %v", view)
	}
	mustExec(t, g.f.rig.db, `UPDATE chat_queued_messages SET state='paused'`)
	if view := contentReply(t, g.card(id, "", true), 200); view["state"] != "allowed" || view["continues"] != false {
		t.Fatalf("held: %v", view)
	}
}

// Without an authority to run on, the permission stands and the card tells the
// person to ask again, also after a reload.
func TestArtifactContentCannotContinue(t *testing.T) {
	g := newPageContentRig(t)
	next := &fakeContentFollowup{}
	g.router.SetAskFollowup(next)
	id := g.ask(t)
	for _, body := range []string{g.allowBody(g.page), g.allowBody(g.page), ""} {
		if view := contentReply(t, g.card(id, body, true), 200); view["state"] != "allowed" || view["active"] != true || view["continues"] != false {
			t.Fatalf("%q: %v", body, view)
		}
	}
	if len(next.sent) != 0 {
		t.Fatalf("sent %v", next.sent)
	}
	// Removed in Share: the card no longer says that it is allowed.
	contentReply(t, g.access(g.f.a.HumanUserID, "DELETE", "", true), 200)
	if view := contentReply(t, g.card(id, "", true), 200); view["state"] != "allowed" || view["active"] != false {
		t.Fatalf("after removal: %v", view)
	}
}

func TestArtifactContentTwoAllowsAreOne(t *testing.T) {
	g := newPageContentRig(t)
	next := &fakeContentFollowup{authority: "receipt"}
	g.router.SetAskFollowup(next)
	id := g.ask(t)
	g.card(id, "", true) // the session exists before the two start
	replies := make([]*httptest.ResponseRecorder, 2)
	var wait sync.WaitGroup
	for i := range replies {
		wait.Go(func() { replies[i] = g.card(id, g.allowBody(g.page), true) })
	}
	wait.Wait()
	allowed := 0
	for _, w := range replies {
		if w.Code == 200 && strings.Contains(w.Body.String(), `"state":"allowed"`) {
			allowed++
		} else {
			t.Logf("the other one: %d %s", w.Code, w.Body)
		}
	}
	if allowed == 0 || len(next.sent) != 1 || g.count(t, `SELECT count(*) FROM artifact_content_consents`) != 1 || g.count(t, `SELECT count(*) FROM chat_ask_followups`) != 1 ||
		g.count(t, `SELECT count(*) FROM audit_logs WHERE action='artifact.content_access_granted'`) != 1 {
		t.Fatalf("%d allowed, %d sent", allowed, len(next.sent))
	}
}

// publish saves another version of the garden, as its owner.
func (g *pageContentRig) publish(t *testing.T, base int64, app string) {
	t.Helper()
	k := artifacts.VersionKey{WorkspaceID: g.f.a.WorkspaceID, PageID: g.page}
	_, err := artifacts.NewVersionStore(g.f.rig.db, artifacts.VersionOptions{Enabled: true, ContentType: "artifact_project"}).Apply(t.Context(), k, artifacts.VersionRequest{BaseVersion: base, EntryPoint: "app.json", Files: map[string]artifacts.VersionFile{
		"app.json":       {MediaType: "application/json", Content: []byte(app)},
		"dashboard.json": {MediaType: "application/json", Content: []byte(`{"schema_version":1,"collections":["diary","other","orders"]}`)},
	}}, func(context.Context, *sql.Tx) (string, error) { return "user:" + g.f.a.HumanUserID, nil })
	if err != nil {
		t.Fatal(err)
	}
}

// The permission is for the lists the owner saw. A form's answers are never
// offered, and a list that a later version adds needs another Allow.
func TestArtifactContentCoversOnlyWhatWasAllowed(t *testing.T) {
	g := newPageContentRig(t)
	block := func(id, collection string) string {
		return `{"id":"` + id + `","type":"cards","title":"List ` + collection + `","source":{"collection":"` + collection + `","sort":"-date"},"fields":{"title":"title","subtitle":"date"}}`
	}
	app := func(blocks ...string) string {
		return `{"schema_version":1,"title":"Garden","screens":[{"id":"home","title":"Home","blocks":[` + strings.Join(blocks, ",") + `]}]}`
	}
	form := `{"id":"order","type":"form","title":"Order","collection":"orders","fields":[{"name":"title","label":"What","kind":"text"},{"name":"date","label":"When","kind":"date"}]}`
	g.publish(t, 1, app(block("d", "diary"), form, block("o", "orders")))
	id := g.ask(t)
	if view := contentReply(t, g.card(id, "", true), 200); fmt.Sprint(view["pages"].([]any)[0].(map[string]any)["collections"]) != "[map[collection:diary label:List diary]]" {
		t.Fatalf("offered: %v", view)
	}
	contentReply(t, g.card(id, g.allowBody(g.page), true), 200)
	g.entry(t, "2026-01-05", `{"title":"a"}`, 0, 200, "added")
	write := func(collection string) string {
		return fmt.Sprint(contentReply(t, g.tool(artifactEntryAdd, "garden", `{"collection":"`+collection+`","date":"2026-01-06","values":{"title":"b"}}`), 403)["code"])
	}
	if code := write("orders"); code != "content_not_allowed" {
		t.Fatalf("into a form's answers: %s", code)
	}

	// The page changes between the card and the click: nothing unseen is allowed.
	g.run(t, "content-run-2", "principal-next-message")
	g.publish(t, 2, app(block("d", "diary"), block("n", "other")))
	if code := write("other"); code != "content_not_allowed" {
		t.Fatalf("into a new list: %s", code)
	}
	if targets := fmt.Sprint(contentReply(t, g.tool(artifactContentTargets, "", `{}`), 200)["apps"]); strings.Contains(targets, "other") || !strings.Contains(targets, "diary") {
		t.Fatalf("targets: %s", targets)
	}
	again := g.ask(t)
	if out := contentReply(t, g.card(again, g.allowBody(g.page), true), 409); out["code"] != "content_request_choice" {
		t.Fatalf("allowed what was not shown: %v", out)
	}
	contentReply(t, g.card(again, strings.Replace(g.allowBody(g.page), `["diary"]`, `["diary","other"]`, 1), true), 200)
	contentReply(t, g.tool(artifactEntryAdd, "garden", `{"collection":"other","date":"2026-01-06","values":{"title":"b"}}`), 200)
	if live, all := g.count(t, `SELECT count(*) FROM artifact_content_consents WHERE ended_at IS NULL`), g.count(t, `SELECT count(*) FROM artifact_content_consents WHERE end_reason='replaced'`); live != 1 || all != 1 {
		t.Fatalf("%d live, %d replaced", live, all)
	}
	// A form that starts to write into the diary takes it from the agent.
	g.publish(t, 3, app(block("d", "diary"), strings.Replace(form, "orders", "diary", 1)))
	g.entry(t, "2026-01-07", `{"title":"c"}`, 0, 409, "content_no_place")
}

func TestArtifactContentStopsWithinTheRun(t *testing.T) {
	g := newPageContentRig(t)
	g.allow(t)
	g.entry(t, "2026-01-05", `{"title":"a"}`, 0, 200, "added")
	contentReply(t, g.access(g.f.a.HumanUserID, "DELETE", "", true), 200)
	g.entry(t, "2026-01-05", `{"title":"changed"}`, 1, 403, "content_not_allowed")
	g.entry(t, "2026-01-06", `{"title":"b"}`, 0, 403, "content_not_allowed")
	if value, _ := g.row(t, "2026-01-05"); !strings.Contains(value, `"title":"a"`) {
		t.Fatalf("changed after removal: %s", value)
	}
}

// Only the person's own message carries the permission: not work another run
// handed over, a webhook, a routine, or a run whose hour is over.
func TestArtifactEntryNeedsThePersonsOwnRun(t *testing.T) {
	const entry = `{"collection":"diary","date":"2026-01-05","values":{"title":"a"}}`
	for _, trigger := range []string{"ASSIGNMENT", "WEBHOOK", "ROUTINE"} {
		t.Run(trigger, func(t *testing.T) {
			g := newPageContentRig(t)
			g.allow(t)
			run := "content-" + strings.ToLower(trigger)
			writer := journal.NewWriter(g.f.rig.db, newTestLogger(), journal.WriterOptions{ChainKey: []byte(artifactRunChainKey), FlushSize: 1})
			t.Cleanup(func() { _ = writer.Close() })
			h := NewInternalHandler(g.f.rig.db, contentRigMaster, newTestLogger())
			h.SetJournal(writer)
			w := httptest.NewRecorder()
			h.CreateRun(w, httptest.NewRequest("POST", "/api/v1/internal/runs", strings.NewReader(fmt.Sprintf(`{"id":%q,"workspace_id":%q,"agent_id":%q,"trigger_type":%q}`, run, g.f.a.WorkspaceID, g.f.a.AgentID, trigger))))
			if w.Code != 201 {
				t.Fatalf("start: %d %s", w.Code, w.Body)
			}
			g.runToken = internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(contentRigMaster, g.f.a.WorkspaceID, g.f.a.CrewID), g.f.a.WorkspaceID, g.f.a.AgentID, run)
			if w := g.tool(artifactEntryAdd, "garden", entry); w.Code < 400 {
				t.Fatalf("wrote: %d %s", w.Code, w.Body)
			}
			if n := g.count(t, `SELECT count(*) FROM artifact_data_documents`); n != 0 {
				t.Fatalf("%d rows", n)
			}
		})
	}
	// Also when the person approved something else for the run meanwhile.
	for name, approved := range map[string]string{"expired": "", "expired, with an approval": "2099-01-01T00:00:00Z"} {
		t.Run(name, func(t *testing.T) {
			g := newPageContentRig(t)
			g.allow(t)
			mustExec(t, g.f.rig.db, `UPDATE artifact_run_principals SET expires_at='2020-01-01T00:00:00Z',approval_expires_at=? WHERE run_id='content-run-1'`, approved)
			if w := g.tool(artifactEntryAdd, "garden", entry); w.Code != 403 {
				t.Fatalf("wrote: %d %s", w.Code, w.Body)
			}
		})
	}
}

// A person approves a workbook change when the run is over an hour old. The
// sender's record of the message must not have used up the approval's hour.
func TestWorkbookApprovalKeepsItsOwnHour(t *testing.T) {
	f := artifactRefsFixture(t, false)
	if code := artifactRefsStartRun(t, f, "late-run", f.a.MessageID); code != 201 {
		t.Fatalf("run start: %d", code)
	}
	f.a.RunID = "late-run"
	expiry := func(column string) string {
		var value sql.NullString
		if err := f.rig.db.QueryRow(`SELECT ` + column + ` FROM artifact_run_principals WHERE run_id='late-run'`).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value.String
	}
	mustExec(t, f.rig.db, `UPDATE artifact_run_principals SET expires_at='2020-01-01T00:00:00Z' WHERE run_id='late-run'`)
	h := &gridcraftHTTP{pages: f.pages}
	approve := func(authority string) error {
		tx, err := f.rig.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		ctx := context.WithValue(t.Context(), pageAuthReaderKey{}, tx)
		a, err := h.approvedRun(ctx, httptest.NewRequest("POST", "/", nil), tx, "late-run", f.a.WorkspaceID, authority)
		if err == nil {
			err = f.pages.checkArtifactRunPrincipal(ctx, &a)
		}
		if err != nil {
			return err
		}
		return tx.Commit()
	}
	if err := approve("user:" + f.rig.adminID); err == nil {
		t.Fatal("somebody else approved the run")
	}
	if err := approve("user:" + f.a.HumanUserID); err != nil {
		t.Fatalf("after the first hour: %v", err)
	}
	first := expiry("approval_expires_at")
	if limit, err := time.Parse(time.RFC3339Nano, first); err != nil || time.Until(limit) < 59*time.Minute || time.Until(limit) > time.Hour {
		t.Fatalf("approved until %q %v", first, err)
	}
	if expiry("expires_at") != "2020-01-01T00:00:00Z" {
		t.Fatal("the approval extended the sender's record")
	}
	if err := f.pages.checkArtifactRunPrincipal(t.Context(), &f.a); err != nil {
		t.Fatalf("the agent uses the approval: %v", err)
	}
	// The second approval of a run extends nothing, as before.
	mustExec(t, f.rig.db, `UPDATE artifact_run_principals SET approval_expires_at='2020-01-01T01:00:00Z' WHERE run_id='late-run'`)
	if err := approve("user:" + f.a.HumanUserID); err == nil {
		t.Fatal("a second approval started another hour")
	}
	// Nor does the first one of a run recorded for its own purpose.
	mustExec(t, f.rig.db, `UPDATE artifact_run_principals SET approval_expires_at=NULL WHERE run_id='late-run'`)
	if err := approve("user:" + f.a.HumanUserID); err == nil {
		t.Fatal("an ordinary expired run was approved")
	}

	// Starting a run that was recorded for its own purpose before, or starting
	// one again, does not offer it another hour.
	mustExec(t, f.rig.db, `INSERT INTO artifact_run_principals(run_id,workspace_id,agent_id,crew_id,human_user_id,chat_id,message_id,member_id,member_revision,chat_generation,chat_revision,expires_at,user_authority_revision,source_credential_kind,source_credential_id,source_credential_expires_at,source_credential_binding)
		SELECT 'recorded-run',workspace_id,agent_id,crew_id,human_user_id,chat_id,message_id,member_id,member_revision,chat_generation,chat_revision,expires_at,user_authority_revision,source_credential_kind,source_credential_id,source_credential_expires_at,source_credential_binding FROM artifact_run_principals WHERE run_id='late-run'`)
	for _, run := range []string{"recorded-run", "late-run"} {
		if code := artifactRefsStartRun(t, f, run, f.a.MessageID); code != 201 {
			t.Fatalf("%s: %d", run, code)
		}
	}
	var n int
	if err := f.rig.db.QueryRow(`SELECT count(*) FROM artifact_run_principals WHERE approval_expires_at=''`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d runs offer another hour %v", n, err)
	}
}

// The sample garden: allowed once, the agent writes in the diary people fill in
// with a form, as itself, and what a person wrote stays as it is.
func TestAgentAddsToTheDiaryOfTheGardenTemplate(t *testing.T) {
	g := newPageContentRig(t)
	g.router.SetAskFollowup(&fakeContentFollowup{authority: "receipt"})
	g.router.pages.storagePath = t.TempDir()
	if w := g.person(g.f.a.HumanUserID, "POST", "/api/v1/pages/artifacts", `{"slug":"zahrada","name":"Novak","template":"garden","language":"cs","time_zone":"Europe/Prague"}`, true, g.router.pages.CreateArtifactProject); w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if err := g.f.rig.db.QueryRow(`SELECT id FROM pages WHERE slug='zahrada'`).Scan(&g.page); err != nil {
		t.Fatal(err)
	}
	add := func(date, values string, version, code int, want string) {
		t.Helper()
		if out := contentReply(t, g.tool(artifactEntryAdd, "zahrada", fmt.Sprintf(`{"collection":"diary","date":%q,"values":%s,"version":%d}`, date, values, version)), code); out["state"] != want && out["code"] != want {
			t.Fatalf("got %v, want %s", out, want)
		}
	}
	const values = `{"what":"Zasadili jsme břízy"}`
	add("2026-01-05", values, 0, 403, "content_not_allowed")
	id := g.ask(t)
	if w := g.card(id, "", true); !strings.Contains(w.Body.String(), `"collection":"diary"`) || strings.Contains(w.Body.String(), `"tasks`) {
		t.Fatalf("card: %s", w.Body)
	}
	if w := g.card(id, g.allowBody(g.page), true); w.Code != 200 {
		t.Fatalf("allow: %d %s", w.Code, w.Body)
	}
	if body := g.tool(artifactContentTargets, "", `{}`).Body.String(); !strings.Contains(body, `"photos":true`) {
		t.Errorf("the diary of the template takes no photos: %s", body)
	}
	people := func() int {
		return g.count(t, `SELECT count(*) FROM artifact_data_documents WHERE page_id=? AND collection='diary' AND updated_by NOT LIKE 'agent:%'`, g.page)
	}
	before := people()
	add("2026-01-05", values, 0, 200, "added")
	add("2026-01-05", `{"what":"Zasadili jsme břízy a habry"}`, 1, 200, "changed")
	row, by := g.row(t, "2026-01-05")
	if !strings.HasPrefix(by, "agent:"+g.f.a.AgentID) || !strings.Contains(row, `"show_author":true`) || !strings.Contains(row, `"sent_at":"2026-01-05"`) {
		t.Errorf("entry: %s by %s", row, by)
	}
	documents := []artifacts.DataDocument{{ID: "2026-01-05", Value: json.RawMessage(row), UpdatedBy: by}}
	shown := make([]artifactDataDocumentResponse, 1)
	if err := g.router.pages.addArtifactDataAuthors(t.Context(), documents, shown); err != nil || shown[0].Author == nil || shown[0].Author.Kind != "agent" {
		t.Errorf("the entry is not marked as the agent's: %+v %v", shown[0].Author, err)
	}
	mustExec(t, g.f.rig.db, `INSERT INTO artifact_data_documents(workspace_id,page_id,collection,id,version,value_json,updated_by,updated_at) VALUES(?,?,'diary','2026-01-06',1,'{"what":"Mine"}',?,'2026-01-06T10:00:00Z')`, g.f.a.WorkspaceID, g.page, g.f.a.HumanUserID)
	add("2026-01-06", values, 1, 409, "entry_of_others")
	if people() != before+1 {
		t.Error("an entry of a person changed")
	}

	// The permission is worth nothing as soon as the diary is not one any more.
	source, err := os.ReadFile("../../examples/app-kit/garden/cs/app.json")
	if err != nil {
		t.Fatal(err)
	}
	version := func(source string) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"base_version": g.count(t, `SELECT latest_version FROM artifact_version_heads WHERE page_id=?`, g.page), "entrypoint": "app.json", "files": []map[string]string{
			{"path": "app.json", "media_type": "application/json", "content": source},
			{"path": "dashboard.json", "media_type": "application/json", "content": `{"schema_version":1,"collections":["tasks","tasks-done","diary"]}`}}})
		if w := g.person(g.f.a.HumanUserID, "POST", "/api/v1/pages/zahrada/artifact/versions", string(body), true, g.router.pages.PublishArtifactProject); w.Code != 200 {
			t.Fatalf("version: %d %s", w.Code, w.Body)
		}
	}
	version(strings.Replace(string(source), `"author": true`, `"author": false`, 1))
	add("2026-01-07", values, 0, 409, "content_no_place")
	if out := contentReply(t, g.tool(artifactContentTargets, "", `{}`), 200); len(out["apps"].([]any)) != 0 {
		t.Errorf("still offered: %v", out)
	}
}
