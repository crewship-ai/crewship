//go:build real_gridcraft_engine

package server

import (
	"errors"
	"strings"
	"testing"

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
