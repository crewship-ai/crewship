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

// The engine adds up 1,5 and 2 and "100 Kč" to 2 and reports nothing.
func TestRealEngineTextsATotalWouldLeaveOut(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	for name, request := range map[string]string{
		"in one call":  `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[["1,5"],[2],["100 Kč"],["=SUM(A1:A3)"]]}]}]}`,
		"by reference": `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[["1,5"],["=A1*2"]]}]}]}`,
		"other sheet":  `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[[3],["12,5 %"]]}]},{"name":"Souhrn","cells":[{"at":"A1","values":[["=MAX(Sheet1!A1:A2)"]]}]}]}`,
	} {
		_, err := editWorkbook(t, e, blank, request)
		var problem *sheetedit.Problem
		if !errors.As(err, &problem) || problem.Param != "cells" || !strings.Contains(problem.Why, "as text") {
			t.Errorf("%s: %v", name, err)
		}
	}
	right, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[[1.5],[2],[100],["=SUM(A1:A3)"]]},{"at":"C1","values":[["1,5"],["007"],["1.2"]]}],"formats":[{"range":"A1:A4","number":"#,##0.00 \"Kč\""}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	book, err := sheetproof.Read(t.Context(), right.File)
	if err != nil {
		t.Fatal(err)
	}
	if got := book.Sheets[0].Shows(1, 4); got != "103.5" {
		t.Errorf("the total is %s", got)
	}
	if len(right.Saved.Texts) != 1 || !strings.Contains(right.Saved.Texts[0], "!C1 ") {
		t.Errorf("told %q", right.Saved.Texts)
	}
	// A total that is there already, and one that reads by a name.
	if _, err := editWorkbook(t, e, right.File, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A2","values":[["2,5"]]}]}]}`); err == nil || !strings.Contains(err.Error(), "send 2.5 without quotes") {
		t.Errorf("into a total: %v", err)
	}
	named, err := e.Run(t.Context(), right.File, []sheetedit.Command{
		{ID: "formulas.defineName", Params: map[string]any{"name": "Ceny", "refersTo": "=Sheet1!$C$1:$C$9"}},
		{ID: "range.setValues", Params: map[string]any{"range": "Sheet1!E1", "parse": false, "values": [][]any{{"=SUM(Ceny)"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := editWorkbook(t, e, named, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"C4","values":[["99.90 Kč"]]}]}]}`); err == nil || !strings.Contains(err.Error(), "=SUM(Ceny)") {
		t.Errorf("by a name: %v", err)
	}
}
