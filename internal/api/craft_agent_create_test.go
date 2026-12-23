package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// craftCreateWord writes one paragraph: the document before it and the call, as JSON.
// onWrite runs while the change is being made.
type craftCreateWord struct {
	craftAgentReadingWord
	onWrite func()
}

func (craftCreateWord) EngineTools(context.Context, craftagent.Document) ([]craftagent.EngineTool, error) {
	return []craftagent.EngineTool{{Name: "document.inspect"}, {Name: "text.newParagraph"}}, nil
}
func (a craftCreateWord) Write(_ context.Context, _ craftagent.Document, call craftagent.Call, current []byte) (craftagent.Candidate, error) {
	if a.onWrite != nil {
		a.onWrite()
	}
	return craftagent.Candidate{Bytes: []byte("{\"was\":" + string(current) + ",\"call\":" + string(call.Params) + "}"), Changes: []craftagent.Change{{}}}, nil
}

type craftCreateRig struct {
	*chatRunSheetRig
	db     *sql.DB
	files  map[string][]byte
	writer func() // set by a test: runs in the middle of a change
	saving func() // set by a test: runs in a save, before its transaction
}

// newCraftCreateRig is a run of the person's plain message in their private
// chat: nothing attached, Word and Sheet installed, stand-in engines.
func newCraftCreateRig(t *testing.T, before func(*artifactPrincipalFixture)) *craftCreateRig {
	t.Helper()
	r := &craftCreateRig{chatRunSheetRig: newChatRunSheetRigBefore(t, true, func(f *artifactPrincipalFixture) {
		// Creating takes MANAGER or the page.create capability, as for an App.
		mustExec(t, f.rig.db, `UPDATE workspace_members SET role='MANAGER' WHERE workspace_id=? AND user_id=?`, f.a.WorkspaceID, f.a.HumanUserID)
		mustExec(t, f.rig.db, `INSERT OR IGNORE INTO crew_members(id,crew_id,user_id,role) VALUES('create-member',?,?,'MEMBER')`, f.a.CrewID, f.a.HumanUserID)
		source := f.receipt.OriginalCredential()
		receipt, err := NewInternalHandler(f.rig.db, "synthetic-chatrun-master", newTestLogger()).originalHumanChatReceipt(t.Context(), f.a.ChatID, f.a.HumanUserID, nil, &source)
		if err != nil || receipt == nil {
			t.Fatalf("receipt: %v", err)
		}
		f.receipt = receipt
		if before != nil {
			before(f)
		}
	}), files: map[string][]byte{}}
	r.db = r.f.rig.db
	// Saving needs full sync on whichever pooled connection it gets.
	const pool = 8
	r.db.SetMaxOpenConns(pool)
	r.db.SetMaxIdleConns(pool)
	var conns []*sql.Conn
	for i := 0; i < pool; i++ {
		conn, err := r.db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err = conn.ExecContext(t.Context(), `PRAGMA synchronous=FULL`); err != nil {
			t.Fatal(err)
		}
		conns = append(conns, conn)
	}
	for _, conn := range conns {
		_ = conn.Close()
	}
	writer := journal.NewWriter(r.db, newTestLogger(), journal.WriterOptions{ChainKey: []byte(artifactRunChainKey), FlushSize: 1})
	t.Cleanup(func() { _ = writer.Close() })
	r.f.pages.journal = writer
	reg := &craftagent.Registry{}
	if err := reg.Register(craftCreateWord{onWrite: func() {
		if r.writer != nil {
			r.writer()
		}
	}}); err != nil {
		t.Fatal(err)
	}
	r.m.config.CraftAgents = reg
	mustExec(t, r.db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('ffo_create_word','ff_craft_agent_tools_wordcraft',?,1)`, r.a.WorkspaceID)
	pin := mooring.NativeStoreConfig{EngineRevision: strings.Repeat("a", 40), EngineSHA256: strings.Repeat("b", 64), EditorBundle: strings.Repeat("c", 64)}
	word, sheet := pin, pin
	word.Application, word.Validate = craftapps.Word, func(context.Context, []byte) error {
		if r.saving != nil {
			r.saving()
		}
		return nil
	}
	sheet.Application, sheet.Format, sheet.Validate = craftapps.Sheet, mooring.NativeFormatWorkbook, craftWorkbookValidate
	d := r.m.documents
	d.mu.Lock()
	d.applications[craftapps.Word] = craftNativeApplication{Store: word}
	d.applications[craftapps.Sheet] = craftNativeApplication{Store: sheet}
	d.profiles = map[string]CraftNativeDocumentProfile{craftapps.Word: {Application: craftapps.Word, Engine: craftAgentTestEngine{}}, craftapps.Sheet: {Application: craftapps.Sheet}}
	d.mu.Unlock()
	d.wordImport = func(_ context.Context, data []byte, ext string) ([]byte, error) {
		if !strings.HasPrefix(string(data), "PK") {
			return nil, errors.New("not a Word file")
		}
		return []byte(`{"word":1}`), nil
	}
	r.f.pages.crewFiles = func(_ context.Context, _ string, file string) (io.ReadCloser, error) {
		data, ok := r.files[path.Base(file)]
		if !ok {
			return nil, &artifactSourceError{code: "source_not_found", message: "No such file."}
		}
		return io.NopCloser(strings.NewReader(string(data))), nil
	}
	return r
}

func (r *craftCreateRig) tools(run string, body map[string]any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/craft-native/agent-tools", strings.NewReader(string(raw)))
	req.Header.Set("Authorization", "Bearer "+internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(r.f.pages.artifactMasterToken, r.a.WorkspaceID, r.a.CrewID), r.a.WorkspaceID, r.a.AgentID, run))
	ctx := context.WithValue(context.WithValue(req.Context(), ctxInternalTokenWS, r.a.WorkspaceID), ctxInternalTokenCrew, r.a.CrewID)
	w := httptest.NewRecorder()
	r.m.craftAgentTools(w, req.WithContext(ctx))
	return w
}

func (r *craftCreateRig) create(t *testing.T, app, name, source, request string) craftCreated {
	t.Helper()
	w := r.tools(r.a.RunID, map[string]any{"op": "create", "app": app, "name": name, "source": source, "request_id": request})
	var out craftCreated
	if (w.Code != http.StatusCreated && w.Code != http.StatusOK) || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.PageID == "" {
		t.Fatalf("create %s: %d %s", app, w.Code, w.Body)
	}
	return out
}

func (r *craftCreateRig) refused(t *testing.T, w *httptest.ResponseRecorder, reason, contains string) {
	t.Helper()
	var out struct {
		Refusal craftagent.Refusal `json:"refusal"`
	}
	if json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Refusal.Reason != reason || !strings.Contains(w.Body.String(), contains) {
		t.Fatalf("answer %d %s, want %s with %q", w.Code, w.Body, reason, contains)
	}
}

func (r *craftCreateRig) count(t *testing.T, query string, args ...any) (n int) {
	t.Helper()
	if err := r.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// write is one change of a document by a run; the version it was made on is base.
func (r *craftCreateRig) write(run, page string, base int64, request string) *httptest.ResponseRecorder {
	return r.tools(run, map[string]any{"op": "call", "doc": page, "tool": "insert_paragraph", "params": map[string]any{"text": "x"}, "base_version": base, "request_id": request})
}

// next is the run of the person's next message in the same chat, nothing attached.
func (r *craftCreateRig) next(t *testing.T, run, message string) {
	t.Helper()
	mustExec(t, r.db, `INSERT INTO conversation_messages(id,session_id,agent_id,role,content,author_user_id) VALUES(?,?,?,'user','Go on',?)`, message, r.a.ChatID, r.a.AgentID, r.a.HumanUserID)
	if code := artifactRefsStartRun(t, r.f, run, message); code != 201 {
		t.Fatalf("run %s: %d", run, code)
	}
}

// person is the signed-in owner, as their browser sends it.
func (r *craftCreateRig) person(user string, source *auth.OriginalCredential) context.Context {
	u := &AuthUser{ID: user, SessionID: source.ID, OriginalCredential: source}
	ctx := context.WithValue(context.WithValue(context.WithValue(context.Background(), ctxUser, u), ctxAuthKind, AuthKindSession), ctxWorkspaceID, r.a.WorkspaceID)
	return auth.WithOriginalCredential(ctx, *source)
}

func (r *craftCreateRig) edits(ctx context.Context, page, chat string, allowed bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(fmt.Sprintf(`{"chat_id":%q,"allowed":%v}`, chat, allowed))).WithContext(ctx)
	req.SetPathValue("slug", "@"+page)
	w := httptest.NewRecorder()
	r.m.human.setAgentAccess(w, req)
	return w
}

func TestCraftAgentCreatesWordAndSheet(t *testing.T) {
	for _, app := range []string{"word", "sheet"} {
		t.Run(app, func(t *testing.T) {
			r := newCraftCreateRig(t, nil)
			made := r.create(t, app, "Nabídka zahrada", "", "one")
			if made.Status != "created" || made.Version != 1 || made.Existing || made.Name != "Nabídka zahrada" || made.URL == "" {
				t.Fatalf("%+v", made)
			}
			if n := r.count(t, `SELECT count(*) FROM pages p JOIN artifact_project_origins o ON o.page_id=p.id JOIN craft_agent_created_documents c ON c.page_id=p.id
 WHERE p.id=? AND p.owner_user_id=? AND p.private_audience=1 AND p.folder_id IS NULL AND p.owner_crew_id IS NULL AND o.agent_id=? AND o.chat_id=? AND c.state='ready'`, made.PageID, r.a.HumanUserID, r.a.AgentID, r.a.ChatID); n != 1 {
				t.Fatal("the document is not the person's private one with its origin")
			}
			if n := r.count(t, `SELECT count(*) FROM artifact_versions WHERE page_id=? AND version=1 AND actor=?`, made.PageID, "agent:"+r.a.AgentID); n != 1 {
				t.Fatal("version 1 does not name the agent")
			}
			if n := r.count(t, `SELECT count(*) FROM page_grants WHERE page_id=?`, made.PageID); n != 0 {
				t.Fatal("a new document was shared")
			}
			if n := r.count(t, `SELECT count(*) FROM artifact_chat_refs WHERE page_id=? AND chat_id=?`, made.PageID, r.a.ChatID); n != 1 {
				t.Fatal("the document is not in the chat")
			}
			if n := r.count(t, `SELECT count(*) FROM mooring_edit_leases WHERE page_id=? AND actor_id<>''`, made.PageID); n != 0 {
				t.Fatal("somebody still holds the new document")
			}
			// The same request is the same document, another use of its id is refused.
			again := r.create(t, app, "Nabídka zahrada", "", "one")
			if !again.Existing || again.PageID != made.PageID || r.count(t, `SELECT count(*) FROM craft_agent_created_documents`) != 1 {
				t.Fatalf("a repeated request made another document: %+v", again)
			}
			r.refused(t, r.tools(r.a.RunID, map[string]any{"op": "create", "app": app, "name": "Jiná", "request_id": "one"}), craftagent.ReasonRequestReused, "")
			list := r.tools(r.a.RunID, map[string]any{"op": "documents"})
			if !strings.Contains(list.Body.String(), made.PageID) || !strings.Contains(list.Body.String(), `"source":"created","write":true`) {
				t.Fatalf("documents: %s", list.Body)
			}
		})
	}
}

func TestCraftAgentCreatesFromItsOwnFile(t *testing.T) {
	r := newCraftCreateRig(t, nil)
	r.files["costs.xlsx"] = craftTestWorkbook(t, "xlsx", "costs")
	r.files["notes.txt"] = []byte("x")
	r.files["broken.docx"] = []byte("x")
	made := r.create(t, "sheet", "", "/crew/shared/costs.xlsx", "one")
	if made.Name != "costs" || made.Version != 1 {
		t.Fatalf("%+v", made)
	}
	for source, contains := range map[string]string{
		"/crew/shared/notes.txt":    "wrong_kind",
		"/crew/shared/missing.docx": "source_not_found",
		"/crew/shared/broken.docx":  "unreadable",
		"/etc/costs.docx":           "",
		"/output/other/costs.docx":  "",
	} {
		r.refused(t, r.tools(r.a.RunID, map[string]any{"op": "create", "app": "word", "name": "x", "source": source, "request_id": path.Base(source) + "-r"}), craftagent.ReasonSource, contains)
	}
	if n := r.count(t, `SELECT count(*) FROM craft_agent_created_documents`); n != 1 {
		t.Fatalf("%d documents after refused files", n)
	}
}

// The agent fills its document, goes on in the next message with nothing
// attached, and stops when the person turns its edits off, until they turn
// them on again.
func TestCraftAgentGoesOnWithItsDocumentUntilTurnedOff(t *testing.T) {
	r := newCraftCreateRig(t, nil)
	made := r.create(t, "word", "Zápis", "", "one")
	if w := r.write(r.a.RunID, made.PageID, 1, "fill"); w.Code != 200 || !strings.Contains(w.Body.String(), `"saved"`) {
		t.Fatalf("fill: %d %s", w.Code, w.Body)
	}
	r.next(t, "run-next", "message-next")
	if w := r.write("run-next", "", 2, "go-on"); w.Code != 200 || !strings.Contains(w.Body.String(), `"saved"`) {
		t.Fatalf("next message: %d %s", w.Code, w.Body)
	}
	person := r.person(r.a.HumanUserID, r.source)
	if w := r.edits(person, made.PageID, r.a.ChatID, false); w.Code != 200 || !strings.Contains(w.Body.String(), `"edits_on":false`) {
		t.Fatalf("off: %d %s", w.Code, w.Body)
	}
	for _, run := range []string{"run-next", "run-after"} {
		if run == "run-after" {
			r.next(t, run, "message-after")
		}
		r.refused(t, r.write(run, made.PageID, 3, "no-"+run), craftagent.ReasonConsent, "")
	}
	if n := r.count(t, `SELECT latest_version FROM artifact_version_heads WHERE page_id=?`, made.PageID); n != 3 {
		t.Fatalf("version %d after edits were turned off, want 3", n)
	}
	get := httptest.NewRequest(http.MethodGet, "/?chat_id="+r.a.ChatID, nil).WithContext(person)
	get.SetPathValue("slug", "@"+made.PageID)
	w := httptest.NewRecorder()
	r.m.human.agentAccess(w, get)
	if !strings.Contains(w.Body.String(), `"created_by_agent":true`) || !strings.Contains(w.Body.String(), `"edits_on":false`) || !strings.Contains(w.Body.String(), `"allowed":false`) {
		t.Fatalf("access: %s", w.Body)
	}
	// Off survives the same choice again, and only a real change is audited.
	r.edits(person, made.PageID, r.a.ChatID, false)
	if n := r.count(t, `SELECT count(*) FROM audit_logs WHERE action='artifact.agent_edits.update' AND entity_id=?`, made.PageID); n != 1 {
		t.Fatalf("%d audit lines", n)
	}
	if w := r.edits(person, made.PageID, r.a.ChatID, true); w.Code != 200 {
		t.Fatalf("on: %d %s", w.Code, w.Body)
	}
	if w := r.write("run-after", made.PageID, 3, "back"); w.Code != 200 || !strings.Contains(w.Body.String(), `"saved"`) {
		t.Fatalf("after turning on again: %d %s", w.Code, w.Body)
	}
}

// Turning edits off stops a change the agent has already started.
func TestCraftAgentEditsOffStopsARunningChange(t *testing.T) {
	r := newCraftCreateRig(t, nil)
	made := r.create(t, "word", "Zápis", "", "one")
	r.writer = func() {
		if w := r.edits(r.person(r.a.HumanUserID, r.source), made.PageID, r.a.ChatID, false); w.Code != 200 {
			t.Errorf("off: %d %s", w.Code, w.Body)
		}
	}
	w := r.write(r.a.RunID, made.PageID, 1, "running")
	if strings.Contains(w.Body.String(), `"saved"`) {
		t.Fatalf("saved after edits were turned off: %s", w.Body)
	}
	if n := r.count(t, `SELECT latest_version FROM artifact_version_heads WHERE page_id=?`, made.PageID); n != 1 {
		t.Fatalf("version %d", n)
	}
}

// A document shared with the crew between the first check and the saving
// transaction takes a proposal, not the change.
func TestCraftAgentDocumentSharedDuringASaveTakesAProposal(t *testing.T) {
	r := newCraftCreateRig(t, nil)
	made := r.create(t, "word", "Zápis", "", "one")
	shared := false
	r.saving = func() {
		if !shared {
			shared = true
			mustExec(t, r.db, `INSERT INTO crew_shared_documents(page_id,workspace_id,crew_id,source_sha256,application,state,created_by) VALUES(?,?,?,?,'wordcraft','ready',?)`, made.PageID, r.a.WorkspaceID, r.a.CrewID, strings.Repeat("d", 64), r.a.HumanUserID)
		}
	}
	r.refused(t, r.write(r.a.RunID, made.PageID, 1, "racing"), craftagent.ReasonProposal, "")
	if !shared {
		t.Fatal("the document was not shared during the save, so this proves nothing")
	}
	if n := r.count(t, `SELECT latest_version FROM artifact_version_heads WHERE page_id=?`, made.PageID); n != 1 {
		t.Fatalf("version %d", n)
	}
}

func TestCraftAgentEditsAreTheOwnersChoiceOnly(t *testing.T) {
	r := newCraftCreateRig(t, nil)
	made := r.create(t, "word", "Zápis", "", "one")
	mustExec(t, r.db, `INSERT INTO user_sessions(id,user_id,expires_at) VALUES('admin-session',?,?)`, r.f.rig.adminID, time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano))
	admin, err := captureOriginalHumanCredential(t.Context(), r.db, &AuthUser{ID: r.f.rig.adminID, SessionID: "admin-session", CredentialExpiresAt: time.Now().Add(time.Hour)}, AuthKindSession, "")
	if err != nil {
		t.Fatal(err)
	}
	person := r.person(r.a.HumanUserID, r.source)
	for name, tc := range map[string]struct {
		ctx        context.Context
		page, chat string
		want       int
	}{
		"another person":            {r.person(r.f.rig.adminID, admin), made.PageID, r.a.ChatID, 403},
		"the agent's run":           {r.ctx(), made.PageID, r.a.ChatID, 403},
		"the person inside the run": {context.WithValue(person, artifactRunKey{}, r.a), made.PageID, r.a.ChatID, 403},
		"another chat":              {person, made.PageID, "other-chat", 404},
		"a document not created":    {person, "word-own", r.a.ChatID, 404},
	} {
		if w := r.edits(tc.ctx, tc.page, tc.chat, false); w.Code != tc.want {
			t.Errorf("%s: %d %s, want %d", name, w.Code, w.Body, tc.want)
		}
	}
	if n := r.count(t, `SELECT count(*) FROM craft_agent_created_documents WHERE edits_off_at IS NOT NULL`); n != 0 {
		t.Fatal("a refused call changed the choice")
	}
}

// A token, which an agent may get hold of, turns edits off but never on.
func TestCraftAgentEditsBackOnOnlyInTheBrowser(t *testing.T) {
	r := newCraftCreateRig(t, nil)
	made := r.create(t, "word", "Zápis", "", "one")
	mustExec(t, r.db, `INSERT INTO cli_tokens(id,user_id,name,token_hash,created_at) VALUES('edits-token',?,'edits','edits-token-hash',datetime('now'))`, r.a.HumanUserID)
	loaded, err := loadOriginalCredential(t.Context(), r.db, r.a.HumanUserID, AuthKindCLIToken, "edits-token")
	if err != nil {
		t.Fatal(err)
	}
	source := &loaded.reference
	u := &AuthUser{ID: r.a.HumanUserID, TokenID: "edits-token", OriginalCredential: source}
	token := auth.WithOriginalCredential(context.WithValue(context.WithValue(context.WithValue(context.Background(), ctxUser, u), ctxAuthKind, AuthKindCLIToken), ctxWorkspaceID, r.a.WorkspaceID), *source)
	if w := r.edits(token, made.PageID, r.a.ChatID, false); w.Code != 200 {
		t.Fatalf("off with a token: %d %s", w.Code, w.Body)
	}
	if w := r.edits(token, made.PageID, r.a.ChatID, true); w.Code != 403 || !strings.Contains(w.Body.String(), "browser_only") {
		t.Fatalf("on with a token: %d %s", w.Code, w.Body)
	}
	if n := r.count(t, `SELECT count(*) FROM craft_agent_created_documents WHERE page_id=? AND edits_off_at IS NOT NULL`, made.PageID); n != 1 {
		t.Fatal("a token turned the edits back on")
	}
	if w := r.edits(r.person(r.a.HumanUserID, r.source), made.PageID, r.a.ChatID, true); w.Code != 200 {
		t.Fatalf("on in the browser: %d %s", w.Code, w.Body)
	}
}

func TestCraftAgentCreateIsRefusedWithAReason(t *testing.T) {
	create := map[string]any{"op": "create", "app": "word", "name": "x", "request_id": "one"}
	for name, tc := range map[string]struct {
		change           func(*testing.T, *craftCreateRig)
		reason, contains string
	}{
		"question": {func(t *testing.T, r *craftCreateRig) {
			mustExec(t, r.db, `INSERT OR IGNORE INTO conversation_messages(id,session_id,agent_id,role,content,ts,author_user_id) VALUES(?,?,?,'user','What is this?','2026-12-18T00:00:00Z',?)`, r.a.MessageID, r.a.ChatID, r.a.AgentID, r.a.HumanUserID)
			mustExec(t, r.db, `INSERT INTO craft_agent_message_documents(message_id,workspace_id,chat_id,human_user_id,page_id,source,version,created_at) VALUES(?,?,?,?,'word-own',?,1,'2026-12-18T00:00:01.000Z')`, r.a.MessageID, r.a.WorkspaceID, r.a.ChatID, r.a.HumanUserID, craftMessageDocumentOpen)
		}, craftagent.ReasonCreateDenied, "question"},
		"person may not create": {func(t *testing.T, r *craftCreateRig) {
			mustExec(t, r.db, `UPDATE workspace_members SET role='MEMBER' WHERE workspace_id=? AND user_id=?`, r.a.WorkspaceID, r.a.HumanUserID)
		}, craftagent.ReasonCreateDenied, ""},
		"not installed": {func(t *testing.T, r *craftCreateRig) { delete(r.m.documents.applications, craftapps.Word) }, craftagent.ReasonAppUnavailable, "not_installed"},
		"agent tools off": {func(t *testing.T, r *craftCreateRig) {
			mustExec(t, r.db, `UPDATE feature_flag_overrides SET enabled=0 WHERE id='ffo_create_word'`)
		}, craftagent.ReasonAppUnavailable, "no_agent_tools"},
		"crew not allowed": {func(t *testing.T, r *craftCreateRig) {
			mustExec(t, r.db, `DELETE FROM workspace_artifact_creation_crews WHERE workspace_id=?`, r.a.WorkspaceID)
		}, craftagent.ReasonAgentPolicy, ""},
		"shared chat": {func(t *testing.T, r *craftCreateRig) {
			mustExec(t, r.db, `UPDATE chats SET visibility='workspace' WHERE id=?`, r.a.ChatID)
		}, craftagent.ReasonCreateDenied, ""},
		"limit": {func(t *testing.T, r *craftCreateRig) {
			mustExec(t, r.db, `UPDATE workspace_artifact_creation_policy SET chat_run_create_cap=1`)
			r.create(t, "word", "first", "", "zero")
		}, craftagent.ReasonCreateLimit, "run"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newCraftCreateRig(t, nil)
			tc.change(t, r)
			before := r.count(t, `SELECT count(*) FROM pages`)
			r.refused(t, r.tools(r.a.RunID, create), tc.reason, tc.contains)
			if n := r.count(t, `SELECT count(*) FROM pages`); n != before {
				t.Fatal("a refused request left a page")
			}
		})
	}
}

// The same for a Sheet, through the tools a chat run changes a Sheet with.
func TestCraftAgentFillsItsNewSheet(t *testing.T) {
	r := newCraftCreateRig(t, nil)
	filled := craftTestWorkbook(t, "xlsx", "filled")
	r.m.config.AgentApply = func(context.Context, CraftNativeDocumentProfile, []byte, json.RawMessage) ([]byte, error) {
		return filled, nil
	}
	r.m.config.AgentInspect = func(context.Context, CraftNativeDocumentProfile, []byte, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"result":{"values":[[null]]}}`), nil
	}
	made := r.create(t, "sheet", "Náklady", "", "one")
	call := func(run, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/craft-native/chat-run", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(r.f.pages.artifactMasterToken, r.a.WorkspaceID, r.a.CrewID), r.a.WorkspaceID, r.a.AgentID, run))
		ctx := context.WithValue(context.WithValue(req.Context(), ctxInternalTokenWS, r.a.WorkspaceID), ctxInternalTokenCrew, r.a.CrewID)
		w := httptest.NewRecorder()
		r.m.chatRunTool(w, req.WithContext(ctx))
		return w
	}
	w := call(r.a.RunID, `{"operation":"acquire"}`)
	var lease struct {
		Generation string `json:"generation"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &lease) != nil {
		t.Fatalf("acquire: %d %s", w.Code, w.Body)
	}
	w = call(r.a.RunID, fmt.Sprintf(`{"operation":"apply","generation":%q,"base_version":"1","request_id":"fill","commands":[{"command":"cell.set","params":{"sheet":"L","cell":"A1","input":"filled"}}]}`, lease.Generation))
	if w.Code != 200 {
		t.Fatalf("fill: %d %s", w.Code, w.Body)
	}
	if n := r.count(t, `SELECT count(*) FROM artifact_versions WHERE page_id=? AND version=2 AND actor=?`, made.PageID, "agent:"+r.a.AgentID); n != 1 {
		t.Fatal("the filled Sheet is not version 2 by the agent")
	}
	if w = r.edits(r.person(r.a.HumanUserID, r.source), made.PageID, r.a.ChatID, false); w.Code != 200 {
		t.Fatalf("off: %d %s", w.Code, w.Body)
	}
	r.next(t, "run-next", "message-next")
	if w = call("run-next", `{"operation":"acquire"}`); w.Code != 403 {
		t.Fatalf("a Sheet with the agent's edits off was taken: %d %s", w.Code, w.Body)
	}
}

// craftCreateFileApp stands in for the engine of an application that keeps the
// file itself: one write tool, which adds a line to the file.
type craftCreateFileApp struct {
	craftCreateWord
	app, tool string
}

func (a craftCreateFileApp) App() string { return a.app }
func (a craftCreateFileApp) EngineTools(context.Context, craftagent.Document) ([]craftagent.EngineTool, error) {
	return []craftagent.EngineTool{{Name: a.tool}}, nil
}
func (craftCreateFileApp) Write(_ context.Context, _ craftagent.Document, _ craftagent.Call, current []byte) (craftagent.Candidate, error) {
	return craftagent.Candidate{Bytes: append(append([]byte{}, current...), '\n'), Changes: []craftagent.Change{{}}}, nil
}

type craftCreateFileEngine struct {
	craftAgentTestEngine
	app string
}

func (e craftCreateFileEngine) Application() string { return e.app }
func (craftCreateFileEngine) SHA256() string        { return strings.Repeat("7", 64) }

// A drawing, a PDF and a design: created empty and from the run's own file,
// changed in the next message, and left alone once the person turns it off.
func TestCraftAgentCreatesFileApplications(t *testing.T) {
	for alias, tool := range map[string]string{"cad": "move", "pdf": "page_rotate", "figcraft": "text.set"} {
		t.Run(alias, func(t *testing.T) {
			r := newCraftCreateRig(t, nil)
			known, _ := craftapps.ByAlias(alias)
			reg := &craftagent.Registry{}
			if err := reg.Register(craftCreateFileApp{app: known.ID, tool: tool}); err != nil {
				t.Fatal(err)
			}
			r.m.config.CraftAgents = reg
			mustExec(t, r.db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('ffo_create_file',?,?,1)`, "ff_craft_agent_tools_"+known.ID, r.a.WorkspaceID)
			kinds := craftNativeFileKinds(known)
			d := r.m.documents
			d.mu.Lock()
			d.applications[known.ID] = craftNativeApplication{Store: mooring.NativeStoreConfig{Application: known.ID, Format: mooring.NativeFormatFile, FileKinds: kinds, Validate: mooring.ValidateNativeFile(kinds),
				EngineRevision: strings.Repeat("8", 40), EngineSHA256: strings.Repeat("7", 64), EditorBundle: strings.Repeat("9", 64)}}
			d.profiles[known.ID] = CraftNativeDocumentProfile{Application: known.ID, Engine: craftCreateFileEngine{app: known.ID}}
			d.mu.Unlock()

			blank, data, _ := craftapps.Blank(known.ID)
			r.files["own"+path.Ext(blank)] = data
			if own := r.create(t, alias, "", "/crew/shared/own"+path.Ext(blank), "file"); own.Name != "own" || own.App != known.ID || own.Version != 1 {
				t.Fatalf("from a file: %+v", own)
			}
			made := r.create(t, alias, "Zahrada", "", "one")
			if made.Status != "created" || made.App != known.ID || made.Version != 1 || made.Format != strings.TrimPrefix(path.Ext(blank), ".") {
				t.Fatalf("%+v", made)
			}
			change := func(run string, base int64, request string) *httptest.ResponseRecorder {
				return r.tools(run, map[string]any{"op": "call", "doc": made.PageID, "tool": tool, "params": map[string]any{}, "base_version": base, "request_id": request})
			}
			if w := change(r.a.RunID, 1, "fill"); w.Code != 200 || !strings.Contains(w.Body.String(), `"saved"`) {
				t.Fatalf("fill: %d %s", w.Code, w.Body)
			}
			r.next(t, "run-next", "message-next")
			if w := change("run-next", 2, "go-on"); w.Code != 200 || !strings.Contains(w.Body.String(), `"saved"`) {
				t.Fatalf("next message: %d %s", w.Code, w.Body)
			}
			if w := r.edits(r.person(r.a.HumanUserID, r.source), made.PageID, r.a.ChatID, false); w.Code != 200 {
				t.Fatalf("off: %d %s", w.Code, w.Body)
			}
			r.refused(t, change("run-next", 3, "off"), craftagent.ReasonConsent, "")
		})
	}
}
