package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/mooring"
	"mime/multipart"
)

type crewDocRig struct {
	f         *pagesTransferRig
	d         *craftNativeDocumentsHTTP
	crew      string
	file      []byte
	serve     []byte // what the fake storage answers; file unless a test changes it
	onServe   func() // runs as the file is read, after the bytes are chosen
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
	// Uploading a chat attachment takes MANAGER or above, as in production.
	mustExec(t, f.db, `UPDATE workspace_members SET role='MANAGER' WHERE workspace_id=? AND user_id=?`, f.wsID, f.userID)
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
		serve, hook := g.serve, g.onServe
		g.mu.Unlock()
		if hook != nil {
			hook()
		}
		_, _ = w.Write(serve)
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

// Which version a reader previews is that reader's own: the crew (a real
// VIEWER and a MEMBER in the database) previews the latest saved version,
// while someone outside the crew whom the owner granted read or comment
// keeps getting only the published one, here an older version with other
// bytes. The VIEWER cannot take the lock or write.
func TestCrewSharedDocumentPreviewFollowsTheReader(t *testing.T) {
	g := newCrewDocRig(t)
	w := g.open(g.upload)
	if w.Code != http.StatusCreated {
		t.Fatalf("open: %d %s", w.Code, w.Body)
	}
	var made craftNativeInitializeResponse
	if err := json.Unmarshal(w.Body.Bytes(), &made); err != nil {
		t.Fatal(err)
	}
	page := made.PageID
	ws := g.f.wsID
	// v2 with other bytes; v1 is the published version.
	later := craftTestWorkbook(t, "xlsx", "later plan")
	versions := artifacts.NewVersionStore(g.f.db, artifacts.VersionOptions{Enabled: true, ContentType: "gridcraft"})
	owner := func(context.Context, *sql.Tx) (string, error) { return "user:" + g.f.userID, nil }
	key := artifacts.VersionKey{WorkspaceID: ws, PageID: page}
	if _, err := versions.Apply(t.Context(), key, artifacts.VersionRequest{BaseVersion: 1, EntryPoint: "workbook.xlsx",
		Files: map[string]artifacts.VersionFile{"workbook.xlsx": {Content: later, MediaType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"}}}, owner); err != nil {
		t.Fatal(err)
	}
	if err := versions.Share(t.Context(), key, 2, 1, owner); err != nil {
		t.Fatal(err)
	}

	for _, u := range []struct{ id, role string }{{"doc-viewer", "VIEWER"}, {"doc-granted", "MEMBER"}} {
		mustExec(t, g.f.db, `INSERT INTO users (id, email) VALUES (?, ?)`, u.id, u.id+"@x")
		mustExec(t, g.f.db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES (?, ?, ?, ?)`, "m-"+u.id, ws, u.id, u.role)
	}
	g.f.seedCrewMember(t, g.crew, "doc-viewer")
	// Outside the crew, granted read by the owner.
	mustExec(t, g.f.db, `INSERT INTO page_grants (page_id, subject_type, subject_id, level, granted_by_user_id) VALUES (?, 'user', 'doc-granted', 'read', ?)`, page, g.f.userID)

	preview := func(ctx context.Context) (int, craftNativePreviewResponse) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/pages/@"+page+"/craft/preview", nil).WithContext(ctx)
		req.SetPathValue("slug", "@"+page)
		rec := httptest.NewRecorder()
		g.d.preview(rec, req)
		var pv craftNativePreviewResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &pv)
		return rec.Code, pv
	}
	viewer, granted := crewDocHuman(t, g.f, "doc-viewer"), crewDocHuman(t, g.f, "doc-granted")
	for name, c := range map[string]struct {
		ctx     context.Context
		version string
		bytes   []byte
	}{
		"crew viewer":          {viewer, "2", later},
		"crew member":          {g.colleague, "2", later},
		"granted outside crew": {granted, "1", g.file},
	} {
		code, pv := preview(c.ctx)
		if code != http.StatusOK || pv.Version != c.version || !bytes.Equal(pv.Bytes, c.bytes) || pv.Latest != (c.version == "2") {
			t.Errorf("%s previews version %q (%d), want %s", name, pv.Version, code, c.version)
		}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/pages/@"+page+"/craft/preview", nil).WithContext(c.ctx)
		req.SetPathValue("slug", "@"+page)
		req.Header.Set("Accept", workbookBinary)
		rec := httptest.NewRecorder()
		g.d.preview(rec, req)
		if rec.Code != 200 || rec.Header().Get("Vary") != "Accept" || rec.Header().Get("Content-Type") != workbookBinary {
			t.Fatalf("%s binary preview: %d", name, rec.Code)
		}
		n := binary.BigEndian.Uint32(rec.Body.Next(4))
		var binaryPreview craftNativePreviewResponse
		if json.Unmarshal(rec.Body.Next(int(n)), &binaryPreview) != nil || binaryPreview.Version != pv.Version || binaryPreview.Latest != pv.Latest || !bytes.Equal(rec.Body.Bytes(), c.bytes) {
			t.Fatalf("%s binary preview differs from JSON", name)
		}

	}

	// The VIEWER reads, but can neither take the lock nor write.
	src := auth.OriginalCredentialFromContext(viewer)
	tx, err := g.f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	scope := mooring.EditLeaseScope{WorkspaceID: ws, ArtifactID: page}
	if _, err := g.d.human.pageAuthority(t.Context(), tx, *src, scope, true); !errors.Is(err, errCraftNativeAccess) {
		t.Fatalf("crew viewer has write authority: %v", err)
	}
	if _, err := g.d.human.pageAuthority(t.Context(), tx, *src, scope, false); err != nil {
		t.Fatalf("crew viewer cannot read: %v", err)
	}
}

// The shared file is held to the document in the transaction that stores
// version 1: unshared, deleted or moved to another crew while it is being
// read, it makes no document, leaves no empty page and grants nothing.
func TestCrewSharedDocumentSourceIsHeldAtPublication(t *testing.T) {
	for name, change := range map[string]string{
		"unshared":       `UPDATE attachments SET shared_crew_id=NULL WHERE id='att-doc'`,
		"deleted":        `UPDATE attachments SET state='pending' WHERE id='att-doc'`,
		"other contents": `UPDATE attachments SET sha256='` + strings.Repeat("0", 64) + `' WHERE id='att-doc'`,
		"another crew":   `INSERT INTO crews (id, workspace_id, name, slug) SELECT 'crew-other', workspace_id, 'Other', 'other' FROM crews WHERE id=(SELECT shared_crew_id FROM attachments WHERE id='att-doc'); UPDATE attachments SET shared_crew_id='crew-other' WHERE id='att-doc'`,
		"crew deleted":   `UPDATE crews SET deleted_at='2026-12-08T00:00:00Z' WHERE id=(SELECT shared_crew_id FROM attachments WHERE id='att-doc')`,
	} {
		t.Run(name, func(t *testing.T) {
			g := newCrewDocRig(t)
			g.onServe = func() { mustExec(t, g.f.db, change) }
			w := g.open(g.upload)
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "source_changed") {
				t.Fatalf("open while the source changes: %d %s", w.Code, w.Body)
			}
			if n := g.count(t, `SELECT count(*) FROM crew_shared_documents`); n != 0 {
				t.Fatalf("crew document rows left: %d", n)
			}
			if n := g.count(t, `SELECT count(*) FROM pages WHERE slug LIKE 'shared-%'`); n != 0 {
				t.Fatalf("empty pages left: %d", n)
			}
		})
	}
}

// The uploader leaving before anyone opened the file: colleagues are told it
// has not been opened (they can still download it), and nothing is made.
func TestCrewSharedDocumentUploaderLeftBeforeOpening(t *testing.T) {
	g := newCrewDocRig(t)
	mustExec(t, g.f.db, `DELETE FROM workspace_members WHERE workspace_id=? AND user_id=?`, g.f.wsID, g.f.userID)
	if w := g.open(g.colleague); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "not_opened") {
		t.Fatalf("colleague after the uploader left: %d %s", w.Code, w.Body)
	}
	if n := g.count(t, `SELECT count(*) FROM crew_shared_documents`); n != 0 {
		t.Fatalf("a document was made: %d", n)
	}
	// Nor can the person who left make it with a session they still hold.
	if w := g.open(g.upload); w.Code == http.StatusCreated || w.Code == http.StatusOK {
		t.Fatalf("the departed uploader opened it: %d %s", w.Code, w.Body)
	}
	if n := g.count(t, `SELECT count(*) FROM crew_shared_documents`); n != 0 {
		t.Fatalf("a document was made by the departed uploader: %d", n)
	}
}

// A reader who leaves the crew between the proof and the read, but keeps a
// read grant, gets nothing rather than the latest bytes. Two checks hold this
// (the crew recheck in the read's transaction and the read's own private
// access); the test holds the outcome, not either one.
func TestCrewSharedDocumentPreviewRechecksTheCrewAtRead(t *testing.T) {
	g := newCrewDocRig(t)
	w := g.open(g.upload)
	if w.Code != http.StatusCreated {
		t.Fatalf("open: %d %s", w.Code, w.Body)
	}
	var made craftNativeInitializeResponse
	if err := json.Unmarshal(w.Body.Bytes(), &made); err != nil {
		t.Fatal(err)
	}
	page := made.PageID
	mustExec(t, g.f.db, `INSERT INTO page_grants (page_id, subject_type, subject_id, level, granted_by_user_id) VALUES (?, 'user', 'doc-colleague', 'read', ?)`, page, g.f.userID)
	craftNativePreviewAfterProof = func() {
		mustExec(t, g.f.db, `DELETE FROM crew_members WHERE user_id='doc-colleague'`)
	}
	t.Cleanup(func() { craftNativePreviewAfterProof = nil })
	req := httptest.NewRequest(http.MethodGet, "/api/v1/pages/@"+page+"/craft/preview", nil).WithContext(g.colleague)
	req.SetPathValue("slug", "@"+page)
	rec := httptest.NewRecorder()
	g.d.preview(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatalf("latest bytes after leaving the crew: %s", rec.Body)
	}
}

// Making the document makes a Page, so the uploader needs page creation now:
// someone who shared a workbook as MANAGER and is now a VIEWER makes nothing.
func TestCrewSharedDocumentNeedsPageCreationNow(t *testing.T) {
	g := newCrewDocRig(t)
	mustExec(t, g.f.db, `UPDATE workspace_members SET role='VIEWER', capabilities=NULL WHERE workspace_id=? AND user_id=?`, g.f.wsID, g.f.userID)
	if w := g.open(g.upload); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "cannot_create") {
		t.Fatalf("a viewer made the document: %d %s", w.Code, w.Body)
	}
	if n := g.count(t, `SELECT count(*) FROM pages WHERE slug LIKE 'shared-%'`); n != 0 {
		t.Fatalf("pages made: %d", n)
	}
}

// A workbook uploaded today lands in the blob store. Shared with the crew and
// opened as a Sheet through the reader the Craft route wires, its version 1 is
// the uploaded file byte for byte, and crewshipd is never asked for it.
func TestCrewSharedDocumentFromABlobUpload(t *testing.T) {
	g := newCrewDocRig(t)
	root := t.TempDir()
	ipcCalls := 0
	sock := newUnixIPCServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		ipcCalls++
		g.mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	router := &Router{db: g.f.db, logger: newTestLogger(), storagePath: root}
	g.d.sharedFiles = router.crewSharedFilesReader(sock)

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "Forecast.xlsx")
	_, _ = fw.Write(g.file)
	_ = mw.WriteField("share", "crew")
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-doc/chats/chat-doc/attachments", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.SetPathValue("agentId", "agent-doc")
	req.SetPathValue("chatId", "chat-doc")
	w := httptest.NewRecorder()
	// The chat's own upload handler stores it; only the open goes through the
	// reader the Craft route wires.
	uploads := NewProxyHandler(g.f.db, newTestLogger(), sock)
	uploads.SetStoragePath(root)
	uploads.AgentChatAttachment(w, withWorkspaceUser(req, g.f.userID, g.f.wsID, "MANAGER"))
	var up struct {
		ID       string            `json:"id"`
		Storage  string            `json:"storage"`
		Audience map[string]string `json:"audience"`
	}
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &up) != nil || up.Storage != "blob" || up.Audience["kind"] != "crew" {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/v1/crews/"+g.crew+"/shared-files/"+up.ID+"/document", nil).WithContext(g.upload)
	req.SetPathValue("crewId", g.crew)
	req.SetPathValue("attachmentId", up.ID)
	w = httptest.NewRecorder()
	g.d.crewSharedDocument(w, req)
	var got craftNativeInitializeResponse
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Version != "1" {
		t.Fatalf("open: %d %s", w.Code, w.Body)
	}
	v := artifacts.NewVersionStore(g.f.db, artifacts.VersionOptions{Enabled: true, ContentType: "gridcraft"})
	m, err := v.ReadVersion(t.Context(), artifacts.VersionKey{WorkspaceID: g.f.wsID, PageID: got.PageID}, 1, func(context.Context, *sql.Tx) (string, error) { return "user:" + g.f.userID, nil })
	if err != nil || !bytes.Equal(m.Files[m.EntryPoint].Content, g.file) {
		t.Fatalf("version 1 is not the uploaded file: %v", err)
	}
	var digest string
	if err := g.f.db.QueryRow(`SELECT source_sha256 FROM crew_shared_documents WHERE attachment_id = ?`, up.ID).Scan(&digest); err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(g.file); digest != hex.EncodeToString(sum[:]) {
		t.Fatalf("document digest %s does not match the upload", digest)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if ipcCalls != 0 {
		t.Fatalf("a blob upload was read through crewshipd (%d calls)", ipcCalls)
	}
}

// Every file a Craft application reads becomes the crew's document in it, not
// only Excel and Word; anything else stays a download.
func TestCrewSharedDocumentOpensInEveryApplication(t *testing.T) {
	g := newCrewDocRig(t)
	for filename, want := range map[string]string{
		"Report.pdf": "PDF isn't turned on", "Plan.DXF": "CAD isn't turned on", "Hero.figcraft": "FigCraft isn't turned on", "Notes.txt": "unsupported",
	} {
		mustExec(t, g.f.db, `UPDATE attachments SET filename=? WHERE id='att-doc'`, filename)
		if w := g.open(g.upload); !strings.Contains(w.Body.String(), want) {
			t.Fatalf("%s: %d %s", filename, w.Code, w.Body)
		}
	}
	for i, app := range []string{"gridcraft", "wordcraft", "pdfcraft", "cadcraft", "figcraft", "deckcraft"} {
		mustExec(t, g.f.db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES(?,?,?,?,?,'{}')`, "every-"+app, g.f.wsID, "every-"+app, app, g.f.userID)
		mustExec(t, g.f.db, `INSERT INTO crew_shared_documents(page_id,workspace_id,crew_id,source_sha256,application,state) VALUES(?,?,?,?,?,'preparing')`, "every-"+app, g.f.wsID, g.crew, strings.Repeat("a", 64), app)
		if n := g.count(t, `SELECT count(*) FROM crew_shared_documents`); n != i+1 {
			t.Fatalf("%s: %d rows", app, n)
		}
	}
}
