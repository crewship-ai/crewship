package api

import (
	"context"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// pivotCells is a workbook where C1 reads a report and D1 is made from it.
// stored is what the file holds for each formula.
func pivotCells(b, c, d string) string {
	return b + `</c><c r="C1"><f>GETPIVOTDATA("Sales",$H$1)</f>` + c + `</c><c r="D1"><f>C1+1</f>` + d
}

// newPivotRig has an engine that answers #REF! for the report, as the real one
// does where it cannot read it.
func newPivotRig(t *testing.T, book []byte) *gateRig {
	t.Helper()
	rig := newGateRig(t)
	rig.p.calculate = func(_ context.Context, _ CraftNativeDocumentProfile, file []byte, report sheetresults.Report) ([]byte, sheetresults.Written, error) {
		rig.calls++
		answer := func(_, ref string) (sheetresults.Value, bool) {
			if ref == "B1" {
				return sheetresults.Value{Kind: sheetresults.Number, Number: 42}, true
			}
			return sheetresults.Value{Kind: sheetresults.Error, Text: "#REF!"}, true
		}
		result := func(sheet, ref string) (sheetresults.Value, bool) {
			if ref != "B1" {
				return sheetresults.Value{}, true
			}
			return answer(sheet, ref)
		}
		if report.Show {
			return sheetresults.WriteShown(file, result, answer, func(string, string) bool { return false })
		}
		return sheetresults.Write(file, result)
	}
	rig.save(t, 0, book)
	return rig
}

func TestSheetEditAnywayKeepsWhatHasNoResultInDoubt(t *testing.T) {
	rig := newPivotRig(t, recalculationBook(t, pivotCells("", "", ""), false))
	rig.refused(t, "calculating")
	rig.work(t)
	rig.expect(t, 2, "incomplete", "functions")
	if got := rig.cells(t); strings.Contains(got, "#REF!") || !strings.Contains(got, "<f>A1*2</f><v>42</v>") {
		t.Fatalf("before anybody decided: %s", got)
	}
	other := rig.open(t, "")
	if code := rig.decide(t, "edit_anyway", "2"); code != 200 {
		t.Fatal(code)
	}
	if got := rig.state(t); got.State != "pending" || got.CanEdit || got.Confirmed {
		t.Fatalf("editable before the file is prepared: %+v", got)
	}
	rig.refused(t, CraftSheetReasonCalculating)
	rig.work(t)

	doubted := func(version int64) {
		t.Helper()
		rig.expect(t, version, "incomplete", "functions")
		if got := rig.cells(t); !strings.Contains(got, `$H$1)</f><v>#REF!</v>`) || !strings.Contains(got, `<f>C1+1</f><v>#REF!</v>`) {
			t.Fatalf("version %d: %s", version, got)
		}
		if got := rig.state(t); !got.CanEdit || !got.Confirmed || got.Cell != "Sheet1!C1" || got.Count != 2 {
			t.Fatalf("version %d: %+v", version, got)
		}
		if got := rig.open(t, "").state(t); got.CanEdit || !got.CanConfirm {
			t.Fatalf("version %d, opened again: %+v", version, got)
		}
		if warning, err := rig.p.warning(rig.ctx, rig.scope, version); err != nil || !strings.Contains(warning, "Sheet1!C1") {
			t.Fatalf("version %d, a reader sees %q %v", version, warning, err)
		}
		if reason, err := rig.agent().sheetGate(rig.ctx, rig.entry(), true); err == nil || reason != CraftSheetReasonNotCalculated {
			t.Fatalf("version %d, an agent: %q %v", version, reason, err)
		}
		if code := shareCode(rig.p.shareGate(rig.ctx, rig.scope, version, sheetPersonOf(rig.d.human.sessionsByID[rig.session]))); code != sheetShareUnconfirmed {
			t.Fatalf("version %d is shared without a question: %q", version, code)
		}
	}
	doubted(3)

	// Each round saves twice and lets the Sheet be calculated again.
	for i, values := range [][3]string{{"21", "22", "23"}, {"23", "24", "25"}} {
		generation := rig.acquired(t)
		rig.edit(t, generation, "<v>"+values[0]+"</v>", "<v>"+values[1]+"</v>")
		rig.edit(t, generation, "<v>"+values[1]+"</v>", "<v>"+values[2]+"</v>")
		if got := rig.state(t); !got.CanEdit || !got.Confirmed {
			t.Fatalf("after two saves: %+v", got)
		}
		rig.release(t, generation)
		mustExec(t, rig.db, `UPDATE sheet_recalculations SET updated_at='2026-01-01T00:00:00Z'`)
		rig.work(t)
		doubted(int64(5 + 2*i))
	}

	// The next person who decides has nothing to wait for.
	calls := rig.calls
	if code := other.decide(t, "edit_anyway", "7"); code != 200 {
		t.Fatal(code)
	}
	if got := other.state(t); !got.CanEdit || rig.calls != calls {
		t.Fatalf("the other editor decided: %+v", got)
	}
}

// The file itself says that its results are in doubt, so nothing is lost when
// it is downloaded and imported as another Sheet.
func TestSheetInDoubtStaysSoInAnotherSheet(t *testing.T) {
	first := newPivotRig(t, recalculationBook(t, pivotCells("", "", ""), false))
	first.refused(t, "calculating")
	first.work(t)
	if code := first.decide(t, "edit_anyway", "2"); code != 200 {
		t.Fatal(code)
	}
	first.work(t)
	second := newPivotRig(t, first.head(t).Manifest.Files["workbook.xlsx"].Content)
	second.refused(t, "calculating")
	second.work(t)
	second.expect(t, 1, "incomplete", "functions")
	second.refused(t, CraftSheetReasonNotCalculated)
}

func TestSheetWithEveryResultIsNotAskedAbout(t *testing.T) {
	rig := newPivotRig(t, recalculationBook(t, pivotCells("<v>42</v>", "<v>30</v>", "<v>31</v>"), false))
	if got := rig.state(t); got.Message != "" && rig.p.gate(rig.ctx, rig.scope, sheetPerson{}) != nil {
		t.Fatalf("%+v", got)
	}
	before := rig.cells(t)
	generation := rig.acquired(t)
	rig.edit(t, generation, "<v>21</v>", "<v>22</v>")
	rig.release(t, generation)
	rig.work(t)
	if got := rig.cells(t); rig.calls != 0 || got != strings.Replace(before, "<v>21</v>", "<v>22</v>", 1) {
		t.Fatalf("%d calculations: %s", rig.calls, got)
	}
	if warning, err := rig.p.warning(rig.ctx, rig.scope, 0); warning != "" || err != nil {
		t.Fatalf("%q %v", warning, err)
	}
	if err := rig.p.shareGate(rig.ctx, rig.scope, 2, sheetPerson{}); err != nil {
		t.Fatal(err)
	}
}

// unanswered counts the formulas of the current file without a result.
func (rig *gateRig) unanswered(t *testing.T) int {
	t.Helper()
	report, err := sheetresults.Scan(rig.head(t).Manifest.Files["workbook.xlsx"].Content)
	if err != nil {
		t.Fatal(err)
	}
	return report.Missing
}

// The preparation fails. Nobody gets to edit the file as it is, and whoever
// decides next has it prepared.
func TestSheetPreparationThatFailsAsksAgain(t *testing.T) {
	rig := newPivotRig(t, recalculationBook(t, pivotCells("", "", ""), false))
	rig.refused(t, "calculating")
	rig.work(t)
	other := rig.open(t, "")
	calculate := rig.p.calculate
	rig.p.calculate = func(context.Context, CraftNativeDocumentProfile, []byte, sheetresults.Report) ([]byte, sheetresults.Written, error) {
		return nil, sheetresults.Written{}, artifacts.ErrStorageQuota
	}
	if code := rig.decide(t, "edit_anyway", "2"); code != 200 {
		t.Fatal(code)
	}
	rig.work(t)
	rig.expect(t, 2, "failed", "storage")
	rig.refused(t, CraftSheetReasonNotCalculated)
	rig.p.calculate = calculate
	if code := rig.decide(t, "retry", "2"); code != 200 {
		t.Fatal(code)
	}
	rig.work(t)
	rig.expect(t, 2, "incomplete", "functions")
	if got := rig.state(t); got.CanEdit || got.Confirmed || !got.CanConfirm || rig.unanswered(t) == 0 {
		t.Fatalf("the old decision opened the file: %+v", got)
	}
	if code := other.decide(t, "edit_anyway", "2"); code != 200 {
		t.Fatal(code)
	}
	rig.work(t)
	if got := other.state(t); !got.CanEdit || !got.Confirmed || rig.unanswered(t) != 0 {
		t.Fatalf("not prepared for the next person: %+v", got)
	}
	generation := other.acquired(t)
	other.edit(t, generation, "<v>21</v>", "<v>22</v>")
}

// A decision from before an update, about a file nobody prepared.
func TestSheetDecisionFromAnEarlierEvaluatorIsAskedAgain(t *testing.T) {
	rig := newPivotRig(t, recalculationBook(t, pivotCells("", "", ""), false))
	rig.refused(t, "calculating")
	rig.work(t)
	other := rig.open(t, "")
	mustExec(t, rig.db, `INSERT INTO sheet_calculation_confirmations(page_id,workspace_id,user_id,editor,purpose,source_sha256,version,cells,kept,created_at)
		SELECT page_id,workspace_id,?,?,'edit',source_sha256,2,cells,kept,updated_at FROM sheet_recalculations WHERE page_id='native-page' AND state='incomplete'`, rig.userID, rig.d.human.sessionsByID[rig.session].editorID())
	if got := rig.state(t); !got.Confirmed {
		t.Fatalf("the test's own decision does not count: %+v", got)
	}
	mustExec(t, rig.db, `UPDATE sheet_recalculations SET evaluated_by='2:earlier'`)
	if err := rig.p.sweep(rig.ctx); err != nil {
		t.Fatal(err)
	}
	rig.work(t)
	rig.expect(t, 2, "incomplete", "functions")
	if got := rig.state(t); got.CanEdit || got.Confirmed || !got.CanConfirm {
		t.Fatalf("%+v", got)
	}
	if code := other.decide(t, "edit_anyway", "2"); code != 200 {
		t.Fatal(code)
	}
	rig.work(t)
	if got := other.state(t); !got.CanEdit || rig.unanswered(t) != 0 {
		t.Fatalf("%+v", got)
	}
	// A decision about a prepared file outlives the next sweep.
	if err := rig.p.sweep(rig.ctx); err != nil {
		t.Fatal(err)
	}
	if got := other.state(t); !got.CanEdit || !got.Confirmed {
		t.Fatalf("after a sweep: %+v", got)
	}
}
