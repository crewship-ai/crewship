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
		all, unchecked, err := sheetproof.Drift(t.Context(), calculated(base), calculated(made), map[string][]sheetproof.Moved{"Sheet1": {{Lines: c.lines}}})
		t.Logf("%s: found %v, %d unchecked, the engine took %v and with both calculations %v", c.name, all, unchecked, ran.Round(time.Millisecond), time.Since(started).Round(time.Millisecond))
		if err != nil || c.found == "" && len(all) > 0 || c.found != "" && (len(all) == 0 || all[0].At.String() != c.found) {
			t.Errorf("%s: %v %v, want %q", c.name, all, err, c.found)
		}
		// Do the results the engine saves beside the change say the same?
		if beside, _, err := sheetproof.Drift(t.Context(), base, made, map[string][]sheetproof.Moved{"Sheet1": {{Lines: c.lines}}}); err != nil || len(beside) != len(all) {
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
	if all := strings.Join(got.Saved.Changed, "; "); !strings.Contains(all, "'Sheet1'!F5 from 4 to 5") || !strings.HasPrefix(got.Saved.Unchecked, "2 formulas") {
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

// The first calculation and the first run are the comparison of results.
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
