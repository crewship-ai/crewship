//go:build real_gridcraft_engine

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/sheetedit"
	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// linesBook is a list with a total, and all that can name its cells: formulas
// here and on another sheet, a name, charts, a conditional format, data
// validations, a filter, merged cells, widths and formats.
func linesBook(t *testing.T, e *sheetEditor) []byte {
	t.Helper()
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	base, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","name":"Data","cells":[{"at":"A1","values":[
	 ["Položka","Kusy","Cena","Celkem"],["Nájem",1,100,"=B2*C2"],["Energie",2,50.5,"=B3*C3"],["Internet",1,30,"=B4*C4"],["Celkem","=SUM(B2:B4)","=SUM(C2:C4)","=SUM(D2:D4)"],[],["Podíl","=C2/C$5"],["Poznámka","dole"]]}],
	 "widths":[{"columns":"A","chars":20},{"columns":"C:D","chars":14}],"merge":["F7:G8"],"freeze":"A2",
	 "formats":[{"range":"A1:D1","bold":true,"fill":"#1F4E79"},{"range":"C2:D5","number":"#,##0.00 \"Kč\""},{"range":"A5:D5","bold":true,"border":"top"}],
	 "charts":[{"type":"column","title":"Ceny","data":"A1:C4","at":"F10"}]},
	 {"name":"Souhrn","cells":[{"at":"A1","values":[["=Data!C5"],["=AVERAGE(Data!C2:C4)"],["=Data!C4"]]}],"charts":[{"type":"line","title":"Vývoj","data":"Data!A1:B4","at":"C2"}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	made, err := e.Run(t.Context(), base.File, []sheetedit.Command{
		{ID: "formulas.defineName", Params: map[string]any{"name": "Ceny", "refersTo": "=Data!$C$2:$C$4"}},
		{ID: "sheet.activate", Params: map[string]any{"sheet": "Data"}},
		{ID: "data.validation", Params: map[string]any{"range": "Data!B2:B4", "type": "whole", "operator": "between", "formula1": "0", "formula2": "=$B$5"}},
		{ID: "range.setValues", Params: map[string]any{"range": "Souhrn!A4", "parse": false, "values": [][]any{{"=SUM(Ceny)"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return made
}

func TestRealEnginePutsRowsAndColumnsIn(t *testing.T) {
	e := realSheetEditor(t)
	base := linesBook(t, e)
	for name, tc := range map[string]struct {
		request, extended, deleted string
		shows                      map[string]string // sheet index and cell
	}{
		"above the total": {`{"sheet":"Data","insert_rows":[{"before":5}],"cells":[{"at":"A5","values":[["Telefon",2,20,"=B5*C5"]]}]}`, "B6 C6 D6", "",
			map[string]string{"0 1 4": "Internet", "0 1 5": "Telefon", "0 1 6": "Celkem", "0 3 6": "200.5", "0 4 6": "271", "1 1 1": "200.5", "1 1 3": "30", "1 1 4": "200.5", "0 1 9": "Poznámka"}},
		"three above the total": {`{"sheet":"Data","insert_rows":[{"before":5,"count":3}],"cells":[{"at":"A5","values":[["x",1,1,"=B5*C5"],["y",1,1,"=B6*C6"],["z",1,1,"=B7*C7"]]}]}`, "B8 C8 D8", "",
			map[string]string{"0 3 8": "183.5", "1 1 4": "183.5"}},
		"empty above the total": {`{"sheet":"Data","insert_rows":[{"before":5}]}`, "B6 C6 D6", "", map[string]string{"0 3 6": "180.5", "0 1 5": ""}},
		"inside":                {`{"sheet":"Data","insert_rows":[{"before":4}],"cells":[{"at":"A4","values":[["Voda",1,10,"=B4*C4"]]}]}`, "", "", map[string]string{"0 3 6": "190.5", "1 1 3": "30"}},
		"two places":            {`{"sheet":"Data","insert_rows":[{"before":5},{"before":3,"count":2}]}`, "B8 C8 D8", "", map[string]string{"0 3 8": "180.5", "0 1 6": "Internet"}},
		"a column":              {`{"sheet":"Data","insert_columns":[{"before":"C"}],"cells":[{"at":"C1","values":[["Jednotka"],["ks"]]}]}`, "", "", map[string]string{"0 4 5": "180.5", "0 3 2": "ks", "1 1 1": "180.5"}},
		"delete a row":          {`{"sheet":"Data","delete_rows":["3"]}`, "", "row 3 ", map[string]string{"0 3 4": "130", "1 1 4": "130", "0 1 3": "Internet"}},
		"delete and add":        {`{"sheet":"Data","delete_rows":["4"],"insert_rows":[{"before":5,"count":2}]}`, "", "", nil},
		"rows and columns":      {`{"sheet":"Data","name":"Nová","delete_rows":["6"],"insert_columns":[{"before":"A"}],"position":2,"charts":[{"chart":1,"title":"Jiný"}]}`, "", "row 6 (empty)", map[string]string{"1 4 5": "180.5", "1 2 1": "Položka"}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := editWorkbook(t, e, base, `{"sheets":[`+tc.request+`]}`)
			if tc.shows == nil {
				var problem *sheetedit.Problem
				if !errors.As(err, &problem) {
					t.Fatalf("%v", err)
				}
				t.Log(problem)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			said, _ := json.Marshal(got.Saved)
			t.Logf("%s", said)
			book, err := sheetproof.Read(t.Context(), got.File)
			if err != nil {
				t.Fatal(err)
			}
			for at, want := range tc.shows {
				var sheet, col, row int
				if _, err := fmt.Sscan(at, &sheet, &col, &row); err != nil {
					t.Fatal(err)
				}
				if shown := book.Sheets[sheet].Shows(col, row); shown != want {
					t.Errorf("%s shows %q, want %q", at, shown, want)
				}
			}
			all := strings.Join(got.Saved.Extended, "; ")
			for _, want := range strings.Fields(tc.extended) {
				if !strings.Contains(all, "'Data'!"+want) {
					t.Errorf("%s does not say %s grew", all, want)
				}
			}
			if tc.extended == "" && all != "" {
				t.Errorf("it says %s", all)
			}
			if tc.extended != "" && (!strings.Contains(all, `the name "Ceny"`) || !strings.Contains(all, `chart "Vývoj"`) || !strings.Contains(all, "data validation")) {
				t.Errorf("it says only %s", all)
			}
			if !strings.Contains(strings.Join(got.Saved.Deleted, "; "), tc.deleted) {
				t.Errorf("deleted: %v", got.Saved.Deleted)
			}
		})
	}
}

// hardBook holds what moves in other ways: a table, a filter, conditional
// formats, links, hidden and tall rows, a print area, an array formula.
func hardBook(t *testing.T, e *sheetEditor, more ...sheetedit.Command) []byte {
	t.Helper()
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	set := func(at string, values ...[]any) sheetedit.Command {
		return sheetedit.Command{ID: "range.setValues", Params: map[string]any{"range": at, "parse": true, "values": values}}
	}
	do := func(id string, params map[string]any) sheetedit.Command {
		return sheetedit.Command{ID: id, Params: params}
	}
	fill := func(kind string, more map[string]any) map[string]any {
		more["type"], more["style"] = kind, map[string]any{"fill": "#FF0000"}
		return more
	}
	commands := append([]sheetedit.Command{
		set("Sheet1!A1:D5", []any{"Položka", "Ks", "Cena", "Podíl"}, []any{"Nájem", 1, 100, "=C2/C$5"}, []any{"Energie", 2, 50, "=C3/C$5"}, []any{"Internet", 1, 30, "=C4/C$5"}, []any{"Celkem", "=SUM(B2:B4)", "=SUM(C2:C4)", "=B5*C5"}),
		set("Sheet1!H11:I14", []any{"X", "Y"}, []any{"a", 1}, []any{"b", 2}, []any{"c", 3}),
		set("Sheet1!A20:B23", []any{"Jméno", "Věk"}, []any{"A", 1}, []any{"B", 2}, []any{"C", 3}),
		set("Sheet1!A30:C30", []any{"=SUM(Ceny)", "=SUM(C:C)", "=ROW()"}),
		do("home.numberFormat", map[string]any{"range": "Sheet1!C2:C5", "code": `#,##0.00 "Kč"`}),
		do("home.rowHeight", map[string]any{"rows": "Sheet1!4:4", "points": 30}),
		do("home.columnWidth", map[string]any{"cols": "Sheet1!C:C", "chars": 22}),
		do("home.hideRows", map[string]any{"rows": "9:9"}),
		do("home.mergeCells", map[string]any{"range": "Sheet1!A7:C7"}),
		do("home.conditionalFormat", map[string]any{"range": "Sheet1!C2:C4", "rule": fill("cellIs", map[string]any{"operator": "greater", "value": 60})}),
		do("home.conditionalFormat", map[string]any{"range": "Sheet1!B2:B4", "rule": map[string]any{"type": "colorScale", "stops": []any{map[string]any{"type": "min", "color": "#FF0000"}, map[string]any{"type": "formula", "value": "=$B$5", "color": "#00FF00"}}}}),
		do("home.conditionalFormat", map[string]any{"range": "Sheet1!D2:D4", "rule": map[string]any{"type": "dataBar", "min": map[string]any{"type": "formula", "value": "=$B$2"}, "max": map[string]any{"type": "formula", "value": "=$B$5"}, "color": "#FF0000"}}),
		do("home.conditionalFormat", map[string]any{"range": "Sheet1!A2:D4", "rule": fill("expression", map[string]any{"formula": "=$C2>$C$5/2"})}),
		do("data.validation", map[string]any{"range": "Sheet1!B2:B4", "type": "whole", "operator": "between", "formula1": "0", "formula2": "=$B$5"}),
		do("formulas.defineName", map[string]any{"name": "Ceny", "refersTo": "=Sheet1!$C$2:$C$4"}),
		do("pageLayout.printArea", map[string]any{"range": "A1:D7"}),
		do("home.formatAsTable", map[string]any{"range": "Sheet1!H11:I14", "style": "TableStyleMedium2", "header": true}),
		do("insert.chart", map[string]any{"range": "Sheet1!A1:B4", "type": "column", "title": "TEST", "at": "K4"}),
		do("view.freezePanes", map[string]any{"sheet": "Sheet1", "cell": "B2"}),
		do("insert.link", map[string]any{"cell": "D9", "target": "https://example.com/", "text": "ven"}),
		do("insert.link", map[string]any{"cell": "D16", "target": "Sheet1!A1", "text": "nahoru"}),
		do("data.filter", map[string]any{"range": "A20:B23"}),
		do("cell.set", map[string]any{"cell": "E40", "input": "=SUM(B2:B4*C2:C4)", "array": true}),
		do("data.group", map[string]any{"rows": "26:27"}),
		do("home.insertSheet", map[string]any{"name": "Souhrn", "before": 1}),
		set("Souhrn!A1:C1", []any{"=Sheet1!C5", "=SUM(Sheet1!C2:C4)", "=SUM(Ceny)"}),
		do("home.conditionalFormat", map[string]any{"range": "Souhrn!A1", "rule": fill("expression", map[string]any{"formula": "=$C$1>100"})}),
		do("data.validation", map[string]any{"range": "Souhrn!B3", "type": "list", "formula1": "=Sheet1!$A$2:$A$4"}),
		do("insert.chart", map[string]any{"range": "Sheet1!A1:B4", "type": "bar", "title": "S", "at": "B5"}),
		do("sheet.activate", map[string]any{"sheet": "Sheet1"}),
	}, more...)
	made, err := e.Run(t.Context(), blank, commands)
	if err != nil {
		t.Fatal(err)
	}
	return made
}

func TestRealEngineMovesWhatABookHolds(t *testing.T) {
	e := realSheetEditor(t)
	base := hardBook(t, e)
	for name, tc := range map[string]struct{ request, refused string }{
		"above the total":       {`"insert_rows":[{"before":5,"count":2}]`, ""},
		"first item":            {`"insert_rows":[{"before":2}]`, ""},
		"over the chart":        {`"insert_rows":[{"before":8,"count":3}]`, ""},
		"into the table":        {`"insert_rows":[{"before":13}]`, ""},
		"a column in the list":  {`"insert_columns":[{"before":"C","count":2}]`, ""},
		"a column on the right": {`"insert_columns":[{"before":"L"}]`, ""},
		"delete an item":        {`"delete_rows":["3"]`, ""},
		"delete an empty run":   {`"delete_rows":["15"]`, ""},
		"under a chart's end":   {`"delete_rows":["15:18"]`, "a chart or picture ends there"},
		"delete the merged row": {`"delete_rows":["7"]`, ""},
		"delete a hidden row":   {`"delete_rows":["9"]`, ""},
		"delete in the table":   {`"delete_rows":["12:13"]`, ""},
		"delete a column":       {`"delete_columns":["E:F"]`, ""},
		"delete merged columns": {`"delete_columns":["B"]`, "reads cells that would be gone"},
		"delete the total":      {`"delete_rows":["5"]`, "reads cells that would be gone"},
		"delete the list":       {`"delete_rows":["2:4"]`, "reads cells that would be gone"},
		"table heading":         {`"delete_rows":["11"]`, "would lose its heading"},
		"table":                 {`"delete_rows":["11:14"]`, "would be gone"},
		"table column":          {`"delete_columns":["I"]`, "would get or lose a column"},
		"filter heading":        {`"delete_rows":["20"]`, "lose its heading"},
		"filtered row":          {`"delete_rows":["21"]`, ""},
		"above a link":          {`"insert_rows":[{"before":9}]`, ""},
		"frozen":                {`"insert_rows":[{"before":1}]`, "kept in view"},
		"inside a deleted run":  {`"insert_rows":[{"before":17}],"delete_rows":["16:18"]`, "this place is deleted"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := editWorkbook(t, e, base, `{"sheets":[{"sheet":"Sheet1",`+tc.request+`}]}`)
			if tc.refused != "" {
				var problem *sheetedit.Problem
				if !errors.As(err, &problem) || !strings.Contains(problem.Why, tc.refused) {
					t.Fatalf("%v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Log(got.Saved.Inserted, got.Saved.Extended, got.Saved.Deleted, got.Saved.Short)
		})
	}
}

// The total moves with its look and its results, and a column put in right
// before a total of the row is said not to be counted.
func TestRealEngineTotalsMove(t *testing.T) {
	e := realSheetEditor(t)
	base, err := editWorkbook(t, e, linesBook(t, e), `{"sheets":[{"sheet":"Data","cells":[{"at":"E1","values":[["Kusy a cena"],["=SUM(B2:C2)"],["=SUM(B3:C3)"],["=SUM(B4,C4)"]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	below, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Data","insert_rows":[{"before":5,"count":2}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	was, err := sheetproof.Read(t.Context(), base.File)
	if err != nil {
		t.Fatal(err)
	}
	now, err := sheetproof.Read(t.Context(), below.File)
	if err != nil {
		t.Fatal(err)
	}
	for col := 1; col <= 4; col++ {
		if a, b := was.Sheets[0].Shows(col, 5), now.Sheets[0].Shows(col, 7); a != b || a == "" || now.Sheets[0].Shows(col, 5) != "" {
			t.Errorf("column %d: %q is now %q", col, a, b)
		}
	}
	beside, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Data","insert_columns":[{"before":"E"}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(beside.Saved.Short) != 0 {
		t.Errorf("not counted, though the new column is not beside the range: %v", beside.Saved.Short)
	}
	moved, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Data","cells":[{"at":"D2","values":[["=SUM(B2:C2)"],["=SUM(B3:C3)"],["=SUM(B4,C4)"]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if beside, err = editWorkbook(t, e, moved.File, `{"sheets":[{"sheet":"Data","insert_columns":[{"before":"D"}]}]}`); err != nil {
		t.Fatal(err)
	}
	// E and F end right before the new column; E4 names C4 by itself.
	want := ""
	for _, cell := range []string{"E2", "F2", "E3", "F3", "E4"} {
		want += "'Data'!" + cell + ` does not include the new column D of sheet "Data" `
	}
	if got := strings.Join(beside.Saved.Short, " ") + " "; got != want || !strings.Contains(beside.Saved.Tell, "not_counted") {
		t.Errorf("%q, %s", got, beside.Saved.Tell)
	}
}

// New rows and columns take the size of the ones before them, not that these
// are hidden.
func TestRealEngineTotalsAndSizesOfNewLines(t *testing.T) {
	e := realSheetEditor(t)
	base := linesBook(t, e)
	do := func(id string, p map[string]any) sheetedit.Command { return sheetedit.Command{ID: id, Params: p} }
	for name, set := range map[string][]sheetedit.Command{
		"plain":       nil,
		"hidden":      {do("home.hideColumns", map[string]any{"cols": "D:D"}), do("home.hideRows", map[string]any{"rows": "3:3"})},
		"high":        {do("home.rowHeight", map[string]any{"sheet": "Data", "rows": "3:3", "points": 40})},
		"high hidden": {do("home.rowHeight", map[string]any{"sheet": "Data", "rows": "3:3", "points": 40}), do("home.hideRows", map[string]any{"rows": "3:3"})},
		"look":        {do("home.bold", map[string]any{"range": "Data!3:3"}), do("home.bold", map[string]any{"range": "Data!D:D"})},
		"fill":        {do("home.fillColor", map[string]any{"range": "Data!3:3", "color": "#FFC000"}), do("home.fillColor", map[string]any{"range": "Data!D:D", "color": "#00B050"})},
		"wrapped":     {do("home.wrapText", map[string]any{"range": "Data!A3"}), do("range.setValues", map[string]any{"range": "Data!A3", "parse": false, "values": [][]any{{"Energie za cely lonsky rok vcetne doplatku a zalohy"}}})},
	} {
		b, err := e.Run(t.Context(), base, append([]sheetedit.Command{do("sheet.activate", map[string]any{"sheet": "Data"})}, set...))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, in := range []string{`"insert_columns":[{"before":"E","count":2}]`, `"insert_columns":[{"before":"D"}]`, `"insert_rows":[{"before":4,"count":2}]`, `"insert_rows":[{"before":3}]`} {
			if _, err := editWorkbook(t, e, b, `{"sheets":[{"sheet":"Data",`+in+`}]}`); err != nil {
				t.Errorf("%s, %s: %v", name, in, err)
			}
		}
	}
}

// wrongEngine runs other commands than it was given.
type wrongEngine struct {
	*sheetEditor
	turn func(sheetedit.Command) (sheetedit.Command, bool)
	// right is how many runs go well first.
	right *int
}

func (w wrongEngine) Run(ctx context.Context, file []byte, commands []sheetedit.Command) ([]byte, error) {
	if *w.right > 0 {
		*w.right--
		return w.sheetEditor.Run(ctx, file, commands)
	}
	var out []sheetedit.Command
	for _, c := range commands {
		if c, ok := w.turn(c); ok {
			out = append(out, c)
		}
	}
	return w.sheetEditor.Run(ctx, file, out)
}

// The server works out itself where everything belongs, so an engine that does
// something close to what was asked for saves nothing.
func TestRealEngineLinesAreChecked(t *testing.T) {
	e := realSheetEditor(t)
	base := linesBook(t, e)
	other := func(id, key, value string) func(sheetedit.Command) (sheetedit.Command, bool) {
		return func(c sheetedit.Command) (sheetedit.Command, bool) {
			if c.ID == id {
				c.Params = map[string]any{key: value}
			}
			return c, true
		}
	}
	without := func(id string) func(sheetedit.Command) (sheetedit.Command, bool) {
		return func(c sheetedit.Command) (sheetedit.Command, bool) { return c, c.ID != id }
	}
	const above, item = `"insert_rows":[{"before":5}]`, `"delete_rows":["3"]`
	for name, c := range map[string]struct {
		request string
		turn    func(sheetedit.Command) (sheetedit.Command, bool)
	}{
		"nothing grew":            {above, other("home.insertRows", "rows", "5:5")},
		"put in elsewhere":        {above, other("home.insertRows", "rows", "3:3")},
		"one row too many":        {above, other("home.insertRows", "rows", "4:5")},
		"last item not put back":  {above, without("range.setValues")},
		"last item without looks": {above, without("edit.formatPainter")},
		"another row deleted":     {item, other("home.deleteRows", "rows", "6:6")},
		"nothing deleted":         {item, without("home.deleteRows")},
		"a column instead":        {`"insert_columns":[{"before":"C"}]`, other("home.insertColumns", "cols", "D:D")},
	} {
		t.Run(name, func(t *testing.T) {
			r, err := sheetedit.Parse(json.RawMessage(`{"sheets":[{"sheet":"Data",`+c.request+`}]}`), goapi.CraftAgentFormulaRefusal)
			if err != nil {
				t.Fatal(err)
			}
			// The comparison of results runs the lines first. An engine that is
			// wrong from the start may be stopped there, one that is wrong only
			// in the file to be saved must be stopped by the proof.
			for _, right := range []int{0, 1} {
				left := right
				_, err = r.Apply(t.Context(), wrongEngine{e, c.turn, &left}, base)
				var differs sheetproof.Differences
				if !errors.As(err, &differs) && (right == 1 || err == nil || !strings.Contains(err.Error(), "alone would change results")) {
					t.Fatalf("%d right: %v", right, err)
				}
				t.Log(right, err)
			}
		})
	}
}

// What can't be moved safely is refused by name before anything is changed.
func TestRealEngineLinesRefuseByName(t *testing.T) {
	e := realSheetEditor(t)
	for want, c := range map[string]sheetedit.Command{
		"a pivot table":                      {ID: "insert.pivotTable", Params: map[string]any{"source": "Sheet1!$A$20:$B$23", "destination": "Souhrn!H3", "rows": []any{"Jméno"}, "values": []any{"Věk"}}},
		"keeps the formula in 'Sheet1'!P2, ": {ID: "cell.set", Params: map[string]any{"cell": "P2", "input": "=SEQUENCE(3)"}},
		"has a note":                         {ID: "review.newNote", Params: map[string]any{"cell": "C5", "text": "x"}},
		"a page break":                       {ID: "pageLayout.breaks", Params: map[string]any{"insert": true, "cell": "C5"}},
		"builds an address from":             {ID: "cell.set", Params: map[string]any{"cell": "P2", "input": `=INDIRECT("C2")`}},
		"reads another sheet, or a":          {ID: "home.conditionalFormat", Params: map[string]any{"range": "Souhrn!A1", "rule": map[string]any{"type": "expression", "formula": "=Sheet1!$C$5>100", "style": map[string]any{"fill": "#0000FF"}}}},
	} {
		base := hardBook(t, e, c)
		_, err := editWorkbook(t, e, base, `{"sheets":[{"sheet":"Sheet1","insert_rows":[{"before":3}]}]}`)
		var problem *sheetedit.Problem
		if !errors.As(err, &problem) || problem.Param != "sheets[0].insert_rows[0]" || !strings.Contains(problem.Why, want) {
			t.Errorf("%s: %v", want, err)
		}
	}
}

// The engine keeps INDEX with a calculated place as a formula that can spill.
// The agent hears which part of the request to change, and the ways around work.
func TestRealEngineFormulasThatCanSpill(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	for formula, refused := range map[string]bool{
		"=INDEX(B1:B5,ROW(A3))": true, "=INDEX(B1:B5,A1+1)": true, "=IF(A1=1,B1:B5,0)": true,
		"=INDEX(B1:B5,A1)": true, "=INDEX(B1:B5,3)": false, "=IF(A1=1,B1,0)": false, "=INDEX(B1:B5,MATCH(3,A1:A5,0))": false, "=SUM(INDEX(B1:B5,ROW(A3)))": false,
	} {
		_, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"D1","values":[["`+formula+`"]]}]}]}`)
		var problem *sheetedit.Problem
		if refused != (err != nil) || refused && (!errors.As(err, &problem) || problem.Param != "sheets[0].cells" || !strings.Contains(problem.Why, "cell D1") || !strings.Contains(problem.Why, "MATCH alone")) {
			t.Errorf("%s: %v", formula, err)
		}
	}
}

// A rule that compares neighbours keeps its meaning or the change is refused.
func TestRealEngineRulesOverNeighbours(t *testing.T) {
	e := realSheetEditor(t)
	base := hardBook(t, e, sheetedit.Command{ID: "home.conditionalFormat", Params: map[string]any{"range": "Sheet1!E2:E8", "rule": map[string]any{"type": "expression", "formula": "=E2=E1", "style": map[string]any{"fill": "#FF0000"}}}})
	_, err := editWorkbook(t, e, base, `{"sheets":[{"sheet":"Sheet1","insert_rows":[{"before":2}]}]}`)
	var problem *sheetedit.Problem
	if !errors.As(err, &problem) || !strings.Contains(problem.Why, "the same distance apart") {
		t.Errorf("%v", err)
	}
	if _, err := editWorkbook(t, e, base, `{"sheets":[{"sheet":"Sheet1","insert_rows":[{"before":4}]}]}`); err != nil {
		t.Error(err)
	}
}

// A name such as Sheet1!A$1 means "row 1 of my column". The engine moves it
// with a new column, and then every formula with it reads the next one.
func TestRealEngineNamesThatCountFromTheirCell(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	base, err := e.Run(t.Context(), blank, []sheetedit.Command{
		{ID: "range.setValues", Params: map[string]any{"range": "Sheet1!A1:C1", "parse": false, "values": [][]any{{10, 20, 30}}}},
		{ID: "formulas.defineName", Params: map[string]any{"name": "Sazba", "refersTo": "=Sheet1!A$1"}},
		{ID: "range.setValues", Params: map[string]any{"range": "Sheet1!A2:C2", "parse": false, "values": [][]any{{"=Sazba*1", "=Sazba*1", "=Sazba*1"}}}},
		{ID: "home.insertSheet", Params: map[string]any{"name": "Jiný"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	shows := func(file []byte) string {
		o, err := sheetproof.Read(t.Context(), file)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(o.Sheets[0].Shows(1, 2), " ", o.Sheets[0].Shows(2, 2), " ", o.Sheets[0].Shows(3, 2))
	}
	if got := shows(base); got != "10 20 30" {
		t.Fatalf("before: %s", got)
	}
	for request, refused := range map[string]bool{
		`{"sheet":"Sheet1","insert_columns":[{"before":"A"}]}`: true, `{"sheet":"Sheet1","insert_columns":[{"before":"C"}]}`: true,
		`{"sheet":"Sheet1","delete_columns":["A"]}`: true, `{"sheet":"Jiný","insert_columns":[{"before":"A"}]}`: true,
		`{"sheet":"Sheet1","insert_rows":[{"before":2}]}`: false, `{"sheet":"Sheet1","name":"Data"}`: false, `{"sheet":"Jiný","delete":true}`: false,
	} {
		got, err := editWorkbook(t, e, base, `{"sheets":[`+request+`]}`)
		var problem *sheetedit.Problem
		if refused {
			if !errors.As(err, &problem) || !strings.Contains(problem.Why, `the name "Sazba"`) {
				t.Errorf("%s: %v", request, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", request, err)
			continue
		}
		if !strings.Contains(request, "insert_rows") {
			if now := shows(got.File); now != "10 20 30" {
				t.Errorf("%s: %s", request, now)
			}
		}
	}
}
