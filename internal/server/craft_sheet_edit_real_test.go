//go:build real_gridcraft_engine

package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/sheetedit"
	"github.com/crewship-ai/crewship/internal/sheetproof"
)

func realSheetEditor(t *testing.T) *sheetEditor {
	t.Helper()
	path := os.Getenv("GRIDCRAFT_ENGINE_WASM")
	module, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("GRIDCRAFT_ENGINE_WASM: %v", err)
	}
	sum := sha256.Sum256(module)
	s := &sheetSessions{}
	t.Cleanup(s.Close)
	return s.sheetEditor(goapi.CraftNativeDocumentProfile{Application: "gridcraft", CLIPath: path, CLISHA256: hex.EncodeToString(sum[:])})
}

func editWorkbook(t *testing.T, e *sheetEditor, base []byte, request string) (sheetedit.Result, error) {
	t.Helper()
	r, err := sheetedit.Parse(json.RawMessage(request), goapi.CraftAgentFormulaRefusal)
	if err != nil {
		return sheetedit.Result{}, err
	}
	started := time.Now()
	out, err := r.Apply(t.Context(), e, base)
	t.Logf("%d commands, %v", len(out.Plan.Commands), time.Since(started).Round(time.Millisecond))
	return out, err
}

// One request on a new workbook, as a person's one sentence would give: two
// sheets, formulas, formats and a chart. Then a second one on what it made.
func TestRealEngineBuildsAWorkbookInOneCall(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	first, err := editWorkbook(t, e, blank, `{"sheets":[
	 {"sheet":"Sheet1","name":"Data","freeze":"A2","tab_color":"#00AA55","widths":[{"columns":"A:B","chars":16}],
	  "cells":[{"at":"A1","values":[["Měsíc","Tržby","Kód","Kdy"],["Leden",1200.5,"007","=DATE(2026,1,31)"],["Únor",900,"'x",null],["Březen",1500,"05.04.2026",true],["Celkem","=SUM(B2:B4)"]]}],
	  "formats":[{"range":"A1:D1","bold":true,"color":"#FFFFFF","fill":"#1F4E79","align":"center","border":"all"},{"range":"B2:B5","number":"#,##0.00 \"Kč\""},{"range":"D2","number":"d.m.yyyy"},{"range":"A5:B5","bold":true,"border":"top","border_style":"medium"}],
	  "charts":[{"type":"line","title":"Vývoj","data":"A1:B4","at":"F2"}]},
	 {"name":"Souhrn","position":1,"cells":[{"at":"A1","values":[["Přehled"],["Celkem","=Data!B5"],["Průměr","=AVERAGE(Data!B2:B4)"],["Nejlepší","=INDEX(Data!A2:A4,MATCH(MAX(Data!B2:B4),Data!B2:B4,0))"]]}],
	  "merge":["A1:B1"],"formats":[{"range":"A1:B1","bold":true,"size":14},{"range":"B2:B3","number":"#,##0"}],"widths":[{"columns":"A","chars":20}],
	  "charts":[{"type":"column","title":"Tržby podle měsíců","data":"Data!A1:B4","at":"D2"}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	said, _ := json.Marshal(first.Saved)
	t.Logf("%s", said)
	want := sheetedit.Saved{Checked: first.Saved.Checked,
		Sheets:  []sheetedit.SavedSheet{{Name: "Souhrn", Used: "A1:B4", Charts: []string{"Tržby podle měsíců"}}, {Name: "Data", Used: "A1:D5", Charts: []string{"Vývoj"}}},
		Written: first.Saved.Written,
		Results: map[string]string{"'Souhrn'!B2": "3600.5", "'Souhrn'!B3": first.Saved.Results["'Souhrn'!B3"], "'Souhrn'!B4": "Březen", "'Data'!B5": "3600.5", "'Data'!D2": "46053"}}
	if !reflect.DeepEqual(first.Saved, want) || !strings.HasPrefix(want.Results["'Souhrn'!B3"], "1200.16") {
		t.Fatalf("%+v", first.Saved)
	}

	// What a new workbook does not try: changes beside each other in one that
	// already holds sheets, formulas and charts.
	second, err := editWorkbook(t, e, first.File, `{"sheets":[
	 {"sheet":"Data","name":"Zdroj dat","freeze":"A1","cells":[{"at":"B3","values":[[1000]]},{"at":"C4","values":[[null]]}],"charts":[{"chart":1,"move_to":"Grafy","at":"B2","title":"Vývoj tržeb"}]},
	 {"sheet":"Souhrn","unmerge":["A1:B1"],"charts":[{"chart":1,"at":"D10"}]},
	 {"name":"Grafy","position":2},{"name":"Pomocný","hidden":true,"cells":[{"at":"A1","values":[["='Zdroj dat'!B3*2"]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	said, _ = json.Marshal(second.Saved)
	t.Logf("%s", said)
	if second.Saved.Results["'Pomocný'!A1"] != "2000" {
		t.Error("the new formula has no result")
	}
	book, err := sheetproof.Read(t.Context(), second.File)
	if err != nil {
		t.Fatal(err)
	}
	if book.Sheets[0].Shows(2, 2) != "3700.5" || book.Sheets[2].Shows(3, 4) != "" || !book.Sheets[3].Hidden || len(book.Sheets[1].Objects) != 1 || len(book.Sheets[2].Objects) != 0 {
		t.Errorf("%+v", second.Saved)
	}

	third, err := editWorkbook(t, e, second.File, `{"sheets":[{"sheet":"Pomocný","delete":true},{"sheet":"Grafy","charts":[{"chart":1,"delete":true}],"position":3},{"sheet":"Souhrn","formats":[{"range":"A1:B4","fill":"none","border":"outside","wrap":true}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(third.Saved.Sheets); n != 3 || third.Saved.Sheets[2].Name != "Grafy" || third.Saved.Sheets[2].Charts != nil || len(third.Saved.Sheets[0].Charts) != 1 {
		t.Errorf("%+v", third.Saved)
	}
}

// Each kind of change alone, on a workbook that holds others of its kind: a
// chart keeps its number, a cell its neighbours.
func TestRealEngineChangesOneThing(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	base, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","name":"A","cells":[{"at":"A1","values":[["M","T","U"],["a",1,2],["b",2,3],["c",3,"=B4*2"]]}],"charts":[{"type":"bar","title":"1","data":"A1:C4","at":"E2"},{"type":"pie","title":"2","data":"A1:B4","at":"E20"},{"type":"area","title":"3","data":"A1:B4","at":"E40"}]},
	 {"name":"B","cells":[{"at":"A1","values":[["=A!C4"]]}],"charts":[{"type":"doughnut","title":"4","data":"A!A1:B4","at":"B2"},{"type":"column","title":"5","data":"A!A1:B4","at":"B20"}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ request, charts string }{
		"title":          {`{"sheet":"B","charts":[{"chart":2,"title":"X"}]}`, "1 2 3|4 X"},
		"no title":       {`{"sheet":"B","charts":[{"chart":1,"title":""}]}`, "1 2 3| 5"},
		"move":           {`{"sheet":"A","charts":[{"chart":2,"at":"K3"}]}`, "1 3 2|4 5"},
		"move away":      {`{"sheet":"A","charts":[{"chart":1,"at":"K3","move_to":"B"}]}`, "2 3|4 5 1"},
		"delete two":     {`{"sheet":"A","charts":[{"chart":1,"delete":true},{"chart":3,"delete":true}]}`, "2|4 5"},
		"empty a cell":   {`{"sheet":"A","cells":[{"at":"B2","values":[[null]]}]}`, "1 2 3|4 5"},
		"a cell":         {`{"sheet":"A","cells":[{"at":"B4","values":[[7]]}]}`, "1 2 3|4 5"},
		"rename":         {`{"sheet":"A","name":"Nový list"}`, "1 2 3|4 5"},
		"hide":           {`{"sheet":"B","hidden":true}`, "1 2 3|4 5"},
		"font and size":  {`{"sheet":"A","formats":[{"range":"A1:B2","font":"Arial","size":9.5,"italic":true,"underline":true,"valign":"top","align":"right"}]}`, "1 2 3|4 5"},
		"borders":        {`{"sheet":"B","formats":[{"range":"A1:C3","border":"all","border_style":"double","border_color":"#FF0000"}]}`, "1 2 3|4 5"},
		"rows and tabs":  {`{"sheet":"A","freeze":"C3","tab_color":"#112233"}`, "1 2 3|4 5"},
		"ragged rows":    {`{"sheet":"A","cells":[{"at":"A6","values":[["Nadpis"],[],["x",1],["y",2],["řádek\nřádek"]]}]}`, "1 2 3|4 5"},
		"text and dates": {`{"sheet":"A","cells":[{"at":"A6","values":[["1,5","+420 777","_x0041_","  mezery ","'","=DATE(2026,2,1)","=TEXT(DATE(2026,2,1),\"yyyy\")"]]}]}`, "1 2 3|4 5"},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := editWorkbook(t, e, base.File, `{"sheets":[`+tc.request+`]}`)
			if err != nil {
				t.Fatal(err)
			}
			book, err := sheetproof.Read(t.Context(), out.File)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, s := range book.Sheets {
				var titles []string
				for _, o := range s.Objects {
					titles = append(titles, o.Title)
				}
				got = append(got, strings.Join(titles, " "))
			}
			if strings.Join(got, "|") != tc.charts {
				t.Errorf("charts %q", got)
			}
		})
	}
}

// What the engine refuses comes back with the parameter it came from.
func TestRealEngineRefusalNamesTheParameter(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	_, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[["a"]]},{"at":"B1","values":[["=SUM(1;2"]]}]}]}`)
	var p *sheetedit.Problem
	if !errors.As(err, &p) || !strings.HasPrefix(p.Param, "sheets[0].cells[1]") {
		t.Fatal(err)
	}
	_, err = editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"B1","values":[["=SUM(1,)*/2"]]}]}]}`)
	if !errors.As(err, &p) || p.Param != "sheets[0].cells[0]" || p.Why == "" {
		t.Fatal(err)
	}
	t.Log(p)
}
