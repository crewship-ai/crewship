//go:build real_gridcraft_engine

package server

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	if n := len(third.Saved.Sheets); n != 3 || third.Saved.Sheets[2].Name != "Grafy" || third.Saved.Sheets[2].Charts != nil || strings.Join(third.Saved.Deleted, "; ") != `chart "Vývoj tržeb" on sheet "Grafy"; sheet "Pomocný"` || len(third.Saved.Sheets[0].Charts) != 1 {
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
		"text and dates": {`{"sheet":"A","cells":[{"at":"A6","values":[["1,5","+420 777","_x0041_","  mezery ","'","=DATE(2026,2,1)","=TEXT(DATE(2026,2,1),\"yyyy\")","=EDATE(DATE(2026,2,1),1)"]]}]}`, "1 2 3|4 5"},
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

// Labels that are numbers or dates would be drawn as values: the request comes
// back with what to write instead.
func TestRealEngineChartNeedsLabelsInText(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	for year, ok := range map[string]bool{`2025`: false, `"2025"`: true, `"=DATE(2025,1,1)"`: false} {
		_, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[["Rok","Tržby"],[`+year+`,10],[`+year+`,20]]}],"charts":[{"type":"column","title":"T","data":"A1:B3","at":"D2"}]}]}`)
		if (err == nil) != ok || err != nil && (!strings.Contains(err.Error(), "as text") || !errors.As(err, new(*sheetedit.Problem))) {
			t.Errorf("%s: %v", year, err)
		}
	}
}

// staleEngine changes one text of the sheet the engine wrote, as an engine
// that left an old result would.
type staleEngine struct {
	*sheetEditor
	from, to string
}

func (s staleEngine) Run(ctx context.Context, file []byte, commands []sheetedit.Command) ([]byte, error) {
	made, err := s.sheetEditor.Run(ctx, file, commands)
	if err != nil {
		return nil, err
	}
	in, err := zip.NewReader(bytes.NewReader(made), int64(len(made)))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	z := zip.NewWriter(&out)
	for _, f := range in.File {
		r, err := f.Open()
		if err != nil {
			return nil, err
		}
		raw, err := io.ReadAll(r)
		if err != nil {
			return nil, err
		}
		w, err := z.Create(f.Name)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(bytes.ReplaceAll(raw, []byte(s.from), []byte(s.to))); err != nil {
			return nil, err
		}
	}
	err = z.Close()
	return out.Bytes(), err
}

// A result left over from before, or damaged, does not reach the saved file.
func TestRealEngineOldResultsAreCalculatedAgain(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	r, err := sheetedit.Parse(json.RawMessage(`{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[[2,"=A1+1"]]}]}]}`), goapi.CraftAgentFormulaRefusal)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Apply(t.Context(), staleEngine{e, `<v>3</v>`, `<v>999</v>`}, blank); !errors.Is(err, sheetedit.ErrResults) {
		t.Errorf("a result nobody calculated: %v", err)
	}
	if out, err := r.Apply(t.Context(), e, blank); err != nil || out.Saved.Results["'Sheet1'!B1"] != "3" {
		t.Errorf("%+v, %v", out.Saved, err)
	}
}

// Every size of a first request, on the workbook a new document starts with.
func TestRealEngineFirstRequests(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	values := `"cells":[{"at":"A1","values":[["Položka","Cena","Kusů"],["Káva",120,2],["Čaj",80.5,1]]}]`
	formulas := `"cells":[{"at":"A1","values":[["Položka","Cena","Kusů","Celkem"],["Káva",120,2,"=B2*C2"],["Čaj",80.5,1,"=B3*C3"],["Součet",null,null,"=SUM(D2:D3)"]]}]`
	formats := `"freeze":"A2","widths":[{"columns":"A:C","chars":18}],"formats":[{"range":"A1:C1","bold":true,"fill":"#1F4E79","color":"#FFFFFF"},{"range":"B2:B3","number":"#,##0.00 \"Kč\""}]`
	chart := `"charts":[{"type":"column","title":"Ceny","data":"A1:B3","at":"F2"}]`
	for name, content := range map[string]string{
		"values": values, "formulas": formulas, "formats": values + "," + formats, "chart": values + "," + chart, "everything": formulas + "," + formats + "," + chart,
	} {
		for n := 1; n <= 3; n++ {
			t.Run(fmt.Sprintf("%s on %d", name, n), func(t *testing.T) {
				entries := []string{`{"sheet":"Sheet1","name":"Ceník",` + content + `}`}
				if n == 1 {
					entries[0] = `{"sheet":"Sheet1",` + content + `}`
				}
				for i := 2; i <= n; i++ {
					entries = append(entries, fmt.Sprintf(`{"name":"List %d",%s}`, i, content))
				}
				out, err := editWorkbook(t, e, blank, `{"sheets":[`+strings.Join(entries, ",")+`]}`)
				if err != nil {
					t.Fatal(err)
				}
				for _, s := range out.Saved.Sheets {
					if (len(s.Charts) == 1) != strings.Contains(content, `"charts"`) {
						t.Errorf("%+v", s)
					}
				}
				if len(out.Saved.Sheets) != n {
					t.Errorf("%+v", out.Saved)
				}
			})
		}
	}
}

// chartParts are the charts of a workbook as they are written.
func chartParts(t *testing.T, file []byte) string {
	t.Helper()
	in, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for _, f := range in.File {
		if !strings.HasPrefix(f.Name, "xl/charts/chart") {
			continue
		}
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		out.Write(raw)
	}
	return out.String()
}

// A budget as an agent makes it, and then a new month: the chart shows it,
// the notes go, all in one call.
func TestRealEngineChangesTheDataOfAChart(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	first, err := editWorkbook(t, e, blank, `{"sheets":[
	 {"sheet":"Sheet1","name":"Rozpočet","freeze":"A2","cells":[{"at":"A1","values":[["Měsíc","Příjmy","Výdaje","Zůstatek"],["Leden",50000,32000,"=B2-C2"],["Únor",51000,30500,"=B3-C3"],["Březen",49000,33000,"=B4-C4"]]}],
	  "formats":[{"range":"A1:D1","bold":true},{"range":"B2:D4","number":"#,##0 \"Kč\""}],"charts":[{"type":"column","title":"Příjmy a výdaje","data":"A1:C4","at":"F2"}]},
	 {"name":"Souhrn","cells":[{"at":"A1","values":[["Celkem","=SUM(Rozpočet!D2:D4)"]]}],"charts":[{"type":"line","title":"Zůstatek","data":"Rozpočet!A1:B4","at":"D2"}]},
	 {"name":"Poznámky","cells":[{"at":"A1","values":[["Doplnit duben"]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	second, err := editWorkbook(t, e, first.File, `{"sheets":[
	 {"sheet":"Rozpočet","cells":[{"at":"A5","values":[["Duben",52000,31000,"=B5-C5"]]}],"formats":[{"range":"B5:D5","number":"#,##0 \"Kč\""}],"charts":[{"chart":1,"data":"A1:C5"}]},
	 {"sheet":"Souhrn","cells":[{"at":"B1","values":[["=SUM(Rozpočet!D2:D5)"]]}],"charts":[{"chart":1,"data":"Rozpočet!A1:B5","title":"Příjmy","at":"D4"}]},
	 {"sheet":"Poznámky","delete":true}]}`)
	if err != nil {
		t.Fatal(err)
	}
	said, _ := json.Marshal(second.Saved)
	t.Logf("%s", said)
	if !reflect.DeepEqual(second.Saved.Deleted, []string{`sheet "Poznámky"`}) || second.Saved.Tell == "" || second.Saved.Results["'Souhrn'!B1"] != "75500" {
		t.Errorf("%+v", second.Saved)
	}
	charts := chartParts(t, second.File)
	if strings.Count(charts, "Duben") != 3 || strings.Count(charts, "<c:v>52000</c:v>") != 2 || !strings.Contains(charts, "$A$5") {
		t.Errorf("the charts do not show the new month: %s", charts)
	}
	// Only a source cell: the points follow it.
	third, err := editWorkbook(t, e, second.File, `{"sheets":[{"sheet":"Rozpočet","cells":[{"at":"B5","values":[[60000]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if charts = chartParts(t, third.File); strings.Contains(charts, "52000") || strings.Count(charts, "<c:v>60000</c:v>") != 2 {
		t.Errorf("the charts show the old value: %s", charts)
	}
	// Fewer series, and data on another sheet.
	for _, request := range []string{`{"sheets":[{"sheet":"Rozpočet","charts":[{"chart":1,"data":"A1:B5"}]}]}`, `{"sheets":[{"sheet":"Rozpočet","charts":[{"chart":1,"data":"A1:D3"}]}]}`,
		`{"sheets":[{"name":"Jiný","cells":[{"at":"A1","values":[["x","y"],["a",1],["b",2]]}]},{"sheet":"Rozpočet","charts":[{"chart":1,"data":"Jiný!A1:B3"}]}]}`} {
		if _, err := editWorkbook(t, e, third.File, request); err != nil {
			t.Errorf("%s: %v", request, err)
		}
	}
	// A colour somebody gave a series would be lost.
	coloured, err := e.Run(t.Context(), third.File, []sheetedit.Command{{ID: "sheet.activate", Params: map[string]any{"sheet": "Rozpočet"}}, {ID: "chart.shapeFill", Params: map[string]any{"chart": 1, "series": 1, "color": "#FF0000"}}})
	if err != nil {
		t.Fatal(err)
	}
	var p *sheetedit.Problem
	if _, err = editWorkbook(t, e, coloured, `{"sheets":[{"sheet":"Rozpočet","charts":[{"chart":1,"data":"A1:C4"}]}]}`); !errors.As(err, &p) || p.Param != "sheets[0].charts[0].data" || !strings.Contains(p.Why, "colours") {
		t.Errorf("a colour of its own: %v", err)
	} else {
		t.Log(p)
	}
}
