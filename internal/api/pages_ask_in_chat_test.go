package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/pages"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// A question about the person's own artifact needs no grant to the agent: the
// run of that message reads that one artifact and never changes it.
func TestAskInChat_RunReadsTheAskedArtifactOnly(t *testing.T) {
	g := newRunScopeRig(t)
	asked := g.create(t, g.f.a.HumanUserID, "MEMBER", "ask-own")
	g.create(t, g.f.a.HumanUserID, "MEMBER", "ask-sibling")
	pages := g.router.pages

	if _, err := pages.ResolvePageChatContext(t.Context(), g.f.a.WorkspaceID, g.f.a.HumanUserID, g.f.a.AgentID, "ask-own"); !errors.Is(err, chatbridge.ErrPageChatAccess) {
		t.Fatalf("baseline: the agent has no grant of its own, got %v", err)
	}
	page, err := pages.ResolvePageAsk(t.Context(), g.f.receipt, "ask-own", 0)
	if err != nil || page.PageID != asked || page.Slug != "ask-own" || page.WorkspaceID != g.f.a.WorkspaceID {
		t.Fatalf("own artifact refused: %+v %v", page, err)
	}
	for i := 0; i < 2; i++ { // an exact retry is the same question
		if err := pages.RecordPageAsk(t.Context(), g.f.receipt, g.f.a.MessageID, asked, 1); err != nil {
			t.Fatal("record", i, err)
		}
	}
	g.start(t)
	if w := g.tool("artifact_versions", "ask-own", `{}`); w.Code != 200 || !strings.Contains(w.Body.String(), "ask-own") {
		t.Fatalf("the asked artifact was not readable: %d %s", w.Code, w.Body)
	}
	sibling, missing := g.tool("artifact_versions", "ask-sibling", `{}`), g.tool("artifact_versions", "ask-nowhere", `{}`)
	if sibling.Code == 200 || sibling.Code != missing.Code || sibling.Body.String() != missing.Body.String() {
		t.Fatalf("sibling %d %s, missing %d %s", sibling.Code, sibling.Body, missing.Code, missing.Body)
	}
	if w := g.tool("artifact_publish", "ask-own", artifactProjectBody(1, "changed")); w.Code == 200 || w.Code == 201 {
		t.Fatalf("a question let the agent change the artifact: %s", w.Body)
	}
	var head int
	if err := g.f.rig.db.QueryRow(`SELECT latest_version FROM artifact_version_heads WHERE page_id=?`, asked).Scan(&head); err != nil || head != 1 {
		t.Fatalf("head %d %v, want 1", head, err)
	}
	if got := artifactRefRows(t, g.f, `SELECT subject_id FROM page_grants WHERE page_id=?`, asked); len(got) != 0 {
		t.Fatalf("a question issued a grant: %v", got)
	}
	// Turning the workspace switch off ends the access at the next read.
	mustExec(t, g.f.rig.db, `DELETE FROM feature_flag_overrides WHERE id='ref-flag-on'`)
	if w := g.tool("artifact_versions", "ask-own", `{}`); w.Code == 200 {
		t.Fatal("the run kept its access with the switch off")
	}
}

func TestAskInChat_Refusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *runScopeRig)
	}{
		{"agent access is off", func(t *testing.T, g *runScopeRig) {
			mustExec(t, g.f.rig.db, `DELETE FROM feature_flag_overrides WHERE id='ref-flag-on'`)
		}},
		{"crew not in the policy", func(t *testing.T, g *runScopeRig) {
			mustExec(t, g.f.rig.db, `DELETE FROM workspace_artifact_creation_crews WHERE workspace_id=?`, g.f.a.WorkspaceID)
		}},
		{"group chat", func(t *testing.T, g *runScopeRig) {
			mustExec(t, g.f.rig.db, `UPDATE chats SET visibility='group' WHERE id=?`, g.f.a.ChatID)
		}},
		{"someone else's chat", func(t *testing.T, g *runScopeRig) {
			mustExec(t, g.f.rig.db, `UPDATE chats SET created_by=? WHERE id=?`, g.f.rig.adminID, g.f.a.ChatID)
		}},
		{"retired agent", func(t *testing.T, g *runScopeRig) {
			mustExec(t, g.f.rig.db, `UPDATE agents SET expired_at='2026-09-23T00:00:00Z' WHERE id=?`, g.f.a.AgentID)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRunScopeRig(t)
			id := g.create(t, g.f.a.HumanUserID, "MEMBER", "ask-own")
			tc.setup(t, g)
			if _, err := g.router.pages.ResolvePageAsk(t.Context(), g.f.receipt, "ask-own", 0); !errors.Is(err, chatbridge.ErrPageChatAccess) {
				t.Fatalf("resolve: %v", err)
			}
			if err := g.router.pages.RecordPageAsk(t.Context(), g.f.receipt, g.f.a.MessageID, id, 1); !errors.Is(err, chatbridge.ErrPageChatAccess) {
				t.Fatalf("record: %v", err)
			}
			if got := artifactRefRows(t, g.f, `SELECT page_id FROM craft_agent_message_documents`); len(got) != 0 {
				t.Fatalf("a refused question was recorded: %v", got)
			}
		})
	}
}

// What an administrator reads only through the role never reaches the agent.
func TestAskInChat_RoleOnlyReachIsNotPassedOn(t *testing.T) {
	for _, role := range []string{"ADMIN", "OWNER"} {
		t.Run(role, func(t *testing.T) {
			g := newRunScopeRig(t, func(f *artifactPrincipalFixture) {
				mustExec(t, f.rig.db, `UPDATE workspace_members SET role=? WHERE user_id=? AND workspace_id=?`, role, f.a.HumanUserID, f.a.WorkspaceID)
			})
			id := g.create(t, g.f.rig.adminID, "OWNER", "ask-others")
			mustExec(t, g.f.rig.db, `UPDATE pages SET private_audience=0 WHERE id=?`, id)
			if _, err := g.router.pages.ResolvePageAsk(t.Context(), g.f.receipt, "ask-others", 0); !errors.Is(err, chatbridge.ErrPageChatAccess) {
				t.Fatalf("role-only reach was handed to the agent: %v", err)
			}
			if ask := askInChatAdvice(t, g, role, "ask-others"); len(ask.Agents) != 0 || ask.Reason != pageAskRoleOnly {
				t.Fatalf("advice %+v", ask)
			}
			// Their own artifact works as for anybody else.
			g.create(t, g.f.a.HumanUserID, role, "ask-own")
			if _, err := g.router.pages.ResolvePageAsk(t.Context(), g.f.receipt, "ask-own", 0); err != nil {
				t.Fatalf("own artifact: %v", err)
			}
		})
	}
}

func askInChatAdvice(t *testing.T, g *runScopeRig, role, slug string) pageAskWire {
	t.Helper()
	req := pagesRequest(t, http.MethodGet, "/api/v1/pages/"+slug+"/access/me", g.f.a.WorkspaceID, g.f.a.HumanUserID, role, "")
	req.SetPathValue("slug", slug)
	w := httptest.NewRecorder()
	g.router.pages.MyPageAccess(w, req)
	if w.Code != 200 {
		t.Fatalf("access/me: %d %s", w.Code, w.Body)
	}
	var doc struct {
		Ask pageAskWire `json:"ask"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil || doc.Ask.Agents == nil {
		t.Fatalf("ask missing: %s %v", w.Body, err)
	}
	return doc.Ask
}

// The panel's advice agrees with what the send will do.
func TestAskInChat_AdviceMatchesTheSend(t *testing.T) {
	has := func(ask pageAskWire, agent string) bool {
		for _, a := range ask.Agents {
			if a.ID == agent {
				return true
			}
		}
		return false
	}
	g := newRunScopeRig(t)
	id := g.create(t, g.f.a.HumanUserID, "MEMBER", "ask-own")
	if ask := askInChatAdvice(t, g, "MEMBER", "ask-own"); !has(ask, g.f.a.AgentID) || ask.Reason != "" {
		t.Fatalf("switch on: %+v", ask)
	}
	mustExec(t, g.f.rig.db, `DELETE FROM feature_flag_overrides WHERE id='ref-flag-on'`)
	if ask := askInChatAdvice(t, g, "MEMBER", "ask-own"); len(ask.Agents) != 0 || ask.Reason != pageAskAccessOff {
		t.Fatalf("switch off: %+v", ask)
	}
	// The agent's own grant answers with the switch off too, as before.
	g.grant(t, id, "agent", g.f.a.AgentID, "read")
	if ask := askInChatAdvice(t, g, "MEMBER", "ask-own"); !has(ask, g.f.a.AgentID) || len(ask.Agents) != 1 {
		t.Fatalf("own grant: %+v", ask)
	}
	// A panel Page is read only with the agent's own grant.
	if ask := askInChatAdvice(t, g, "MEMBER", "ref-own"); len(ask.Agents) != 0 || ask.Reason != pageAskUnsupported {
		t.Fatalf("panel page: %+v", ask)
	}
}

// A chat an administrator reads only through the role is marked as not theirs.
func TestListChats_CallerParticipates(t *testing.T) {
	g := newRunScopeRig(t)
	db, ws, agent, human := g.f.rig.db, g.f.a.WorkspaceID, g.f.a.AgentID, g.f.a.HumanUserID
	admin := g.f.rig.adminID
	mustExec(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility,mode,origin) VALUES
 ('cp-admins',?,?,?,'private','CHAT','UI'),('cp-group-in',?,?,?,'group','CHAT','UI'),('cp-group-out',?,?,?,'group','CHAT','UI')`,
		ws, agent, admin, ws, agent, human, ws, agent, human)
	mustExec(t, db, `INSERT INTO chat_participants(chat_id,user_id,role) VALUES('cp-group-in',?,'member')`, admin)
	for _, role := range []string{"ADMIN", "OWNER"} {
		t.Run(role, func(t *testing.T) {
			if role == "ADMIN" {
				mustExec(t, db, `UPDATE workspace_members SET role='OWNER' WHERE user_id=? AND workspace_id=?`, human, ws)
			}
			mustExec(t, db, `UPDATE workspace_members SET role=? WHERE user_id=? AND workspace_id=?`, role, admin, ws)
			req := pagesRequest(t, http.MethodGet, "/api/v1/agents/"+agent+"/chats?kind=all", ws, admin, role, "")
			req.SetPathValue("agentId", agent)
			w := httptest.NewRecorder()
			NewAgentHandler(db, newTestLogger()).ListChats(w, req)
			var rows []chatResponse
			if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil || w.Code != 200 {
				t.Fatalf("list: %d %s %v", w.Code, w.Body, err)
			}
			got := map[string]bool{}
			for _, row := range rows {
				got[row.ID] = row.CallerParticipates
			}
			for id, want := range map[string]bool{"cp-admins": true, "cp-group-in": true, "cp-group-out": false, g.f.a.ChatID: false} {
				if have, listed := got[id]; !listed || have != want {
					t.Errorf("%s: listed %v, participates %v, want %v", id, listed, have, want)
				}
			}
		})
	}
}

// ask records the run's message as a question about version (0: the default).
func (g *runScopeRig) ask(t *testing.T, id string, version int64) {
	t.Helper()
	page, err := g.router.pages.ResolvePageAsk(t.Context(), g.f.receipt, "@"+id, version)
	if err != nil || page.Mode != chatbridge.PageModeAsk {
		t.Fatalf("resolve: %+v %v", page, err)
	}
	if err := g.router.pages.RecordPageAsk(t.Context(), g.f.receipt, g.f.a.MessageID, page.PageID, page.Version); err != nil {
		t.Fatal("record", err)
	}
}

// publishTo adds Project versions as the owner until the head is latest.
func (g *runScopeRig) publishTo(t *testing.T, slug string, latest int) {
	t.Helper()
	for base := 1; base < latest; base++ {
		w := g.human(t, g.router.pages.PublishArtifactProject, "/api/v1/pages/"+slug+"/artifact/versions", slug, artifactProjectBody(base, fmt.Sprintf("body-of-v%d", base+1)))
		if w.Code != 200 {
			t.Fatalf("publish v%d: %d %s", base+1, w.Code, w.Body)
		}
	}
}

// A question only reads the artifact, whatever the agent was granted itself.
func TestAskInChat_ReadOnlyWhateverTheAgentHolds(t *testing.T) {
	for _, level := range []string{"none", "read", "write"} {
		t.Run(level, func(t *testing.T) {
			g := newRunScopeRig(t)
			id := g.create(t, g.f.a.HumanUserID, "MEMBER", "ask-own")
			if level != "none" {
				g.grant(t, id, "agent", g.f.a.AgentID, level)
			}
			g.ask(t, id, 1)
			g.start(t)
			if w := g.tool("artifact_versions", "ask-own", `{}`); w.Code != 200 {
				t.Fatalf("read: %d %s", w.Code, w.Body)
			}
			for operation, payload := range map[string]string{
				"artifact_publish":      artifactProjectBody(1, "changed"),
				"artifact_restore":      `{"base_version":1,"version":1}`,
				"artifact_files_remove": `{"base_version":1,"remove":["details.html"]}`,
			} {
				if w := g.tool(operation, "ask-own", payload); w.Code < 400 {
					t.Fatalf("%s: %d %s", operation, w.Code, w.Body)
				}
			}
			var head int
			if err := g.f.rig.db.QueryRow(`SELECT latest_version FROM artifact_version_heads WHERE page_id=?`, id).Scan(&head); err != nil || head != 1 {
				t.Fatalf("head %d %v", head, err)
			}
		})
	}
}

// The run reads the version the person had open, not the newest one.
func TestAskInChat_ReadsTheVersionAskedAbout(t *testing.T) {
	g := newRunScopeRig(t)
	id := g.create(t, g.f.a.HumanUserID, "MEMBER", "ask-own")
	g.publishTo(t, "ask-own", 5)
	g.ask(t, id, 3)
	g.start(t)
	for _, payload := range []string{`{}`, `{"version":3}`} {
		if w := g.tool("artifact_versions", "ask-own", payload); w.Code != 200 || !strings.Contains(w.Body.String(), "body-of-v3") || strings.Contains(w.Body.String(), "body-of-v5") {
			t.Fatalf("%s: %d %s", payload, w.Code, w.Body)
		}
	}
	for _, call := range [][2]string{{"artifact_versions", `{"version":5}`}, {"artifact_files_list", `{"version":5}`}, {"artifact_files_list", `{"since":2}`}, {"artifact_comments", `{"version":4}`}} {
		if w := g.tool(call[0], "ask-own", call[1]); w.Code != 409 || !strings.Contains(w.Body.String(), "question_version") || !strings.Contains(w.Body.String(), "about version 3") {
			t.Fatalf("%v: %d %s", call, w.Code, w.Body)
		}
	}
	// The version goes away mid run: nothing is read in its place.
	mustExec(t, g.f.rig.db, `PRAGMA foreign_keys=OFF`)
	mustExec(t, g.f.rig.db, `DELETE FROM artifact_versions WHERE page_id=? AND version=3`, id)
	if w := g.tool("artifact_versions", "ask-own", `{}`); w.Code != 409 || !strings.Contains(w.Body.String(), "can't be read any more") {
		t.Fatalf("gone: %d %s", w.Code, w.Body)
	}
}

func TestAskInChat_VersionsThePersonMayNotAskAbout(t *testing.T) {
	g := newRunScopeRig(t)
	own := g.create(t, g.f.a.HumanUserID, "MEMBER", "ask-own")
	g.publishTo(t, "ask-own", 2)
	theirs := g.create(t, g.f.rig.adminID, "OWNER", "ask-theirs")
	g.grant(t, theirs, "user", g.f.a.HumanUserID, "read")
	h := g.router.pages
	for _, tc := range []struct {
		slug    string
		version int64
		err     error
		want    int64
	}{
		{slug: "ask-own", version: 0, want: 2}, {slug: "ask-own", version: 1, want: 1},
		{slug: "ask-own", version: 9, err: chatbridge.ErrPageAskVersion},
		{slug: "ask-theirs", version: 0, want: 1}, {slug: "ask-theirs", version: 7, err: chatbridge.ErrPageAskVersion},
		{slug: "ask-nowhere", version: 1, err: chatbridge.ErrPageChatAccess},
	} {
		page, err := h.ResolvePageAsk(t.Context(), g.f.receipt, tc.slug, tc.version)
		if !errors.Is(err, tc.err) || page.Version != tc.want {
			t.Errorf("%s v%d: %+v %v", tc.slug, tc.version, page, err)
		}
	}
	// The exact retry keeps its version; the message is about no other one.
	for i := 0; i < 2; i++ {
		if err := h.RecordPageAsk(t.Context(), g.f.receipt, g.f.a.MessageID, own, 1); err != nil {
			t.Fatal(i, err)
		}
	}
	if err := h.RecordPageAsk(t.Context(), g.f.receipt, g.f.a.MessageID, own, 2); !errors.Is(err, chatbridge.ErrPageChatAccess) {
		t.Fatalf("another version for the same message: %v", err)
	}
}

// Access taken from the person while the run works ends its reads.
func TestAskInChat_AccessRevokedMidRun(t *testing.T) {
	g := newRunScopeRig(t)
	id := g.create(t, g.f.rig.adminID, "OWNER", "ask-theirs")
	g.grant(t, id, "user", g.f.a.HumanUserID, "read")
	g.ask(t, id, 1)
	g.start(t)
	if w := g.tool("artifact_versions", "ask-theirs", `{}`); w.Code != 200 {
		t.Fatalf("read: %d %s", w.Code, w.Body)
	}
	mustExec(t, g.f.rig.db, `DELETE FROM page_grants WHERE page_id=?`, id)
	gone, missing := g.tool("artifact_versions", "ask-theirs", `{}`), g.tool("artifact_versions", "ask-nowhere", `{}`)
	if gone.Code == 200 || gone.Code != missing.Code || gone.Body.String() != missing.Body.String() {
		t.Fatalf("revoked %d %s, missing %d %s", gone.Code, gone.Body, missing.Code, missing.Body)
	}
}

// A Design is read in the version asked about and never changed.
func TestAskInChat_Design(t *testing.T) {
	g := newDesignRunRig(t)
	id := g.design(t, g.f.a.HumanUserID, "MEMBER", "ask-design")
	g.grant(t, id, "agent", g.f.a.AgentID, "write")
	g.ask(t, id, 0)
	g.start(t)
	if w := g.designTool("design_get", "ask-design", `{}`); w.Code != 200 {
		t.Fatalf("read: %d %s", w.Code, w.Body)
	}
	if w := g.designTool("design_apply", "ask-design", designRunOp); w.Code < 400 {
		t.Fatalf("write: %d %s", w.Code, w.Body)
	}
	// The question is about the live canvas: no saved version is read, and
	// the list names none.
	if w := g.designTool("design_get", "ask-design", `{"version":1}`); w.Code != 409 || !strings.Contains(w.Body.String(), "question_version") {
		t.Fatalf("an older version of a live canvas: %d %s", w.Code, w.Body)
	}
	if w := g.designTool("design_versions", "ask-design", `{}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"versions":[]`) {
		t.Fatalf("versions of a live canvas: %d %s", w.Code, w.Body)
	}
	// The person no longer opens the canvas: the shared version is not read instead.
	mustExec(t, g.f.rig.db, `UPDATE artifact_version_heads SET shared_version=1 WHERE page_id=?`, id)
	mustExec(t, g.f.rig.db, `UPDATE pages SET owner_user_id=? WHERE id=?`, g.f.rig.adminID, id)
	mustExec(t, g.f.rig.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES(?,'user',?,'read',?)`, id, g.f.a.HumanUserID, g.f.rig.adminID)
	if w := g.designTool("design_get", "ask-design", `{}`); w.Code < 400 {
		t.Fatalf("the shared version was read for the live canvas: %d %s", w.Code, w.Body)
	}
}

// What a question reads about its artifact names no other version: neither
// the version list nor the comments made on the others.
func TestAskInChat_OtherVersionsStayOut(t *testing.T) {
	g := newRunScopeRig(t)
	id := g.create(t, g.f.a.HumanUserID, "MEMBER", "ask-own")
	g.publishTo(t, "ask-own", 3)
	for _, version := range []int{2, 3} {
		mustExec(t, g.f.rig.db, `INSERT INTO artifact_project_comments(id,workspace_id,page_id,version,path,selector,quote,text,author,created_at) VALUES(?,?,?,?,'index.html','','',?,?,?)`,
			fmt.Sprintf("comment-v%d", version), g.f.a.WorkspaceID, id, version, fmt.Sprintf("note-on-v%d", version), g.f.a.HumanUserID, tsformat.Format(time.Now()))
	}
	mustExec(t, g.f.rig.db, `INSERT INTO artifact_project_comment_replies(id,comment_id,version,text,author,created_at,needs_clarification) VALUES('reply-v3','comment-v2',3,'fixed-in-v3',?,?,0)`, g.f.a.HumanUserID, tsformat.Format(time.Now()))
	g.ask(t, id, 2)
	g.start(t)
	for _, operation := range []string{"artifact_comments", "artifact_versions"} {
		w := g.tool(operation, "ask-own", `{}`)
		body := w.Body.String()
		if w.Code != 200 || !strings.Contains(body, "note-on-v2") || strings.Contains(body, "note-on-v3") || strings.Contains(body, "fixed-in-v3") {
			t.Fatalf("%s comments: %d %s", operation, w.Code, body)
		}
		var view struct {
			Versions  []struct{ Version int } `json:"versions"`
			Retention any                     `json:"retention_preview"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil || len(view.Versions) != 1 || view.Versions[0].Version != 2 || view.Retention != nil {
			t.Fatalf("%s versions: %+v %v", operation, view, err)
		}
	}
}

// The hold on a page is decided from the page's questions, never by reading
// the journal, and a damaged journal entry does not break it.
func TestAskInChat_LiveQuestionLookup(t *testing.T) {
	h, _, _, ws, user := newPagesFixture(t)
	mustExec(t, h.db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug,timeout_seconds) SELECT 'q-agent',workspace_id,id,'Q','q-agent',600 FROM crews WHERE id='crew-lookout'`)
	mustExec(t, h.db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('q-page',?,'q-page','Q',?,'{}'),('quiet',?,'quiet','Quiet',?,'{}')`, ws, user, ws, user)
	mustExec(t, h.db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('q-chat',?,'q-agent',?,'private')`, ws, user)
	mustExec(t, h.db, `INSERT INTO conversation_messages(id,session_id,agent_id,role,content,ts,author_user_id) VALUES('q-msg','q-chat','q-agent','user','why?',?,?)`, tsformat.Format(time.Now()), user)
	mustExec(t, h.db, `INSERT INTO craft_agent_message_documents(message_id,workspace_id,chat_id,human_user_id,page_id,source,created_at) VALUES('q-msg',?,'q-chat',?,'q-page','open_document',?)`, ws, user, tsformat.Format(time.Now()))
	start := func(id string, age time.Duration, payload string) {
		mustExec(t, h.db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,ts,entry_type,actor_type,summary,payload,trace_id) VALUES(?,?,'crew-lookout','q-agent',?,'run.started','system','test',?,?)`, id, ws, tsformat.Format(time.Now().Add(-age)), payload, id)
	}
	live := func(page string) bool {
		t.Helper()
		on, err := h.pageQuestionLive(t.Context(), ws, "crew-lookout", "q-agent", "", page)
		if err != nil {
			t.Fatal(err)
		}
		return on
	}
	start("damaged", 0, `{broken`)
	if live("q-page") || live("quiet") {
		t.Fatal("held without a run")
	}
	// The end was never recorded: the agent's 10 minutes and the margin.
	const payload = `{"chat_id":"q-chat","trigger_message_id":"q-msg"}`
	start("old", 26*time.Minute, payload)
	if live("q-page") {
		t.Fatal("held longer than the agent may run")
	}
	start("recent", 24*time.Minute, payload)
	if !live("q-page") || live("quiet") {
		t.Fatal("a running answer does not hold exactly its page")
	}
	rows, err := h.db.Query(`EXPLAIN QUERY PLAN `+pageQuestionLiveSQL, ws, "q-page", craftMessageDocumentOpen, "q-agent", "q-agent", "q-agent", "crew-lookout", 900)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	text := strings.Join(plan, "\n")
	d, s := strings.Index(text, "SEARCH d USING"), strings.Index(text, "SEARCH s USING INDEX idx_journal_run_started_chat")
	if d < 0 || s < d || strings.Contains(text, "SCAN d") || strings.Contains(text, "SCAN s") || strings.Contains(text, "SCAN e") {
		t.Fatalf("the lookup does not start from the page's question:\n%s", text)
	}
}

// A Panel Page: the agent that produces and edits it does neither while it
// answers a question about it; afterwards the question no longer stops it.
func TestAskInChat_PanelPageIsReadOnlyWhileAnswering(t *testing.T) {
	h, ws, crew, agent := pageInternalSaveFixture(t)
	h.SetProjectStore(&pages.ProjectStore{Directory: t.TempDir()})
	mustExec(t, h.db, `UPDATE crews SET autonomy_level='full' WHERE id=?`, crew)
	w := httptest.NewRecorder()
	h.InternalSave(w, hostCall(httptest.NewRequest("POST", "/", strings.NewReader(`{"workspace_id":"`+ws+`","crew_id":"`+crew+`","agent_id":"`+agent+`","name":"Health","panels":[{"id":"p1","schema":"status.v1","owner":"crew/eng-pages","producer":"agent/lead-pages","sla_seconds":30,"span":4}]}`))))
	if w.Code != 201 {
		t.Fatal(w.Body.String())
	}
	var id, user string
	if err := h.db.QueryRow(`SELECT id,(SELECT user_id FROM workspace_members WHERE workspace_id=pages.workspace_id LIMIT 1) FROM pages WHERE slug='health'`).Scan(&id, &user); err != nil {
		t.Fatal(err)
	}
	mustExec(t, h.db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('q-chat',?,?,?,'private')`, ws, agent, user)
	mustExec(t, h.db, `INSERT INTO conversation_messages(id,session_id,agent_id,role,content,ts,author_user_id) VALUES('q-msg','q-chat',?,'user','why?',?,?)`, agent, tsformat.Format(time.Now()), user)
	mustExec(t, h.db, `INSERT INTO craft_agent_message_documents(message_id,workspace_id,chat_id,human_user_id,page_id,source,created_at) VALUES('q-msg',?,'q-chat',?,?,'open_document',?)`, ws, user, id, tsformat.Format(time.Now()))
	project := func(operation string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"workspace_id": ws, "crew_id": crew, "agent_id": agent, "operation": operation, "slug": "health", "expected_revision": 0})
		r := httptest.NewRequest("POST", "/", bytes.NewReader(body))
		w := httptest.NewRecorder()
		h.InternalProject(w, r.WithContext(crewBoundCtx1222(ws, crew)))
		return w
	}
	push := func(by string) *httptest.ResponseRecorder {
		return pagesInternalPush(t, h, "health", map[string]any{"workspace_id": ws, "crew_id": crew, "agent_id": by, "panel": "p1", "data": map[string]any{"items": []any{map[string]any{"label": "API", "state": "ok"}}}})
	}
	run := func(entry string) {
		mustExec(t, h.db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,ts,entry_type,actor_type,summary,payload,trace_id) VALUES(?,?,?,?,?,?,'system','test','{"chat_id":"q-chat","trigger_message_id":"q-msg"}','q-run')`, entry, ws, crew, agent, tsformat.Format(time.Now()), entry)
	}
	run("run.started")
	for name, got := range map[string]*httptest.ResponseRecorder{"push": push(agent), "push without an agent": push(""), "project init": project("init"), "project read": project("read"), "project status": project("status")} {
		if got.Code != 403 || !strings.Contains(got.Body.String(), "question_read_only") {
			t.Errorf("%s while answering: %d %s", name, got.Code, got.Body)
		}
	}
	run("run.completed")
	seedScheduledRun(t, h.db, ws, crew, agent, "later-run")
	if got := project("init"); got.Code != 200 {
		t.Fatalf("init after the answer: %d %s", got.Code, got.Body)
	}
	// Whether the agent may push is again only its produce grant's business.
	if got := push(agent); strings.Contains(got.Body.String(), "question_read_only") {
		t.Fatalf("push after the answer: %d %s", got.Code, got.Body)
	}
}

// A Craft question is answered from the version it names, or not at all.
func TestAskInChat_CraftVersion(t *testing.T) {
	r := newChatRunSheetRigBefore(t, true, func(f *artifactPrincipalFixture) {
		page, err := f.pages.ResolvePageAsk(t.Context(), f.receipt, "@sheet-own", 1)
		if err != nil || page.Version != 1 {
			t.Fatalf("resolve: %+v %v", page, err)
		}
		if err := f.pages.RecordPageAsk(t.Context(), f.receipt, f.a.MessageID, "sheet-own", 1); err != nil {
			t.Fatal(err)
		}
	})
	e, err := r.attach(t)
	if err != nil || e.grant.Scope.ArtifactID != "sheet-own" || !e.chat.viaAgentFiles {
		t.Fatalf("attach: %+v %v", e, err)
	}
	if err := r.check(e); err != nil {
		t.Fatal(err)
	}
	mustExec(t, r.f.rig.db, `UPDATE artifact_version_heads SET latest_version=2 WHERE page_id='sheet-own'`)
	var refused craftNativeChatRefusal
	if err := r.check(e); !errors.As(err, &refused) || refused.reason != CraftSheetReasonQuestionVersion {
		t.Fatalf("a newer version was served: %v", err)
	}
}
