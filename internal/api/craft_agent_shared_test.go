package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
)

// share is the person's choice in Share, through the same endpoint; an empty
// level removes it.
func (r *craftCreateRig) share(t *testing.T, page, agent, level string) {
	t.Helper()
	if w := r.grant(t, r.a.HumanUserID, AuthKindSession, page, "agent", agent, level); w.Code != http.StatusOK {
		t.Fatalf("share %s %q: %d %s", agent, level, w.Code, w.Body)
	}
}

// grant is a grant change by user, signed in with kind; an empty level removes
// whatever the subject holds.
func (r *craftCreateRig) grant(t *testing.T, user, kind, page, subjectType, subject, level string) *httptest.ResponseRecorder {
	t.Helper()
	method, target, body := "PUT", "/", fmt.Sprintf(`{"subject_type":%q,"subject":%q,"level":%q}`, subjectType, subject, level)
	if level == "" {
		method, target, body = "DELETE", "/?subject_type="+subjectType+"&subject="+subject, ""
	}
	req := pagesRequest(t, method, target, r.a.WorkspaceID, user, "OWNER", body)
	req = req.WithContext(context.WithValue(req.Context(), ctxAuthKind, kind))
	req.SetPathValue("slug", "@"+page)
	w := httptest.NewRecorder()
	if level == "" {
		r.f.pages.DeleteGrant(w, req)
	} else {
		r.f.pages.PutGrant(w, req)
	}
	return w
}

func (r *craftCreateRig) publish(t *testing.T, page string) {
	t.Helper()
	mustExec(t, r.db, `UPDATE pages SET private_audience=0 WHERE id=?`, page)
}

func (r *craftCreateRig) documents(run string) string {
	return r.tools(run, map[string]any{"op": "documents"}).Body.String()
}

// Whatever the application: hidden without a share, read with Read and
// Propose, changed with Edit, refused from the next call once it is removed,
// in the same run.
func TestCraftAgentSharedDocumentFollowsTheGrant(t *testing.T) {
	for alias, tool := range map[string]string{"word": "insert_paragraph", "cad": "move", "fig": "text.set", "pdf": "page_rotate", "presentation": "text.set"} {
		t.Run(alias, func(t *testing.T) {
			r := newCraftCreateRig(t, nil)
			known, _ := craftapps.ByAlias(alias)
			if known.Format == craftapps.FormatFile {
				r.fileApp(t, craftCreateFileApp{app: known.ID, tool: tool})
			}
			page := r.create(t, alias, "Zahrada", "", "one").PageID
			if alias == "cad" {
				r.publish(t, page) // the same rules outside the private space
			}
			other := r.colleague(t)
			change := func(run string, base int64, request string) *httptest.ResponseRecorder {
				return other.tools(run, map[string]any{"op": "call", "doc": page, "tool": tool, "params": map[string]any{"text": "x"}, "base_version": base, "request_id": request})
			}
			versions := func(want int) {
				t.Helper()
				if n := r.count(t, `SELECT count(*) FROM artifact_versions WHERE page_id=?`, page); n != want {
					t.Fatalf("%d versions, want %d", n, want)
				}
			}
			other.ask(t, "none", nil)
			if got := other.documents("none"); strings.Contains(got, page) {
				t.Fatalf("shown without a share: %s", got)
			}
			other.refused(t, change("none", 1, "none"), craftagent.ReasonNotBound, "")

			for _, level := range []string{"read", "propose"} {
				r.share(t, page, other.a.AgentID, level)
				other.ask(t, level, nil)
				if got := other.documents(level); !strings.Contains(got, page) || !strings.Contains(got, `"source":"shared"`) || strings.Contains(got, `"write":true`) {
					t.Fatalf("%s: %s", level, got)
				}
				other.refused(t, change(level, 1, level), craftagent.ReasonConsent, "")
			}
			versions(1)

			r.share(t, page, other.a.AgentID, "write")
			other.ask(t, "edit", nil)
			if got := other.documents("edit"); !strings.Contains(got, page) || !strings.Contains(got, `"write":true`) {
				t.Fatalf("edit: %s", got)
			}
			if w := change("edit", 1, "first"); w.Code != 200 || !strings.Contains(w.Body.String(), `"saved"`) {
				t.Fatalf("edit: %d %s", w.Code, w.Body)
			}
			versions(2)

			// The same run, right after the share is gone.
			r.share(t, page, other.a.AgentID, "")
			if w := change("edit", 2, "second"); w.Code < 400 {
				t.Fatalf("changed after the share was removed: %d %s", w.Code, w.Body)
			}
			if got := other.documents("edit"); strings.Contains(got, page) {
				t.Fatalf("still shown: %s", got)
			}
			versions(2)
		})
	}
}

// Lowering Edit to Read in the middle of a run stops changes too.
func TestCraftAgentSharedEditLoweredMidRun(t *testing.T) {
	r := newCraftCreateRig(t, nil)
	page := r.create(t, "word", "Zahrada", "", "one").PageID
	other := r.colleague(t)
	r.share(t, page, other.a.AgentID, "write")
	other.ask(t, "run", nil)
	if w := other.write("run", page, 1, "first"); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	r.share(t, page, other.a.AgentID, "read")
	if w := other.write("run", page, 2, "second"); w.Code < 400 {
		t.Fatalf("changed with Read: %d %s", w.Code, w.Body)
	}
}

// The owner's open document with "Allow agent edits" off is only read in that
// message, also with Edit. A crew's document is never changed directly.
func TestCraftAgentSharedEditLimits(t *testing.T) {
	r := newCraftCreateRig(t, nil)
	page := r.create(t, "word", "Zahrada", "", "one").PageID
	r.publish(t, page)
	other := r.colleague(t)
	r.share(t, page, other.a.AgentID, "write")
	other.ask(t, "off", func(ctx context.Context, receipt *chataudience.Receipt, message string) error {
		return r.f.pages.RecordCraftMessageDocument(ctx, receipt, message, page, craftMessageDocumentOpen, 0)
	})
	if n := r.count(t, `SELECT count(*) FROM craft_agent_message_documents WHERE message_id='off-message'`); n != 1 {
		t.Fatal("the open document was not recorded, so this proves nothing")
	}
	other.refused(t, other.write("off", page, 1, "off"), craftagent.ReasonConsent, "")

	mustExec(t, r.db, `INSERT INTO crew_shared_documents(page_id,workspace_id,crew_id,source_sha256,application,state,created_by) VALUES(?,?,?,?,'wordcraft','ready',?)`, page, r.a.WorkspaceID, r.a.CrewID, strings.Repeat("d", 64), r.a.HumanUserID)
	other.ask(t, "crew", nil)
	if w := other.write("crew", page, 1, "crew"); w.Code < 400 {
		t.Fatalf("a crew's document was changed directly: %d %s", w.Code, w.Body)
	}
	if n := r.count(t, `SELECT count(*) FROM artifact_versions WHERE page_id=?`, page); n != 1 {
		t.Fatalf("%d versions", n)
	}
}

// Only the owner's own chat: a share by the owner says nothing about a
// document of somebody else, and an agent shares nothing.
func TestCraftAgentSharedOnlyByAndForTheOwner(t *testing.T) {
	r := newCraftCreateRig(t, nil)
	page := r.create(t, "word", "Zahrada", "", "one").PageID
	r.publish(t, page)
	other := r.colleague(t)
	r.share(t, page, other.a.AgentID, "write")
	if got, err := r.f.pages.craftSharedDocuments(t.Context(), r.a.WorkspaceID, "somebody-else", other.a.AgentID, ""); err != nil || len(got) != 0 {
		t.Fatalf("in another person's chat: %+v %v", got, err)
	}
	if got, err := r.f.pages.craftSharedDocuments(t.Context(), r.a.WorkspaceID, r.a.HumanUserID, r.a.AgentID, ""); err != nil || len(got) != 0 {
		t.Fatalf("another agent: %+v %v", got, err)
	}

	req := pagesRequest(t, "PUT", "/", r.a.WorkspaceID, r.a.HumanUserID, "OWNER", fmt.Sprintf(`{"subject_type":"agent","subject":%q,"level":"write"}`, r.a.AgentID))
	req = req.WithContext(context.WithValue(context.WithValue(req.Context(), ctxInternalTokenWS, r.a.WorkspaceID), ctxInternalTokenCrew, r.a.CrewID))
	req.SetPathValue("slug", "@"+page)
	w := httptest.NewRecorder()
	r.f.pages.PutGrant(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("an agent shared: %d %s", w.Code, w.Body)
	}

	// A person who lost the document lends nothing any more.
	mustExec(t, r.db, `UPDATE pages SET owner_user_id=NULL, owner_crew_id=? WHERE id=?`, r.a.CrewID, page)
	other.ask(t, "gone", nil)
	if w := other.write("gone", page, 1, "gone"); w.Code < 400 {
		t.Fatalf("changed a document the person no longer owns: %d %s", w.Code, w.Body)
	}
}

// The switch beside the chat and the open document follow the same share.
func TestCraftAgentSharedAccessAdvice(t *testing.T) {
	r := newCraftCreateRig(t, nil)
	page := r.create(t, "word", "Zahrada", "", "one").PageID
	other := r.colleague(t)
	advice := func() string {
		req := httptest.NewRequest(http.MethodGet, "/?chat_id="+other.a.ChatID, nil).WithContext(r.person(r.a.HumanUserID, r.source))
		req.SetPathValue("slug", "@"+page)
		w := httptest.NewRecorder()
		r.m.human.agentAccess(w, req)
		return w.Body.String()
	}
	open := func() error {
		_, err := r.f.pages.OpenCraftPage(t.Context(), other.f.receipt, chatqueue.OpenDocumentRequest{PageID: page})
		return err
	}
	for _, step := range []struct {
		level   string
		allowed bool
		opens   bool
	}{{"", false, true}, {"read", false, true}, {"write", true, true}} {
		if step.level != "" {
			r.share(t, page, other.a.AgentID, step.level)
		}
		if got := advice(); strings.Contains(got, `"default_allowed":true`) != step.allowed {
			t.Errorf("%q: %s", step.level, got)
		}
		if err := open(); (err == nil) != step.opens {
			t.Errorf("%q: open: %v", step.level, err)
		}
	}
}

// A private document stays private: only its owner, in the browser, and only
// for a named live agent.
func TestCraftAgentPrivateShareIsTheOwnersAlone(t *testing.T) {
	r := newCraftCreateRig(t, nil)
	page := r.create(t, "word", "Tajná nabídka", "", "one").PageID
	other := r.colleague(t)
	agent := other.a.AgentID
	pagesSeedUser(t, r.f.pages, r.a.WorkspaceID, "ws-owner", "ws-owner@example.com", "OWNER")
	pagesSeedUser(t, r.f.pages, r.a.WorkspaceID, "ws-admin", "ws-admin@example.com", "ADMIN")
	pagesSeedUser(t, r.f.pages, r.a.WorkspaceID, "ws-member", "ws-member@example.com", "MEMBER")
	refused := func(name string, w *httptest.ResponseRecorder, code int) {
		t.Helper()
		if w.Code != code {
			t.Errorf("%s: %d %s, want %d", name, w.Code, w.Body, code)
		}
	}
	owner := r.a.HumanUserID
	for _, level := range []string{"read", "write"} {
		refused("a person", r.grant(t, owner, AuthKindSession, page, "user", "ws-member", level), 409)
		refused("a crew", r.grant(t, owner, AuthKindSession, page, "crew", r.a.CrewID, level), 409)
		refused("the workspace", r.grant(t, owner, AuthKindSession, page, "workspace", "", level), 409)
		refused("a token", r.grant(t, owner, AuthKindCLIToken, page, "agent", agent, level), 403)
		for _, user := range []string{"ws-owner", "ws-admin", "ws-member"} {
			if w := r.grant(t, user, AuthKindSession, page, "agent", agent, level); w.Code < 400 {
				t.Errorf("%s shared: %d %s", user, w.Code, w.Body)
			}
		}
	}
	refused("produce", r.grant(t, owner, AuthKindSession, page, "agent", agent, "produce"), 409)
	mustExec(t, r.db, `UPDATE agents SET expired_at='2026-12-01T00:00:00Z' WHERE id=?`, agent)
	refused("an agent that is gone", r.grant(t, owner, AuthKindSession, page, "agent", agent, "read"), 400)
	mustExec(t, r.db, `UPDATE agents SET expired_at=NULL WHERE id=?`, agent)
	if n := r.count(t, `SELECT count(*) FROM page_grants WHERE page_id=?`, page); n != 0 {
		t.Fatalf("%d grants were stored", n)
	}

	r.share(t, page, agent, "write")
	if n := r.count(t, `SELECT private_audience FROM pages WHERE id=?`, page); n != 1 {
		t.Fatal("the document left the private space")
	}
	refused("a token removes", r.grant(t, owner, AuthKindCLIToken, page, "agent", agent, ""), 403)
	for _, user := range []string{"ws-owner", "ws-admin"} {
		if w := r.grant(t, user, AuthKindSession, page, "agent", agent, ""); w.Code < 400 {
			t.Errorf("%s removed the share: %d", user, w.Code)
		}
	}
	// The owner sees it in Share.
	list := pagesRequest(t, "GET", "/", r.a.WorkspaceID, owner, "OWNER", "")
	list = list.WithContext(context.WithValue(list.Context(), ctxAuthKind, AuthKindSession))
	list.SetPathValue("slug", "@"+page)
	w := httptest.NewRecorder()
	r.f.pages.ListGrants(w, list)
	if w.Code != 200 || !strings.Contains(w.Body.String(), agent) || !strings.Contains(w.Body.String(), `"live":true`) {
		t.Fatalf("the owner's list: %d %s", w.Code, w.Body)
	}
	r.share(t, page, agent, "")

	// Adding and removing are recorded, without the document's name.
	rows, err := r.db.Query(`SELECT entry_type,summary,payload,actor_id FROM journal_entries WHERE entry_type IN ('page.grant_added','page.grant_removed') ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var kinds []string
	for rows.Next() {
		var kind, summary, payload, actor string
		if err := rows.Scan(&kind, &summary, &payload, &actor); err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, kind)
		if actor != owner || !strings.Contains(payload, page) || strings.Contains(summary+payload, "nabidka") || strings.Contains(summary+payload, "nabídka") || strings.Contains(payload, `"page":`) {
			t.Errorf("%s by %s: %s %s", kind, actor, summary, payload)
		}
	}
	if fmt.Sprint(kinds) != "[page.grant_added page.grant_removed]" {
		t.Fatalf("recorded %v", kinds)
	}
}

// Edit on a private document counts only for a message the owner wrote in
// their own private chat with that agent.
func TestCraftAgentPrivateShareOnlyInTheOwnersChat(t *testing.T) {
	r := newCraftCreateRig(t, nil)
	page := r.create(t, "word", "Zahrada", "", "one").PageID
	other := r.colleague(t)
	r.share(t, page, other.a.AgentID, "write")
	run := *other.a
	other.ask(t, "own", nil)
	run.RunID, run.MessageID = "own", "own-message"
	sees := func(a artifactRunAuthority) bool {
		t.Helper()
		got, err := r.f.pages.craftSharedOfRun(t.Context(), &a, "")
		if err != nil {
			t.Fatal(err)
		}
		return len(got) == 1
	}
	if !sees(run) {
		t.Fatal("not found in the owner's own chat, so this proves nothing")
	}
	unattended := run
	unattended.Unattended = true
	person, message := run, run
	person.HumanUserID, message.MessageID = "somebody-else", "no-such-message"
	for name, a := range map[string]artifactRunAuthority{"without a person": unattended, "another person": person, "no message of the owner": message} {
		if sees(a) {
			t.Errorf("%s: found", name)
		}
	}
	for name, change := range map[string][2]string{
		"group chat":        {`UPDATE chats SET visibility='group' WHERE id='colleague-chat'`, `UPDATE chats SET visibility='private' WHERE id='colleague-chat'`},
		"another agent's":   {`UPDATE chats SET origin='AGENT' WHERE id='colleague-chat'`, `UPDATE chats SET origin=NULL WHERE id='colleague-chat'`},
		"routine":           {`UPDATE chats SET origin='ROUTINE' WHERE id='colleague-chat'`, `UPDATE chats SET origin=NULL WHERE id='colleague-chat'`},
		"somebody's words":  {`UPDATE conversation_messages SET author_user_id=NULL WHERE id='own-message'`, `UPDATE conversation_messages SET author_user_id='` + r.a.HumanUserID + `' WHERE id='own-message'`},
		"archived document": {`UPDATE pages SET archived_at='2026-12-20T00:00:00Z' WHERE id='` + page + `'`, `UPDATE pages SET archived_at=NULL WHERE id='` + page + `'`},
	} {
		mustExec(t, r.db, change[0])
		if sees(run) {
			t.Errorf("%s: found", name)
		}
		mustExec(t, r.db, change[1])
		if !sees(run) {
			t.Fatalf("after %s: not found", name)
		}
	}
	// Every other way an agent uses its grants knows nothing of it.
	rec, err := r.f.pages.loadPageForRead(withDelegationUser(t.Context(), r.a.HumanUserID), r.a.WorkspaceID, "@"+page)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := r.f.pages.agentGrants(t.Context(), r.a.WorkspaceID, rec, other.a.AgentID); err != nil || len(got) != 0 {
		t.Fatalf("outside the owner's chat: %+v %v", got, err)
	}
	// The next owner did not share it.
	mustExec(t, r.db, `UPDATE page_grants SET level='read' WHERE page_id=?`, page)
	pagesSeedUser(t, r.f.pages, r.a.WorkspaceID, "next-owner", "next-owner@example.com", "OWNER")
	mustExec(t, r.db, `UPDATE pages SET owner_user_id='next-owner' WHERE id=?`, page)
	if got, err := r.f.pages.craftSharedDocuments(t.Context(), r.a.WorkspaceID, "next-owner", other.a.AgentID, ""); err != nil || len(got) != 0 {
		t.Fatalf("after a change of owner: %+v %v", got, err)
	}
}

// Leaving the workspace ends it, and so does the end of the agent.
func TestCraftAgentPrivateShareEndsWithThePersonOrAgent(t *testing.T) {
	for name, end := range map[string]string{
		"person": `UPDATE workspace_members SET access_mode='restricted' WHERE user_id=?`,
		"agent":  `UPDATE agents SET deleted_at='2026-12-20T00:00:00Z' WHERE id=?`,
	} {
		t.Run(name, func(t *testing.T) {
			r := newCraftCreateRig(t, nil)
			page := r.create(t, "word", "Zahrada", "", "one").PageID
			other := r.colleague(t)
			r.share(t, page, other.a.AgentID, "write")
			other.ask(t, "run", nil)
			if w := other.write("run", page, 1, "first"); w.Code != 200 {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			id := other.a.AgentID
			if name == "person" {
				id = r.a.HumanUserID
			}
			mustExec(t, r.db, end, id)
			if w := other.write("run", page, 2, "second"); w.Code < 400 {
				t.Fatalf("changed afterwards: %d %s", w.Code, w.Body)
			}
			if n := r.count(t, `SELECT count(*) FROM artifact_versions WHERE page_id=?`, page); n != 2 {
				t.Fatalf("%d versions", n)
			}
		})
	}
}

// Attached with "Allow agent edits", a private document is changed for that
// message also by an agent that otherwise only reads it.
func TestCraftAgentPrivateReadAndAttached(t *testing.T) {
	r := newCraftCreateRig(t, nil)
	page := r.create(t, "word", "Zahrada", "", "one").PageID
	other := r.colleague(t)
	r.share(t, page, other.a.AgentID, "read")
	other.ask(t, "handed", func(ctx context.Context, receipt *chataudience.Receipt, message string) error {
		return r.f.pages.RecordArtifactRefs(ctx, receipt, message, []string{page})
	})
	if w := other.write("handed", page, 1, "one"); w.Code != 200 {
		t.Fatalf("handed over: %d %s", w.Code, w.Body)
	}
	other.ask(t, "later", nil)
	other.refused(t, other.write("later", page, 2, "two"), craftagent.ReasonConsent, "")
}

// What the agent is told never says whether a document exists: one that does
// not, one it was not given and one of another person get the same bytes, and
// the hint names the way that works for a person's own document.
func TestCraftAgentRefusalDoesNotTellADocumentExists(t *testing.T) {
	for alias, tool := range map[string]string{"word": "insert_paragraph", "sheet": "set_cells", "cad": "move"} {
		t.Run(alias, func(t *testing.T) {
			r := newCraftCreateRig(t, nil)
			if known, _ := craftapps.ByAlias(alias); known.Format == craftapps.FormatFile {
				r.fileApp(t, craftCreateFileApp{app: known.ID, tool: tool})
			}
			private := r.create(t, alias, "Private", "", "one").PageID
			open := r.create(t, alias, "Open", "", "two").PageID
			r.publish(t, open)
			foreign := r.create(t, alias, "Foreign", "", "three").PageID
			mustExec(t, r.db, `INSERT INTO users(id,email,full_name) VALUES('someone-else','else@example.test','Else')`)
			mustExec(t, r.db, `UPDATE pages SET owner_user_id='someone-else' WHERE id=?`, foreign)
			other := r.colleague(t)
			for _, body := range []map[string]any{
				{"op": "tools"},
				{"op": "call", "tool": "inspect", "params": map[string]any{}},
				{"op": "call", "tool": tool, "params": map[string]any{}, "base_version": 1, "request_id": "write"},
				{"op": "undo", "version": 1, "request_id": "undo"},
			} {
				ask := func(page string) *httptest.ResponseRecorder {
					body["doc"] = page
					return other.tools(other.a.RunID, body)
				}
				missing := ask("cdoesnotexist000000000000")
				other.refused(t, missing, craftagent.ReasonNotBound, "choose Share and give you Edit")
				for name, page := range map[string]string{"private": private, "open": open, "foreign": foreign} {
					if got := ask(page); got.Code != missing.Code || got.Body.String() != missing.Body.String() {
						t.Errorf("%v, %s: %d %s, a missing one: %d %s", body["op"], name, got.Code, got.Body, missing.Code, missing.Body)
					}
				}
			}
		})
	}
}

// The switch names Share to the owner exactly while giving Edit there would
// turn it on.
func TestCraftAgentAccessNamesShareToTheOwner(t *testing.T) {
	r := newCraftCreateRig(t, nil)
	page := r.create(t, "word", "Zahrada", "", "one").PageID
	r.publish(t, page)
	other := r.colleague(t)
	advice := func() (out craftNativeAgentAccessResponse) {
		req := httptest.NewRequest(http.MethodGet, "/?chat_id="+other.a.ChatID, nil).WithContext(r.person(r.a.HumanUserID, r.source))
		req.SetPathValue("slug", "@"+page)
		w := httptest.NewRecorder()
		r.m.human.agentAccess(w, req)
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return out
	}
	for _, level := range []string{"", "read"} {
		if level != "" {
			r.share(t, page, other.a.AgentID, level)
		}
		if got := advice(); got.Allowed || got.Detail != craftSheetDetailShareEdit || !strings.Contains(got.Message, "Open Share and give it Edit") {
			t.Errorf("%q: %+v", level, got)
		}
	}
	r.share(t, page, other.a.AgentID, "write")
	if got := advice(); !got.Allowed || got.Detail != "" {
		t.Errorf("with Edit: %+v", got)
	}
	// Where Edit in Share would not help, Share is not offered.
	rec := &pageRecord{ID: page, OwnerUserID: r.a.HumanUserID}
	for name, c := range map[string]struct {
		change func(*pageRecord)
		opens  bool
	}{
		"own":               {func(*pageRecord) {}, true},
		"someone else's":    {func(p *pageRecord) { p.OwnerUserID = "someone-else" }, false},
		"a crew's":          {func(p *pageRecord) { p.OwnerCrewID = "crew" }, false},
		"private in folder": {func(p *pageRecord) { p.PrivateAudience, p.FolderID = true, "folder" }, false},
	} {
		p := *rec
		c.change(&p)
		if opens, err := r.f.pages.craftShareOpensEdits(t.Context(), r.a.WorkspaceID, r.a.HumanUserID, &p); err != nil || opens != c.opens {
			t.Errorf("%s: %v %v", name, opens, err)
		}
	}
}
