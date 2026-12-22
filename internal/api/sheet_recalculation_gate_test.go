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
	"github.com/crewship-ai/crewship/internal/craftapps"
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
	if reason, err := rig.agent().sheetGate(rig.ctx, rig.entry(), true); err == nil || reason != code {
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
	if w := rig.tryEdit(t, generation, from, to); w.Code != 200 {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
}

func (rig *gateRig) tryEdit(t *testing.T, generation, from, to string) *httptest.ResponseRecorder {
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
	return editor.save(file, strconv.FormatInt(head.LatestVersion, 10), workbookHash(file))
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
			if reason, err := rig.agent().sheetGate(rig.ctx, rig.entry(), true); reason != "" || err != nil {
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
	// A calculation that did not finish says nothing about any total, so there
	// is nothing a person could judge: try again or download.
	for _, reason := range []string{"timeout", "engine", "attempts", "storage"} {
		mustExec(t, rig.db, `UPDATE sheet_recalculations SET reason=?`, reason)
		if got := rig.state(t); !got.CanRetry || got.CanConfirm || got.CanEdit {
			t.Fatalf("%s: %+v", reason, got)
		}
		if rig.decide(t, "edit_anyway", "1") != 409 || rig.decide(t, "share_anyway", "1") != 409 {
			t.Fatal("confirmed after a failure:", reason)
		}
		rig.refused(t, CraftSheetReasonNotCalculated)
		if reason, err := rig.agent().sheetGate(rig.ctx, rig.entry(), false); err == nil || reason != CraftSheetReasonNotCalculated {
			t.Fatal("an agent reads it:", reason, err)
		}
	}
}

// A lease can be older than the records, and a chat session takes none: a save
// then meets a file that nobody checked.
func TestSheetGateRefusesASaveOverAFileNobodyChecked(t *testing.T) {
	refused := func(t *testing.T, rig *gateRig, generation string) {
		t.Helper()
		before := rig.head(t).LatestVersion
		w := rig.tryEdit(t, generation, "<v>21</v>", "<v>22</v>")
		if w.Code != 409 || !strings.Contains(w.Body.String(), `"code":"calculating"`) || rig.head(t).LatestVersion != before {
			t.Fatalf("save: %d %s, version %d", w.Code, w.Body, rig.head(t).LatestVersion)
		}
	}
	t.Run("the lease is older than the records", func(t *testing.T) {
		rig := newGateRig(t)
		rig.save(t, 0, recalculationBook(t, "<v>42</v>", false))
		generation := rig.acquired(t)
		mustExec(t, rig.db, `DELETE FROM sheet_recalculations`)
		if w := rig.lease("renew", `{"generation":"`+generation+`"}`); w.Code != 200 {
			t.Fatalf("a look at the Sheet was refused: %d %s", w.Code, w.Body)
		}
		refused(t, rig, generation)
		rig.work(t) // the refusal asked for the check
		rig.edit(t, generation, "<v>21</v>", "<v>22</v>")
	})
	t.Run("the file was replaced", func(t *testing.T) {
		rig := newGateRig(t)
		rig.save(t, 0, recalculationBook(t, "<v>42</v>", false))
		generation := rig.acquired(t)
		rig.save(t, 1, recalculationBook(t, "<v>0</v>", true))
		refused(t, rig, generation)
	})
	t.Run("an agent", func(t *testing.T) {
		rig := newGateRig(t)
		rig.save(t, 0, recalculationBook(t, "<v>42</v>", false))
		tx, err := rig.db.BeginTx(rig.ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := rig.p.fence(rig.ctx, tx, rig.scope, true, sheetPerson{}); err == nil {
			t.Fatal("saved over a file nobody checked")
		}
	})
}

func TestSheetGateKeepsSavingAHealthySheet(t *testing.T) {
	rig := newGateRig(t)
	rig.save(t, 0, recalculationBook(t, "<v>42</v>", false))
	generation := rig.acquired(t)
	for i := 21; i < 25; i++ {
		rig.edit(t, generation, "<v>"+strconv.Itoa(i)+"</v>", "<v>"+strconv.Itoa(i+1)+"</v>")
	}
	// The saved file itself is still checked before the next editor or agent.
	if _, known, err := sheetResultsKnown(rig.ctx, rig.db, rig.scope, 0); known || err != nil {
		t.Fatal(known, err)
	}
	rig.acquired(t)
	if _, known, err := sheetResultsKnown(rig.ctx, rig.db, rig.scope, 0); !known || err != nil {
		t.Fatal(known, err)
	}
	// A healthy file from elsewhere does not stop the editor that brought it.
	rig.save(t, 5, recalculationBook(t, "<v>43</v>", false))
	rig.p.replaced(rig.ctx, rig.scope)
	rig.edit(t, generation, "<v>21</v>", "<v>22</v>")
}

// The editor asks for the state again and again, so the answer must neither
// wait for a writer nor need a second connection while it holds one.
func TestSheetGateStateOnlyReads(t *testing.T) {
	rig := newGateRig(t)
	policy := &craftapps.Policy{}
	if _, _, err := policy.Set(t.Context(), rig.db, craftapps.Sheet, craftapps.Enabled, "admin", 0); err != nil {
		t.Fatal(err)
	}
	rig.d.human.apps = newCraftAppsGate(policy, rig.db)
	rig.save(t, 0, recalculationBook(t, "<v>0</v>", true))
	rig.refused(t, "calculating")
	mustExec(t, rig.db, `UPDATE sheet_recalculations SET state='failed',reason='timeout'`)
	var cancel context.CancelFunc
	rig.ctx, cancel = context.WithTimeout(rig.ctx, 5*time.Second)
	defer cancel()
	t.Run("one connection", func(t *testing.T) {
		rig.db.SetMaxOpenConns(1)
		defer rig.db.SetMaxOpenConns(5)
		if got := rig.state(t); !got.CanRetry {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("a writer at work", func(t *testing.T) {
		writer, err := rig.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Rollback()
		entry := rig.d.human.sessionsByID[rig.session]
		if !rig.d.mayDecide(context.WithValue(rig.ctx, craftNativeContextKey{}, entry), entry) {
			t.Fatal("the check waited for the writer")
		}
	})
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
	if got := rig.state(t); got.State != "failed" || !got.CanRetry || got.CanConfirm {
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
	if code := shareCode(rig.p.shareGate(rig.ctx, rig.scope, 1, sheetPerson{})); code != CraftSheetReasonCalculating {
		t.Fatal("shared before it was calculated", code)
	}
	mustExec(t, rig.db, `UPDATE artifact_version_heads SET shared_version=1`)
	rig.work(t)
	rig.expect(t, 2, "current", "")
	// The version shared before stays shared as it is, with a warning to its
	// readers. Sharing one anew takes its results: restore it first.
	var shared int
	if err := rig.db.QueryRow(`SELECT shared_version FROM artifact_version_heads WHERE page_id='native-page'`).Scan(&shared); err != nil || shared != 1 {
		t.Fatal(shared, err)
	}
	for _, known := range []bool{true, false} {
		if !known {
			mustExec(t, rig.db, `DELETE FROM sheet_recalculations`)
		}
		if text, err := rig.p.warning(rig.ctx, rig.scope, 1); err != nil || text == "" {
			t.Fatalf("no warning to the readers of the shared version: %q %v", text, err)
		}
		if code := shareCode(rig.p.shareGate(rig.ctx, rig.scope, 1, sheetPerson{})); code != sheetShareRestore {
			t.Fatal(known, code)
		}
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
