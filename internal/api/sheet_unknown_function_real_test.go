//go:build (linux || darwin) && real_gridcraft_engine

package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/sheetresults"
)

const (
	unknownMissing = "no results"
	unknownFlagged = "results, asks to be calculated"
	unknownHealthy = "results"
)

// The engine saves a workbook with a function it does not know only once the
// file says #NAME? itself. After "Edit anyway" every edit of the person is
// saved, by the real engine, and their decision holds for each version.
func TestHostedGridcraftEditAnywayWithAnUnknownFunction(t *testing.T) {
	for _, kind := range []string{unknownMissing, unknownFlagged, unknownHealthy} {
		t.Run(kind, func(t *testing.T) {
			manager := newRealSheetManager(t, nil, false)
			path := os.Getenv("GRIDCRAFT_ENGINE_WASM")
			module, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(module)
			calculator := craftsession.NewManager(craftsession.Config{Launch: craftsession.ExecLauncher("gridcraft", path, hex.EncodeToString(sum[:]), 2048), MaxSessions: 1})
			defer calculator.Close()
			rig := newGateRig(t)
			rig.p.calculate = func(ctx context.Context, _ CraftNativeDocumentProfile, file []byte, report sheetresults.Report) ([]byte, sheetresults.Written, error) {
				return calculator.Recalculate(ctx, file, report, CraftFormulaComputed, CraftFormulaKnown, CraftFunctionUnsure)
			}
			stored := func(value string) string {
				if kind == unknownMissing {
					return ""
				}
				return "<v>" + value + "</v>"
			}
			base := realSheetTestNamedWorkbook(t, "Sheet1", sitCells{"A1": "1"})
			parts := map[string]string{"xl/worksheets/sheet1.xml": `<worksheet xmlns="` + craftSpreadsheetNS + `"><sheetData><row r="1"><c r="A1"><v>21</v></c><c r="B1"><f>A1*2</f>` + stored("42") + `</c><c r="C1"><f>MYFUNC(A1)</f>` + stored("1234") +
				`</c><c r="D1"><f>C1+B1</f>` + stored("1276") + `</c><c r="E1"><f>IFERROR(MYFUNC(A1),0)</f>` + stored("1234") + `</c><c r="F1"><f>_xlfn.WEBSERVICE("http://service.invalid/")</f><v>77</v></c><c r="G1"><f>F1+1</f>` + stored("78") + `</c></row></sheetData></worksheet>`}
			if kind != unknownHealthy {
				parts["xl/workbook.xml"] = strings.Replace(string(sitParts(t, base)["xl/workbook.xml"]), "</sheets>", `</sheets><calcPr fullCalcOnLoad="1"/>`, 1)
			}
			book := workbookEdited(t, base, "", parts)
			rig.save(t, 0, book)
			if rig.p.gate(rig.ctx, rig.scope, sheetPerson{}) == nil {
				t.Fatal("the workbook passes for a healthy one")
			}
			rig.work(t)
			before := rig.state(t)
			if before.CanEdit || !before.CanConfirm || !strings.Contains(before.Message, "MYFUNC (Sheet1!C1)") || strings.Contains(rig.cells(t), "#NAME?") {
				t.Fatalf("before the decision: %+v %s", before, rig.cells(t))
			}
			if kind != unknownMissing && !strings.Contains(rig.cells(t), "<f>MYFUNC(A1)</f><v>1234</v>") {
				t.Fatalf("a reader lost the stored result: %s", rig.cells(t))
			}

			// One edit through the engine, as an editor makes it.
			edit := func(cell, input string) ([]byte, error) {
				t.Helper()
				file := rig.head(t).Manifest.Files["workbook.xlsx"].Content
				session, release, err := manager.Acquire(t.Context(), workbookHash(file), func() ([]byte, error) { return file, nil })
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				defer session.Close()
				if _, err := session.Apply(t.Context(), []craftsession.WriteOp{{Cell: "Sheet1!" + cell, Input: input}}); err != nil {
					return nil, err
				}
				return session.Snapshot(t.Context())
			}
			if _, err := edit("H9", "1"); err == nil || !strings.Contains(err.Error(), "formula_cache_type") {
				t.Fatalf("the engine no longer refuses the file as it is: %v", err)
			}

			if code := rig.decide(t, "edit_anyway", before.Version); code != 200 {
				t.Fatal(code)
			}
			rig.work(t)
			if got := rig.state(t); !got.CanEdit || !got.Confirmed {
				t.Fatalf("after the decision: %+v", got)
			}
			generation := rig.acquired(t)
			application, _ := rig.d.application("gridcraft")
			editor := &workbookRig{d: rig.d, ctx: rig.ctx, token: rig.token, session: rig.session, generation: generation, pin: mooring.NewNativeStore(nil, application.Store).EnginePin(), db: rig.db, ws: rig.wsID}
			for i, change := range [][2]string{{"H9", "5"}, {"A1", "100"}} {
				out, err := edit(change[0], change[1])
				if err != nil {
					t.Fatalf("edit %d: %v", i, err)
				}
				if w := editor.save(out, strconv.FormatInt(rig.head(t).LatestVersion, 10), workbookHash(out)); w.Code != 200 {
					t.Fatalf("save %d: %d %s", i, w.Code, w.Body)
				}
				if got := rig.state(t); !got.CanEdit || !got.Confirmed {
					t.Fatalf("after save %d: %+v", i, got)
				}
			}
			rig.release(t, generation)
			rig.work(t)
			rig.expect(t, rig.head(t).LatestVersion, "incomplete", "functions")
			if got := rig.state(t); !got.CanEdit || !got.Confirmed {
				t.Fatalf("calculated again: %+v", got)
			}
			got := rig.cells(t)
			if held := `<f>F1+1</f><v>78</v>`; kind != unknownMissing && !strings.Contains(got, held) {
				t.Errorf("missing %s in %s", held, got)
			}
			for _, want := range []string{`<f>A1*2</f><v>200</v>`, `t="e"><f>MYFUNC(A1)</f><v>#NAME?</v>`, `t="e"><f>C1+B1</f><v>#NAME?</v>`, `<f>IFERROR(MYFUNC(A1),0)</f><v>0</v>`,
				`<f>_xlfn.WEBSERVICE("http://service.invalid/")</f><v>77</v>`, `<c r="H9"><v>5</v>`} {
				if !strings.Contains(got, want) {
					t.Errorf("missing %s in %s", want, got)
				}
			}
			if book := recalculationPart(t, rig.head(t).Manifest.Files["workbook.xlsx"].Content, "xl/workbook.xml"); !strings.Contains(book, `fullCalcOnLoad="1"`) {
				t.Errorf("Excel is not asked to calculate: %s", book)
			}
		})
	}
}

// The server's lists decide who gets the warning, so the engine must agree: a
// function that counts as known never turns a stored result into #NAME?.
func TestHostedGridcraftKnowsTheFunctionsTheServerTrusts(t *testing.T) {
	manager := newRealSheetManager(t, nil, false)
	names := append(strings.Fields(craftComputedFunctionList), strings.Fields(craftExcelFunctionList)...)
	var row strings.Builder
	for i, name := range names {
		fmt.Fprintf(&row, `<c r="%s"><f>%s()</f><v>7</v></c>`, sheetresults.Address(i+3, 1), name)
	}
	extra := []string{"_xlfn.SINGLE(A1:A3)", "_xlfn.ANCHORARRAY(A1)", `IFERROR(__xludf.DUMMYFUNCTION("""COMPUTED_VALUE"""),7)`}
	for i, formula := range extra {
		fmt.Fprintf(&row, `<c r="%s"><f>%s</f><v>7</v></c>`, sheetresults.Address(len(names)+i+3, 1), formula)
	}
	names = append(names, extra...)
	file := recalculationBook(t, `<v>42</v></c>`+strings.TrimSuffix(row.String(), "</c>"), false)
	session, release, err := manager.Acquire(t.Context(), "functions", func() ([]byte, error) { return file, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	defer session.Close()
	if _, err := session.Apply(t.Context(), []craftsession.WriteOp{{Cell: "Sheet1!A9", Input: "1"}}); err != nil {
		t.Fatal(err)
	}
	got, err := session.ReadRangeWith(t.Context(), "Sheet1!C1:"+sheetresults.Address(len(names)+2, 1), craftsession.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i, value := range got.Values[0] {
		if failed, ok := value.(map[string]any); ok && failed["error"] == "#NAME?" {
			t.Errorf("%s is #NAME?", names[i])
		}
	}
}
