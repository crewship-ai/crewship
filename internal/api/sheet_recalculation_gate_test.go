package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// gateRig is a person with an open session on the Sheet of a recalculationRig.
type gateRig struct {
	*recalculationRig
	token, session string
}

func newGateRig(t *testing.T) *gateRig {
	t.Helper()
	rig := newRecalculationRig(t)
	token, id := craftNativeIssued(t, rig.d.human, rig.ctx)
	return &gateRig{recalculationRig: rig, token: token, session: id}
}

func (rig *gateRig) lease(operation, body string) *httptest.ResponseRecorder {
	return craftNativeLeaseCall(rig.d.human, rig.ctx, rig.token, "native-page", operation, body)
}

func (rig *gateRig) call(t *testing.T, method, body string, handler http.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, "/api/v1/pages/native-page/craft/document/calculation", strings.NewReader(body)).WithContext(rig.ctx)
	r.SetPathValue("slug", "native-page")
	r.Header.Set("X-Craft-Session", rig.token)
	w := httptest.NewRecorder()
	handler(w, r)
	return w
}

func (rig *gateRig) state(t *testing.T) (out craftSheetCalculationResponse) {
	t.Helper()
	w := rig.call(t, "GET", "", rig.d.calculation)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("state: %d %s", w.Code, w.Body)
	}
	return out
}

func (rig *gateRig) decide(t *testing.T, action, version string) int {
	t.Helper()
	return rig.call(t, "POST", `{"action":"`+action+`","version":"`+version+`"}`, rig.d.decideCalculation).Code
}

// refused expects that nobody gets to edit, with the code an editor sees.
func (rig *gateRig) refused(t *testing.T, code string) {
	t.Helper()
	w := rig.lease("acquire", `{}`)
	if w.Code != 409 || !strings.Contains(w.Body.String(), `"code":"`+code+`"`) {
		t.Fatalf("acquire: %d %s, want %s", w.Code, w.Body, code)
	}
	if reason, err := rig.agent().sheetGate(rig.ctx, rig.entry()); err == nil || reason != code {
		t.Fatalf("agent: %q %v, want %s", reason, err, code)
	}
}

func (rig *gateRig) acquired(t *testing.T) string {
	t.Helper()
	w := rig.lease("acquire", `{}`)
	var view struct {
		Generation string `json:"generation"`
		CanWrite   bool   `json:"can_write"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &view) != nil || !view.CanWrite {
		t.Fatalf("acquire: %d %s", w.Code, w.Body)
	}
	return view.Generation
}

func (rig *gateRig) agent() *craftNativeAgentManager {
	return &craftNativeAgentManager{human: rig.d.human, documents: rig.d}
}

func (rig *gateRig) entry() *craftNativeAgentEntry {
	e := &craftNativeAgentEntry{}
	e.grant.Application, e.grant.Scope = "gridcraft", rig.scope
	return e
}

// edit saves the current workbook with another A1 through the editor's route.
func (rig *gateRig) edit(t *testing.T, generation, from, to string) {
	t.Helper()
	head := rig.head(t)
	file := craftRezip(t, head.Manifest.Files["workbook.xlsx"].Content, func(name string, b []byte) []byte {
		if name == "xl/worksheets/sheet1.xml" {
			return []byte(strings.Replace(string(b), from, to, 1))
		}
		return b
	}, nil)
	if generation != "1" {
		t.Fatalf("lease generation %s", generation)
	}
	application, _ := rig.d.application("gridcraft")
	editor := &workbookRig{d: rig.d, ctx: rig.ctx, token: rig.token, session: rig.session, pin: mooring.NewNativeStore(nil, application.Store).EnginePin(), db: rig.db, ws: rig.wsID}
	w := editor.save(file, strconv.FormatInt(head.LatestVersion, 10), workbookHash(file))
	if w.Code != 200 {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
}

func TestSheetGateChecksAFileNobodyChecked(t *testing.T) {
	for name, lose := range map[string]func(*testing.T, *gateRig){
		"the server stopped before the request was recorded": func(*testing.T, *gateRig) {},
		"the queue was full": func(t *testing.T, rig *gateRig) {
			for len(rig.p.queue) < cap(rig.p.queue) {
				rig.p.queue <- mooring.EditLeaseScope{WorkspaceID: rig.wsID, ArtifactID: "another-page"}
			}
			rig.p.request(rig.scope)
		},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newGateRig(t)
			rig.save(t, 0, recalculationBook(t, "<v>0</v>", true))
			lose(t, rig)
			rig.refused(t, "calculating")
			if got := rig.state(t); got.State != "pending" || got.CanEdit || got.Message == "" {
				t.Fatalf("%+v", got)
			}
			rig.work(t)
			rig.expect(t, 2, "current", "")
			rig.acquired(t)
			if reason, err := rig.agent().sheetGate(rig.ctx, rig.entry()); reason != "" || err != nil {
				t.Fatal(reason, err)
			}
			if got := rig.state(t); got.State != "current" || !got.CanEdit {
				t.Fatalf("%+v", got)
			}
		})
	}
}

func TestSheetGateLeavesAHealthySheetAlone(t *testing.T) {
	rig := newGateRig(t)
	rig.save(t, 0, recalculationBook(t, "<v>42</v>", false))
	rig.edit(t, rig.acquired(t), "<v>21</v>", "<v>22</v>")
	rig.work(t)
	if rig.calls != 0 || rig.head(t).LatestVersion != 2 || len(rig.agent().sheetWarnings(rig.ctx, rig.entry())) != 0 {
		t.Fatalf("%d calculations, version %d", rig.calls, rig.head(t).LatestVersion)
	}
}

func TestSheetGateWithoutAnEngineSaysWhy(t *testing.T) {
	rig := newGateRig(t)
	rig.p.calculate = nil
	rig.save(t, 0, recalculationBook(t, "", false))
	rig.refused(t, CraftSheetReasonNotCalculated)
	if got := rig.state(t); got.CanEdit || got.CanConfirm || got.CanRetry || !strings.Contains(got.Message, "turned off") {
		t.Fatalf("%+v", got)
	}
}

func TestSheetGateEditAnyway(t *testing.T) {
	rig := newGateRig(t)
	rig.unknown = "B1"
	rig.save(t, 0, recalculationBook(t, `<v>7</v></c><c r="C1"><f>A1*2</f><v>42</v>`, true))
	rig.refused(t, "calculating")
	if rig.decide(t, "edit_anyway", "1") != 409 {
		t.Fatal("confirmed while it was calculated")
	}
	rig.work(t)
	rig.refused(t, CraftSheetReasonNotCalculated)
	got := rig.state(t)
	if got.State != "incomplete" || got.Cell != "Sheet1!B1" || got.Count != 1 || !got.CanConfirm || got.CanRetry || !strings.Contains(got.Message, "Sheet1!B1") {
		t.Fatalf("%+v", got)
	}
	if rig.decide(t, "edit_anyway", "9") != 409 || rig.decide(t, "retry", "1") != 409 || rig.decide(t, "other", "1") != 400 {
		t.Fatal("a decision about something else was taken")
	}
	if code := rig.decide(t, "edit_anyway", "1"); code != 200 {
		t.Fatal(code)
	}
	var audited int
	if err := rig.db.QueryRow(`SELECT count(*) FROM audit_logs WHERE action=? AND user_id=? AND entity_id='native-page'`, auditActionSheetEditAnyway, rig.userID).Scan(&audited); err != nil || audited != 1 {
		t.Fatal(audited, err)
	}
	generation := rig.acquired(t)
	warnings := rig.agent().sheetWarnings(rig.ctx, rig.entry())
	if len(warnings) != 1 || !strings.Contains(warnings[0], "Sheet1!B1") {
		t.Fatal(warnings)
	}

	// The saved file has the same formula: still allowed, still marked, and
	// calculated again when the editing ends.
	rig.edit(t, generation, "<v>21</v>", "<v>22</v>")
	if got := rig.state(t); got.State != "pending" || !got.CanEdit || !got.Confirmed || got.Cell != "Sheet1!B1" {
		t.Fatalf("after a save: %+v", got)
	}
	rig.edit(t, generation, "<v>22</v>", "<v>21</v>")
	if w := rig.lease("release", `{"generation":"`+generation+`"}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	mustExec(t, rig.db, `UPDATE sheet_recalculations SET updated_at='2026-01-01T00:00:00Z'`)
	rig.work(t)
	if got := rig.state(t); got.State != "incomplete" || !got.CanEdit || !got.Confirmed {
		t.Fatalf("after the calculation: %+v", got)
	}

	// One more formula asks again.
	mustExec(t, rig.db, `UPDATE sheet_recalculations SET cells='["Sheet1!B1","Sheet1!C1"]',kept=2`)
	rig.refused(t, CraftSheetReasonNotCalculated)
	if got := rig.state(t); !got.CanConfirm || !strings.Contains(got.Message, "1 more cell") {
		t.Fatalf("%+v", got)
	}
}

func TestSheetGateOffersWhatCanHelp(t *testing.T) {
	rig := newGateRig(t)
	rig.save(t, 0, recalculationBook(t, "<v>0</v>", true))
	rig.refused(t, "calculating")
	mustExec(t, rig.db, `UPDATE sheet_recalculations SET state='failed',reason='timeout'`)
	if got := rig.state(t); !got.CanRetry || !got.CanConfirm {
		t.Fatalf("%+v", got)
	}
	// Without room to save, editing would not help either.
	mustExec(t, rig.db, `UPDATE sheet_recalculations SET reason='storage'`)
	if got := rig.state(t); !got.CanRetry || got.CanConfirm {
		t.Fatalf("%+v", got)
	}
}

func TestSheetGateReleaseWhileNotCalculated(t *testing.T) {
	rig := newGateRig(t)
	rig.save(t, 0, recalculationBook(t, "<v>42</v>", false))
	generation := rig.acquired(t)
	mustExec(t, rig.db, `UPDATE sheet_recalculations SET state='pending'`)
	if w := rig.lease("renew", `{"generation":"`+generation+`"}`); w.Code != 409 {
		t.Fatalf("renew: %d %s", w.Code, w.Body)
	}
	if w := rig.lease("release", `{"generation":"`+generation+`"}`); w.Code != 200 {
		t.Fatalf("release: %d %s", w.Code, w.Body)
	}
}

func TestSheetGateTryAgain(t *testing.T) {
	rig := newGateRig(t)
	rig.p.timeout = 20 * time.Millisecond
	rig.during = func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	rig.save(t, 0, recalculationBook(t, "<v>0</v>", true))
	rig.refused(t, "calculating")
	rig.work(t)
	rig.refused(t, CraftSheetReasonNotCalculated)
	if got := rig.state(t); got.State != "failed" || !got.CanRetry || !got.CanConfirm {
		t.Fatalf("%+v", got)
	}
	rig.p.timeout, rig.during = time.Minute, nil
	if code := rig.decide(t, "retry", "1"); code != 200 {
		t.Fatal(code)
	}
	rig.refused(t, "calculating")
	rig.work(t)
	rig.expect(t, 2, "current", "")
	rig.acquired(t)
}

func TestSheetGateUnreadableOffersNothing(t *testing.T) {
	rig := newGateRig(t)
	rig.save(t, 0, recalculationBook(t, "<v>0</v>", true))
	rig.refused(t, "calculating")
	for _, reason := range []string{"unreadable", "invalid"} {
		mustExec(t, rig.db, `UPDATE sheet_recalculations SET state='failed',reason=?`, reason)
		if got := rig.state(t); got.CanRetry || got.CanConfirm || got.CanEdit {
			t.Fatalf("%s: %+v", reason, got)
		}
		if rig.decide(t, "edit_anyway", "1") != 409 {
			t.Fatal(reason)
		}
	}
}

func TestSheetGateSharing(t *testing.T) {
	rig := newGateRig(t)
	rig.save(t, 0, recalculationBook(t, "<v>0</v>", true))
	if err := rig.p.shareGate(rig.ctx, rig.scope, 1); err == nil {
		t.Fatal("shared before it was calculated")
	}
	mustExec(t, rig.db, `UPDATE artifact_version_heads SET shared_version=1`)
	rig.work(t)
	rig.expect(t, 2, "current", "")
	// The version shared before stays shared as it is, and sharing it again is
	// possible with a warning to its readers.
	var shared int
	if err := rig.db.QueryRow(`SELECT shared_version FROM artifact_version_heads WHERE page_id='native-page'`).Scan(&shared); err != nil || shared != 1 {
		t.Fatal(shared, err)
	}
	mustExec(t, rig.db, `DELETE FROM sheet_recalculations`)
	if err := rig.p.shareGate(rig.ctx, rig.scope, 1); err != nil {
		t.Fatal(err)
	}
	if err := rig.p.sweep(rig.ctx); err != nil {
		t.Fatal(err)
	}
	for version, want := range map[int64]bool{1: true, 2: false} {
		if text, err := rig.p.warning(rig.ctx, rig.scope, version); err != nil || (text != "") != want {
			t.Fatalf("version %d: %q %v", version, text, err)
		}
	}
	// Restored, it is calculated like any other.
	rig.save(t, 2, recalculationBook(t, "<v>0</v>", true))
	rig.p.request(rig.scope)
	rig.work(t)
	rig.expect(t, 4, "current", "")
}

func TestSheetGateRefusalForTheAgent(t *testing.T) {
	refusal := sheetGateRefusal(CraftSheetReasonNotCalculated, &sheetNotCalculated{State: "incomplete", Reason: "functions", Cells: []string{"Sheet1!B1"}, Kept: 1})
	detail, _ := refusal.Detail.(map[string]string)
	if refusal.Reason != craftagent.ReasonNotCalculated || detail["cell"] != "Sheet1!B1" || refusal.Message == "" {
		t.Fatalf("%+v", refusal)
	}
}
