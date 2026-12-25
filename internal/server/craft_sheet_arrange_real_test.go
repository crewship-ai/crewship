//go:build real_gridcraft_engine

package server

import (
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/sheetedit"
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
	sheet := zipParts(t, sorted.File, "xl/worksheets/sheet1")
	if a, b, c := strings.Index(sheet, "Petr"), strings.Index(sheet, "Adam"), strings.Index(sheet, "Eva"); a < 0 || a > b || b > c || !strings.Contains(sheet, "C2*2") {
		t.Errorf("not sorted: %s", sheet)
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
