package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newImportRig is an empty page whose owner has not started a Sheet yet.
func newImportRig(t *testing.T) *gateRig {
	t.Helper()
	rig := &gateRig{recalculationRig: newRecalculationRig(t)}
	mustExec(t, rig.db, `DELETE FROM craft_native_documents WHERE page_id='native-page'`)
	return rig
}

// upload starts the Sheet from an .xlsx file the way the browser does, and
// goes on in the session the answer opened.
func (rig *gateRig) upload(t *testing.T, file []byte, chat string) craftNativeInitializeResponse {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/pages/native-page/craft/initialize", bytes.NewReader(file)).WithContext(rig.ctx)
	r.SetPathValue("slug", "native-page")
	r.Header.Set("Content-Type", workbookBinary)
	r.Header.Set("X-Craft-Metadata", base64.RawURLEncoding.EncodeToString([]byte(`{"application_id":"gridcraft"}`)))
	if chat != "" {
		r.Header.Set("X-Craft-Chat", chat)
	}
	w := httptest.NewRecorder()
	rig.d.initialize(w, r)
	made := createdDocument(t, w)
	if made.ContentHash != workbookHash(file) {
		t.Fatalf("version 1 is not the uploaded file: %+v", made)
	}
	rig.token, rig.session = made.Token, made.SessionID
	return made
}

// original downloads the uploaded file as a workspace with default settings
// does, both as the current file and as the original.
func (rig *gateRig) original(t *testing.T, file []byte, calculation string) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/pages/native-page/craft/document/export.xlsx", nil).WithContext(rig.ctx)
	r.SetPathValue("slug", "native-page")
	r.Header.Set("X-Craft-Session", rig.token)
	head := httptest.NewRecorder()
	rig.d.exportXLSX(head, r)
	for name, w := range map[string]*httptest.ResponseRecorder{"current": head, "original": rig.export(t, "1")} {
		if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), file) || w.Header().Get(craftSheetCalculationHeader) != calculation {
			t.Fatalf("download the %s file: %d %v", name, w.Code, w.Header())
		}
	}
}

func (rig *gateRig) sheetXML(t *testing.T) string {
	t.Helper()
	return recalculationPart(t, rig.head(t).Manifest.Files["workbook.xlsx"].Content, "xl/worksheets/sheet1.xml")
}

func TestSheetImportOfAFileWithResults(t *testing.T) {
	rig := newImportRig(t)
	made := rig.upload(t, recalculationBook(t, "<v>42</v>", false), "")
	rig.expect(t, 1, "current", "")
	if got := rig.state(t); got.State != "current" || !got.CanEdit || got.Message != "" {
		t.Fatalf("%+v", got)
	}
	rig.edit(t, made.Generation, "<v>21</v>", "<v>22</v>")
	if rig.head(t).LatestVersion != 2 || rig.calls != 0 {
		t.Fatalf("version %d, %d calculations", rig.head(t).LatestVersion, rig.calls)
	}
}

func TestSheetImportOfAFileWithoutResults(t *testing.T) {
	for name, tc := range map[string]struct {
		stored  string
		flag    bool
		chat    bool
		restart bool
	}{
		"zeros":                      {stored: "<v>0</v>", flag: true},
		"no stored result":           {},
		"opened from a chat":         {stored: "<v>0</v>", flag: true, chat: true},
		"the server restarted first": {stored: "<v>0</v>", flag: true, restart: true},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newImportRig(t)
			chat := ""
			if tc.chat {
				chat = "import-chat"
				mustExec(t, rig.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('import-crew',?,'Import','import')`, rig.wsID)
				mustExec(t, rig.db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('import-agent',?,'import-crew','Import','import')`, rig.wsID)
				mustExec(t, rig.db, `INSERT INTO chats(id,agent_id,workspace_id,created_by,origin) VALUES(?,'import-agent',?,?,'UI')`, chat, rig.wsID, rig.userID)
			}
			file := recalculationBook(t, tc.stored, tc.flag)
			made := rig.upload(t, file, chat)
			if made.ChatRef != tc.chat {
				t.Fatalf("chat: %+v", made)
			}
			rig.expect(t, 1, "pending", "")
			rig.refused(t, CraftSheetReasonCalculating)
			if got := rig.state(t); got.CanEdit || got.Message == "" {
				t.Fatalf("%+v", got)
			}
			if w := rig.tryEdit(t, made.Generation, "<v>21</v>", "<v>22</v>"); w.Code != 409 {
				t.Fatalf("saved before the calculation: %d %s", w.Code, w.Body)
			}
			// The uploaded file can always be taken back, with a warning.
			rig.original(t, file, "pending")
			if tc.restart {
				rig.restart(t)
			} else {
				rig.work(t)
			}
			rig.expect(t, 2, "current", "")
			if !strings.Contains(rig.sheetXML(t), "<v>42</v>") || rig.calls != 1 {
				t.Fatalf("%d calculations: %s", rig.calls, rig.sheetXML(t))
			}
			if w := rig.export(t, "1"); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), file) {
				t.Fatalf("the original after the calculation: %d", w.Code)
			}
			rig.edit(t, rig.acquired(t), "<v>21</v>", "<v>22</v>")
		})
	}
}

func TestSheetImportOfAFileWithAnUnknownFunction(t *testing.T) {
	rig := newImportRig(t)
	rig.unknown = "B1"
	rig.upload(t, recalculationBook(t, `<v>7</v></c><c r="C1"><f>A1*2</f><v>0</v>`, true), "")
	rig.work(t)
	rig.expect(t, 2, "incomplete", "functions")
	// What the file had for it stays; the rest is calculated.
	if xml := rig.sheetXML(t); !strings.Contains(xml, "<v>7</v>") || !strings.Contains(xml, "<v>42</v>") {
		t.Fatal(xml)
	}
	rig.refused(t, CraftSheetReasonNotCalculated)
	if got := rig.state(t); !got.CanConfirm || !strings.Contains(got.Message, "Sheet1!B1") {
		t.Fatalf("%+v", got)
	}
	if code := rig.decide(t, "edit_anyway", "2"); code != 200 {
		t.Fatal(code)
	}
	rig.edit(t, rig.acquired(t), "<v>21</v>", "<v>22</v>")
}

func TestSheetImportOfAFileTheEngineFailsOn(t *testing.T) {
	rig := newImportRig(t)
	file := recalculationBook(t, "<v>0</v>", true)
	rig.upload(t, file, "")
	mustExec(t, rig.db, `UPDATE sheet_recalculations SET attempts=2,updated_at='2026-01-01T00:00:00Z'`)
	rig.during = func(context.Context) error { return errors.New("engine stopped") }
	if err := rig.p.drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	rig.expect(t, 1, "failed", "engine")
	rig.refused(t, CraftSheetReasonNotCalculated)
	rig.original(t, file, "failed")
	rig.during = nil
	if code := rig.decide(t, "retry", "1"); code != 200 {
		t.Fatal(code)
	}
	rig.work(t)
	rig.expect(t, 2, "current", "")
}

// The import through a finished conversion job belongs to servers that keep
// Sheets in the old format; here it must not start one past the check.
func TestSheetImportJobDoesNotPublishAWorkbook(t *testing.T) {
	rig := newImportRig(t)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/pages/native-page/craft/import/x/initialize", nil).WithContext(rig.ctx)
	r.SetPathValue("slug", "native-page")
	r.SetPathValue("id", "x")
	w := httptest.NewRecorder()
	rig.d.importInitialize(w, r)
	var out struct {
		Code string `json:"code"`
	}
	if w.Code != 404 || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Code != "use_initialize" || rig.records(t) != 0 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var n int
	if err := rig.db.QueryRow(`SELECT count(*) FROM artifact_version_heads WHERE page_id='native-page'`).Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}
