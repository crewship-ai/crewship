//go:build (linux || darwin) && real_gridcraft_engine

package api

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftsession"
)

// structuralEdit runs one structural tool on base, with the lock check of a
// real call.
func structuralEdit(t *testing.T, m *craftsession.Manager, key, tool, params string, base []byte) ([]byte, string, error) {
	t.Helper()
	w, release, err := m.OpenHostedWrite(t.Context(), craftsession.HostedWorkbookKey{WorkspaceID: "workspace", PageID: key, Version: 1, EnginePin: strings.Repeat("a", 64)}, func() ([]byte, error) { return base, nil })
	if err != nil {
		t.Fatal(key, err)
	}
	defer release()
	run := &gridCraftStructuralRun{op: gridCraftStructuralOps[tool]}
	call, err := gridCraftStructuralEngineCall(run.op, json.RawMessage(params))
	if err != nil {
		t.Fatal(err)
	}
	plan, err := gridCraftStructuralPlan(t.Context(), w, call, run)
	if err != nil {
		return nil, "", fmt.Errorf("plan: %w", err)
	}
	if lock, err := craftWorkbookLocked(base, run.op.engineClass, run.footprint.Kind, run.footprint.Sheet); err != nil || lock != "" {
		return nil, lock, err
	}
	out, err := gridCraftStructuralApply(t.Context(), w, release, base, call, plan, run, nil)
	return out, "", err
}

func newStructuralSheetManager(t *testing.T) *craftsession.Manager {
	t.Helper()
	pin := engineTestDigest(t)
	m := craftsession.NewManager(craftsession.Config{Launch: craftsession.ExecLauncher("gridcraft", os.Getenv("GRIDCRAFT_ENGINE_WASM"), pin, 1024), HostedGridcraft: true, HostedGridcraftStructural: true})
	t.Cleanup(m.Close)
	return m
}

var (
	foreignCell      = regexp.MustCompile(`(?s)<c r="([A-Z]+[0-9]+)"[^>]*?(?:/>|>.*?</c>)`)
	foreignResult    = regexp.MustCompile(`<v>[^<]*</v>`)
	foreignDimension = regexp.MustCompile(`<dimension ref="[^"]*" ?/>`)
	foreignEmptyRow  = regexp.MustCompile(`<row [^>]*(?:/>|></row>)`)
	foreignCache     = regexp.MustCompile(`(?s)<c:numCache>.*?</c:numCache>`)
)

// foreignRest is a part without what an edit of cell may change: the cell, the
// results of formulas, the used range and the cached points of charts.
func foreignRest(name, text, cell string) string {
	if strings.HasPrefix(name, "xl/charts/") {
		return foreignCache.ReplaceAllString(text, "")
	}
	if !strings.HasPrefix(name, "xl/worksheets/sheet") {
		return text
	}
	text = foreignCell.ReplaceAllStringFunc(foreignDimension.ReplaceAllString(text, ""), func(c string) string {
		if foreignCell.FindStringSubmatch(c)[1] == cell {
			return ""
		}
		if strings.Contains(c, "<f") {
			return foreignResult.ReplaceAllString(c, "")
		}
		return c
	})
	return foreignEmptyRow.ReplaceAllString(text, "")
}

// A workbook made elsewhere keeps everything a change does not name: its other
// parts byte for byte, and in the changed ones everything but the change.
func TestForeignWorkbookKeepsWhatAChangeDoesNotName(t *testing.T) {
	person := newRealSheetManager(t, nil, false)
	structural := newStructuralSheetManager(t)
	const sheet, sheetRels = "xl/worksheets/sheet2.xml", "xl/worksheets/_rels/sheet2.xml.rels"
	const book, bookRels, types = "xl/workbook.xml", "xl/_rels/workbook.xml.rels", "[Content_Types].xml"
	for _, file := range []string{"everything.xlsx", "script-made.xlsx"} {
		base, err := os.ReadFile("testdata/craft-foreign/" + file)
		if err != nil {
			t.Fatal(err)
		}
		before := sitParts(t, base)
		second := "Souhrn"
		if file == "script-made.xlsx" {
			second = "Druhý"
		}
		check := func(what, cell string, out []byte, may ...string) {
			t.Helper()
			after := sitParts(t, out)
			for name, old := range before {
				next, ok := after[name]
				if !ok {
					t.Errorf("%s, %s: %s is gone", file, what, name)
				} else if cell != "" && foreignRest(name, string(old), cell) != foreignRest(name, string(next), cell) {
					t.Errorf("%s, %s: %s changed beyond the cell", file, what, name)
				} else if cell == "" && string(old) != string(next) && !slices.Contains(may, name) {
					t.Errorf("%s, %s: %s changed", file, what, name)
				}
			}
		}
		for _, cell := range []string{"B2", "K30"} { // a number of a chart and a formula, and an empty cell
			s, release, err := person.Acquire(t.Context(), file+cell, func() ([]byte, error) { return base, nil })
			if err != nil {
				t.Fatal(err)
			}
			if err = s.SetCell(t.Context(), "Data!"+cell, "777"); err != nil {
				t.Fatal(file, cell, err)
			}
			out, err := s.Snapshot(t.Context()) // the save of an open editor
			release()
			if err != nil {
				t.Fatal(file, cell, err)
			}
			touched, _ := craftWorkbookTouched([]string{`["'Data'!` + cell + `"]`})
			if lost := craftWorkbookPartsLost(t.Context(), base, out, craftWorkbookHumanEdits(touched)); lost != nil {
				t.Errorf("%s, a person's %s: refused %v", file, cell, lost)
			}
			if string(sitParts(t, out)["xl/worksheets/sheet1.xml"]) == string(before["xl/worksheets/sheet1.xml"]) {
				t.Errorf("%s, a person's %s: nothing was saved", file, cell)
			}
			check("a person's "+cell, cell, out)
		}
		tools := []struct {
			tool, params string
			may          []string
		}{
			{"insert_chart", `{"range":"` + second + `!A1:A2","type":"column","title":"TEST"}`, []string{sheet, sheetRels, types}},
			{"home.columnWidth", `{"cols":"Data!B:B","chars":30}`, []string{"xl/worksheets/sheet1.xml"}},
			{"home.rowHeight", `{"rows":"Data!2:2","points":40}`, []string{"xl/worksheets/sheet1.xml"}},
			{"home.insertSheet", `{"name":"New"}`, []string{book, bookRels, types}},
		}
		for _, c := range tools {
			out, _, err := structuralEdit(t, structural, file+c.tool, c.tool, c.params, base)
			if err != nil {
				// A refusal saves nothing, so nothing is lost either; the
				// workbook of a spreadsheet program must take every tool.
				if file == "everything.xlsx" {
					t.Errorf("%s: %v", c.tool, err)
				}
				t.Logf("%s, %s: %v", file, c.tool, err)
				continue
			}
			check(c.tool, "", out, c.may...)
		}
	}
}

// The engine and the host together keep each lock, and nothing more.
func TestStructuralToolsKeepTheLocks(t *testing.T) {
	m := newStructuralSheetManager(t)
	var names []string
	for i, c := range lockCases {
		if c.name == "written as true" || c.name == "switched off" {
			continue // TestCraftWorkbookLocked has them
		}
		names = append(names, c.name)
		base := lockedWorkbook(t, c.sheet, c.structure)
		// The second sheet has no drawing yet, so the chart goes on it: lock that one.
		if c.sheet != "" {
			parts := sitParts(t, base)
			base = workbookEdited(t, base, "", map[string]string{"xl/worksheets/sheet2.xml": strings.Replace(string(parts["xl/worksheets/sheet2.xml"]), "</sheetData>", "</sheetData>"+c.sheet, 1)})
		}
		for _, call := range []struct{ tool, params, want string }{
			{"insert_chart", `{"range":"Souhrn!A1:A2","type":"column","title":"TEST"}`, c.chart},
			{"home.columnWidth", `{"cols":"Souhrn!B:B","chars":30}`, c.columns},
			{"home.rowHeight", `{"rows":"Souhrn!2:2","points":40}`, c.rows},
			{"home.insertSheet", `{"name":"New"}`, c.newSheet},
		} {
			_, lock, err := structuralEdit(t, m, fmt.Sprint(i, call.tool), call.tool, call.params, base)
			if lock != call.want || err != nil {
				t.Errorf("%s, %s: lock %q error %v, want lock %q", c.name, call.tool, lock, err, call.want)
			}
		}
	}
	sort.Strings(names)
	t.Log(names)
}
