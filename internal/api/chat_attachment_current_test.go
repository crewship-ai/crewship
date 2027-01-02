package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
)

// downloadChatDoc is the chat file's download as ctx reads it, with query
// appended to the route ("" for none).
func (g *crewDocRig) downloadChatDoc(ctx context.Context, attachmentID, query string) *httptest.ResponseRecorder {
	target := "/api/v1/agents/agent-doc/chats/chat-doc/attachments/" + attachmentID
	if query != "" {
		target += "?" + query
	}
	req := httptest.NewRequest(http.MethodGet, target, nil).WithContext(context.WithValue(ctx, ctxRole, "MEMBER"))
	req.SetPathValue("agentId", "agent-doc")
	req.SetPathValue("chatId", "chat-doc")
	req.SetPathValue("attachmentId", attachmentID)
	w := httptest.NewRecorder()
	g.d.sharedFiles.chatDocumentExport, g.d.sharedFiles.sheetFile = g.d.chatDocumentExport, g.d.chatSheetFile
	g.d.sharedFiles.DownloadAgentChatAttachment(w, req)
	return w
}

func expectChatDownload(t *testing.T, what string, w *httptest.ResponseRecorder, body []byte, source, version string) {
	t.Helper()
	if w.Code != http.StatusOK || w.Body.String() != string(body) {
		t.Fatalf("%s: %d, %d bytes (want %d) %.80q", what, w.Code, w.Body.Len(), len(body), w.Body.String())
	}
	if got := w.Header().Get(chatAttachmentSourceHeader); got != source {
		t.Errorf("%s: source %q, want %q", what, got, source)
	}
	if got := w.Header().Get(chatAttachmentVersionHeader); got != version {
		t.Errorf("%s: version %q, want %q", what, got, version)
	}
	if got := w.Header().Get("Cache-Control"); !strings.Contains(got, "no-store") {
		t.Errorf("%s: Cache-Control %q", what, got)
	}
}

// A workbook saved in Sheet downloads as the saved workbook, under the
// file's own name; the upload is still there on request. Until the first
// save the download is the upload. Someone outside the private chat gets the
// chat's 404 either way.
func TestChatAttachmentDownloadServesTheLatestSave(t *testing.T) {
	g := newCrewDocRig(t)
	expectChatDownload(t, "never opened", g.downloadChatDoc(g.upload, "att-doc", ""), g.file, chatAttachmentSourceUpload, "")
	pageID := g.openChatDocPage(t)
	expectChatDownload(t, "opened, not saved", g.downloadChatDoc(g.upload, "att-doc", ""), g.file, chatAttachmentSourceUpload, "")

	saved := craftTestWorkbook(t, "xlsx", "saved plan")
	g.saveChatDocVersion(t, pageID, "user:"+g.f.userID, 1, "workbook.xlsx", saved, nil)
	w := g.downloadChatDoc(g.upload, "att-doc", "")
	expectChatDownload(t, "after a save", w, saved, chatAttachmentSourceDocument, "2")
	if cd := w.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment;") || !strings.Contains(cd, "Pl%C3%A1n%20Q1.xlsx") {
		t.Errorf("Content-Disposition %q", cd)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Errorf("Content-Type %q", ct)
	}
	expectChatDownload(t, "latest asked", g.downloadChatDoc(g.upload, "att-doc", "version=latest"), saved, chatAttachmentSourceDocument, "2")
	expectChatDownload(t, "original asked", g.downloadChatDoc(g.upload, "att-doc", "version=original"), g.file, chatAttachmentSourceUpload, "")

	again := []byte("PK\x03\x04 third")
	g.saveChatDocVersion(t, pageID, "agent:agent-doc", 2, "workbook.xlsx", again, nil)
	expectChatDownload(t, "after an agent's save", g.downloadChatDoc(g.upload, "att-doc", ""), again, chatAttachmentSourceDocument, "3")

	if w := g.downloadChatDoc(g.upload, "att-doc", "version=2"); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown version: %d %s", w.Code, w.Body)
	}
	for _, q := range []string{"", "version=original"} {
		if w := g.downloadChatDoc(g.colleague, "att-doc", q); w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "PK") {
			t.Fatalf("outside the private chat (%q): %d %s", q, w.Code, w.Body)
		}
	}
}

// A Word file saved in Word downloads as a .docx the Word engine writes from
// the saved document, under the file's own name. When the export fails the
// download says so and hands out nothing — never the stale upload.
func TestChatAttachmentDownloadExportsTheSavedWordDocument(t *testing.T) {
	for _, ext := range []string{".doc", ".docx"} {
		t.Run(ext, func(t *testing.T) { checkChatWordDownload(t, ext) })
	}
}

func checkChatWordDownload(t *testing.T, ext string) {
	g := newCrewDocRig(t)
	engine := &wordConvertEngine{model: wordChatModel}
	g.withWord(engine)
	upload := []byte("PK\x03\x04word meeting notes")
	if ext == ".doc" {
		upload = []byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1word meeting notes")
	}
	g.wordAttachment(t, "att-word", "Meeting notes"+ext, upload)
	w := g.openInChat(g.upload, "att-word")
	var opened craftNativeInitializeResponse
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &opened) != nil {
		t.Fatalf("open: %d %s", w.Code, w.Body)
	}
	expectChatDownload(t, "opened, not saved", g.downloadChatDoc(g.upload, "att-word", ""), upload, chatAttachmentSourceUpload, "")

	model := `{"body":[{"kind":"para","text":"Edited notes","runs":[]}]}`
	v := artifacts.NewVersionStore(g.f.db, artifacts.VersionOptions{Enabled: true, ContentType: "wordcraft"})
	if _, err := v.Apply(t.Context(), artifacts.VersionKey{WorkspaceID: g.f.wsID, PageID: opened.PageID},
		artifacts.VersionRequest{BaseVersion: 1, EntryPoint: "document.json", Files: map[string]artifacts.VersionFile{"document.json": {Content: []byte(model), MediaType: "application/json"}}},
		func(context.Context, *sql.Tx) (string, error) { return "user:" + g.f.userID, nil }); err != nil {
		t.Fatal(err)
	}
	w = g.downloadChatDoc(g.upload, "att-word", "")
	expectChatDownload(t, "after a save", w, []byte("PK\x03\x04docx:"+model), chatAttachmentSourceDocument, "2")
	if cd := w.Header().Get("Content-Disposition"); !strings.Contains(cd, "Meeting notes.docx") {
		t.Errorf("Content-Disposition %q", cd)
	}
	if w.Header().Get("Content-Type") != documentDOCXMediaType {
		t.Fatalf("export MIME: %v", w.Header())
	}
	original := g.downloadChatDoc(g.upload, "att-word", "version=original")
	if !strings.Contains(original.Header().Get("Content-Disposition"), "Meeting notes"+ext+`"`) || original.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("original metadata: %v", original.Header())
	}
	engine.mu.Lock()
	exports := engine.exports
	engine.mu.Unlock()
	if exports != 1 {
		t.Fatalf("exports: %d", exports)
	}
	expectChatDownload(t, "original asked", g.downloadChatDoc(g.upload, "att-word", "version=original"), upload, chatAttachmentSourceUpload, "")
	if w := g.downloadChatDoc(g.colleague, "att-word", ""); w.Code != http.StatusNotFound {
		t.Fatalf("outside the private chat: %d %s", w.Code, w.Body)
	}

	g.d.wordExport = func(context.Context, []byte) ([]byte, error) { return nil, errors.New("engine failed") }
	w = g.downloadChatDoc(g.upload, "att-word", "")
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), `"code":"export_failed"`) || strings.Contains(w.Body.String(), "meeting notes") {
		t.Fatalf("failed export: %d %s", w.Code, w.Body)
	}
	if w.Header().Get("Content-Disposition") != "" {
		t.Fatalf("a failed export is framed as a file: %q", w.Header().Get("Content-Disposition"))
	}
}

// seedChatDocVersions makes the attachment's Craft document with the given
// versions, version 1 first.
func seedChatDocVersions(t *testing.T, db *sql.DB, ws, chat, attachmentID, user, application, entry string, versions ...[]byte) {
	t.Helper()
	mustExec(t, db, `PRAGMA synchronous=FULL`)
	pageID := "page-" + attachmentID
	execOrFatal(t, db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json,created_at,updated_at) VALUES(?,?,?,?,?,'{}','2026-12-17T00:00:00Z','2026-12-17T00:00:00Z')`,
		pageID, ws, "chat-"+pageID, attachmentID, user)
	execOrFatal(t, db, `INSERT INTO chat_attachment_documents(page_id,workspace_id,chat_id,attachment_id,source_sha256,application,state,created_by) VALUES(?,?,?,?,?,?,'ready',?)`,
		pageID, ws, chat, attachmentID, strings.Repeat("0", 64), application, user)
	v := artifacts.NewVersionStore(db, artifacts.VersionOptions{Enabled: true, ContentType: application})
	for i, content := range versions {
		if _, err := v.Apply(t.Context(), artifacts.VersionKey{WorkspaceID: ws, PageID: pageID},
			artifacts.VersionRequest{BaseVersion: int64(i), EntryPoint: entry, Files: map[string]artifacts.VersionFile{entry: {Content: content, MediaType: "application/octet-stream"}}},
			func(context.Context, *sql.Tx) (string, error) { return "user:" + user, nil }); err != nil {
			t.Fatalf("version %d: %v", i+1, err)
		}
	}
}

// The agent's read of its chat's file answers the latest saved version and
// says so (source "document", its version and the served bytes' size and
// digest); ?version=original answers the upload. The audience is unchanged:
// another chat's run still gets the 404.
func TestInternalChatAttachmentRead_LatestSavedVersion(t *testing.T) {
	issues, ws, crew, lead, user := newInternalIssueHandler(t)
	db := issues.db
	execOrFatal(t, db, `UPDATE workspace_members SET role='MANAGER' WHERE user_id=?`, user)
	door := NewInternalChatAttachmentHandler(db, newTestLogger(), inboxTestMaster, t.TempDir())
	own := seedInboxPrivateRun(t, db, ws, crew, lead, user, "cur-chat-a", "cur-run-a", "read my workbook")
	other := seedInboxPrivateRun(t, db, ws, crew, lead, user, "cur-chat-b", "cur-run-b", "another chat")
	seedBlobChatAttachment(t, door, ws, own.chat, "cur-book", "book.xlsx", "UPLOADED BOOK", attachmentStateStored)
	seedBlobChatAttachment(t, door, ws, own.chat, "cur-word", "notes.docx", "UPLOADED NOTES", attachmentStateStored)
	ownDoor := newChatAttachmentDoor(own, door)

	readJSON := func(rr *httptest.ResponseRecorder) chatAgentAttachmentContent {
		t.Helper()
		var got chatAgentAttachmentContent
		if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &got) != nil {
			t.Fatalf("read: %d %s", rr.Code, rr.Body)
		}
		return got
	}
	if got := readJSON(ownDoor.read(t, "cur-book")); got.Source != chatAttachmentSourceUpload || got.Version != 0 || !strings.Contains(got.Content, "UPLOADED BOOK") {
		t.Fatalf("before any document: %+v", got)
	}

	seedChatDocVersions(t, db, ws, own.chat, "cur-book", user, "gridcraft", "workbook.xlsx", []byte("UPLOADED BOOK"), []byte("SAVED BOOK"))
	got := readJSON(ownDoor.read(t, "cur-book"))
	if got.Source != chatAttachmentSourceDocument || got.Version != 2 || !strings.Contains(got.Content, "SAVED BOOK") ||
		got.SizeBytes != int64(len("SAVED BOOK")) || got.SHA256 != attachmentDigest([]byte("SAVED BOOK")) {
		t.Fatalf("after a save: %+v", got)
	}
	rr := ownDoor.content(t, "cur-book")
	if rr.Code != http.StatusOK || rr.Body.String() != "SAVED BOOK" || rr.Header().Get(agentAttachmentSHA256Header) != attachmentDigest([]byte("SAVED BOOK")) ||
		rr.Header().Get(agentAttachmentSizeHeader) != "10" || rr.Header().Get(chatAttachmentSourceHeader) != chatAttachmentSourceDocument || rr.Header().Get(chatAttachmentVersionHeader) != "2" {
		t.Fatalf("content after a save: %d %q %v", rr.Code, rr.Body, rr.Header())
	}

	original := ownDoor
	original.qRun += "&version=original"
	if got := readJSON(original.read(t, "cur-book")); got.Source != chatAttachmentSourceUpload || !strings.Contains(got.Content, "UPLOADED BOOK") {
		t.Fatalf("original asked: %+v", got)
	}
	if rr := original.content(t, "cur-book"); rr.Code != http.StatusOK || rr.Body.String() != "UPLOADED BOOK" || rr.Header().Get(chatAttachmentSourceHeader) != chatAttachmentSourceUpload {
		t.Fatalf("original content: %d %q", rr.Code, rr.Body)
	}

	// Word's saved model is exported as .docx; without an exporter the read
	// fails instead of answering the stale upload.
	seedChatDocVersions(t, db, ws, own.chat, "cur-word", user, "wordcraft", "document.json", []byte(`{"v":1}`), []byte(`{"v":2}`))
	if rr := ownDoor.read(t, "cur-word"); rr.Code != http.StatusBadGateway || strings.Contains(rr.Body.String(), "UPLOADED") {
		t.Fatalf("no exporter: %d %s", rr.Code, rr.Body)
	}
	door.chatDocumentExport = func(_ context.Context, application string, native []byte) ([]byte, error) {
		return append([]byte("PK\x03\x04"+application+":"), native...), nil
	}
	for _, ext := range []string{".doc", ".docx"} {
		execOrFatal(t, db, `UPDATE attachments SET filename=?, content_type='application/msword' WHERE id='cur-word'`, "notes"+ext)
		latest := readJSON(ownDoor.read(t, "cur-word"))
		if !strings.Contains(latest.Filename, "notes.docx") || latest.ContentType != documentDOCXMediaType {
			t.Fatalf("latest metadata: %+v", latest)
		}
		upload := readJSON(original.read(t, "cur-word"))
		if !strings.Contains(upload.Filename, "notes"+ext) || upload.ContentType != "application/msword" {
			t.Fatalf("original metadata: %+v", upload)
		}
	}
	rr = ownDoor.content(t, "cur-word")
	if rr.Code != http.StatusOK || rr.Body.String() != "PK\x03\x04wordcraft:{\"v\":2}" || rr.Header().Get(chatAttachmentVersionHeader) != "2" {
		t.Fatalf("exported Word: %d %q", rr.Code, rr.Body)
	}

	// Another chat's run is refused as before, whatever version it asks for.
	otherDoor := newChatAttachmentDoor(other, door)
	if rr := otherDoor.read(t, "cur-book"); rr.Code != http.StatusNotFound {
		t.Fatalf("another chat's run: %d %s", rr.Code, rr.Body)
	}
	otherDoor.qRun += "&version=original"
	if rr := otherDoor.content(t, "cur-book"); rr.Code != http.StatusNotFound {
		t.Fatalf("another chat's run, original: %d %s", rr.Code, rr.Body)
	}
}

// A workbook opened as a Sheet says on the download whether its results can be
// used, as the Sheet's own download does.
func TestChatAttachmentDownloadSaysWhetherTheSheetIsCalculated(t *testing.T) {
	g := newCrewDocRig(t)
	g.d.recalculations = newSheetRecalculations(g.d, g.f.db, newTestLogger(), nil)
	expect := func(query, want string) {
		t.Helper()
		if w := g.downloadChatDoc(g.upload, "att-doc", query); w.Code != http.StatusOK || w.Header().Get(craftSheetCalculationHeader) != want {
			t.Fatalf("%q: %d, state %q, want %q", query, w.Code, w.Header().Get(craftSheetCalculationHeader), want)
		}
	}
	expect("", "") // never opened as a Sheet
	pageID := g.openChatDocPage(t)
	g.saveChatDocVersion(t, pageID, "user:"+g.f.userID, 1, "workbook.xlsx", recalculationBook(t, "", false), nil)
	expect("", "pending")
	mustExec(t, g.f.db, `UPDATE sheet_recalculations SET state='incomplete',reason='functions',cells='["Sheet1!B1"]',kept=1 WHERE state='pending'`)
	expect("", "incomplete")
	g.saveChatDocVersion(t, pageID, "user:"+g.f.userID, 2, "workbook.xlsx", recalculationBook(t, "<v>42</v>", false), nil)
	expect("", "current")
	mustExec(t, g.f.db, `INSERT INTO sheet_recalculations(page_id,workspace_id,source_sha256,state,reason,created_at,updated_at)
		SELECT page_id,workspace_id,json_extract(f.value,'$.hash'),'failed','unreadable','','' FROM artifact_versions v, json_each(v.manifest_json,'$.files') f WHERE v.page_id=? AND v.version=1
		ON CONFLICT DO UPDATE SET state=excluded.state,reason=excluded.reason`, pageID)
	expect("version=original", "failed")
}
