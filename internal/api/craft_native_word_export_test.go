package api

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// wordExportRig is a Word document with two versions and a recording converter.
type wordExportRig struct {
	f     *pagesTransferRig
	h     *craftNativeHTTP
	d     *craftNativeDocumentsHTTP
	owner context.Context
	token string
	got   [][]byte
	fail  error
}

func wordExportFixture(t *testing.T) *wordExportRig {
	t.Helper()
	f, h, d, ctx, token, _, _ := craftNativeDocumentsFixture(t)
	s := artifacts.NewVersionStore(f.db, artifacts.VersionOptions{Enabled: true, ContentType: "wordcraft"})
	if _, err := s.Apply(t.Context(), artifacts.VersionKey{WorkspaceID: f.wsID, PageID: "native-page"}, artifacts.VersionRequest{BaseVersion: 1, EntryPoint: "document.json", Files: map[string]artifacts.VersionFile{"document.json": {Content: []byte(`{"v":2}`), MediaType: "application/json"}}}, func(context.Context, *sql.Tx) (string, error) { return "user:" + f.userID, nil }); err != nil {
		t.Fatal(err)
	}
	rig := &wordExportRig{f: f, h: h, d: d, owner: ctx, token: token}
	d.wordExport = func(_ context.Context, native []byte) ([]byte, error) {
		rig.got = append(rig.got, append([]byte(nil), native...))
		if rig.fail != nil {
			return nil, rig.fail
		}
		return []byte("PK-docx-of-" + string(native)), nil
	}
	return rig
}

func (rig *wordExportRig) issued(t *testing.T, ctx context.Context) string {
	t.Helper()
	w := craftNativeSessionCall(rig.h, ctx)
	if w.Code != 201 {
		return ""
	}
	var admission struct {
		Token string `json:"session_token"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &admission); err != nil {
		t.Fatal(err)
	}
	return admission.Token
}

func (rig *wordExportRig) export(ctx context.Context, token, query string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/api/v1/pages/native-page/craft/document/export.docx"+query, nil).WithContext(ctx)
	r.SetPathValue("slug", "native-page")
	if token != "" {
		r.Header.Set("X-Craft-Session", token)
	}
	w := httptest.NewRecorder()
	rig.d.exportDOCX(w, r)
	return w
}

func (rig *wordExportRig) audited(t *testing.T) []sheetAuditRow {
	t.Helper()
	return auditRowsOf(t, rig.f.db, "artifact.word_exported", "native-page")
}

// refused checks that nothing was handed out: no file, no file headers, no text.
func refusedWordExport(t *testing.T, name string, w *httptest.ResponseRecorder, want int) {
	t.Helper()
	if w.Code != want || strings.Contains(w.Body.String(), "PK-") || w.Header().Get("Content-Disposition") != "" {
		t.Fatalf("%s: %d %s %v, want %d without a file", name, w.Code, w.Body, w.Header(), want)
	}
}

// The owner downloads the last saved version, named after the page; the audit has no text.
func TestCraftWordExportDownloadsTheSavedHead(t *testing.T) {
	rig := wordExportFixture(t)
	w := rig.export(rig.owner, rig.token, "")
	if w.Code != 200 || w.Body.String() != `PK-docx-of-{"v":2}` {
		t.Fatalf("export %d %q", w.Code, w.Body)
	}
	h := w.Header()
	if h.Get("Content-Type") != documentDOCXMediaType || h.Get("Cache-Control") != "no-store" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("X-Craft-Version") != "2" {
		t.Fatalf("headers %v", h)
	}
	if h.Get(craftSheetCalculationHeader) != "" || h.Get(craftWordImportLossHeader) != "" {
		t.Fatalf("a whole Word document says something is missing: %v", h)
	}
	if cd := h.Get("Content-Disposition"); cd != `attachment; filename="Native.docx"; filename*=UTF-8''Native.docx` {
		t.Fatalf("disposition %q", cd)
	}
	rows := rig.audited(t)
	if len(rows) != 1 || rows[0].user != rig.f.userID {
		t.Fatalf("audit %+v", rows)
	}
	sum := sha256.Sum256(w.Body.Bytes())
	m := rows[0].meta
	if len(m) != 4 || m["version"] != "2" || m["format"] != "docx" || m["bytes"] != float64(w.Body.Len()) || m["sha256"] != fmt.Sprintf("%x", sum[:8]) {
		t.Fatalf("audit metadata %v", m)
	}
}

func TestCraftWordExportOfAVersion(t *testing.T) {
	rig := wordExportFixture(t)
	// Unlike a workbook Sheet, a Word document's version 1 is not the uploaded file.
	refusedWordExport(t, "history off", rig.export(rig.owner, rig.token, "?version=1"), 404)
	craftNativeEnableVersionHistory(t, rig.f.db, true)
	if w := rig.export(rig.owner, rig.token, "?version=1"); w.Code != 200 || w.Body.String() != `PK-docx-of-{"v":1}` || w.Header().Get("X-Craft-Version") != "1" {
		t.Fatalf("version 1: %d %q", w.Code, w.Body)
	}
	for q, want := range map[string]int{"?version=0": 400, "?version=01": 400, "?version=x": 400, "?version=9": 404} {
		refusedWordExport(t, q, rig.export(rig.owner, rig.token, q), want)
	}
	if rows := rig.audited(t); len(rows) != 1 || rows[0].meta["version"] != "1" {
		t.Fatalf("audit %+v", rows)
	}
}

// Whoever the document read refuses gets the same answer here, without a conversion or an audit row.
func TestCraftWordExportAuthorityMatchesDocumentRead(t *testing.T) {
	rig := wordExportFixture(t)
	f := rig.f
	mustExec(t, f.db, `INSERT INTO workspaces(id,name,slug) VALUES('word-other-ws','Other','word-other-ws')`)
	editor := craftNativeVersionsUser(t, f, "native-version-editor", "Editor Eva", true, "write")
	reader := craftNativeVersionsUser(t, f, "native-version-reader", "Reader Rita", true, "read")
	commenter := craftNativeVersionsUser(t, f, "native-version-commenter", "Commenter Cyril", true, "comment")
	guest := craftNativeVersionsUser(t, f, "native-version-guest", "Guest Gita", true, "read")
	mustExec(t, f.db, `UPDATE workspace_members SET access_mode='restricted' WHERE user_id='native-version-guest'`)
	outsider := craftNativeVersionsUser(t, f, "native-version-outsider", "Outsider Olga", false, "")
	admin := craftNativeVersionsMember(t, f, "native-version-admin", "Admin Ada", "ADMIN", "")
	elsewhere := context.WithValue(rig.owner, ctxWorkspaceID, "word-other-ws")
	ok := 0
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		token  string
		status int
	}{
		{"owner", rig.owner, rig.token, 200},
		{"editor", editor, rig.issued(t, editor), 200},
		{"administrator", admin, rig.issued(t, admin), 200},
		{"reader", reader, rig.issued(t, reader), 403},
		{"commenter", commenter, rig.issued(t, commenter), 403},
		{"guest", guest, rig.issued(t, guest), 403},
		{"non-member", outsider, rig.issued(t, outsider), 403},
		{"reader replaying the owner's admission", reader, rig.token, 403},
		{"non-member replaying the owner's admission", outsider, rig.token, 403},
		{"owner from another workspace", elsewhere, rig.token, 403},
		{"no admission", rig.owner, "", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := craftNativeDocumentCall(t, rig.d, tc.ctx, tc.token, "read", nil)
			before := len(rig.got)
			w := rig.export(tc.ctx, tc.token, "")
			if w.Code != tc.status || read.Code != tc.status {
				t.Fatalf("export %d %s, document read %d, want %d", w.Code, w.Body, read.Code, tc.status)
			}
			if tc.status == 200 {
				ok++
				return
			}
			refusedWordExport(t, tc.name, w, tc.status)
			if len(rig.got) != before {
				t.Fatal("a refused export was converted")
			}
		})
	}
	if rows := rig.audited(t); len(rows) != ok {
		t.Fatalf("%d audit rows for %d exports", len(rows), ok)
	}
}

// Access taken away, or the document deleted, ends the download on an admission already given.
func TestCraftWordExportEndsWithAccess(t *testing.T) {
	for name, revoke := range map[string]string{
		"grant revoked":    `DELETE FROM page_grants WHERE page_id='native-page' AND subject_id='native-version-editor'`,
		"document deleted": `DELETE FROM pages WHERE id='native-page'`,
	} {
		t.Run(name, func(t *testing.T) {
			rig := wordExportFixture(t)
			editor := craftNativeVersionsUser(t, rig.f, "native-version-editor", "Editor Eva", true, "write")
			token := rig.issued(t, editor)
			if w := rig.export(editor, token, ""); w.Code != 200 {
				t.Fatalf("before: %d %s", w.Code, w.Body)
			}
			mustExec(t, rig.f.db, revoke)
			read := craftNativeDocumentCall(t, rig.d, editor, token, "read", nil)
			if read.Code == 200 {
				t.Fatal("the document read still answers")
			}
			refusedWordExport(t, name, rig.export(editor, token, ""), read.Code)
			if len(rig.got) != 1 {
				t.Fatalf("%d conversions, want only the first", len(rig.got))
			}
		})
	}
}

// A failed conversion hands out and records nothing; the limit on conversions is the Sheet's own.
func TestCraftWordExportFailures(t *testing.T) {
	rig := wordExportFixture(t)
	for err, want := range map[error]int{
		mooring.ErrWordExportTooLarge:                           413,
		mooring.ErrWordExport:                                   500,
		errors.New("engine gone"):                               500,
		&mooring.EnginePreparingError{Application: "wordcraft"}: 503,
	} {
		rig.fail = err
		refusedWordExport(t, err.Error(), rig.export(rig.owner, rig.token, ""), want)
	}
	rig.fail = nil
	im := rig.d.importer()
	im.mu.Lock()
	im.exporting += craftNativeExportMaxActive
	im.mu.Unlock()
	before := len(rig.got)
	w := rig.export(rig.owner, rig.token, "")
	refusedWordExport(t, "busy", w, 503)
	if w.Header().Get("Retry-After") != "30" || len(rig.got) != before {
		t.Fatalf("busy: %v, converted %d", w.Header(), len(rig.got)-before)
	}
	im.mu.Lock()
	im.exporting -= craftNativeExportMaxActive
	im.mu.Unlock()
	if rows := rig.audited(t); len(rows) != 0 {
		t.Fatalf("failed exports audited: %+v", rows)
	}
	if w := rig.export(rig.owner, rig.token, ""); w.Code != 200 || im.exporting != 0 {
		t.Fatalf("after the failures: %d, %d slots held", w.Code, im.exporting)
	}
}

// Both audits come before the file: when either cannot be written, nothing is handed out.
func TestCraftWordExportNeedsBothAudits(t *testing.T) {
	for name, action := range map[string]string{
		"read audit":   "artifact.workspace_admin_accessed",
		"export audit": auditActionCraftWordExported,
	} {
		t.Run(name, func(t *testing.T) {
			rig := wordExportFixture(t)
			admin := craftNativeVersionsMember(t, rig.f, "native-version-admin", "Admin Ada", "ADMIN", "")
			token := rig.issued(t, admin)
			mustExec(t, rig.f.db, `CREATE TRIGGER deny_word_audit BEFORE INSERT ON audit_logs WHEN NEW.action='`+action+`' BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`)
			w := rig.export(admin, token, "")
			if len(rig.got) != 1 {
				t.Fatalf("%d conversions, want the one whose file is held back", len(rig.got))
			}
			if w.Code < 500 {
				t.Fatalf("status %d", w.Code)
			}
			refusedWordExport(t, name, w, w.Code)
			if rows := rig.audited(t); len(rows) != 0 {
				t.Fatalf("audited as exported: %+v", rows)
			}
			mustExec(t, rig.f.db, `DROP TRIGGER deny_word_audit`)
			if w := rig.export(admin, token, ""); w.Code != 200 {
				t.Fatalf("with the audit back: %d %s", w.Code, w.Body)
			}
		})
	}
}

// Access is judged again once the file is ready: taken away during the conversion, nothing is
// handed out or recorded as downloaded.
func TestCraftWordExportAccessRemovedDuringConversion(t *testing.T) {
	rig := wordExportFixture(t)
	editor := craftNativeVersionsUser(t, rig.f, "native-version-editor", "Editor Eva", true, "write")
	token := rig.issued(t, editor)
	convert := rig.d.wordExport
	rig.d.wordExport = func(ctx context.Context, native []byte) ([]byte, error) {
		mustExec(t, rig.f.db, `DELETE FROM page_grants WHERE page_id='native-page' AND subject_id='native-version-editor'`)
		return convert(ctx, native)
	}
	refusedWordExport(t, "running download", rig.export(editor, token, ""), 403)
	if len(rig.got) != 1 {
		t.Fatalf("%d conversions, want one", len(rig.got))
	}
	if rows := rig.audited(t); len(rows) != 0 {
		t.Fatalf("audited as exported: %+v", rows)
	}
}

// A Sheet has no docx export.
func TestCraftWordExportRefusesASheet(t *testing.T) {
	rig := sheetExportFixture(t)
	rig.d.wordExport = func(context.Context, []byte) ([]byte, error) { t.Fatal("converted a Sheet"); return nil, nil }
	r := httptest.NewRequest(http.MethodGet, "/api/v1/pages/native-page/craft/document/export.docx", nil).WithContext(rig.owner)
	r.SetPathValue("slug", "native-page")
	r.Header.Set("X-Craft-Session", rig.token)
	w := httptest.NewRecorder()
	rig.d.exportDOCX(w, r)
	refusedWordExport(t, "sheet", w, 422)
}

// What the import left out is said on every download, also after a save that dropped the
// document's own record of it.
func TestCraftWordExportSaysWhatTheImportLeftOut(t *testing.T) {
	const table, unchecked = `"http://schemas.openxmlformats.org/wordprocessingml/2006/main#trPr/ins"`, `"http://schemas.openxmlformats.org/wordprocessingml/2006/main#unchecked"`
	for name, tc := range map[string]struct{ namespaces, want string }{
		"tracked table rows": {table, "table-changes"},
		"extension markup":   {`"urn:x-zz"`, "extension"},
		"not checked":        {unchecked, "unchecked"},
		"everything":         {`"urn:x-zz",` + table + `,` + unchecked, "table-changes, extension, unchecked"},
	} {
		t.Run(name, func(t *testing.T) {
			rig := wordExportFixture(t)
			mustExec(t, rig.f.db, `INSERT INTO craft_native_import_losses(page_id,workspace_id,record_json,created_at) VALUES('native-page',?,?,'2026-12-26T00:00:00Z')`, rig.f.wsID, `[{"part":"word/document.xml","namespaces":[`+tc.namespaces+`]}]`)
			if w := rig.export(rig.owner, rig.token, ""); w.Code != 200 || w.Header().Get(craftWordImportLossHeader) != tc.want {
				t.Fatalf("%d, says %q, want %q", w.Code, w.Header().Get(craftWordImportLossHeader), tc.want)
			}
		})
	}
	rig := wordExportFixture(t)
	mustExec(t, rig.f.db, `INSERT INTO craft_native_import_losses(page_id,workspace_id,record_json,created_at) VALUES('native-page',?,'[1]','2026-12-26T00:00:00Z')`, rig.f.wsID)
	if w := rig.export(rig.owner, rig.token, ""); w.Code != 200 || w.Header().Get(craftWordImportLossHeader) != "unknown" {
		t.Fatalf("an unreadable record: %d %q, want unknown", w.Code, w.Header().Get(craftWordImportLossHeader))
	}
}

// wordRoundTripEngine writes the model into a real .docx package and reads it back from one.
type wordRoundTripEngine struct{ wordConvertEngine }

func (e *wordRoundTripEngine) Run(_ context.Context, dir string, args []string, stdout, _ io.Writer) error {
	in, err := os.ReadFile(filepath.Join(dir, filepath.Base(args[1])))
	if err != nil {
		return err
	}
	var out bytes.Buffer
	if filepath.Ext(args[2]) == ".docx" {
		e.exports++
		z := zip.NewWriter(&out)
		part, err := z.Create("word/document.xml")
		if err != nil {
			return err
		}
		if err := errors.Join(xml.EscapeText(part, in), z.Close()); err != nil {
			return err
		}
	} else {
		e.imports++
		z, err := zip.NewReader(bytes.NewReader(in), int64(len(in)))
		if err != nil {
			return err
		}
		part, err := z.Open("word/document.xml")
		if err != nil {
			return err
		}
		text, err := io.ReadAll(part)
		if err != nil {
			return err
		}
		out.WriteString(html.UnescapeString(string(text)))
	}
	if err := os.WriteFile(filepath.Join(dir, filepath.Base(args[2])), out.Bytes(), 0o600); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "wrote %s\n", args[2])
	return err
}

// The downloaded file is a Word file the upload takes, and it gives the same document again.
func TestCraftWordExportCanBeUploadedAgain(t *testing.T) {
	rig := wordExportFixture(t)
	rig.d.wordExport = nil
	engine := &wordRoundTripEngine{}
	rig.d.mu.Lock()
	rig.d.profiles = map[string]CraftNativeDocumentProfile{"wordcraft": {Application: "wordcraft", Engine: engine, CLISHA256: engine.SHA256()}}
	rig.d.mu.Unlock()
	w := rig.export(rig.owner, rig.token, "")
	if w.Code != 200 || engine.exports != 1 {
		t.Fatalf("export %d %s, engine wrote %d files", w.Code, w.Body, engine.exports)
	}
	native, err := rig.d.convertWordFile(t.Context(), w.Body.Bytes(), "Native.docx")
	if err != nil || string(native) != `{"v":2}` || engine.imports != 1 {
		t.Fatalf("upload of the download: %q %v", native, err)
	}
}

// The check before sending leaves the page as it was read alone: the audits and the file name go by that.
func TestCraftWordExportKeepsTheRecordOfTheRead(t *testing.T) {
	rig := wordExportFixture(t)
	var capture *craftNativeReadCapture
	var read *pageRecord
	convert := rig.d.wordExport
	rig.d.wordExport = func(ctx context.Context, native []byte) ([]byte, error) {
		capture, _ = ctx.Value(craftNativeReadCaptureKey{}).(*craftNativeReadCapture)
		if capture == nil || capture.record == nil {
			t.Fatal("no record of the read")
		}
		read = capture.record
		mustExec(t, rig.f.db, `UPDATE pages SET name='Renamed meanwhile' WHERE id='native-page'`)
		return convert(ctx, native)
	}
	w := rig.export(rig.owner, rig.token, "")
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if capture.record != read {
		t.Fatalf("the record of the read was replaced: %q, want %q", capture.record.Name, read.Name)
	}
	if name := w.Header().Get("Content-Disposition"); strings.Contains(name, "Renamed") {
		t.Fatalf("named after a later state: %s", name)
	}
}
