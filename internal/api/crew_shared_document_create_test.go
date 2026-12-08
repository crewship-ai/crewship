package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/mooring"
)

type crewDocRig struct {
	f         *pagesTransferRig
	d         *craftNativeDocumentsHTTP
	crew      string
	file      []byte
	serve     []byte // what the fake storage answers; file unless a test changes it
	mu        sync.Mutex
	upload    context.Context
	colleague context.Context
}

func newCrewDocRig(t *testing.T) *crewDocRig {
	t.Helper()
	f, h, ctx := craftNativeHTTPFixture(t)
	cfg := mooring.NativeStoreConfig{Application: "gridcraft", Format: mooring.NativeFormatWorkbook, EngineRevision: strings.Repeat("a", 40), EngineSHA256: strings.Repeat("b", 64), EditorBundle: strings.Repeat("c", 64), Validate: craftWorkbookValidate}
	d := newCraftNativeDocumentsHTTP(h, map[string]craftNativeApplication{"gridcraft": {Store: cfg, EditorURL: "/_editor/b/" + cfg.EditorBundle + "/index.html"}})
	g := &crewDocRig{f: f, d: d, crew: "crew-doc", file: craftTestWorkbook(t, "xlsx", "shared plan"), upload: ctx}
	g.serve = g.file
	f.seedCrew(t, g.crew, "Finance", "finance")
	seedAgentRow(t, f.db, "agent-doc", f.wsID, g.crew, "Alex", "alex", "AGENT")
	mustExec(t, f.db, `INSERT INTO chats (id, workspace_id, agent_id, created_by, visibility) VALUES ('chat-doc', ?, 'agent-doc', ?, 'private')`, f.wsID, f.userID)
	f.seedCrewMember(t, g.crew, f.userID)
	// A colleague in the crew, not in the chat.
	mustExec(t, f.db, `INSERT INTO users (id, email) VALUES ('doc-colleague', 'c@x')`)
	mustExec(t, f.db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m-doc-colleague', ?, 'doc-colleague', 'MEMBER')`, f.wsID)
	f.seedCrewMember(t, g.crew, "doc-colleague")
	g.colleague = crewDocHuman(t, f, "doc-colleague")
	sum := sha256.Sum256(g.file)
	mustExec(t, f.db, `INSERT INTO attachments (id, workspace_id, owner_type, chat_id, filename, content_type, size_bytes, sha256, storage_key, uploaded_by_user_id, state, shared_crew_id)
		VALUES ('att-doc', ?, 'chat', 'chat-doc', 'Plán Q1.xlsx', 'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet', ?, ?, ?, ?, 'stored', ?)`,
		f.wsID, len(g.file), hex.EncodeToString(sum[:]), g.crew+"/alex/attachments/chat-doc/att-doc/Plán Q1.xlsx", f.userID, g.crew)
	sock := newUnixIPCServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		_, _ = w.Write(g.serve)
	}))
	d.sharedFiles = NewProxyHandler(f.db, newTestLogger(), sock)
	return g
}

// crewDocHuman is a current session credential for user in the rig's workspace.
func crewDocHuman(t *testing.T, f *pagesTransferRig, user string) context.Context {
	t.Helper()
	session := "doc-session-" + user
	mustExec(t, f.db, `INSERT INTO user_sessions(id,user_id,expires_at) VALUES(?,?,?)`, session, user, time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano))
	u := &AuthUser{ID: user, SessionID: session, CredentialExpiresAt: time.Now().Add(time.Hour)}
	source, err := captureOriginalHumanCredential(t.Context(), f.db, u, AuthKindSession, "")
	if err != nil {
		t.Fatal(err)
	}
	u.OriginalCredential = source
	return auth.WithOriginalCredential(context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxUser, u), ctxAuthKind, AuthKindSession), ctxWorkspaceID, f.wsID), *source)
}

func (g *crewDocRig) open(ctx context.Context) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/crews/"+g.crew+"/shared-files/att-doc/document", nil).WithContext(ctx)
	req.SetPathValue("crewId", g.crew)
	req.SetPathValue("attachmentId", "att-doc")
	w := httptest.NewRecorder()
	g.d.crewSharedDocument(w, req)
	return w
}

func (g *crewDocRig) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := g.f.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The uploader opens the shared file: a Page owned by them, never private,
// whose version 1 is the stored file byte for byte, recorded as the crew's
// document. Asking again, by anyone in the crew, gives the same document.
func TestCrewSharedDocumentIsMadeFromTheStoredFile(t *testing.T) {
	g := newCrewDocRig(t)
	if w := g.open(g.colleague); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "not_opened") {
		t.Fatalf("colleague before the uploader: %d %s", w.Code, w.Body)
	}
	w := g.open(g.upload)
	if w.Code != http.StatusCreated {
		t.Fatalf("open: %d %s", w.Code, w.Body)
	}
	var got craftNativeInitializeResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Version != "1" || got.Token == "" {
		t.Fatalf("response %+v %v", got, err)
	}
	var owner, state, name string
	var private bool
	if err := g.f.db.QueryRow(`SELECT p.owner_user_id, p.private_audience, p.name, d.state FROM crew_shared_documents d JOIN pages p ON p.id=d.page_id WHERE d.attachment_id='att-doc'`).Scan(&owner, &private, &name, &state); err != nil {
		t.Fatal(err)
	}
	if owner != g.f.userID || private || state != "ready" || name != "Plán Q1" || got.PageID == "" {
		t.Fatalf("document: owner=%s private=%v state=%s name=%q", owner, private, state, name)
	}
	v := artifacts.NewVersionStore(g.f.db, artifacts.VersionOptions{Enabled: true, ContentType: "gridcraft"})
	m, err := v.ReadVersion(t.Context(), artifacts.VersionKey{WorkspaceID: g.f.wsID, PageID: got.PageID}, 1, func(context.Context, *sql.Tx) (string, error) { return "user:" + g.f.userID, nil })
	if err != nil || !bytes.Equal(m.Files[m.EntryPoint].Content, g.file) {
		t.Fatalf("version 1 is not the shared file: %v", err)
	}
	for _, ctx := range []context.Context{g.upload, g.colleague} {
		w := g.open(ctx)
		var again crewSharedDocumentResponse
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &again) != nil || again.PageID != got.PageID || again.State != "ready" {
			t.Fatalf("asking again: %d %s", w.Code, w.Body)
		}
	}
	if n := g.count(t, `SELECT count(*) FROM pages WHERE workspace_id=?`, g.f.wsID); n != 2 { // native-page + this one
		t.Fatalf("pages: %d", n)
	}

	// A reader without edit previews the crew's latest version; nobody has to
	// publish one first, as they would on an ordinary page.
	{
		req := httptest.NewRequest(http.MethodGet, "/api/v1/pages/@"+got.PageID+"/craft/preview", nil).WithContext(context.WithValue(g.colleague, ctxRole, "VIEWER"))
		req.SetPathValue("slug", "@"+got.PageID)
		w := httptest.NewRecorder()
		g.d.preview(w, req)
		var pv craftNativePreviewResponse
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &pv) != nil || pv.Version != "1" || !bytes.Equal(pv.Bytes, g.file) {
			t.Fatalf("crew preview: %d %s", w.Code, w.Body.String()[:min(200, w.Body.Len())])
		}
	}

	// The colleague opens the page itself (the editor loads it first), but
	// only to read it: no authored spec, and renaming or deleting it stays
	// with its owner. Someone outside the crew does not see it at all.
	slug := "shared-" + got.PageID
	page := func(ctx context.Context, method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/v1/pages/"+slug, strings.NewReader(body)).WithContext(context.WithValue(ctx, ctxRole, "MEMBER"))
		req.SetPathValue("slug", slug)
		w := httptest.NewRecorder()
		switch method {
		case http.MethodGet:
			g.d.human.pages.Get(w, req)
		case http.MethodPatch:
			req.Header.Set("Content-Type", "application/json")
			g.d.human.pages.Update(w, req)
		default:
			g.d.human.pages.Delete(w, req)
		}
		return w
	}
	if w := page(g.colleague, http.MethodGet, ""); w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"authored"`) {
		t.Fatalf("colleague reads the page: %d %s", w.Code, w.Body)
	}
	if w := page(g.colleague, http.MethodPatch, `{"name":"Renamed"}`); w.Code < 400 {
		t.Fatalf("colleague renamed the page: %d %s", w.Code, w.Body)
	}
	if w := page(g.colleague, http.MethodDelete, ""); w.Code < 400 {
		t.Fatalf("colleague deleted the page: %d %s", w.Code, w.Body)
	}
	if n := g.count(t, `SELECT count(*) FROM pages WHERE id=? AND name='Plán Q1'`, got.PageID); n != 1 {
		t.Fatalf("page changed by a colleague")
	}
	mustExec(t, g.f.db, `DELETE FROM crew_members WHERE user_id='doc-colleague'`)
	if w := page(g.colleague, http.MethodGet, ""); w.Code != http.StatusNotFound {
		t.Fatalf("former crew member reads the page: %d", w.Code)
	}
}

// Two opens at once make one document; the other request is told to retry.
func TestCrewSharedDocumentConcurrentOpenMakesOne(t *testing.T) {
	g := newCrewDocRig(t)
	var wg sync.WaitGroup
	codes := make([]int, 4)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = g.open(g.upload).Code
		}(i)
	}
	wg.Wait()
	created := 0
	for _, c := range codes {
		switch c {
		case http.StatusCreated:
			created++
		case http.StatusOK, http.StatusConflict:
		default:
			t.Fatalf("unexpected answer %d in %v", c, codes)
		}
	}
	if created != 1 || g.count(t, `SELECT count(*) FROM crew_shared_documents`) != 1 || g.count(t, `SELECT count(*) FROM pages WHERE slug LIKE 'shared-%'`) != 1 {
		t.Fatalf("concurrent opens: %v", codes)
	}
}

// A document whose request ended before publishing is not left half made:
// after a short while the uploader's next open makes it again.
func TestCrewSharedDocumentInterruptedIsMadeAgain(t *testing.T) {
	g := newCrewDocRig(t)
	g.f.seedPage(t, "doc-lost", "shared-lost", "Lost", g.f.userID, "")
	mustExec(t, g.f.db, `UPDATE pages SET private_audience=0 WHERE id='doc-lost'`)
	mustExec(t, g.f.db, `INSERT INTO crew_shared_documents(page_id,workspace_id,crew_id,attachment_id,source_sha256,application,state,created_at) SELECT 'doc-lost', workspace_id, shared_crew_id, id, sha256, 'gridcraft', 'preparing', ? FROM attachments WHERE id='att-doc'`, time.Now().UTC().Format(time.RFC3339Nano))
	if w := g.open(g.upload); w.Code != http.StatusConflict {
		t.Fatalf("fresh preparing: %d %s", w.Code, w.Body)
	}
	if w := g.open(g.colleague); w.Code != http.StatusConflict {
		t.Fatalf("colleague while preparing: %d %s", w.Code, w.Body)
	}
	mustExec(t, g.f.db, `UPDATE crew_shared_documents SET created_at=? WHERE page_id='doc-lost'`, time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano))
	if w := g.open(g.upload); w.Code != http.StatusCreated {
		t.Fatalf("taking over: %d %s", w.Code, w.Body)
	}
	if g.count(t, `SELECT count(*) FROM pages WHERE id='doc-lost'`) != 0 || g.count(t, `SELECT count(*) FROM crew_shared_documents WHERE state='ready'`) != 1 {
		t.Fatal("the abandoned document was not replaced")
	}
}

// Stored bytes that no longer match the upload's digest make nothing; and a
// crew document accepts no initialize but the server's own.
func TestCrewSharedDocumentStartsOnlyFromTheVerifiedFile(t *testing.T) {
	g := newCrewDocRig(t)
	g.serve = craftTestWorkbook(t, "xlsx", "something else")
	if w := g.open(g.upload); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "source_changed") {
		t.Fatalf("changed source: %d %s", w.Code, w.Body)
	}
	if g.count(t, `SELECT count(*) FROM crew_shared_documents`) != 0 || g.count(t, `SELECT count(*) FROM pages WHERE slug LIKE 'shared-%'`) != 0 {
		t.Fatal("a document was made from unverified bytes")
	}
	g.serve = g.file
	// A vacant crew document named directly: initialize refuses any client bytes.
	g.f.seedPage(t, "doc-vacant", "shared-vacant", "Vacant", g.f.userID, "")
	mustExec(t, g.f.db, `UPDATE pages SET private_audience=0 WHERE id='doc-vacant'`)
	mustExec(t, g.f.db, `INSERT INTO crew_shared_documents(page_id,workspace_id,crew_id,source_sha256,application,state) VALUES('doc-vacant',?,?,?,'gridcraft','preparing')`, g.f.wsID, g.crew, strings.Repeat("f", 64))
	req := httptest.NewRequest("POST", "/api/v1/pages/@doc-vacant/craft/initialize", workbookInitializeReader(g.file)).WithContext(g.upload)
	req.SetPathValue("slug", "@doc-vacant")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	g.d.initialize(w, req)
	if w.Code == http.StatusCreated || g.count(t, `SELECT count(*) FROM artifact_versions WHERE page_id='doc-vacant'`) != 0 {
		t.Fatalf("client initialize of a crew document: %d %s", w.Code, w.Body)
	}
}
