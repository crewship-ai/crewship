package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/mooring"
)

func shareCode(err error) string {
	var refused *sheetShareRefused
	if errors.As(err, &refused) {
		return refused.code
	}
	if err != nil {
		return err.Error()
	}
	return ""
}

// newUnknownRig is a Sheet with one formula Crewship cannot calculate, B1,
// after the calculation: version 2 has the result of C1.
func newUnknownRig(t *testing.T) *gateRig {
	t.Helper()
	rig := newGateRig(t)
	rig.unknown = "B1"
	rig.save(t, 0, recalculationBook(t, `<v>7</v></c><c r="C1"><f>A1*2</f><v>0</v>`, true))
	rig.refused(t, "calculating")
	rig.work(t)
	rig.expect(t, 2, "incomplete", "functions")
	return rig
}

// open is another admission; from names the one it continues.
func (rig *gateRig) open(t *testing.T, from string) *gateRig {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/pages/native-page/craft/sessions", strings.NewReader(`{}`)).WithContext(rig.ctx)
	r.SetPathValue("slug", "native-page")
	if from != "" {
		r.Header.Set("X-Craft-Session", from)
	}
	w := httptest.NewRecorder()
	rig.d.human.issue(w, r)
	var out craftNativeSessionResponse
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.SessionID == rig.session {
		t.Fatalf("session: %d %s", w.Code, w.Body)
	}
	return &gateRig{recalculationRig: rig.recalculationRig, token: out.SessionToken, session: out.SessionID}
}

func (rig *gateRig) share(t *testing.T, generation string, version int64) (int, string) {
	t.Helper()
	application, _ := rig.d.application("gridcraft")
	body, _ := json.Marshal(craftNativeShareBody{WorkspaceID: rig.wsID, PageID: "native-page", ApplicationID: "gridcraft", EnginePin: mooring.NewNativeStore(nil, application.Store).EnginePin(),
		SessionID: rig.session, Generation: generation, BaseVersion: strconv.FormatInt(rig.head(t).LatestVersion, 10), TargetVersion: strconv.FormatInt(version, 10)})
	w := rig.call(t, "POST", string(body), rig.d.shareSnapshot)
	var out struct{ Code string }
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out.Code
}

func (rig *gateRig) sharedVersion(t *testing.T) (version int64) {
	t.Helper()
	if err := rig.db.QueryRow(`SELECT COALESCE(shared_version,0) FROM artifact_version_heads WHERE page_id='native-page'`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	return version
}

func (rig *gateRig) release(t *testing.T, generation string) {
	t.Helper()
	if w := rig.lease("release", `{"generation":"`+generation+`"}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
}

func TestSheetGateConfirmationBelongsToOneEditor(t *testing.T) {
	rig := newUnknownRig(t)
	if code := rig.decide(t, "edit_anyway", "2"); code != 200 {
		t.Fatal(code)
	}
	other := rig.open(t, "")
	if got := other.state(t); got.CanEdit || got.Confirmed || !got.CanConfirm {
		t.Fatalf("another editor of the same person: %+v", got)
	}
	other.refused(t, CraftSheetReasonNotCalculated)

	// The connection was lost and the same editor opened again, twice.
	again := rig.open(t, rig.token)
	again = again.open(t, again.token)
	if got := again.state(t); !got.CanEdit || !got.Confirmed {
		t.Fatalf("the same editor after a lost connection: %+v", got)
	}
	if got := rig.open(t, strings.Repeat("0", 64)).state(t); got.CanEdit {
		t.Fatalf("an unknown admission: %+v", got)
	}
	generation := again.acquired(t)
	again.edit(t, generation, "<v>21</v>", "<v>22</v>")
	if got := again.state(t); !got.CanEdit || !got.Confirmed {
		t.Fatalf("its own save: %+v", got)
	}
	if got := other.state(t); got.CanEdit || got.CanConfirm || got.State != "pending" {
		t.Fatalf("somebody else's save: %+v", got)
	}
}

func TestSheetGateConfirmationIsNotForAnotherPerson(t *testing.T) {
	rig := newUnknownRig(t)
	if code := rig.decide(t, "edit_anyway", "2"); code != 200 {
		t.Fatal(code)
	}
	entry := rig.d.human.sessionsByID[rig.session]
	mine, theirs := sheetPersonOf(entry), sheetPerson{user: rig.adminID, editor: entry.editorID()}
	for by, want := range map[sheetPerson]bool{mine: true, theirs: false, {}: false} {
		if err := rig.p.gate(rig.ctx, rig.scope, by); (err == nil) != want {
			t.Fatalf("%+v: %v", by, err)
		}
	}
}

func TestSheetGateConfirmationIsNotForARestoredVersion(t *testing.T) {
	rig := newUnknownRig(t)
	if code := rig.decide(t, "edit_anyway", "2"); code != 200 {
		t.Fatal(code)
	}
	// Not saved by this person from this editor.
	head := rig.head(t).Manifest.Files["workbook.xlsx"].Content
	rig.recalculationRig.save(t, 2, craftRezip(t, head, func(name string, b []byte) []byte {
		return []byte(strings.Replace(string(b), "<v>21</v>", "<v>30</v>", 1))
	}, nil))
	rig.p.replaced(rig.ctx, rig.scope)
	rig.refused(t, "calculating")
	rig.work(t)
	rig.refused(t, CraftSheetReasonNotCalculated)
}

func TestSheetGateConfirmationSurvivesTheCalculation(t *testing.T) {
	rig := newUnknownRig(t)
	if code := rig.decide(t, "edit_anyway", "2"); code != 200 {
		t.Fatal(code)
	}
	generation := rig.acquired(t)
	rig.edit(t, generation, "<v>21</v>", "<v>22</v>")
	rig.result = 44
	rig.release(t, generation)
	mustExec(t, rig.db, `UPDATE sheet_recalculations SET updated_at='2026-01-01T00:00:00Z'`)
	rig.work(t)
	rig.expect(t, 4, "incomplete", "functions") // a version of the server's own
	if got := rig.state(t); !got.CanEdit || !got.Confirmed {
		t.Fatalf("asked again about the same formula: %+v", got)
	}
	if got := rig.open(t, "").state(t); got.CanEdit {
		t.Fatalf("another editor: %+v", got)
	}
}

func TestSheetGateAgentOnlyReads(t *testing.T) {
	rig := newUnknownRig(t)
	for _, confirmed := range []bool{false, true} {
		if confirmed {
			if code := rig.decide(t, "edit_anyway", "2"); code != 200 {
				t.Fatal(code)
			}
		}
		if reason, err := rig.agent().sheetGate(rig.ctx, rig.entry(), false); reason != "" || err != nil {
			t.Fatal("read:", confirmed, reason, err)
		}
		warnings := rig.agent().sheetWarnings(rig.ctx, rig.entry())
		if len(warnings) != 1 || !strings.Contains(warnings[0], "Sheet1!B1") || !strings.Contains(warnings[0], "not change it") {
			t.Fatal(confirmed, warnings)
		}
		if reason, err := rig.agent().sheetGate(rig.ctx, rig.entry(), true); reason != CraftSheetReasonNotCalculated || err == nil {
			t.Fatal("change:", confirmed, reason, err)
		}
		tx, err := rig.db.BeginTx(rig.ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := rig.p.fence(rig.ctx, tx, rig.scope, true, sheetPerson{}); err == nil {
			t.Fatal("an agent's save passed", confirmed)
		}
		_ = tx.Rollback()
	}
}

func TestSheetGateSharingAsksForItself(t *testing.T) {
	rig := newUnknownRig(t)
	if code := rig.decide(t, "edit_anyway", "2"); code != 200 {
		t.Fatal(code)
	}
	generation := rig.acquired(t)
	if status, code := rig.share(t, generation, 2); status != 409 || code != sheetShareUnconfirmed || rig.sharedVersion(t) != 0 {
		t.Fatal("the decision to edit was taken for sharing:", status, code)
	}
	if code := rig.decide(t, "share_anyway", "2"); code != 200 {
		t.Fatal(code)
	}
	if status, code := rig.share(t, generation, 2); status != 200 || rig.sharedVersion(t) != 2 {
		t.Fatal(status, code)
	}
	if text, err := rig.p.warning(rig.ctx, rig.scope, 2); err != nil || !strings.Contains(text, "Sheet1!B1") {
		t.Fatal(text, err)
	}

	// The next version is another one: calculated first, then asked about.
	rig.edit(t, generation, "<v>21</v>", "<v>22</v>")
	if status, code := rig.share(t, generation, 3); status != 409 || code != CraftSheetReasonCalculating {
		t.Fatal(status, code)
	}
	if rig.decide(t, "share_anyway", "3") != 409 {
		t.Fatal("confirmed before it was calculated")
	}
	rig.release(t, generation)
	mustExec(t, rig.db, `UPDATE sheet_recalculations SET updated_at='2026-01-01T00:00:00Z'`)
	rig.work(t)
	head := rig.head(t).LatestVersion
	if code := shareCode(rig.p.shareGate(rig.ctx, rig.scope, head, sheetPersonOf(rig.d.human.sessionsByID[rig.session]))); code != sheetShareUnconfirmed {
		t.Fatal("the decision was carried to version", head, code)
	}
	if rig.sharedVersion(t) != 2 {
		t.Fatal("the shared version changed")
	}
}

func TestSheetGateOnlyTheOwnerDecidesAboutSharing(t *testing.T) {
	rig := newUnknownRig(t)
	mustExec(t, rig.db, `UPDATE pages SET owner_user_id=? WHERE id='native-page'`, rig.adminID)
	mustExec(t, rig.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES('native-page','user',?,'write',?)`, rig.userID, rig.adminID)
	editor := rig.open(t, "")
	if code := editor.decide(t, "share_anyway", "2"); code != 403 {
		t.Fatal(code)
	}
	if code := editor.decide(t, "edit_anyway", "2"); code != 200 {
		t.Fatal(code)
	}
}

// Nothing in a file says that one of its results is an old one, so a version
// that is not the current one any more must not pass as calculated.
func TestSheetGateRemembersWhatAnEarlierVersionLacks(t *testing.T) {
	rig := newUnknownRig(t)
	if code := rig.decide(t, "edit_anyway", "2"); code != 200 {
		t.Fatal(code)
	}
	generation := rig.acquired(t)
	rig.edit(t, generation, "<v>21</v>", "<v>22</v>")
	rig.edit(t, generation, "<v>22</v>", "<v>23</v>")
	if err := rig.p.sweep(rig.ctx); err != nil {
		t.Fatal(err)
	}
	mustExec(t, rig.db, `UPDATE sheet_recalculations SET updated_at='2026-01-01T00:00:00Z'`)
	rig.release(t, generation)
	rig.work(t)
	for version, want := range map[int64]string{2: sheetShareUnconfirmed, 3: sheetShareRestore} {
		if code := shareCode(rig.p.shareGate(rig.ctx, rig.scope, version, sheetPerson{})); code != want {
			t.Fatalf("version %d: %q, want %q", version, code, want)
		}
	}
}

// Everybody in the workspace reads the journal, so only a Sheet they may know
// about is named there. The audit log keeps both.
func TestSheetGateDecisionsAreAudited(t *testing.T) {
	for name, private := range map[string]int{"private": 1, "for the workspace": 0} {
		t.Run(name, func(t *testing.T) {
			rig := newUnknownRig(t)
			mustExec(t, rig.db, `UPDATE pages SET private_audience=? WHERE id='native-page'`, private)
			// The change of audience ends the open session.
			rig = rig.open(t, "")
			for action, recorded := range map[string]string{"edit_anyway": auditActionSheetEditAnyway, "share_anyway": auditActionSheetShareAnyway} {
				if code := rig.decide(t, action, "2"); code != 200 {
					t.Fatal(action, code)
				}
				var audited, chained int
				if err := rig.db.QueryRow(`SELECT count(*), count(j.id) FROM audit_logs a LEFT JOIN journal_entries j ON j.id=a.id AND j.actor_id=a.user_id AND j.entry_hash<>'' WHERE a.action=?`, recorded).Scan(&audited, &chained); err != nil || audited != 1 || chained != 1-private {
					t.Fatal(action, audited, chained, err)
				}
			}
		})
	}
}
