package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// The engine decides which results it keeps for Excel's own functions, so the
// server's list has to be the engine's.
func TestCraftExcelFunctionsMirrorTheEngine(t *testing.T) {
	if sum := sha256.Sum256([]byte(craftExcelFunctionList)); hex.EncodeToString(sum[:]) != craftExcelFunctionsSHA256 {
		t.Fatalf("craftExcelFunctionsSHA256 is not %x", sum)
	}
	want := strings.Fields(craftExcelFunctionList)
	for _, path := range []string{"../../tools/craft-components/patches/gridcraft-wasi.patch", "../../tools/craft-components/candidate/patches/gridcraft-wasi.patch"} {
		patch, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		_, list, _ := strings.Cut(string(patch), "+const EXCEL_FUNCTIONS: &[&str] = &[")
		list, _, _ = strings.Cut(list, "+];")
		var got []string
		for _, m := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(list, -1) {
			got = append(got, m[1])
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s lists other functions", path)
		}
	}
}

func TestCraftKnownFunction(t *testing.T) {
	for name, want := range map[string]bool{"sum": true, "_xlfn.XLOOKUP": true, "_xlfn._xlws.FILTER": true, "_xlfn.WEBSERVICE": true, "GETPIVOTDATA": true, "RTD": true,
		"_xlfn.SINGLE": true, "__xludf.DUMMYFUNCTION": true, "_xlpm.f": true, "MYFUNC": false, "SUMM": false, "_xludf.MYFUNC": false} {
		if craftKnownFunction(name) != want {
			t.Errorf("%s: %t", name, !want)
		}
	}
}

// foreignCells is a workbook another program calculated: B1 calls a function
// only that program has, C1 and D1 read it, E1 does not.
const foreignCells = `<v>42</v></c><c r="C1"><f>MYFUNC(A1)</f><v>1234</v></c><c r="D1"><f>C1+1</f><v>1235</v></c><c r="E1"><f>IFERROR(MYFUNC(A1),0)</f><v>1234</v>`

// newForeignRig has an engine that answers as the real one does.
func newForeignRig(t *testing.T, flag bool) *gateRig {
	t.Helper()
	return newForeignRigWith(t, recalculationBook(t, foreignCells, flag))
}

func newForeignRigWith(t *testing.T, book []byte) *gateRig {
	t.Helper()
	rig := newGateRig(t)
	rig.p.calculate = func(_ context.Context, _ CraftNativeDocumentProfile, file []byte, report sheetresults.Report) ([]byte, sheetresults.Written, error) {
		rig.calls++
		result := func(_, ref string) (sheetresults.Value, bool) {
			switch ref {
			case "C1", "D1":
				return sheetresults.Value{Kind: sheetresults.Unknown}, true
			case "E1":
				return sheetresults.Value{Kind: sheetresults.Number}, report.Show
			}
			return sheetresults.Value{Kind: sheetresults.Number, Number: 42}, true
		}
		if report.Show {
			return sheetresults.WriteShown(file, result, result, func(_, ref string) bool { return ref != "B1" })
		}
		return sheetresults.Write(file, result)
	}
	rig.save(t, 0, book)
	if rig.p.gate(rig.ctx, rig.scope, sheetPerson{}) == nil {
		t.Fatal("the workbook passes for a healthy one")
	}
	return rig
}

func (rig *gateRig) cells(t *testing.T) string {
	t.Helper()
	return recalculationPart(t, rig.head(t).Manifest.Files["workbook.xlsx"].Content, "xl/worksheets/sheet1.xml")
}

func TestSheetWithForeignResultsIsLeftAloneUntilAPersonDecides(t *testing.T) {
	rig := newForeignRig(t, false)
	uploaded := rig.cells(t)
	rig.work(t)
	rig.expect(t, 1, "incomplete", sheetForeign)
	if rig.calls != 0 || rig.cells(t) != uploaded {
		t.Fatalf("calculated %d times by itself: %s", rig.calls, rig.cells(t))
	}
	rig.refused(t, CraftSheetReasonNotCalculated)
	got := rig.state(t)
	if got.CanEdit || !got.CanConfirm || got.CanRetry || !strings.HasPrefix(got.Message, "This workbook uses functions Crewship can't calculate: MYFUNC (Sheet1!C1) and 1 more cell. If you edit it here, those cells and the totals that use them will show #NAME?") {
		t.Fatalf("%+v", got)
	}
	// Whoever only reads, downloads or shares it has the results of the file.
	if warning, err := rig.p.warning(rig.ctx, rig.scope, 1); warning != "" || err != nil {
		t.Fatalf("a reader sees %q %v", warning, err)
	}
	if warnings, err := rig.p.warnings(rig.ctx, rig.scope); len(warnings) != 0 || err != nil {
		t.Fatalf("the history says %v %v", warnings, err)
	}
	if err := rig.p.shareGate(rig.ctx, rig.scope, 1, sheetPerson{}); err != nil {
		t.Fatalf("sharing: %v", err)
	}
	if reason, err := rig.agent().sheetGate(rig.ctx, rig.entry(), false); reason != "" || err != nil {
		t.Fatalf("an agent that reads: %q %v", reason, err)
	}
}

func TestSheetEditAnywayShowsWhatIsNotCalculated(t *testing.T) {
	for name, flag := range map[string]bool{"results from another program": false, "asks to be calculated": true} {
		t.Run(name, func(t *testing.T) {
			rig := newForeignRig(t, flag)
			uploaded := rig.cells(t)
			rig.work(t)
			if rig.cells(t) != uploaded || rig.head(t).LatestVersion != 1 {
				t.Fatalf("before anybody decided: %s", rig.cells(t))
			}
			other := rig.open(t, "")
			if code := rig.decide(t, "edit_anyway", "1"); code != 200 {
				t.Fatal(code)
			}
			if got := rig.state(t); got.State != "pending" || got.CanEdit || got.Confirmed {
				t.Fatalf("before #NAME? is written: %+v", got)
			}
			rig.refused(t, CraftSheetReasonCalculating)
			rig.work(t)
			rig.expect(t, 2, "incomplete", "functions")
			for _, want := range []string{`<c r="C1" t="e"><f>MYFUNC(A1)</f><v>#NAME?</v></c>`, `<c r="D1" t="e"><f>C1+1</f><v>#NAME?</v></c>`, `<f>IFERROR(MYFUNC(A1),0)</f><v>0</v>`, `<f>A1*2</f><v>42</v>`} {
				if got := rig.cells(t); !strings.Contains(got, want) {
					t.Errorf("missing %s in %s", want, got)
				}
			}
			if got := recalculationPart(t, rig.head(t).Manifest.Files["workbook.xlsx"].Content, "xl/workbook.xml"); !strings.Contains(got, `fullCalcOnLoad="1"`) {
				t.Errorf("a program that knows the function is not asked to calculate: %s", got)
			}

			// The decision is this person's, in this editor, and moves on with their saves.
			if got := rig.state(t); !got.CanEdit || !got.Confirmed {
				t.Fatalf("after: %+v", got)
			}
			if got := other.state(t); got.CanEdit || !got.CanConfirm {
				t.Fatalf("another editor: %+v", got)
			}
			if reason, err := rig.agent().sheetGate(rig.ctx, rig.entry(), true); err == nil || reason != CraftSheetReasonNotCalculated {
				t.Fatalf("an agent: %q %v", reason, err)
			}
			generation := rig.acquired(t)
			rig.edit(t, generation, "<v>21</v>", "<v>22</v>")
			rig.edit(t, generation, "<v>22</v>", "<v>23</v>")
			if got := rig.state(t); !got.CanEdit || !got.Confirmed {
				t.Fatalf("after two saves: %+v", got)
			}
			rig.release(t, generation)
			rig.work(t)
			rig.expect(t, 4, "incomplete", "functions")
			if got := rig.state(t); !got.CanEdit || !got.Confirmed || !strings.Contains(rig.cells(t), "<v>#NAME?</v>") {
				t.Fatalf("calculated again: %+v %s", got, rig.cells(t))
			}

			// Nothing is left to write for the next one who decides.
			calls := rig.calls
			if code := other.decide(t, "edit_anyway", "4"); code != 200 {
				t.Fatal(code)
			}
			if got := other.state(t); !got.CanEdit || rig.calls != calls {
				t.Fatalf("the other editor decided: %+v", got)
			}

			// The first version still is what was uploaded.
			var state, reason string
			if err := rig.db.QueryRow(`SELECT r.state,r.reason FROM sheet_recalculations r JOIN artifact_versions v ON v.page_id=r.page_id AND v.version=1
				WHERE r.page_id='native-page' AND r.source_sha256=json_extract(v.manifest_json,'$.files."workbook.xlsx".hash')`).Scan(&state, &reason); err != nil {
				t.Fatal(err)
			}
			want := sheetForeign
			if flag {
				want = "functions"
			}
			if state != "incomplete" || reason != want {
				t.Fatalf("version 1: %s %s", state, reason)
			}
		})
	}
}

func TestSignedSheetWithForeignResultsSaysWhatEditingDoes(t *testing.T) {
	original := signedBook(t, foreignCells, false)
	rig := newForeignRigWith(t, original)
	rig.work(t)
	if got := rig.state(t); !got.CanConfirm || !strings.Contains(got.Message, "signature will no longer be valid") || !bytes.Equal(rig.download(t, ""), original) {
		t.Fatalf("%+v", got)
	}
	if code := rig.decide(t, "edit_anyway", "1"); code != 200 {
		t.Fatal(code)
	}
	rig.work(t)
	rig.expect(t, 2, "incomplete", "functions")
	if breaks := rig.signatureBreaks(t); len(breaks) != 1 || breaks[0] != 2 || !bytes.Equal(rig.download(t, "?version=1"), original) {
		t.Fatalf("breaks %v, or the signed file changed", breaks)
	}
}

func TestSheetEditAnywayThatFailsLetsNobodyEdit(t *testing.T) {
	rig := newForeignRig(t, false)
	rig.work(t)
	calculate := rig.p.calculate
	rig.p.calculate = func(context.Context, CraftNativeDocumentProfile, []byte, sheetresults.Report) ([]byte, sheetresults.Written, error) {
		panic("engine")
	}
	if code := rig.decide(t, "edit_anyway", "1"); code != 200 {
		t.Fatal(code)
	}
	rig.work(t)
	rig.refused(t, CraftSheetReasonNotCalculated)
	mustExec(t, rig.db, `UPDATE sheet_recalculations SET reason='engine' WHERE page_id='native-page'`)
	rig.p.calculate = calculate
	if code := rig.decide(t, "retry", "1"); code != 200 {
		t.Fatal(code)
	}
	rig.work(t)
	rig.expect(t, 1, "incomplete", sheetForeign)
	rig.refused(t, CraftSheetReasonNotCalculated)
}

// A file found healthy before Crewship looked for such functions is looked at again.
func TestSheetForeignResultsAreFoundAfterAnUpgrade(t *testing.T) {
	rig := newForeignRig(t, false)
	rig.work(t)
	mustExec(t, rig.db, `UPDATE sheet_recalculations SET state='current',reason='',cells='[]',kept=0,unknown='',evaluated_by='1:old' WHERE page_id='native-page'`)
	if err := rig.p.sweep(rig.ctx); err != nil {
		t.Fatal(err)
	}
	rig.refused(t, CraftSheetReasonNotCalculated)
	rig.expect(t, 1, "incomplete", sheetForeign)
}
