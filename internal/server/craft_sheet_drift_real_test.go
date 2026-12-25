//go:build real_gridcraft_engine

package server

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/sheetedit"
	"github.com/crewship-ai/crewship/internal/sheetproof"
	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// What comparing the results finds by itself, without the refusals that know a
// reason. Where a total merely misses the new line nothing changes, so only the
// notices can say it: those cases are written down here as not found.
func TestRealEngineResultsAfterLines(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	set := func(at string, rows ...[]any) sheetedit.Command {
		return sheetedit.Command{ID: "range.setValues", Params: map[string]any{"range": at, "parse": false, "values": rows}}
	}
	do := func(id string, params map[string]any) sheetedit.Command {
		return sheetedit.Command{ID: id, Params: params}
	}
	other := do("home.insertSheet", map[string]any{"name": "Jiny"})
	first := do("sheet.activate", map[string]any{"sheet": "Sheet1"})
	list := set("Sheet1!A1:B6", []any{"x", "n"}, []any{"x", 1}, []any{"y", 2}, []any{"x", 4}, []any{"y", 8}, []any{"x", 16})
	rows, columns := "home.insertRows", "home.insertColumns"
	calculated := func(file []byte) []byte {
		asking, err := sheetresults.RequestCalculation(file)
		if err != nil {
			t.Fatal(err)
		}
		report, err := sheetresults.Scan(asking)
		if err != nil {
			t.Fatal(err)
		}
		out, _, err := e.Calculate(t.Context(), asking, report)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, c := range []struct {
		name     string
		commands []sheetedit.Command
		lines    sheetproof.Lines
		found    string // the cell that drifts, "" for none
	}{
		{"a name without $", []sheetedit.Command{set("Sheet1!A1:C1", []any{10, 20, 30}), do("formulas.defineName", map[string]any{"name": "Sazba", "refersTo": "=Sheet1!A$1"}), set("Sheet1!A2:C2", []any{"=Sazba*1", "=Sazba*1", "=Sazba*1"})}, sheetproof.Lines{Columns: true, At: 1, Count: 1}, "'Sheet1'!B2"},
		{"1 a running balance", []sheetedit.Command{list, set("Sheet1!D2:D6", []any{"=B2"}, []any{"=D2+B3"}, []any{"=D3+B4"}, []any{"=D4+B5"}, []any{"=D5+B6"})}, sheetproof.Lines{At: 4, Count: 1}, ""},
		{"2 a total elsewhere", []sheetedit.Command{list, set("Sheet1!D2", []any{"=SUM(B2:B6)"})}, sheetproof.Lines{At: 7, Count: 1}, ""},
		{"3 ranges side by side", []sheetedit.Command{list, other, set("Jiny!B2:B6", []any{1}, []any{2}, []any{4}, []any{8}, []any{16}), set("Jiny!D1", []any{`=SUMIF(Sheet1!A2:A6,"x",Jiny!B2:B6)`}), first}, sheetproof.Lines{At: 4, Count: 1}, "'Jiny'!D1"},
		{"4 a column by number", []sheetedit.Command{list, set("Sheet1!C2:C6", []any{100}, []any{200}, []any{300}, []any{400}, []any{500}), set("Sheet1!G1", []any{`=VLOOKUP("y",A2:C6,3,FALSE)`})}, sheetproof.Lines{Columns: true, At: 2, Count: 1}, "'Sheet1'!H1"},
		{"5 a total of a table", []sheetedit.Command{list, do("insert.table", map[string]any{"range": "Sheet1!A1:B6"}), set("Sheet1!B7", []any{"=SUM(Table1[n])"})}, sheetproof.Lines{At: 7, Count: 1}, ""},
		{"an offset", []sheetedit.Command{list, set("Sheet1!D1", []any{"=OFFSET(B1,3,0)"})}, sheetproof.Lines{At: 3, Count: 1}, "'Sheet1'!D1"},
		{"nothing special", []sheetedit.Command{list, set("Sheet1!B7", []any{"=SUM(B2:B6)"}), set("Sheet1!D1:D3", []any{"=AVERAGE(B2:B6)"}, []any{"=0.1+0.2"}, []any{`=A2&"-"&B3`})}, sheetproof.Lines{At: 4, Count: 2}, ""},
	} {
		base, err := e.Run(t.Context(), blank, c.commands)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		id := rows
		key := "rows"
		if c.lines.Columns {
			id, key = columns, "cols"
		}
		started := time.Now()
		made, err := e.Run(t.Context(), base, []sheetedit.Command{first, do(id, map[string]any{key: c.lines.Range()})})
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		ran := time.Since(started)
		all, err := sheetproof.Drift(t.Context(), calculated(base), calculated(made), nil, map[string][]sheetproof.Moved{"Sheet1": {{Lines: c.lines}}})
		t.Logf("%s: found %v, the engine took %v and with both calculations %v", c.name, all, ran.Round(time.Millisecond), time.Since(started).Round(time.Millisecond))
		if err != nil || c.found == "" && len(all) > 0 || c.found != "" && (len(all) == 0 || all[0].At.String() != c.found) {
			t.Errorf("%s: %v %v, want %q", c.name, all, err, c.found)
		}
		// Do the results the engine saves beside the change say the same?
		if beside, err := sheetproof.Drift(t.Context(), base, made, nil, map[string][]sheetproof.Moved{"Sheet1": {{Lines: c.lines}}}); err != nil || len(beside) != len(all) {
			t.Logf("%s: without calculating again: %v %v", c.name, beside, err)
		}
	}
}

func TestRealEngineLinesThatChangeResults(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	set := func(at string, rows ...[]any) sheetedit.Command {
		return sheetedit.Command{ID: "range.setValues", Params: map[string]any{"range": at, "parse": false, "values": rows}}
	}
	base, err := e.Run(t.Context(), blank, []sheetedit.Command{
		set("Sheet1!A1:C4", []any{"x", 1, 100}, []any{"y", 2, 200}, []any{"z", 4, 300}, []any{"Celkem", "=SUM(B1:B3)", nil}),
		set("Sheet1!F1:F6", []any{`=VLOOKUP("y",A1:C3,3,FALSE)`}, []any{"=NOW()"}, []any{"=F2+1"}, []any{"=ROW()"}, []any{`=TEXT(F4,"0")`}, []any{"=B2*2"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	var problem *sheetedit.Problem
	if _, err := editWorkbook(t, e, base, `{"sheets":[{"sheet":"Sheet1","insert_columns":[{"before":"B"}]}]}`); !errors.As(err, &problem) || problem.Param != "sheets[0].insert_columns[0]" || !strings.Contains(problem.Why, "'Sheet1'!G1 from 200 to 2") {
		t.Errorf("a column inside a lookup: %v", err)
	}
	got, err := editWorkbook(t, e, base, `{"sheets":[{"sheet":"Sheet1","insert_rows":[{"before":3}],"cells":[{"at":"A3","values":[["w",8,250]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if all := strings.Join(got.Saved.Changed, "; "); !strings.Contains(all, "'Sheet1'!F5 from 4 to 5") || !strings.Contains(all, "'Sheet1'!F6 from \"4\" to \"5\"") || got.Saved.Unchecked != "" && !strings.Contains(got.Saved.Unchecked, "'Sheet1'!F2 from ") {
		t.Errorf("%q, %q", all, got.Saved.Unchecked)
	}
	gone, err := editWorkbook(t, e, base, `{"sheets":[{"sheet":"Sheet1","delete_rows":["3"]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if all := strings.Join(gone.Saved.Changed, "; "); !strings.Contains(all, "'Sheet1'!B3 from 7 to 3") {
		t.Errorf("deleted: %q", all)
	}
	// A result in the file that is not the engine's own is no reason to refuse,
	// and none to be silent where the lines change it.
	wrong := rewriteSheet(t, base, strings.NewReplacer("<v>7</v>", "<v>70</v>", "<v>200</v></c></row><row r=\"2\"", "<v>2</v></c></row><row r=\"2\"").Replace)
	if again, err := editWorkbook(t, e, wrong, `{"sheets":[{"sheet":"Sheet1","insert_rows":[{"before":3}]}]}`); err != nil || strings.Contains(strings.Join(again.Saved.Changed, "; "), "!B5") {
		t.Errorf("an old result: %v %v", again.Saved.Changed, err)
	}
	if _, err := editWorkbook(t, e, wrong, `{"sheets":[{"sheet":"Sheet1","insert_columns":[{"before":"B"}]}]}`); !errors.As(err, &problem) || !strings.Contains(problem.Why, "'Sheet1'!G1 from 200 to 2") {
		t.Errorf("a column inside a lookup with old results: %v", err)
	}
}

// Where a new row is only left out no result changes, so the answer must name
// the cell and the row, and have the agent tell the person.
func TestRealEngineSaysWhatLeavesARowOut(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	set := func(at string, rows ...[]any) sheetedit.Command {
		return sheetedit.Command{ID: "range.setValues", Params: map[string]any{"range": at, "parse": false, "values": rows}}
	}
	list := set("Sheet1!A1:B6", []any{"x", "n"}, []any{"x", 1}, []any{"y", 2}, []any{"x", 4}, []any{"y", 8}, []any{"x", 16})
	for _, c := range []struct {
		name     string
		commands []sheetedit.Command
		before   string
		cell     string
	}{
		{"a running balance", []sheetedit.Command{list, set("Sheet1!D2:D6", []any{"=B2"}, []any{"=D2+B3"}, []any{"=D3+B4"}, []any{"=D4+B5"}, []any{"=D5+B6"})}, "4", "'Sheet1'!D5"},
		{"a total elsewhere", []sheetedit.Command{list, set("Sheet1!D2", []any{"=SUM(B2:B6)"})}, "7", "'Sheet1'!D2"},
		{"a total under a table", []sheetedit.Command{list, {ID: "insert.table", Params: map[string]any{"range": "Sheet1!A1:B6"}}, set("Sheet1!B7", []any{"=SUM(Table1[n])"})}, "7", "'Sheet1'!B8"},
	} {
		base, err := e.Run(t.Context(), blank, c.commands)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		got, err := editWorkbook(t, e, base, `{"sheets":[{"sheet":"Sheet1","insert_rows":[{"before":`+c.before+`}],"cells":[{"at":"B`+c.before+`","values":[[32]]}]}]}`)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		want := c.cell + ` does not include the new row ` + c.before + ` of sheet "Sheet1"`
		if !slices.Contains(got.Saved.Short, want) || !strings.Contains(got.Saved.Tell, "What not_counted names does not include the new rows") || !strings.Contains(got.Saved.Tell, "tell the person, by cell") {
			t.Errorf("%s: %q, %s", c.name, got.Saved.Short, got.Saved.Tell)
		}
		t.Logf("%s: %q", c.name, got.Saved.Short)
	}
}

// costBook is a list with a total and a chart, and a sheet that reads it.
func costBook(t *testing.T, e *sheetEditor) []byte {
	t.Helper()
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	made, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","name":"Data","cells":[{"at":"A1","values":[["Item","Pieces","Price","Total"],["Rent",1,10000,"=B2*C2"],["Power",2,1500,"=B3*C3"],["Net",1,500,"=B4*C4"],["Office",4,250,"=B5*C5"],["Total","=SUM(B2:B5)",null,"=SUM(D2:D5)"]]}],
	 "charts":[{"type":"column","title":"Costs","data":"A1:A5,D1:D5","at":"H2"}]},
	 {"name":"Sum","cells":[{"at":"A1","values":[["=Data!D6"],["=AVERAGE(Data!D2:D5)"],["=MAX(Data!D2:D5)"],["=Data!B2*3"],["=COUNT(Data!D2:D5)"]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	return made.File
}

// One call that deletes, puts in, fills and renames: the answer compares the
// workbook as it was with the one saved, by the names and places it has now.
func TestRealEngineResultsOfTheWholeCall(t *testing.T) {
	e := realSheetEditor(t)
	base := costBook(t, e)
	for name, c := range map[string]struct {
		request string
		want    []string
	}{
		"more than before": {`{"sheets":[{"sheet":"Data","name":"Costs 2026","delete_rows":["3"],"insert_rows":[{"before":6,"count":2}],"cells":[{"at":"A5","values":[["Insurance",2,600,"=B5*C5"],["Repairs",3,700,"=B6*C6"]]}]}]}`,
			[]string{"'Costs 2026'!B7 from 8 to 11", "'Costs 2026'!D7 from 14500 to 14800", "'Sum'!A1 from 14500 to 14800", "'Sum'!A2 from 3625 to 2960", "'Sum'!A5 from 4 to 5"}},
		"the same in the end": {`{"sheets":[{"sheet":"Data","delete_rows":["3"],"insert_rows":[{"before":6}],"cells":[{"at":"A5","values":[["Insurance",2,1500,"=B5*C5"]]}]}]}`, nil},
		"by what is written":  {`{"sheets":[{"sheet":"Data","insert_rows":[{"before":4}],"cells":[{"at":"B2","values":[[2]]}]}]}`, []string{"'Data'!D2 from 10000 to 20000", "'Data'!B7 from 8 to 9", "'Data'!D7 from 14500 to 24500", "'Sum'!A1 from 14500 to 24500", "'Sum'!A2 from 3625 to 6125", "'Sum'!A3 from 10000 to 20000", "'Sum'!A4 from 3 to 6"}},
		"nothing at all":      {`{"sheets":[{"sheet":"Data","insert_rows":[{"before":4}]}]}`, nil},
	} {
		got, err := editWorkbook(t, e, base, c.request)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if !slices.Equal(got.Saved.Changed, c.want) || strings.Contains(got.Saved.Tell, "because of") || strings.Contains(got.Saved.Tell, "changed_results") != (len(c.want) > 0) {
			t.Errorf("%s: %q, want %q; %s", name, got.Saved.Changed, c.want, got.Saved.Tell)
		}
	}
}

// What a call puts right itself is not said to leave the row out.
func TestRealEngineNoticesAfterTheWholeCall(t *testing.T) {
	e := realSheetEditor(t)
	base, err := editWorkbook(t, e, costBook(t, e), `{"sheets":[{"sheet":"Data","cells":[{"at":"F2","values":[["=SUM(D2:D3)"]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	const row = `{"sheets":[{"sheet":"Data","name":"Costs","insert_rows":[{"before":4}],"cells":[{"at":"A4","values":[["New",1,7,"=B4*C4"]]}`
	for name, c := range map[string]struct{ request, want string }{
		"left as it is":        {row + `]}]}`, `'Costs'!F2 does not include the new row 4 of sheet "Costs"`},
		"put right":            {row + `,{"at":"F2","values":[["=SUM(D2:D4)"]]}]}]}`, ""},
		"written wrong again":  {row + `,{"at":"F2","values":[["=SUM(D2:D3)*1"]]}]}]}`, `'Costs'!F2 does not include the new row 4 of sheet "Costs"`},
		"a value in its place": {row + `,{"at":"F2","values":[[5]]}]}]}`, ""},
	} {
		got, err := editWorkbook(t, e, base.File, c.request)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if all := strings.Join(got.Saved.Short, "; "); all != c.want || strings.Contains(got.Saved.Tell, "not_counted") != (c.want != "") {
			t.Errorf("%s: %q, want %q; %s", name, all, c.want, got.Saved.Tell)
		}
	}
}

// A deletion elsewhere does not excuse what a line put in does.
// Formulas that tell of places are compared with what they must give, and random
// ones are told of. A result that nothing explains is refused.
func TestRealEnginePlacesAndRandomNumbers(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	made, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","name":"Data","cells":[
		{"at":"A1","values":[["No","Item","Amount"],["=ROW()-1","a",10],["=ROW()-1","b",20],["=ROW()-1","c",null],["=ROW()-1","d",40]]},
		{"at":"E1","values":[["=ROWS(A2:A5)"],["=COUNTBLANK(C2:C5)"],["=COLUMN(C1)"],["=ROW(A3)*10"],["=A5*2"]]}]},
		{"name":"Other","cells":[{"at":"A1","values":[["=1+1"],["=SUM(Data!C2:C5)"],["=Data!A5&\"!\""],[7]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	random, err := e.Run(t.Context(), made.File, []sheetedit.Command{{ID: "range.setValues", Params: map[string]any{"range": "'Other'!C1:C8", "parse": false,
		"values": [][]any{{"=RAND()"}, {"=IF(FALSE,C1,42)"}, {"=C1*2"}, {"=RAND()"}, {"=RAND()"}, {"=RAND()"}, {"=RAND()"}, {"=RAND()"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		request string
		want    []string
	}{
		"a row in the list": {`{"sheets":[{"sheet":"Data","insert_rows":[{"before":4}]}]}`,
			[]string{"'Data'!E1 from 4 to 5", "'Data'!E2 from 1 to 2", "'Data'!A5 from 3 to 4", "'Data'!A6 from 4 to 5", "'Data'!E6 from 8 to 10", "'Other'!A3 from \"4!\" to \"5!\""}},
		"a column before it":        {`{"sheets":[{"sheet":"Data","insert_columns":[{"before":"B"}]}]}`, []string{"'Data'!F3 from 3 to 4"}},
		"an empty row far below":    {`{"sheets":[{"sheet":"Data","delete_rows":["30"]}]}`, nil},
		"a row nothing else reads":  {`{"sheets":[{"sheet":"Other","delete_rows":["4"]}]}`, nil},
		"a row that a total counts": {`{"sheets":[{"sheet":"Data","delete_rows":["2"]}]}`, []string{"'Data'!E1 from 4 to 3", "'Data'!E3 from 30 to 20", "'Data'!A4 from 4 to 3", "'Other'!A2 from 70 to 60"}},
	} {
		got, err := editWorkbook(t, e, random, c.request)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		for _, want := range c.want {
			if !slices.Contains(got.Saved.Changed, want) {
				t.Errorf("%s: no %s in %q", name, want, got.Saved.Changed)
			}
		}
		if c.want == nil && len(got.Saved.Changed) > 0 {
			t.Errorf("%s: %q", name, got.Saved.Changed)
		}
		// The engine draws the same random numbers in the same order each time, so
		// only a line gone among them gives other ones.
		drawn := name == "a row nothing else reads"
		if strings.Contains(got.Saved.Unchecked, "'Other'!C4 from ") != drawn || strings.Contains(got.Saved.Unchecked, "!C2 ") || strings.Contains(got.Saved.Tell, "not_checked") != drawn {
			t.Errorf("%s: %q, %s", name, got.Saved.Unchecked, got.Saved.Tell)
		}
		t.Logf("%s: %q; %s", name, got.Saved.Changed, got.Saved.Unchecked)
	}
	// The engine gives another result somewhere it must not, when the lines alone
	// are put in.
	for name, c := range map[string]struct{ request, at, to, cell string }{
		"beside a deletion":        {`{"sheets":[{"sheet":"Data","delete_rows":["2"]}]}`, "'Other'!A1", "=1+2", "'Other'!A1 from 2 to 3"},
		"beside an empty row gone": {`{"sheets":[{"sheet":"Data","delete_rows":["30"]}]}`, "'Other'!A1", "=1+2", "'Other'!A1 from 2 to 3"},
		"a branch not taken":       {`{"sheets":[{"sheet":"Data","insert_rows":[{"before":4}]}]}`, "'Other'!A1", "=3+0*ROW()", "'Other'!A1 from 2 to 3"},
		"a number that stays":      {`{"sheets":[{"sheet":"Data","insert_rows":[{"before":4}]}]}`, "'Data'!A6", "=4+0*ROW()", "'Data'!A6 stays 4 instead of 5"},
		"its reader that stays":    {`{"sheets":[{"sheet":"Data","insert_rows":[{"before":4}]}]}`, "'Data'!E6", "=8+0*A6", "'Data'!E6 stays 8 instead of 10"},
	} {
		runs := 0
		wrong := func(file []byte) []byte {
			if runs++; runs > 1 {
				return file
			}
			out, err := e.Run(t.Context(), file, []sheetedit.Command{{ID: "range.setValues", Params: map[string]any{"range": c.at, "parse": false, "values": [][]any{{c.to}}}}})
			if err != nil {
				t.Fatal(err)
			}
			return out
		}
		r, err := sheetedit.Parse([]byte(c.request), goapi.CraftAgentFormulaRefusal)
		if err != nil {
			t.Fatal(err)
		}
		var problem *sheetedit.Problem
		if _, err := r.Apply(t.Context(), resultsEngine{e, wrong, nil}, made.File); !errors.As(err, &problem) || !strings.Contains(problem.Why, c.cell) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// After a deletion a formula gives what it gives with the cells emptied, in a table
// too. One that chooses another cell instead is refused with advice.
func TestRealEngineDeletionsAndWhatReadsThem(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	set := func(at string, rows ...[]any) sheetedit.Command {
		return sheetedit.Command{ID: "range.setValues", Params: map[string]any{"range": at, "parse": false, "values": rows}}
	}
	base, err := e.Run(t.Context(), blank, []sheetedit.Command{
		set("Sheet1!A1:B5", []any{"k", "n"}, []any{"x", 1}, []any{"y", 2}, []any{"x", 4}, []any{"y", 8}),
		{ID: "insert.table", Params: map[string]any{"range": "Sheet1!A1:B5"}},
		set("Sheet1!D1", []any{"=SUM(Table1[n])"}),
		{ID: "home.insertSheet", Params: map[string]any{"name": "Other"}},
		{ID: "formulas.defineName", Params: map[string]any{"name": "Prices", "refersTo": "=Sheet1!$B$2:$B$5"}},
		set("Other!A1:B4", []any{"=Sheet1!D1*2", 5}, []any{"=SUM(Table1[n])", 6}, []any{nil, 7}, []any{nil, 8}),
	})
	if err != nil {
		t.Fatal(err)
	}
	const request = `{"sheets":[{"sheet":"Sheet1","delete_rows":["3"]}]}`
	got, err := editWorkbook(t, e, base, request)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"'Sheet1'!D1 from 15 to 13", "'Other'!A1 from 30 to 26", "'Other'!A2 from 15 to 13"}; !slices.Equal(got.Saved.Changed, want) {
		t.Errorf("%q", got.Saved.Changed)
	}
	// The engine keeps INDEX over a table or a name as one that can spill, and an
	// earlier check refuses that.
	for formula, refused := range map[string]string{
		"=OFFSET(Sheet1!B1,2,0)":                       "'Other'!C1 from 2 to 4",
		"=OFFSET(B1,1,0)":                              "",
		"=SUM(OFFSET(Sheet1!B1,1,0,4))":                "",
		"=SUM(OFFSET(Sheet1!B1,1,0,2))":                "'Other'!C1 from 3 to 5",
		"=INDEX(Table1[n],3)":                          "'Other'!C1 as one that can spill",
		"=INDEX(Prices,3)":                             "'Other'!C1 as one that can spill",
		"=INDEX(Sheet1!B2:B5,3)":                       "'Other'!C1 from 4 to 8",
		"=INDEX(Table1[n],1)":                          "'Other'!C1 as one that can spill",
		"=INDEX(Prices,1)":                             "'Other'!C1 as one that can spill",
		"=INDEX(Sheet1!B2:B5,1)":                       "",
		"=CHOOSE(3,Sheet1!B2,Sheet1!B4,Sheet1!B5)":     "",
		"=VLOOKUP(\"y\",Sheet1!A2:B5,2,FALSE)":         "",
		"=VLOOKUP(\"x\",Sheet1!A2:B5,2,FALSE)":         "",
		"=VLOOKUP(2,Sheet1!B2:B5,1,FALSE)":             "a formula looks up what would be gone",
		"=INDEX(Sheet1!B2:B5,MATCH(8,Sheet1!B2:B5,0))": "",
		"=MATCH(8,Sheet1!B2:B5,0)":                     "'Other'!C1 from 4 to 3",
		"=SUMIF(Sheet1!A2:A5,\"y\",Sheet1!B2:B5)":      "",
		"=COUNTIF(Sheet1!A2:A5,\"<>x\")":               "",
		"=AVERAGE(Table1[n])":                          "",
	} {
		file, err := e.Run(t.Context(), base, []sheetedit.Command{set("Other!C1", []any{formula}), set("Other!D1", []any{"=C1+1"}), set("Sheet1!E1", []any{"=Other!D1"})})
		if err != nil {
			t.Fatal(err)
		}
		_, err = editWorkbook(t, e, file, request)
		t.Log(formula, err)
		if (err != nil) != (refused != "") || err != nil && !strings.Contains(err.Error(), refused) {
			t.Errorf("%s: %v", formula, err)
		}
	}
}

// Ranges side by side that do not lose the same lines pair other values afterwards,
// though each result is a number like the one before. What counts an empty cell
// counts the ones that go, except in a count of one range.
func TestRealEngineDeletionsBesideEachOther(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	set := func(at string, rows ...[]any) sheetedit.Command {
		return sheetedit.Command{ID: "range.setValues", Params: map[string]any{"range": at, "parse": false, "values": rows}}
	}
	base, err := e.Run(t.Context(), blank, []sheetedit.Command{
		set("Sheet1!A2:B6", []any{1, nil}, []any{2, 10}, []any{4, 20}, []any{8, 40}, []any{nil, 80}),
		set("Sheet1!K1:P2", []any{1, 2, 4, 8, nil, nil}, []any{nil, 10, 20, 40, 80, nil}),
		{ID: "home.insertSheet", Params: map[string]any{"name": "Table"}},
		set("Table!A1:B6", []any{"k", "n"}, []any{"x", 1}, []any{"y", 2}, []any{"x", 4}, []any{"y", 8}, []any{"x", 16}),
		{ID: "insert.table", Params: map[string]any{"range": "Table!A1:B6"}},
		{ID: "home.insertSheet", Params: map[string]any{"name": "Out"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	const row, column, inTable = `{"sheets":[{"sheet":"Sheet1","delete_rows":["4"]}]}`, `{"sheets":[{"sheet":"Sheet1","delete_columns":["M"]}]}`, `{"sheets":[{"sheet":"Table","delete_rows":["4"]}]}`
	for _, c := range []struct{ formula, request, refused, changed string }{
		{"=SUMPRODUCT(Sheet1!A2:A5,Sheet1!B3:B6)", row, "'Out'!A1 from 850 to 730, 'Out'!B1 from 1700 to 1460", ""},
		{"=SUMPRODUCT(Sheet1!K1:N1,Sheet1!L2:O2)", column, "'Out'!A1 from 850 to 730", ""},
		{"=SUMPRODUCT(Sheet1!A3:A5,Sheet1!B3:B5)", row, "", "'Out'!A1 from 420 to 340"},
		{"=COUNTIFS(Sheet1!A2:A5,\">1\",Sheet1!B3:B6,\">30\")", row, "side by side", ""},
		{"=COUNTIFS(Sheet1!A3:A5,\">1\",Sheet1!B3:B5,\">10\")", row, "", "'Out'!A1 from 2 to 1"},
		{"=SUMIFS(Table!B2:B5,Table!A3:A6,\"y\")", inTable, "side by side", ""},
		{"=SUMPRODUCT(Table1[n],Table!B2:B6)", inTable, "", "'Out'!A1 from 341 to 325"},
		{"=SUMPRODUCT(Table1[n],Sheet1!A2:A6)", inTable, "'Out'!A1", ""},
		{"=COUNTIF(Table!A2:A6,\"<>x\")", inTable, "", ""},
		{"=COUNTIF(Table!A2:A6,\"<>y\")", inTable, "", "'Out'!A1 from 3 to 2"},
		{"=COUNTIFS(Table!A2:A6,\"<>y\")", inTable, "", "'Out'!A1 from 3 to 2"},
		{"=COUNTIF(Table!A2:A6,\"\")", inTable, "", ""},
		{"=COUNTIF(Table1[k],\"x\")", inTable, "", "'Out'!A1 from 3 to 2"},
		{"=COUNTIF(Table1[k],\"<>y\")", inTable, "a condition that an empty cell meets", ""},
		{"=COUNTIFS(Table!A2:A6,\"<>y\",Table!B2:B6,\"<>1\")", inTable, "a condition that an empty cell meets", ""},
		{"=COUNTIFS(Table!A2:A6,\"<>y\",Table!B2:B6,\"<>1\",Table!A2:A6,\"<>\")", inTable, "", "'Out'!A1 from 2 to 1"},
		{"=TEXTJOIN(\"-\",TRUE,Table!A2:A6)", inTable, "", "'Out'!A1 from \"x-y-x-y-x\" to \"x-y-y-x\""},
		{"=TEXTJOIN(\"-\",FALSE,Table!A2:A6)", inTable, "leaves empty cells out with TRUE", ""},
	} {
		file, err := e.Run(t.Context(), base, []sheetedit.Command{set("Out!A1", []any{c.formula}), set("Out!B1", []any{"=A1*2"})})
		if err != nil {
			t.Fatal(c.formula, err)
		}
		got, err := editWorkbook(t, e, file, c.request)
		if c.refused != "" {
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(c.refused)) {
				t.Errorf("%s: %v %q", c.formula, err, got.Saved.Changed)
			}
			continue
		}
		if err != nil || c.changed != "" && !slices.Contains(got.Saved.Changed, c.changed) || c.changed == "" && len(got.Saved.Changed) > 0 {
			t.Errorf("%s: %v %q", c.formula, err, got.Saved.Changed)
		}
	}
	// SUBTOTAL leaves out what a filter hides, before the deletion and after it.
	for name, c := range map[string]struct {
		hide    []sheetedit.Command
		changed []string
	}{
		"a filter": {[]sheetedit.Command{{ID: "sheet.activate", Params: map[string]any{"sheet": "Sheet1"}}, set("Sheet1!A1:B1", []any{"a", "b"}), {ID: "data.filter", Params: map[string]any{"range": "A1:B6"}}, {ID: "data.filterBy", Params: map[string]any{"column": "A", "values": []any{"1", "4", "8"}}}}, []string{"'Out'!A1 from 60 to 40", "'Out'!A2 from 60 to 40"}},
		"none":     {nil, []string{"'Out'!A1 from 150 to 130", "'Out'!A2 from 150 to 130"}},
	} {
		file, err := e.Run(t.Context(), base, append(c.hide, set("Out!A1:A2", []any{"=SUBTOTAL(9,Sheet1!B2:B6)"}, []any{"=SUBTOTAL(109,Sheet1!B2:B6)"})))
		if err != nil {
			t.Fatal(name, err)
		}
		got, err := editWorkbook(t, e, file, row)
		if err != nil || !slices.Equal(got.Saved.Changed, c.changed) {
			t.Errorf("SUBTOTAL with %s: %q %v", name, got.Saved.Changed, err)
		}
	}
}

// The condition of a count may be a cell or an area. What it gives after a deletion
// is exact, or the deletion is refused.
func TestRealEngineDeletionsUnderACondition(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	set := func(at string, rows ...[]any) sheetedit.Command {
		return sheetedit.Command{ID: "range.setValues", Params: map[string]any{"range": at, "parse": false, "values": rows}}
	}
	base, err := e.Run(t.Context(), blank, []sheetedit.Command{
		set("Sheet1!A1:C6", []any{"k", nil, "want"}, []any{"x", nil, "x"}, []any{"y", nil, "y"}, []any{"x", nil, "z"}, []any{"y", nil, "x"}, []any{"x", nil, "y"}),
		{ID: "formulas.defineName", Params: map[string]any{"name": "Wanted", "refersTo": "=Sheet1!$C$2:$C$5"}},
		{ID: "home.insertSheet", Params: map[string]any{"name": "Out"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	const refused = "refused"
	for formula, right := range map[string][]string{
		`=COUNTIF(Sheet1!A2:A6,Sheet1!C4)`:                {refused}, // the cell goes
		`=IFERROR(COUNTIF(Sheet1!A2:A6,Sheet1!C4),0)`:     {refused},
		`=COUNTIF(Sheet1!A2:A6,"<>"&Sheet1!C4)`:           {refused},
		`=COUNTIF(Sheet1!A2:A6,Sheet1!C2)`:                {"3 to 2"},
		`=COUNTIF(Sheet1!A2:A6,"<>"&Sheet1!C2)`:           {"none"},
		`=COUNTIF(Sheet1!A2:A6,"<>"&Sheet1!C3)`:           {"3 to 2"},
		`=SUMPRODUCT(COUNTIF(Sheet1!A2:A6,Sheet1!C2:C5))`: {"8 to 6", refused}, // x3 y2 z0 x3, then x2 y2 x2
		`=SUM(COUNTIF(Sheet1!A2:A6,Sheet1!C2:C5))`:        {"8 to 6", refused},
		`=SUMPRODUCT(COUNTIF(Sheet1!A2:A6,Wanted))`:       {"8 to 6", refused},
		`=SUMPRODUCT(COUNTIF(Sheet1!A2:A6,"<>"&Wanted))`:  {"12 to 6", refused}, // 2 3 5 2, then 2 2 2
		`=SUMPRODUCT(COUNTIF(Sheet1!A2:A6,Sheet1!A2:A6))`: {"13 to 8", refused},
	} {
		file, err := e.Run(t.Context(), base, []sheetedit.Command{set("Out!A1", []any{formula})})
		if err != nil {
			t.Error(formula, err)
			continue
		}
		got, err := editWorkbook(t, e, file, `{"sheets":[{"sheet":"Sheet1","delete_rows":["4"]}]}`)
		said := refused
		if err == nil {
			said = strings.TrimPrefix(strings.Join(got.Saved.Changed, "; "), "'Out'!A1 from ")
			if said == "" {
				said = "none"
			}
		} else {
			t.Log(formula, err)
		}
		if !slices.Contains(right, said) {
			t.Errorf("%s: %s, want one of %q", formula, said, right)
		}
	}
}

// Rows under a count of different values stay when nothing says what the count is
// to be, and the refusal says how. Counts over a whole column are no obstacle.
func TestRealEngineDeletionsWithACountOfDifferentValues(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	const different, whole = `"=SUMPRODUCT(1/COUNTIF(A2:A6,A2:A6))"`, `"=COUNTIF(A:A,\"A1\")","=SUMIF(A:A,\"A1\",B:B)","=COUNTIF(B:B,\">15\")"`
	made := func(formulas string) []byte {
		out, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[["Kód","Cena"],["A1",10],["B2",20],["A1",30],["C3",40],["D4",50]]},{"at":"D1","values":[[`+formulas+`]]}]}]}`)
		if err != nil {
			t.Fatal(err)
		}
		return out.File
	}
	for _, more := range []string{"", `,"cells":[{"at":"D1","values":[[4]]}]`} {
		_, err := editWorkbook(t, e, made(different), `{"sheets":[{"sheet":"Sheet1","delete_rows":["4"]`+more+`}]}`)
		if err == nil || !strings.Contains(err.Error(), "send the deletion again with that formula for the cells that stay") {
			t.Errorf("deleted with %q: %v", more, err)
		}
	}
	done, err := editWorkbook(t, e, made(whole), `{"sheets":[{"sheet":"Sheet1","delete_rows":["4"]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"1", "10", "3"} {
		if got := strings.TrimSpace(columnShown(t, done.File, 0, 4+i)); got != want {
			t.Errorf("result %d is %q, want %s", i, got, want)
		}
	}
}

// A column goes from the middle of a table that VLOOKUP reads by number. IFERROR
// would hide that nothing is found there.
func TestRealEngineDeletedColumnOfALookup(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	for formula, refused := range map[string]string{
		`=IFERROR(VLOOKUP(\"y\",Sheet1!A1:D2,3,FALSE),0)`:  "'Other'!A1 from 20 to 200",
		`=IFERROR(VLOOKUP(\"y\",Sheet1!A1:D2,4,FALSE),0)`:  "'Other'!A1 from 200 to 0",
		`=INDEX(Sheet1!C1:C2,MATCH(\"y\",Sheet1!A1:A2,0))`: "",
	} {
		base, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[["x",1,10,100],["y",2,20,200]]}]},{"name":"Other","cells":[{"at":"A1","values":[["`+formula+`"]]}]}]}`)
		if err != nil {
			t.Fatal(err)
		}
		_, err = editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Sheet1","delete_columns":["B"]}]}`)
		if (err != nil) != (refused != "") || err != nil && !strings.Contains(err.Error(), refused) {
			t.Errorf("%s: %v", formula, err)
		}
	}
}

func TestRealEngineDeletionsExcuseNoInsertion(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	base, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[["x",1,100],["y",2,200]]},{"at":"F1","values":[["=VLOOKUP(\"y\",A1:C2,3,FALSE)"]]}]},{"name":"Other","cells":[{"at":"A1","values":[[1],[2],["=SUM(A1:A2)"]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	var problem *sheetedit.Problem
	if _, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Sheet1","insert_columns":[{"before":"B"}]},{"sheet":"Other","delete_rows":["1"]}]}`); !errors.As(err, &problem) || problem.Param != "sheets[0].insert_columns[0]" || !strings.Contains(problem.Why, "'Sheet1'!G1 from 200 to 2") {
		t.Errorf("a wrong result beside a deletion: %v", err)
	}
	if got, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Sheet1","insert_rows":[{"before":2}]},{"sheet":"Other","delete_rows":["1"]}]}`); err != nil || !slices.Equal(got.Saved.Changed, []string{"'Other'!A2 from 3 to 2"}) {
		t.Errorf("a right one: %v %v", got.Saved.Changed, err)
	}
}

// resultsEngine leaves old results beside a change, or can't calculate a cell.
type resultsEngine struct {
	*sheetEditor
	run  func([]byte) []byte
	kept []string
}

func (s resultsEngine) Run(ctx context.Context, file []byte, commands []sheetedit.Command) ([]byte, error) {
	out, err := s.sheetEditor.Run(ctx, file, commands)
	if err == nil && s.run != nil {
		out = s.run(out)
	}
	return out, err
}

func (s resultsEngine) Calculate(ctx context.Context, file []byte, report sheetresults.Report) ([]byte, sheetresults.Written, error) {
	out, written, err := s.sheetEditor.Calculate(ctx, file, report)
	written.Kept = append(written.Kept, s.kept...)
	return out, written, err
}

func TestRealEngineComparesCalculatedResults(t *testing.T) {
	e := realSheetEditor(t)
	base := costBook(t, e)
	r, err := sheetedit.Parse([]byte(`{"sheets":[{"sheet":"Data","insert_rows":[{"before":4}]}]}`), goapi.CraftAgentFormulaRefusal)
	if err != nil {
		t.Fatal(err)
	}
	runs := 0 // the first is the comparison; a file saved with an old result is refused
	stale := func(file []byte) []byte {
		if runs++; runs > 1 {
			return file
		}
		return rewriteSheet(t, file, strings.NewReplacer("<v>14500</v>", "<v>1</v>").Replace)
	}
	if got, err := r.Apply(t.Context(), resultsEngine{e, stale, nil}, base); err != nil || len(got.Saved.Changed) > 0 {
		t.Errorf("an old result beside the change: %v %v", got.Saved.Changed, err)
	}
	if runs != 2 {
		t.Errorf("%d runs", runs)
	}
	var problem *sheetedit.Problem
	if _, err := r.Apply(t.Context(), resultsEngine{e, nil, []string{"'Data'!D6"}}, base); !errors.As(err, &problem) || !strings.Contains(problem.Why, "can't be checked") {
		t.Errorf("a result that is missing: %v", err)
	}
}

// timedEngine says how long each step of a change takes.
type timedEngine struct {
	sheetedit.Engine
	steps *[]string
}

func (e timedEngine) Run(ctx context.Context, file []byte, commands []sheetedit.Command) ([]byte, error) {
	started := time.Now()
	defer func() {
		*e.steps = append(*e.steps, fmt.Sprintf("run %v", time.Since(started).Round(100*time.Millisecond)))
	}()
	return e.Engine.Run(ctx, file, commands)
}

func (e timedEngine) Calculate(ctx context.Context, file []byte, report sheetresults.Report) ([]byte, sheetresults.Written, error) {
	started := time.Now()
	defer func() {
		*e.steps = append(*e.steps, fmt.Sprintf("calculate %v", time.Since(started).Round(100*time.Millisecond)))
	}()
	return e.Engine.Calculate(ctx, file, report)
}

// The steps up to the second calculation are the comparison of results.
func TestRealEngineTimeOfRows(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	for _, n := range []int{10, 1000, 5000} {
		rows := make([][]any, n)
		for i := range rows {
			rows[i] = []any{fmt.Sprintf("Položka %d", i), i, float64(i) + 0.5, fmt.Sprintf("=B%d*C%d", i+1, i+1)}
		}
		base, err := e.Run(t.Context(), blank, []sheetedit.Command{
			{ID: "range.setValues", Params: map[string]any{"range": fmt.Sprintf("Sheet1!A1:D%d", n), "parse": false, "values": rows}},
			{ID: "range.setValues", Params: map[string]any{"range": fmt.Sprintf("Sheet1!D%d", n+1), "parse": false, "values": [][]any{{fmt.Sprintf("=SUM(D1:D%d)", n)}}}},
		})
		if err != nil {
			t.Logf("%d rows: %v", n, err)
			continue
		}
		request, err := sheetedit.Parse([]byte(`{"sheets":[{"sheet":"Sheet1","insert_rows":[{"before":5}],"cells":[{"at":"A5","values":[["nová",2,3,"=B5*C5"]]}]}]}`), goapi.CraftAgentFormulaRefusal)
		if err != nil {
			t.Fatal(err)
		}
		var steps []string
		started := time.Now()
		_, err = request.Apply(t.Context(), timedEngine{e, &steps}, base)
		t.Logf("%d rows, %d kB: %v in all: %s; %v", n, len(base)>>10, time.Since(started).Round(100*time.Millisecond), strings.Join(steps, ", "), err)
		if err != nil {
			t.Errorf("%d rows: %v", n, err)
		}
	}
}

// rewriteSheet changes the first sheet of a file as another program might.
func rewriteSheet(t *testing.T, file []byte, change func(string) string) []byte {
	t.Helper()
	in, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	z, changed := zip.NewWriter(&out), false
	for _, f := range in.File {
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		if f.Name == "xl/worksheets/sheet1.xml" {
			now := change(string(raw))
			changed, raw = now != string(raw), []byte(now)
		}
		w, err := z.Create(f.Name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil || !changed {
		t.Fatalf("nothing changed: %v", err)
	}
	return out.Bytes()
}

// A deletion and the formula in its way, in one call. Every other formula has to
// be proven, with the old result in that cell and with the new one.
func TestRealEngineDeletesAndWritesTheFormulaAgain(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	const count, five, four = "=SUMPRODUCT(1/COUNTIF(A2:A6,A2:A6))", "SUMPRODUCT(1/COUNTIF(A2:A6,A2:A6))", "=SUMPRODUCT(1/COUNTIF(A2:A5,A2:A5))"
	write := func(at, formula string) string {
		return `,"cells":[{"at":"` + at + `","values":[["` + formula + `"]]}]`
	}
	for name, tc := range map[string]struct {
		values       string            // A2:A6, 10 20 30 40 50 when empty
		cells, other string            // more cells of the first sheet, those of the second
		typed        map[string]string // by a person, who may use every function
		request      string            // after "delete_rows":["4"], or all of it
		want         map[string]string // sheet index, column and row to result
		rewritten    string
		refused      string
	}{
		"a value of its own": {request: write("D1", four), want: map[string]string{"0 4 1": "4"},
			rewritten: "'Sheet1'!D1 was =" + five + " and gave 5, now it is " + four + " and gives 4"},
		"one that is there twice": {values: `[10],[20],[10],[40],[50]`, request: write("D1", four), want: map[string]string{"0 4 1": "4"},
			rewritten: "and gave 4, now it is " + four + " and gives 4"},
		"read here and elsewhere": {cells: `,{"at":"E1","values":[["=D1*2"]]}`, other: `=Sheet1!D1+1`, request: write("D1", four), want: map[string]string{"0 5 1": "8", "1 1 1": "5"}},
		"two, one reads the other": {cells: `,{"at":"D2","values":[["=D1+SUMPRODUCT(1/COUNTIF(A2:A6,A2:A6))"]]}`, request: `,"cells":[{"at":"D1","values":[["` + four + `"],["=D1+SUMPRODUCT(1/COUNTIF(A2:A5,A2:A5))"]]}]`,
			want: map[string]string{"0 4 1": "4", "0 4 2": "8"}},
		"one of two":  {cells: `,{"at":"D2","values":[["=D1+SUMPRODUCT(1/COUNTIF(A2:A6,A2:A6))"]]}`, request: write("D1", four), refused: "'Sheet1'!D2"},
		"it moves up": {cells: `,{"at":"D9","values":[["` + count + `"]]},{"at":"D1","values":[["x"]]}`, request: write("D8", four), want: map[string]string{"0 4 8": "4"}},
		"a text of digits": {cells: `,{"at":"D1","values":[["=TEXT(INDEX(A2:A6,4),\"000\")"]]},{"at":"E1","values":[["=LEN(D1)&D1"]]}`, request: `,"cells":[{"at":"D1","values":[["=TEXT(INDEX(A2:A5,3),\"000\")"]]}]`,
			want: map[string]string{"0 4 1": "040", "0 5 1": "3040"}},
		"on another sheet": {cells: `,{"at":"D1","values":[["x"]]}`, other: "=SUMPRODUCT(1/COUNTIF(Sheet1!A2:A6,Sheet1!A2:A6))",
			request: `},{"sheet":"Other","cells":[{"at":"A1","values":[["=SUMPRODUCT(1/COUNTIF(Sheet1!A2:A5,Sheet1!A2:A5))"]]}]`, want: map[string]string{"1 1 1": "4"}},
		"another formula breaks":             {cells: `,{"at":"G1","values":[["=INDEX(A2:A6,3)"]]}`, request: write("D1", four), refused: "'Sheet1'!G1"},
		"another breaks with the new result": {cells: `,{"at":"F1","values":[["=IF(D1=4,INDEX(A2:A6,3),0)"]]}`, request: write("D1", four), refused: "'Sheet1'!F1"},
		"a switch beside it": {cells: `,{"at":"E1","values":[[0,"=IF(E1=1,INDEX(A2:A6,3),D1)"]]}`,
			request: `,"cells":[{"at":"D1","values":[["=4"]]},{"at":"E1","values":[[1]]}]`, refused: "only with nothing else in that call"},
		"a switch on another sheet": {cells: `,{"at":"F1","values":[["=IF(Other!A1=1,INDEX(A2:A6,3),D1)"]]}`, other: "0",
			request: write("D1", "=4") + `},{"sheet":"Other","cells":[{"at":"A1","values":[[1]]}]`, refused: "only with nothing else in that call"},
		"a new sheet before it": {request: write("D1", four) + `},{"name":"New","position":1`, refused: "only with nothing else in that call"},
		"another sheet deleted": {request: write("D1", four) + `},{"sheet":"Other","delete":true`, refused: "only with nothing else in that call"},
		"a format too":          {request: write("D1", four) + `,"formats":[{"range":"D1","bold":true}]`, refused: "only with nothing else in that call"},
		"a row put in too":      {request: write("D1", four) + `,"insert_rows":[{"before":2}]`, refused: "only with nothing else in that call"},
		"a formula nowhere":     {request: `,"cells":[{"at":"D1","values":[["` + four + `","=1"]]}]`, refused: "only with nothing else in that call"},
		"an error now":          {request: write("D1", count), refused: "gives the error"},
		"by chance before":      {cells: `,{"at":"G1","values":[["` + count + `"]]}`, typed: map[string]string{"H1": "=RAND()", "D1": count + "+0*H1"}, request: `,"cells":[{"at":"D1","values":[["=1"]]},{"at":"G1","values":[["` + four + `"]]}]`, refused: "'Sheet1'!D1 depends on the time or a random number"},
		"by chance now":         {typed: map[string]string{"H1": "=RAND()"}, request: write("D1", four+"+0*H1"), refused: "'Sheet1'!D1 depends on the time or a random number"},
	} {
		t.Run(name, func(t *testing.T) {
			values, other := tc.values, tc.other
			if values == "" {
				values = `[10],[20],[30],[40],[50]`
			}
			if other == "" {
				other = "x"
			}
			made, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[["Kód"],`+values+`]},{"at":"D1","values":[["`+count+`"]]}`+tc.cells+`]},{"name":"Other","cells":[{"at":"A1","values":[["`+other+`"]]}]}]}`)
			if err != nil {
				t.Fatal(err)
			}
			for at, formula := range tc.typed {
				if made.File, err = e.Run(t.Context(), made.File, []sheetedit.Command{{ID: "range.setValues", Params: map[string]any{"range": "'Sheet1'!" + at, "parse": false, "values": [][]any{{formula}}}}}); err != nil {
					t.Fatal(err)
				}
			}
			got, err := editWorkbook(t, e, made.File, `{"sheets":[{"sheet":"Sheet1","delete_rows":["4"]`+tc.request+`}]}`)
			if tc.refused != "" {
				if t.Log(err); err == nil || !strings.Contains(err.Error(), tc.refused) {
					t.Errorf("%v, want %s", err, tc.refused)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			said := strings.Join(got.Saved.Rewritten, "; ")
			if t.Log(said); said == "" || !strings.Contains(said, tc.rewritten) || !strings.Contains(got.Saved.Tell, "rewritten") {
				t.Errorf("it says %q", said)
			}
			book, err := sheetproof.Read(t.Context(), got.File)
			if err != nil {
				t.Fatal(err)
			}
			for at, want := range tc.want {
				var sheet, col, row int
				if _, err := fmt.Sscan(at, &sheet, &col, &row); err != nil {
					t.Fatal(err)
				}
				if shown := book.Sheets[sheet].Shows(col, row); shown != want {
					t.Errorf("%s shows %q, want %q", at, shown, want)
				}
			}
		})
	}
}

// A formula may choose its cells by a value that the same call writes. The lines
// are checked with that value too, or nothing is saved.
func TestRealEngineLinesWithTheValuesWritten(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	base, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A2","values":[[10],[20],[30],[40],[50]]},{"at":"D1","values":[[0,"=IF(D1=1,INDEX(A2:A6,3),40)","=IF(Other!A1=1,INDEX(A2:A6,3),40)","=SUM(A2:A6)","=D9*2"]]}]},{"name":"Other","cells":[{"at":"A1","values":[[0]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	const refused = "Send what is written in a call of its own first"
	for name, tc := range map[string]struct{ request, refused, sum, base string }{
		"beside it":                {`{"sheet":"Sheet1","delete_rows":["3"],"cells":[{"at":"D1","values":[[1]]}]}`, "'Sheet1'!E1 from 30 to 40", "", ""},
		"by a formula":             {`{"sheet":"Sheet1","delete_rows":["3"],"cells":[{"at":"D1","values":[["=3-2"]]}]}`, "'Sheet1'!E1 from 30 to 40", "", ""},
		"on another sheet":         {`{"sheet":"Sheet1","delete_rows":["3"]},{"sheet":"Other","cells":[{"at":"A1","values":[[1]]}]}`, "'Sheet1'!F1 from 30 to 40", "", ""},
		"on one with another name": {`{"sheet":"Sheet1","delete_rows":["3"]},{"sheet":"Other","name":"Next","cells":[{"at":"A1","values":[[1]]}]}`, "'Sheet1'!F1 from 30 to 40", "", ""},
		"an error":                 {`{"sheet":"Sheet1","delete_rows":["3"],"cells":[{"at":"D8","values":[["=1/0"]]}]}`, "gives #DIV/0!", "", ""},
		"a row put in":             {`{"sheet":"Sheet1","insert_rows":[{"before":3}],"cells":[{"at":"D1","values":[[1]]}]}`, "'Sheet1'!E1 from 30 to 20", "", ""},
		"a value of the list":      {`{"sheet":"Sheet1","delete_rows":["3"],"cells":[{"at":"A2","values":[[11]]}]}`, "", "131", ""},
		"a value that moved":       {`{"sheet":"Sheet1","delete_rows":["3"],"cells":[{"at":"D8","values":[[7]]}]}`, "", "130", ""},
		"one nobody reads":         {`{"sheet":"Sheet1","delete_rows":["3"],"cells":[{"at":"K1","values":[["=1/0"]]}]}`, "", "130", ""},
		"in the new row":           {`{"sheet":"Sheet1","insert_rows":[{"before":3}],"cells":[{"at":"A3","values":[[5]]}]}`, "", "155", ""},
		// D1 gives 1 before and after, but the formula that was there would give 0 beside the new F1.
		"a formula with the same result": {`{"sheet":"Sheet1","delete_rows":["3"],"cells":[{"at":"D1","values":[["=F1"]]},{"at":"F1","values":[[1]]}]}`, "'Sheet1'!E1 from 30 to 40", "",
			`"=1-F1","=IF(D1*F1=1,INDEX(A2:A6,3),40)",0`},
		"the same, read by a sum": {`{"sheet":"Sheet1","delete_rows":["3"],"cells":[{"at":"D1","values":[["=F1"]]},{"at":"F1","values":[[1]]}]}`, "", "131",
			`"=1-F1","=D1*F1",0,"=SUM(A2:A6)+E1"`},
	} {
		t.Run(name, func(t *testing.T) {
			start, file := time.Now(), base.File
			if tc.base != "" {
				made, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A2","values":[[10],[20],[30],[40],[50]]},{"at":"D1","values":[[`+tc.base+`]]}]}]}`)
				if err != nil {
					t.Fatal(err)
				}
				file = made.File
			}
			out, err := editWorkbook(t, e, file, `{"sheets":[`+tc.request+`]}`)
			t.Log(time.Since(start).Round(time.Millisecond), err)
			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refused) || !strings.Contains(err.Error(), refused) {
					t.Errorf("%v, want %s", err, tc.refused)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(columnShown(t, out.File, 0, 7)); !strings.Contains(got, tc.sum) {
				t.Errorf("the total is %q, want %s", got, tc.sum)
			}
		})
	}
}

// A filter changes what SUBTOTAL gives, and that may choose the cell another
// formula reads. Such a filter is refused, with rows in the same call or alone.
func TestRealEngineLinesWithAFilter(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	const show, rows = `"filter":{"range":"A1:A6","show":[{"column":"A","values":["k10","k20"]}]}`, `"delete_rows":["4"]`
	for name, tc := range map[string]struct{ formulas, request, refused string }{
		"a cell chosen by it":   {`"=SUBTOTAL(103,A2:A6)","=IF(D1<5,INDEX(A2:A6,4),40)"`, `{"sheet":"Sheet1",` + rows + `,` + show + `}`, "'Sheet1'!D1 counts only rows that show"},
		"in one formula":        {`0,"=IF(SUBTOTAL(103,A2:A6)<5,INDEX(A2:A6,4),40)"`, `{"sheet":"Sheet1",` + rows + `,` + show + `}`, "'Sheet1'!E1 counts only rows that show"},
		"rows of another sheet": {`"=SUBTOTAL(103,A2:A6)",0`, `{"sheet":"Sheet1",` + show + `},{"sheet":"Other","insert_rows":[{"before":1}]}`, "'Sheet1'!D1 counts only rows that show"},
		"the filter alone":      {`"=SUBTOTAL(103,A2:A6)",0`, `{"sheet":"Sheet1",` + show + `}`, "'Sheet1'!D1 counts only rows that show"},
		"written now":           {`0,0`, `{"sheet":"Sheet1",` + rows + `,` + show + `,"cells":[{"at":"D1","values":[["=SUBTOTAL(103,A2:A5)"]]}]}`, "counts only rows that show"},
		"no such formula":       {`"=COUNTA(A2:A6)","=D1*2"`, `{"sheet":"Sheet1",` + rows + `,` + show + `}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			made, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[["Code"],["k10"],["k20"],["k30"],["k40"],["k50"]]},{"at":"D1","values":[[`+tc.formulas+`]]}]},{"name":"Other","cells":[{"at":"A1","values":[["=Sheet1!D1"]]}]}]}`)
			if err != nil {
				t.Fatal(err)
			}
			_, err = editWorkbook(t, e, made.File, `{"sheets":[`+tc.request+`]}`)
			if t.Log(err); tc.refused == "" && err != nil || tc.refused != "" && (err == nil || !strings.Contains(err.Error(), tc.refused)) {
				t.Errorf("%v, want %q", err, tc.refused)
			}
		})
	}
	// Taking off a filter that hides rows is one too, when a person wrote the formula since.
	made, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[["Code"],["k10"],["k20"],["k30"]]}],"filter":{"range":"A1:A4","show":[{"column":"A","values":["k10"]}]}}]}`)
	if err != nil {
		t.Fatal(err)
	}
	file, err := e.Run(t.Context(), made.File, []sheetedit.Command{{ID: "range.setValues", Params: map[string]any{"range": "'Sheet1'!D1", "parse": false, "values": [][]any{{"=AGGREGATE(3,5,A2:A4)"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = editWorkbook(t, e, file, `{"sheets":[{"sheet":"Sheet1","delete_rows":["3"],"filter":{"delete":true}}]}`); err == nil || !strings.Contains(err.Error(), "counts only rows that show") {
		t.Errorf("taken off: %v", err)
	}
}

// A count of what shows, written on another sheet by the call that filters, has
// its result by then, and the lines are looked at with it.
func TestRealEngineLinesWithACountOnAnotherSheet(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	const count = `{"at":"D1","values":[["=SUBTOTAL(103,Sheet1!A2:A5)"]]}`
	for name, tc := range map[string]struct{ reads, other, cells string }{
		"another count":                {"Other!D1<5", `5,0`, count},
		"the same count":               {"Other!D1*Other!E1=2", `2,0`, count + `,{"at":"E1","values":[[1]]}`},
		"the same count, by a formula": {"Other!D1*Other!E1=2", `"=2-E1",0`, count + `,{"at":"E1","values":[[1]]}`},
	} {
		t.Run(name, func(t *testing.T) {
			made, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[["Code"],["k10"],["k20"],["k30"],["k40"],["k50"]]}]},{"name":"Other","cells":[{"at":"D1","values":[[`+tc.other+`]]}]}]}`)
			if err != nil {
				t.Fatal(err)
			}
			if made, err = editWorkbook(t, e, made.File, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"E1","values":[["=IF(`+tc.reads+`,INDEX(A2:A6,4),40)"]]}]}]}`); err != nil {
				t.Fatal(err)
			}
			_, err = editWorkbook(t, e, made.File, `{"sheets":[{"sheet":"Sheet1","delete_rows":["4"],"filter":{"range":"A1:A6","show":[{"column":"A","values":["k10","k20"]}]}},{"sheet":"Other","cells":[`+tc.cells+`]}]}`)
			if err == nil || !strings.Contains(err.Error(), `'Sheet1'!E1 from "k40" to "k50"`) {
				t.Errorf("%v", err)
			}
		})
	}
}
