package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/mooring"
)

func (rig *gateRig) export(t *testing.T, version string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/pages/native-page/craft/document/export.xlsx?version="+version, nil).WithContext(rig.ctx)
	r.SetPathValue("slug", "native-page")
	r.Header.Set("X-Craft-Session", rig.token)
	w := httptest.NewRecorder()
	rig.d.exportXLSX(w, r)
	return w
}

// history is the warning of every listed version.
func (rig *gateRig) history(t *testing.T) map[string]string {
	t.Helper()
	w := craftNativeVersionsCall(rig.d, rig.ctx, rig.token)
	var out craftNativeVersionsResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("versions: %d %s", w.Code, w.Body)
	}
	got := map[string]string{}
	for _, v := range out.Versions {
		got[v.Version] = v.CalculationWarning
	}
	return got
}

func TestSheetStateOfAFileNobodyChecked(t *testing.T) {
	for name, tc := range map[string]struct {
		stored  string
		version string
	}{"healthy": {"<v>42</v>", "1"}, "without results": {"<v>0</v>", "2"}} {
		t.Run(name, func(t *testing.T) {
			rig := newGateRig(t)
			rig.save(t, 0, recalculationBook(t, tc.stored, tc.stored == "<v>0</v>"))
			mustExec(t, rig.db, `DELETE FROM sheet_recalculations`)
			got := rig.state(t)
			if got.State != sheetUnchecked || got.CanEdit || got.Message == "" {
				t.Fatalf("%+v", got)
			}
			rig.work(t) // the look alone asked for the check
			if got = rig.state(t); got.State != "current" || !got.CanEdit || got.Version != tc.version {
				t.Fatalf("%+v", got)
			}
		})
	}
}

func TestSheetStateDuringEditing(t *testing.T) {
	rig := newGateRig(t)
	rig.save(t, 0, recalculationBook(t, "<v>42</v>", false))
	generation := rig.acquired(t)
	rig.edit(t, generation, "<v>21</v>", "<v>22</v>")
	if got := rig.state(t); got.State != sheetUnchecked || !got.CanEdit || got.Message != "" {
		t.Fatalf("%+v", got)
	}
	if len(rig.p.queue) != 0 {
		t.Fatal("looking at a Sheet in the middle of editing asked for a check")
	}
	rig.edit(t, generation, "<v>22</v>", "<v>23</v>")
}

func TestSheetHistoryAndDownloadWarn(t *testing.T) {
	rig := newUnknownRig(t)
	craftNativeEnableVersionHistory(t, rig.db, true)
	if err := rig.p.sweep(rig.ctx); err != nil {
		t.Fatal(err)
	}
	got := rig.history(t)
	if !strings.Contains(got["1"], "may be missing or wrong") || !strings.Contains(got["2"], "Sheet1!B1") {
		t.Fatalf("%q", got)
	}
	for version, want := range map[string]string{"1": "failed", "2": "incomplete"} {
		if w := rig.export(t, version); w.Code != 200 || w.Header().Get(craftSheetCalculationHeader) != want {
			t.Fatalf("download %s: %d %v", version, w.Code, w.Header())
		}
	}
	// A version from before the records is checked when somebody opens it.
	mustExec(t, rig.db, `DELETE FROM sheet_recalculations`)
	if got = rig.history(t); got["1"] != "" {
		t.Fatalf("%q", got)
	}
	r := httptest.NewRequest(http.MethodGet, "/api/v1/pages/native-page/craft/document/versions/1", nil).WithContext(rig.ctx)
	r.SetPathValue("slug", "native-page")
	r.SetPathValue("version", "1")
	r.Header.Set("X-Craft-Session", rig.token)
	w := httptest.NewRecorder()
	rig.d.readVersion(w, r)
	var opened craftNativeVersionDocumentResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &opened) != nil || opened.CalculationWarning == "" {
		t.Fatalf("open: %d %s", w.Code, w.Body)
	}
	if got = rig.history(t); got["1"] == "" {
		t.Fatalf("%q", got)
	}

	healthy := newGateRig(t)
	healthy.save(t, 0, recalculationBook(t, "<v>42</v>", false))
	craftNativeEnableVersionHistory(t, healthy.db, true)
	if w := healthy.export(t, "1"); w.Header().Get(craftSheetCalculationHeader) != "current" || healthy.history(t)["1"] != "" {
		t.Fatalf("a healthy Sheet: %v", w.Header())
	}
}

// A decision is about one version, also when another one has the same file.
func TestSheetGateConfirmationIsForOneVersion(t *testing.T) {
	rig := newUnknownRig(t)
	if code := rig.decide(t, "edit_anyway", "2"); code != 200 {
		t.Fatal(code)
	}
	mustExec(t, rig.db, `UPDATE sheet_calculation_confirmations SET version=1`)
	if got := rig.state(t); got.CanEdit || got.Confirmed || !got.CanConfirm {
		t.Fatalf("%+v", got)
	}
	rig.refused(t, CraftSheetReasonNotCalculated)
}

// While a person edits a Sheet with an unknown formula, the worker does not
// read the file again every few seconds.
func TestSheetWorkerLeavesAKnownFileAloneDuringEditing(t *testing.T) {
	rig := newUnknownRig(t)
	if code := rig.decide(t, "edit_anyway", "2"); code != 200 {
		t.Fatal(code)
	}
	generation := rig.acquired(t)
	rig.edit(t, generation, "<v>21</v>", "<v>22</v>")
	var job sheetRecalculationJob
	job.scope = rig.scope
	if err := rig.db.QueryRow(`SELECT source_sha256,cells<>'[]' FROM sheet_recalculations WHERE state='pending'`).Scan(&job.sha256, &job.known); err != nil || !job.known {
		t.Fatal(job, err)
	}
	job.sha256 = "not a file, which reading it would show"
	if _, err := rig.p.recalculate(rig.ctx, job); err == nil || strings.Contains(err.Error(), errSheetRecalculationGone.Error()) {
		t.Fatal(err)
	}
}

func TestInternalChatAttachmentSheetFollowsTheRuleOfTheTools(t *testing.T) {
	issues, ws, crew, lead, user := newInternalIssueHandler(t)
	db := issues.db
	execOrFatal(t, db, `UPDATE workspace_members SET role='MANAGER' WHERE user_id=?`, user)
	door := NewInternalChatAttachmentHandler(db, newTestLogger(), inboxTestMaster, t.TempDir())
	own := seedInboxPrivateRun(t, db, ws, crew, lead, user, "calc-chat", "calc-run", "read my workbook")
	upload := recalculationBook(t, "<v>0</v>", true)
	seedBlobChatAttachment(t, door, ws, own.chat, "calc-book", "book.xlsx", string(upload), attachmentStateStored)
	run := newChatAttachmentDoor(own, door)
	original := run
	original.qRun += "&version=original"

	// The recalculation of another rig, over this database, with an engine that is on.
	rig := newRecalculationRig(t)
	rig.p.db = db
	door.sheetFile = rig.d.chatSheetFile
	if rr := run.content(t, "calc-book"); rr.Code != 200 || rr.Header().Get(chatAttachmentWarningHeader) != "" {
		t.Fatalf("a file never opened as a Sheet: %d %v", rr.Code, rr.Header())
	}

	refused := func(code string) {
		t.Helper()
		for name, rr := range map[string]*httptest.ResponseRecorder{"read": run.read(t, "calc-book"), "content": run.content(t, "calc-book")} {
			if rr.Code != 409 || !strings.Contains(rr.Body.String(), `"code":"`+code+`"`) || strings.Contains(rr.Body.String(), "content_type") {
				t.Fatalf("%s: %d %s", name, rr.Code, rr.Body)
			}
		}
	}
	warned := func(door chatAttachmentDoor, want string) {
		t.Helper()
		var got chatAgentAttachmentContent
		if rr := door.read(t, "calc-book"); rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &got) != nil || !strings.Contains(got.Warning, want) {
			t.Fatalf("read: %d %q", rr.Code, got.Warning)
		}
		rr := door.content(t, "calc-book")
		if text, err := url.PathUnescape(rr.Header().Get(chatAttachmentWarningHeader)); err != nil || rr.Code != 200 || text != got.Warning {
			t.Fatalf("content: %d %q %v", rr.Code, text, err)
		}
	}
	seedChatDocVersions(t, db, ws, own.chat, "calc-book", user, "gridcraft", "workbook.xlsx", upload)
	refused(CraftSheetReasonCalculating) // version 1 is the upload
	execOrFatal(t, db, `UPDATE sheet_recalculations SET state='failed',reason='timeout'`)
	refused(CraftSheetReasonNotCalculated)
	warned(original, "may be wrong")
	execOrFatal(t, db, `UPDATE sheet_recalculations SET state='incomplete',reason='functions',cells='["Tržby!B1"]',kept=1`)
	warned(run, "Tržby!B1")
	execOrFatal(t, db, `UPDATE sheet_recalculations SET state='current',reason='',cells='[]',kept=0`)
	warned(run, "")
}

func TestChatAttachmentDocumentShareNeedsResults(t *testing.T) {
	g := newCrewDocRig(t)
	g.d.recalculations = newSheetRecalculations(g.d, g.f.db, newTestLogger(), nil)
	w := g.openInChat(g.upload, "att-doc")
	var made craftNativeInitializeResponse
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &made) != nil {
		t.Fatalf("open: %d %s", w.Code, w.Body)
	}
	set := func(state, reason, cells string, kept int) {
		t.Helper()
		if _, err := g.d.recalculations.about(t.Context(), mooring.EditLeaseScope{WorkspaceID: g.f.wsID, ArtifactID: made.PageID}, 0); err != nil {
			t.Fatal(err)
		}
		mustExec(t, g.f.db, `UPDATE sheet_recalculations SET state=?,reason=?,cells=?,kept=? WHERE page_id=?`, state, reason, cells, kept, made.PageID)
	}
	share := func(body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-doc/chats/chat-doc/attachments/att-doc/document/share", strings.NewReader(body)).WithContext(g.upload)
		req.SetPathValue("agentId", "agent-doc")
		req.SetPathValue("chatId", "chat-doc")
		req.SetPathValue("attachmentId", "att-doc")
		w := httptest.NewRecorder()
		g.d.chatAttachmentDocumentShare(w, req)
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(w.Code, w.Body, err)
		}
		return w.Code, out
	}
	audits := func() int {
		return g.count(t, `SELECT count(*) FROM audit_logs WHERE action=? AND entity_id=?`, auditActionSheetShareAnyway, made.PageID)
	}
	for _, tc := range []struct{ state, reason, want string }{{"pending", "", CraftSheetReasonCalculating}, {"failed", "timeout", CraftSheetReasonNotCalculated}} {
		set(tc.state, tc.reason, "[]", 0)
		if status, out := share(`{"share_anyway":"1"}`); status != 409 || out["code"] != tc.want {
			t.Fatal(tc, status, out)
		}
	}
	set("incomplete", "functions", `["Sheet1!B1"]`, 1)
	for _, body := range []string{"", "{}", `{"share_anyway":"2"}`} {
		if status, out := share(body); status != 409 || out["code"] != sheetShareUnconfirmed || out["version"] != "1" || !strings.Contains(out["error"].(string), "Sheet1!B1") {
			t.Fatal(body, status, out)
		}
	}
	if status, _ := share(`{"other":1}`); status != 400 {
		t.Fatal(status)
	}
	if g.libraryLists(t, made.PageID) || audits() != 0 {
		t.Fatal("a refused share changed something")
	}
	if status, out := share(`{"share_anyway":"1"}`); status != 200 || out["shared"] != true || !g.libraryLists(t, made.PageID) || audits() != 1 {
		t.Fatal(status, out, audits())
	}
	// Shared already: nothing to decide any more.
	if status, _ := share(""); status != 200 || audits() != 1 {
		t.Fatal(status, audits())
	}
}
