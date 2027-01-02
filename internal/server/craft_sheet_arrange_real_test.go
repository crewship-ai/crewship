//go:build real_gridcraft_engine

package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/sheetedit"
	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// A list is sorted and filtered; every row stays whole, and what programs do
// not agree on is refused.
func TestRealEngineSortsAndFilters(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	base, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[["Jméno","Město","Částka","Dvojnásobek"],["Adam","Brno",3,"=C2*2"],["Eva","Praha",1,"=C3*2"],["Jan","Brno",2,"=C4*2"],["Petr",null,5,"=C5*2"]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	sorted, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Sheet1","sort":{"range":"A1:D5","header":true,"by":[{"column":"C","order":"desc"}]}}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := columnShown(t, sorted.File, 0, 1); got != "Jméno Petr Adam Jan Eva" {
		t.Errorf("not sorted: %s", got)
	}
	if got := columnShown(t, sorted.File, 0, 4); got != "Dvojnásobek 10 6 4 2" {
		t.Errorf("the formulas did not follow: %s", got)
	}
	filtered, err := editWorkbook(t, e, sorted.File, `{"sheets":[{"sheet":"Sheet1","filter":{"range":"A1:D5","show":[{"column":"B","values":["Brno"]}]}}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if sheet := zipParts(t, filtered.File, "xl/worksheets/sheet1"); strings.Count(sheet, `hidden="1"`) != 2 || !strings.Contains(sheet, "<autoFilter") {
		t.Errorf("not filtered: %s", sheet)
	}
	off, err := editWorkbook(t, e, filtered.File, `{"sheets":[{"sheet":"Sheet1","filter":{"delete":true}}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if sheet := zipParts(t, off.File, "xl/worksheets/sheet1"); strings.Contains(sheet, `hidden="1"`) || strings.Contains(sheet, "<autoFilter") {
		t.Errorf("the filter is still there: %s", sheet)
	}
	if _, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[["Jméno","Město"],["Adam","Brno"],["Eva","Praha"],["Jan",null]]}],"filter":{"range":"A1:B4","show":[{"column":"B","values":["Brno",null]}]}}]}`); err != nil {
		t.Errorf("a new list and its filter: %v", err)
	}
	czech, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[["Jméno"],["Dvořák"],["Čáp"],["Hora"],["Chata"]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	var problem *sheetedit.Problem
	if _, err := editWorkbook(t, e, czech.File, `{"sheets":[{"sheet":"Sheet1","sort":{"range":"A1:A5","header":true,"by":[{"column":"A"}]}}]}`); !errors.As(err, &problem) || !strings.Contains(problem.Why, "programs disagree which comes first") {
		t.Errorf("names with accents: %v", err)
	}
}

// A budget as people keep it: a total under the list, a summary on another sheet
// and a chart. It sorts, and it is filtered with the chart over its rows.
func TestRealEngineSortsAListWithATotal(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	base, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","name":"Rozpočet","cells":[{"at":"A1","values":[["Položka","Částka","Podíl"],["Jídlo",30,"=B2/B$6"],["Bydlení",50,"=B3/B$6"],["Doprava",5,"=B4/B$6"],["Léky",15,"=B5/B$6"],["Celkem","=SUM(B2:B5)","=SUM(C2:C5)"]]}],"charts":[{"type":"column","title":"Útrata","data":"A1:B5","at":"E2"}]},
		{"name":"Souhrn","cells":[{"at":"A1","values":[["Nejvíc","=INDEX(Rozpočet!A2:A5,MATCH(MAX(Rozpočet!B2:B5),Rozpočet!B2:B5,0))"],["Jídlo","=VLOOKUP(\"Jídlo\",Rozpočet!A2:B5,2,FALSE)"],["Nad 10","=COUNTIF(Rozpočet!B2:B5,\">10\")"]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	const sort = `{"sheets":[{"sheet":"Rozpočet","sort":{"range":"A1:C5","header":true,"by":[{"column":"B","order":"desc"}]}}]}`
	sorted, err := editWorkbook(t, e, base.File, sort)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		sheet, column int
		want          string
	}{{0, 1, "Položka Bydlení Jídlo Léky Doprava Celkem"}, {0, 2, "Částka 50 30 15 5 100"}, {0, 3, "Podíl 0.5 0.3 0.15 0.05 1"}, {1, 2, "Bydlení 30 3"}} {
		if got := columnShown(t, sorted.File, c.sheet, c.column); got != c.want {
			t.Errorf("sorted: %q, want %q", got, c.want)
		}
	}
	filtered, err := editWorkbook(t, e, sorted.File, `{"sheets":[{"sheet":"Rozpočet","filter":{"range":"A1:C5","show":[{"column":"A","values":["Jídlo"]}]}}]}`)
	if err != nil {
		t.Fatal("a filter beside a chart:", err)
	}
	if sheet := zipParts(t, filtered.File, "xl/worksheets/sheet1"); strings.Count(sheet, `hidden="1"`) != 3 {
		t.Errorf("not filtered: %s", sheet)
	}
	if _, err := editWorkbook(t, e, filtered.File, `{"sheets":[{"sheet":"Rozpočet","filter":{"delete":true}}]}`); err != nil {
		t.Error("the filter taken off again:", err)
	}
	// Shares added up in another order differ in the last digit of their total.
	shares, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[["Položka","Částka","Podíl"],["Bydlení",18500,"=B2/B$9"],["Jídlo",9870,"=B3/B$9"],["Doprava",2940,"=B4/B$9"],["Pojištění",2500,"=B5/B$9"],["Léky",1130,"=B6/B$9"],["Zábava",4150,"=B7/B$9"],["Spoření",6000,"=B8/B$9"],["Celkem","=SUM(B2:B8)","=SUM(C2:C8)"]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if shares, err = editWorkbook(t, e, shares.File, `{"sheets":[{"sheet":"Sheet1","sort":{"range":"A1:C8","header":true,"by":[{"column":"B","order":"desc"}]}}]}`); err != nil {
		t.Error("a total of shares:", err)
	} else if got := columnShown(t, shares.File, 0, 1); got != "Položka Bydlení Jídlo Spoření Zábava Doprava Pojištění Léky Celkem" {
		t.Errorf("sorted: %s", got)
	}
	// Two rows are the largest: the lookup would name another one after the sort.
	tie, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Rozpočet","cells":[{"at":"B2","values":[[50]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := editWorkbook(t, e, tie.File, `{"sheets":[{"sheet":"Rozpočet","sort":{"range":"A1:C5","header":true,"by":[{"column":"A"}]}}]}`); err == nil || !strings.Contains(err.Error(), "sorting would change results elsewhere: 'Souhrn'!B1") {
		t.Errorf("a lookup that finds another row: %v", err)
	}
	// A total of some of the rows would add up others.
	part, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Souhrn","cells":[{"at":"B4","values":[["=SUM(Rozpočet!B2:B3)"]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := editWorkbook(t, e, part.File, sort); err == nil {
		t.Error("a total of two of the rows was sorted")
	}
}

// Two rows with one name: after the sort a lookup finds the other one. That is seen
// however close the two numbers are, and however large.
func TestRealEngineSortsBesideALookup(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	for _, c := range []struct{ first, second string }{
		{"1000000000000", "1000000000001"}, {"0.3", `"=0.1+0.2"`}, {"100", "100.01"}, {"1000000000", "1000000000.01"},
	} {
		for _, formula := range []string{`=VLOOKUP(\"x\",Data!A2:B3,2,FALSE)`, `=VLOOKUP(\"x\",Data!A2:B3,2,FALSE)*2`} {
			base, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","name":"Data","cells":[{"at":"A1","values":[["Kód","Kč"],["x",`+c.first+`],["x",`+c.second+`]]}]},{"name":"Jinde","cells":[{"at":"A1","values":[["`+formula+`","=A1+1"]]}]}]}`)
			if err != nil {
				t.Fatal(err)
			}
			_, err = editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Data","sort":{"range":"A1:B3","header":true,"by":[{"column":"B","order":"desc"}]}}]}`)
			if err == nil || !strings.Contains(err.Error(), "sorting would change results elsewhere: 'Jinde'!A1") {
				t.Errorf("%s of %s and %s: %v", formula, c.first, c.second, err)
			}
		}
	}
}

// Amounts with fractions: 0.1 + 0.2 + 0.3 is 0.6000000000000001 and 0.3 + 0.2 + 0.1
// is 0.6. The total changes with the sort, and with it the shares in the sorted
// rows and what reads the total elsewhere.
func TestRealEngineSortsAmountsWithFractions(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	base, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","name":"Data","cells":[{"at":"A1","values":[["Kód","Kč","Podíl"],["a",0.1,"=B2/B$5"],["b",0.2,"=B3/B$5"],["c",0.3,"=B4/B$5"],["Celkem","=SUM(B2:B4)","=SUM(C2:C4)"]]}]},{"name":"Souhrn","cells":[{"at":"A1","values":[["=Data!B5*1.21","=SUMIF(Data!A2:A4,\"<>x\",Data!B2:B4)","=AVERAGE(Data!B2:B4)"]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	const sort = `{"sheets":[{"sheet":"Data","sort":{"range":"A1:C4","header":true,"by":[{"column":"B","order":"desc"}]}}]}`
	sorted, err := editWorkbook(t, e, base.File, sort)
	if err != nil {
		t.Fatal(err)
	}
	if got := columnShown(t, sorted.File, 0, 1); got != "Kód c b a Celkem" {
		t.Errorf("sorted: %s", got)
	}
	before, after := zipParts(t, base.File, "xl/worksheets/sheet1"), zipParts(t, sorted.File, "xl/worksheets/sheet1")
	if !strings.Contains(before, "<v>0.6000000000000001</v>") || !strings.Contains(after, "<f>SUM(B2:B4)</f><v>0.6</v>") {
		t.Errorf("the total does not round differently, so this shows nothing: %s\n%s", before, after)
	}
	last := func(file []byte) string {
		return columnShown(t, file, 1, 1)[strings.LastIndex(columnShown(t, file, 1, 1), " ")+1:]
	}
	// What turns the last digit into another answer is refused.
	for _, formula := range []string{"=IF(Data!B5=0.6,1,2)", "=IF(Data!B5>0.6,1,2)", "=(Data!B5-0.6)*1000000"} {
		flips, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Souhrn","cells":[{"at":"A2","values":[["`+formula+`"]]}]}]}`)
		if err != nil {
			t.Fatal(err)
		}
		done, err := editWorkbook(t, e, flips.File, sort)
		if err == nil {
			if was, now := last(flips.File), last(done.File); was != now {
				t.Errorf("%s: saved, from %s to %s", formula, was, now)
			}
			t.Logf("%s keeps its result", formula)
		} else if !strings.Contains(err.Error(), "'Souhrn'!A2") {
			t.Errorf("%s: %v", formula, err)
		}
	}
}

// columnShown is what a column of a sheet shows, from its first row down.
func columnShown(t *testing.T, file []byte, sheet, column int) string {
	t.Helper()
	book, err := sheetproof.Read(t.Context(), file)
	if err != nil {
		t.Fatal(err)
	}
	s := book.Sheets[sheet]
	var out []string
	for row := 1; row <= s.Used.Row2; row++ {
		out = append(out, s.Shows(column, row))
	}
	return strings.Join(out, " ")
}

// Break the last command after the temporary ranks and the sort have run.
type failedRankClear struct {
	*sheetEditor
	omit    bool
	success *bool
}

func (e failedRankClear) Run(ctx context.Context, file []byte, commands []sheetedit.Command) ([]byte, error) {
	for i, c := range commands {
		if c.ID == "data.sort" && i+1 < len(commands) {
			commands = slices.Clone(commands)
			if e.omit {
				file, err := e.sheetEditor.Run(ctx, file, slices.Delete(commands, i+1, i+2))
				*e.success = err == nil
				return file, err
			}
			commands[i+1] = sheetedit.Command{ID: "range.setValues", Params: map[string]any{"range": "invalid!"}}
			return e.sheetEditor.Run(ctx, file, commands)
		}
	}
	return e.sheetEditor.Run(ctx, file, commands)
}

func TestRealEngineSortLanguage(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	base, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[["Name","Count","Double"],["Chalín",10,"=B2*2"],["Čelka",2,"=B3*2"],["Ivín",4,"=B4*2"],["Culka",5,"=B5*2"],["Hánek",6,"=B6*2"],[null,8,"=B7*2"],["čELKA",1,"=B8*2"]]}],"formats":[{"range":"A2","bold":true}],"conditional_formats":[{"range":"B2:B8","when":"greater","value":3,"bold":true}],"validations":[{"range":"A2:A8","allow":"list","items":["Chalín","Čelka","Ivín","Culka","Hánek","čELKA"]}]},{"name":"Summary","cells":[{"at":"A1","values":[["=COUNTA(Sheet1!A2:A8)","=SUM(Sheet1!D:D)","=COUNTA(Sheet1!D:D)"]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	const req = `{"sheets":[{"sheet":"Sheet1","sort":{"range":"A1:C8","header":true,"language":"cs","by":[{"column":"A"}]}}]}`
	original := slices.Clone(base.File)
	parsed, err := sheetedit.Parse([]byte(req), goapi.CraftAgentFormulaRefusal)
	if err != nil {
		t.Fatal(err)
	}
	failed, err := parsed.Apply(t.Context(), failedRankClear{sheetEditor: e}, base.File)
	if err == nil || len(failed.File) != 0 || !slices.Equal(base.File, original) {
		t.Fatalf("partial edit escaped: %v", err)
	}
	t.Run("uncleared ranks", func(t *testing.T) {
		var success bool
		failed, err := parsed.Apply(t.Context(), failedRankClear{e, true, &success}, base.File)
		if !success || err == nil || len(failed.File) != 0 || !slices.Equal(base.File, original) {
			t.Fatalf("engine success %t, edit error %v", success, err)
		}
	})
	out, err := editWorkbook(t, e, base.File, req)
	if err != nil {
		t.Fatal(err)
	}
	if out.Saved.SortLanguages["Sheet1"] != "cs" || !strings.Contains(out.Saved.Tell, "language") {
		t.Fatalf("missing language: %+v", out.Saved)
	}
	reopened, err := e.Run(t.Context(), out.File, []sheetedit.Command{{ID: "sheet.activate", Params: map[string]any{"sheet": "Sheet1"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Run("whole column totals", func(t *testing.T) {
		for _, file := range [][]byte{base.File, out.File, reopened} {
			for _, col := range []int{2, 3} {
				if got := columnShown(t, file, 1, col); got != "0" {
					t.Fatalf("summary column %d: %q", col, got)
				}
			}
		}
	})
	t.Run("used range", func(t *testing.T) {
		for _, file := range [][]byte{base.File, out.File, reopened} {
			book, err := sheetproof.Read(t.Context(), file)
			if err != nil {
				t.Fatal(err)
			}
			if got := book.Sheets[0].Used.String(); got != "A1:C8" {
				t.Fatalf("used range %s", got)
			}
		}
	})
	for _, file := range [][]byte{out.File, reopened} {
		if got := columnShown(t, file, 0, 1); got != "Name Culka Čelka čELKA Hánek Chalín Ivín " {
			t.Fatalf("names %q", got)
		}
		if got := columnShown(t, file, 0, 2); got != "Count 5 2 1 6 10 4 8" {
			t.Fatalf("counts %q", got)
		}
		if got := columnShown(t, file, 0, 4); strings.TrimSpace(got) != "" {
			t.Fatal("temporary ranks remained")
		}
	}
	if got := columnShown(t, out.File, 0, 3); got != "Double 10 4 2 12 20 8 16" {
		t.Fatalf("formulas %q", got)
	}
	if got := columnShown(t, out.File, 1, 1); got != "6" {
		t.Fatalf("summary %q", got)
	}
	if _, err := editWorkbook(t, e, base.File, strings.Replace(req, `"column":"A"`, `"column":"C"`, 1)); err == nil || !strings.Contains(err.Error(), "formula") {
		t.Fatalf("formula key: %v", err)
	}
}
