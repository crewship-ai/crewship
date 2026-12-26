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
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/sheetedit"
	"github.com/crewship-ai/crewship/internal/sheetproof"
)

var (
	compileOnce  sync.Once
	compileCache string
)

// runSheetTests runs the tests and takes the compiled engine away after them.
func runSheetTests(m *testing.M) int {
	defer func() {
		if compileCache != "" {
			_ = os.RemoveAll(compileCache)
		}
	}()
	return m.Run()
}

func realSheetEditor(t *testing.T) *sheetEditor {
	t.Helper()
	path := os.Getenv("GRIDCRAFT_ENGINE_WASM")
	module, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("GRIDCRAFT_ENGINE_WASM: %v", err)
	}
	// As the server does: the engine is compiled once, not for every step.
	compileOnce.Do(func() {
		dir, err := os.MkdirTemp("", "craft-compile-cache-")
		if err == nil {
			compileCache = dir
			err = craftengine.EnableCompileCache(dir)
		}
		if err != nil {
			t.Fatal(err)
		}
	})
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
		Texts:   []string{`'Data'!C4 "05.04.2026"; if it is a date, send =DATE(2026,4,5) and give it a date format`},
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

// Years label a chart, in the first column or in the first row, also when they
// are written in the same call. Dates would show as bare numbers.
func TestRealEngineChartLabelledByYears(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	ask := func(values, kind, area string) (sheetedit.Result, error) {
		return editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":`+values+`}],"charts":[{"type":"`+kind+`","title":"T","data":"`+area+`","at":"H2"}]}]}`)
	}
	for _, c := range [][4]string{
		{`[["Rok","Tržby","Zisk"],[2024,10,1],[2025,20,2],[2026,30,3]]`, "column", "A1:C4", "$A$2:$A$4"},
		{`[["Rok","Tržby"],[2024,10],["=A2+1",20]]`, "line", "A1:B3", "$A$2:$A$3"},
		{`[["Rok","p","q","r","s"],[2024,1,2,3,4],[2025,5,6,7,8]]`, "bar", "A1:E3", "$A$2:$A$3"},
		{`[["Položka",2024,2025,2026],["Káva",1,2,3],["Čaj",4,5,6]]`, "column", "A1:D3", "$B$1:$D$1"},
		{`[["Rok","Tržby"],[2024,10],[2025,20]]`, "pie", "A1:B3", "$A$2:$A$3"},
	} {
		out, err := ask(c[0], c[1], c[2])
		if err != nil {
			t.Errorf("%s: %v", c[0], err)
			continue
		}
		if got := chartParts(t, out.File); !strings.Contains(got, "<c:cat><c:strRef><c:f>Sheet1!"+c[3]) || strings.Contains(got, "<c:v>2024</c:v></c:pt><c:pt idx=\"1\"><c:v>10<") {
			t.Errorf("%s: %s", c[0], got)
		}
	}
	// Columns and rows that are not beside each other.
	table := `[["Pol","p","q","r","s"],["a",1,"t",3,4],["b",5,"t",7,8],["c",9,"t",11,12]]`
	for area, want := range map[string][]string{"A1:A4,D1:D4": {"$D$2:$D$4"}, "A1:B4,D1:D4": {"$B$2:$B$4", "$D$2:$D$4"}, "'Sheet1'!A1:A4,B1:B4,E1:E4": {"$B$2:$B$4", "$E$2:$E$4"}, "A1:E1,A3:E3": {"$B$3:$E$3"}, "A1:E2,A4:E4": {"$B$2:$E$2", "$B$4:$E$4"}} {
		out, err := ask(table, "column", area)
		if err != nil {
			t.Errorf("%s: %v", area, err)
			continue
		}
		got := chartParts(t, out.File)
		for _, w := range want {
			if !strings.Contains(got, "<c:val><c:numRef><c:f>Sheet1!"+w) || strings.Count(got, "<c:ser>") != len(want) {
				t.Errorf("%s: %s", area, got)
			}
		}
	}
	base, err := ask(`[["Rok","Tržby"],[2024,10],[2025,20],[2026,30]]`, "column", "A1:B3")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Sheet1","charts":[{"chart":1,"data":"A1:B4"}]}]}`); err != nil {
		t.Errorf("one more year: %v", err)
	}
	for values, why := range map[string]string{`[["Den","Tržby"],["=DATE(2025,1,1)",10],["=DATE(2025,1,2)",20]]`: "without its format", `[["x",2024,2025],[1,10,20],[2,30,40]]`: "as text"} {
		area := "A1:B3"
		if strings.Contains(values, "2024") {
			area = "A1:C3"
		}
		if _, err := ask(values, "column", area); err == nil || !strings.Contains(err.Error(), why) || !errors.As(err, new(*sheetedit.Problem)) {
			t.Errorf("%s: %v", values, err)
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
func chartParts(t *testing.T, file []byte) string { return zipParts(t, file, "xl/charts/chart") }

// zipParts is the text of the parts whose names start with prefix.
func zipParts(t *testing.T, file []byte, prefix string) string {
	t.Helper()
	in, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for _, f := range in.File {
		if !strings.HasPrefix(f.Name, prefix) {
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

// Results worked out without the engine, by hand and with Python's decimal and
// datetime: the second calculation repeats the engine, this does not.
func TestRealEngineResultsKnownInAdvance(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	known := [][2]string{
		{"=SUM(A1:A5)", "150"}, {"=AVERAGE(A1:A5)", "30"}, {"=MIN(A1:A5)", "10"}, {"=MAX(A1:A5)", "50"}, {"=COUNT(A1:B5)", "5"}, {"=COUNTA(A1:B5)", "10"},
		{"=MEDIAN(A1:A4)", "25"}, {"=PRODUCT(A1:A3)", "6000"}, {"=SUMPRODUCT(A1:A2,A3:A4)", "1100"}, {"=SUMIF(B1:B5,\"x\",A1:A5)", "90"}, {"=COUNTIF(A1:A5,\">20\")", "3"},
		{"=ROUND(2.345,2)", "2.35"}, {"=ROUND(-2.5,0)", "-3"}, {"=ROUNDUP(2.341,2)", "2.35"}, {"=ROUNDDOWN(-2.349,2)", "-2.34"}, {"=INT(-2.5)", "-3"}, {"=MOD(-7,3)", "2"}, {"=2^10", "1024"}, {"=-2^2", "4"}, {"=10%", "0.1"},
		{"=IF(A1>5,\"ano\",\"ne\")", "ano"}, {"=INDEX(A1:A5,3)", "30"}, {"=MATCH(40,A1:A5,0)", "4"}, {"=VLOOKUP(30,A1:B5,2,FALSE)", "x"}, {"=LEN(\"čaj\")", "3"}, {"=UPPER(\"čaj\")", "ČAJ"}, {"=LEFT(\"káva\",2)&\"!\"", "ká!"},
		{"=YEAR(DATE(2026,2,29))", "2026"}, {"=MONTH(DATE(2026,2,29))", "3"}, {"=DATE(2026,3,1)", "46082"}, {"=DATE(1900,3,1)", "61"}, {"=EOMONTH(DATE(2024,2,10),0)", "45351"},
		{"=1000*21%", "210"}, {"=A9", "0"}, {"=1/4", "0.25"},
	}
	var rows []string
	for i, k := range known {
		extra := ""
		if i < 5 {
			extra = fmt.Sprintf("%d,%q", (i+1)*10, []string{"x", "y", "x", "y", "x"}[i])
		} else {
			extra = "null,null"
		}
		formula, _ := json.Marshal(strings.ReplaceAll(k[0], `\"`, `"`))
		rows = append(rows, "["+extra+",null,"+string(formula)+"]")
	}
	out, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[`+strings.Join(rows, ",")+`]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	book, err := sheetproof.Read(t.Context(), out.File)
	if err != nil {
		t.Fatal(err)
	}
	for i, k := range known {
		if got := shown15(book.Sheets[0].Shows(4, i+1)); got != k[1] {
			t.Errorf("%s is %s, the engine says %s", k[0], k[1], got)
		}
	}
}

// shown15 is a number with the 15 digits a workbook shows.
func shown15(s string) string {
	if n, err := strconv.ParseFloat(s, 64); err == nil {
		return strconv.FormatFloat(n, 'g', 15, 64)
	}
	return s
}

// The two requests people made on a server, word for word, as calls:
// „Vytvoř sešit „TEST rozpočet“ se třemi listy: „Data“ (měsíce leden až červen,
// příjmy, náklady a zisk vzorcem), „Souhrn“ (součty a průměry vzorcem z listu
// Data) a „Poznámky“ (tři krátké řádky). Částky ve formátu Kč, zvýrazněná
// záhlaví, ukotvený první řádek, a na list Souhrn sloupcový graf příjmů a
// nákladů.“ and „Vytvoř sešit „TEST ceník“ s jedním listem: pět položek, cena
// bez DPH, DPH 21 % vzorcem a cena s DPH vzorcem. Zvýrazni záhlaví.“
func TestRealEngineRequestsOfPeople(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	budget, err := editWorkbook(t, e, blank, `{"sheets":[
	 {"sheet":"Sheet1","name":"Data","freeze":"A2","widths":[{"columns":"A:D","chars":14}],
	  "cells":[{"at":"A1","values":[["Měsíc","Příjmy","Náklady","Zisk"],["Leden",120000,85000,"=B2-C2"],["Únor",115000,82000,"=B3-C3"],["Březen",130000,90000,"=B4-C4"],["Duben",128000,88000,"=B5-C5"],["Květen",135000,91000,"=B6-C6"],["Červen",140000,95000,"=B7-C7"]]}],
	  "formats":[{"range":"A1:D1","bold":true,"fill":"#D9E1F2"},{"range":"B2:D7","number":"#,##0 \"Kč\""}]},
	 {"name":"Souhrn","freeze":"A2","widths":[{"columns":"A:C","chars":16}],
	  "cells":[{"at":"A1","values":[["Ukazatel","Součet","Průměr"],["Příjmy","=SUM(Data!B2:B7)","=AVERAGE(Data!B2:B7)"],["Náklady","=SUM(Data!C2:C7)","=AVERAGE(Data!C2:C7)"],["Zisk","=SUM(Data!D2:D7)","=AVERAGE(Data!D2:D7)"]]}],
	  "formats":[{"range":"A1:C1","bold":true,"fill":"#D9E1F2"},{"range":"B2:C4","number":"#,##0 \"Kč\""}],"charts":[{"type":"column","title":"Příjmy a náklady","data":"Data!A1:C7","at":"E2"}]},
	 {"name":"Poznámky","freeze":"A2","cells":[{"at":"A1","values":[["Poznámky"],["Částky jsou bez DPH."],["Červen je odhad."],["Doplnit druhé pololetí."]]}],"formats":[{"range":"A1","bold":true,"fill":"#D9E1F2"}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	for at, want := range map[string]string{"'Souhrn'!B2": "768000", "'Souhrn'!C2": "128000", "'Souhrn'!B3": "531000", "'Souhrn'!C3": "88500", "'Souhrn'!B4": "237000", "'Souhrn'!C4": "39500", "'Data'!D7": "45000"} {
		if budget.Saved.Results[at] != want {
			t.Errorf("%s is %q, want %s", at, budget.Saved.Results[at], want)
		}
	}
	prices, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","name":"Ceník","cells":[{"at":"A1","values":[["Položka","Cena bez DPH","DPH 21 %","Cena s DPH"],["Káva",100,"=B2*21%","=B2+C2"],["Čaj",80,"=B3*21%","=B3+C3"],["Voda",30,"=B4*21%","=B4+C4"],["Džus",55,"=B5*21%","=B5+C5"],["Dort",120,"=B6*21%","=B6+C6"]]}],"formats":[{"range":"A1:D1","bold":true,"fill":"#FFE699"}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	for at, want := range map[string]string{"'Ceník'!C2": "21", "'Ceník'!D2": "121", "'Ceník'!C5": "11.55", "'Ceník'!D5": "66.55", "'Ceník'!D6": "145.2"} {
		if prices.Saved.Results[at] != want {
			t.Errorf("%s is %q, want %s", at, prices.Saved.Results[at], want)
		}
	}
	// „Zdraž všechny položky o 10 % a přidej na stejný list sloupcový graf cen
	// s DPH.“ The names are in column A, the prices in column D.
	dearer, err := editWorkbook(t, e, prices.File, `{"sheets":[{"sheet":"Ceník","cells":[{"at":"B2","values":[[110],[88],[33],[60.5],[132]]}],"charts":[{"type":"column","title":"Ceny s DPH","data":"A1:A6,D1:D6","at":"F2"}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := chartParts(t, dearer.File); strings.Count(got, "<c:ser>") != 1 || !strings.Contains(got, "$A$2:$A$6") || !strings.Contains(got, "$D$2:$D$6") || !strings.Contains(got, ">Dort<") || !strings.Contains(got, "<c:v>133.1</c:v>") {
		t.Errorf("the chart shows %s", got)
	}
}

// watchedEngine sees whether two workbooks are ever changed at once.
type watchedEngine struct {
	*sheetEditor
	turns, inside, most *atomic.Int32
}

func (w watchedEngine) Turn(ctx context.Context) (func(), error) {
	release, err := w.sheetEditor.Turn(ctx)
	if err != nil {
		return nil, err
	}
	w.turns.Add(1)
	if n := w.inside.Add(1); n > w.most.Load() {
		w.most.Store(n)
	}
	return func() { w.inside.Add(-1); release() }, nil
}

func TestRealEngineChangesOneWorkbookAtATime(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	w := watchedEngine{e, new(atomic.Int32), new(atomic.Int32), new(atomic.Int32)}
	r, err := sheetedit.Parse(json.RawMessage(`{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[[1,"=A1+1"]]}]}]}`), goapi.CraftAgentFormulaRefusal)
	if err != nil {
		t.Fatal(err)
	}
	var all sync.WaitGroup
	for range 3 {
		all.Add(1)
		go func() {
			defer all.Done()
			if _, err := r.Apply(t.Context(), w, blank); err != nil {
				t.Error(err)
			}
		}()
	}
	all.Wait()
	if w.turns.Load() != 3 || w.most.Load() != 1 {
		t.Errorf("%d turns, %d at once", w.turns.Load(), w.most.Load())
	}
	// Whoever gives up does not wait for a turn.
	release, _ := e.Turn(t.Context())
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := r.Apply(ctx, e, blank); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("out of turn: %v", err)
	}
}

// TestRealEngineMemory logs the most memory one engine process took for the
// largest request there is.
func TestRealEngineMemory(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	peak := func() int64 {
		var u syscall.Rusage
		if err := syscall.Getrusage(syscall.RUSAGE_CHILDREN, &u); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS == "darwin" {
			return int64(u.Maxrss) >> 20
		}
		return int64(u.Maxrss) >> 10
	}
	if _, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[[1,"=A1+1"]]}]}]}`); err != nil {
		t.Fatal(err)
	}
	t.Logf("two cells: %d MiB", peak())
	for _, n := range []int{500, 1000} {
		rows := make([]string, n)
		for i := range rows {
			rows[i] = fmt.Sprintf(`["Položka %d",%d,%d.5,"=B%d*C%d","=SUM(D$1:D%d)"]`, i, i, i, i+1, i+1, i+1)
		}
		_, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[`+strings.Join(rows, ",")+`]}]}]}`)
		t.Logf("%d cells: %d MiB, %v", n*5, peak(), err)
	}
}

// A wrapped heading makes its row as tall as its text needs in the width the
// columns get in the same call.
func TestRealEngineWrappedHeadingIsNotTooTall(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	out, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[["Položka","Cena bez DPH v korunách","DPH 21 %","Cena s DPH v korunách"],["Káva",1,2,3]]}],"formats":[{"range":"A1:D1","bold":true,"wrap":true}],"widths":[{"columns":"A:D","chars":18}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	row := regexp.MustCompile(`<row r="1"[^>]* ht="([0-9.]+)"`).FindStringSubmatch(zipParts(t, out.File, "xl/worksheets/sheet1.xml"))
	if row == nil {
		t.Fatal("the row has no height")
	}
	if tall, _ := strconv.ParseFloat(row[1], 64); tall < 28 || tall > 34 {
		t.Errorf("two lines of text are %s points tall", row[1])
	}
}

// A total row and a new column look like the table they are added to, without
// the request saying so, and nothing else takes a format.
func TestRealEngineNewCellsLookLikeTheTable(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	base, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","name":"Ceník",
	 "cells":[{"at":"A1","values":[["Kód","Název","Datum","Cena"],["a","A","=DATE(2026,1,2)",10],["b","B","=DATE(2026,1,3)",20.5],["c","C","=DATE(2026,1,4)",30]]}],
	 "formats":[{"range":"A1:D1","bold":true,"fill":"#DDEBF7","border":"all","wrap":true},{"range":"D2:D4","number":"#,##0.00 \"Kč\"","font":"Georgia","size":13},{"range":"C2:C4","number":"d.m.yyyy"}]},{"name":"Jiný"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	style := func(file []byte, cell string) string {
		m := regexp.MustCompile(`<c r="` + cell + `"(?: s="([0-9]+)")?`).FindStringSubmatch(zipParts(t, file, "xl/worksheets/sheet1.xml"))
		if m == nil {
			t.Fatalf("no cell %s", cell)
		}
		xfs := regexp.MustCompile(`(?s)<cellXfs.*?</cellXfs>`).FindString(zipParts(t, file, "xl/styles.xml"))
		all := regexp.MustCompile(`(?s)<xf [^>]*?(?:/>|>.*?</xf>)`).FindAllString(xfs, -1)
		n, _ := strconv.Atoi(m[1])
		return all[n]
	}
	same := func(file []byte, a, b string, want bool) {
		t.Helper()
		if x, y := style(file, a), style(file, b); (x == y) != want {
			t.Errorf("%s is %s\n%s is %s, want equal %v", a, x, b, y, want)
		}
	}
	number := func(file []byte, cell string) string {
		return regexp.MustCompile(`numFmtId="[0-9]+"`).FindString(style(file, cell))
	}

	row, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Ceník","cells":[{"at":"A5","values":[["Celkem",null,null,"=SUM(D2:D4)"]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	t.Log(row.Saved.Format)
	same(row.File, "D5", "D4", true)
	if row.Saved.Format != "'Ceník'!D5 looks like D4, number format too" {
		t.Error(row.Saved.Format)
	}

	column, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Ceník","cells":[{"at":"E1","values":[["Za 10 ks","Od"],["=D2*10","=DATE(2026,5,6)"],["=D3*10",1],["=D4*10",2]]}],"formats":[{"range":"E1","italic":true}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	t.Log(column.Saved.Format)
	same(column.File, "F1", "D1", true)
	same(column.File, "E1", "D1", false) // its italic
	if got := number(column.File, "E2"); got != `numFmtId="0"` {
		t.Errorf("the new column took a number format: %s", got)
	}
	if got := number(column.File, "F2"); got != `numFmtId="14"` {
		t.Errorf("a date in the new column shows as a number: %s", got)
	}
	if fontOf := regexp.MustCompile(`fontId="[0-9]+"`); fontOf.FindString(style(column.File, "E3")) != fontOf.FindString(style(base.File, "D3")) {
		t.Error("the new column has another font")
	}

	// A new chart has the usual style, in the colours of the theme.
	chart, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Ceník","charts":[{"type":"column","title":"Ceny","data":"B1:B4,D1:D4","at":"F2"}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if parts := chartParts(t, chart.File); !strings.Contains(parts, `<c:style val="2"/>`) || strings.Contains(parts, "<a:srgbClr") {
		t.Errorf("%s", parts)
	}

	// Both at once, with the total bold on top of what the row takes.
	both, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Ceník","cells":[{"at":"E1","values":[["Za 10 ks"],["=D2*10"],["=D3*10"],["=D4*10"]]},{"at":"A5","values":[["Celkem",null,null,"=SUM(D2:D4)","=SUM(E2:E4)"]]}],"formats":[{"range":"A5:E5","bold":true},{"range":"E2:E5","number":"#,##0.00 \"Kč\""}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	t.Log(both.Saved.Format)
	same(both.File, "D5", "E5", true)

	// Apart from the table nothing is taken, and neither is the look of a heading
	// or a total row.
	for _, request := range []string{`{"at":"G9","values":[["Poznámka",5]]}`, `{"at":"A6","values":[["mimo",1]]}`} {
		apart, err := editWorkbook(t, e, both.File, `{"sheets":[{"sheet":"Ceník","cells":[`+request+`]}]}`)
		if err != nil || apart.Saved.Format != "" {
			t.Errorf("%s: %q %v", request, apart.Saved.Format, err)
		}
	}
}

// Emptying the hidden cells of a merged area leaves its first cell; emptying the
// whole area empties it. The area itself stays.
func TestRealEngineEmptiesInsideAMergedArea(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	base, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[["x",1,2],["stays",null,4],["z",5,6]]}],"merge":["A2:B2"]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	for request, want := range map[string]string{
		`{"at":"B2","values":[[null]]}`:           "stays 4",
		`{"at":"B2","values":[[null,9]]}`:         "stays 9",
		`{"at":"B1","values":[[7],[null],[8]]}`:   "stays 4",
		`{"at":"A2","values":[[null,null,null]]}`: " ",
	} {
		out, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Sheet1","cells":[`+request+`]}]}`)
		if err != nil {
			t.Errorf("%s: %v", request, err)
			continue
		}
		book, err := sheetproof.Read(t.Context(), out.File)
		if err != nil {
			t.Fatal(err)
		}
		s := book.Sheets[0]
		if got := s.Shows(1, 2) + " " + s.Shows(3, 2); got != want || len(s.Merged) != 1 || s.Merged[0].String() != "A2:B2" {
			t.Errorf("%s: %q, merged %v", request, got, s.Merged)
		}
	}
}

// A sheet that the limits of colour scales, data bars and icon sets name is
// renamed together with them, or not at all.
func TestRealEngineRenamesTheSheetALimitNames(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	limit := map[string]any{"type": "formula", "value": "=Sheet1!$B$5"}
	for name, rule := range map[string]map[string]any{
		"colour scale": {"type": "colorScale", "stops": []any{map[string]any{"type": "min", "color": "#FF0000"}, map[string]any{"type": "formula", "value": "=Sheet1!$B$5", "color": "#00FF00"}}},
		"data bar":     {"type": "dataBar", "min": map[string]any{"type": "min"}, "max": limit, "color": "#FF0000"},
	} {
		base, err := e.Run(t.Context(), blank, []sheetedit.Command{
			{ID: "range.setValues", Params: map[string]any{"range": "Sheet1!B2:B5", "parse": true, "values": [][]any{{1}, {2}, {3}, {6}}}},
			{ID: "home.conditionalFormat", Params: map[string]any{"range": "Sheet1!B2:B4", "rule": rule}},
		})
		if err != nil {
			t.Fatal(name, err)
		}
		if was := zipParts(t, base, "xl/worksheets/"); !strings.Contains(was, "Sheet1!") {
			t.Logf("%s: the engine does not write the sheet's name: %s", name, was)
		}
		got, err := editWorkbook(t, e, base, `{"sheets":[{"sheet":"Sheet1","name":"Rozpočet"}]}`)
		if err != nil {
			t.Logf("%s: refused, %v", name, err)
			continue
		}
		now := zipParts(t, got.File, "xl/worksheets/")
		t.Logf("%s: renamed, its name in the rules: %t", name, strings.Contains(now, "Rozpočet"))
		if strings.Contains(now, "Sheet1") {
			t.Errorf("%s: a limit still names Sheet1: %s", name, now)
		}
	}
}

// A list in a workbook another program made is sorted in its own file. The engine
// opens it, reads the rows in the new order and calculates the same total.
func TestRealEngineOpensAListSortedInPlace(t *testing.T) {
	e := realSheetEditor(t)
	base, err := os.ReadFile("../sheetpatch/testdata/invoices.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	for by, want := range map[string]string{
		`{"column":"C"}`: "0215 0007 0310 0021 0104 0098",
		`{"column":"B"},{"column":"D","order":"desc"}`: "0021 0098 0215 0104 0310 0007",
	} {
		r, err := sheetedit.Parse(json.RawMessage(`{"sheets":[{"sheet":"Faktury","sort":{"language":"cs","range":"A1:D7","header":true,"by":[`+by+`]}}]}`), goapi.CraftAgentFormulaRefusal)
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.ApplyInPlace(t.Context(), e, base)
		if err != nil {
			t.Errorf("%s: %v", by, err)
			continue
		}
		made, err := e.Run(t.Context(), out.File, nil)
		if err != nil {
			t.Fatal(err)
		}
		book, err := sheetproof.Read(t.Context(), made)
		if err != nil {
			t.Fatal(err)
		}
		var all []string
		for row := 2; row <= 7; row++ {
			all = append(all, book.Sheets[0].Shows(1, row))
		}
		if got := strings.Join(all, " "); got != want {
			t.Errorf("%s: %s, want %s", by, got, want)
		}
	}
}

// A workbook another program made: the engine opens what was written into its
// file, and every value and formula in it reads as before.
func TestRealEngineOpensAWorkbookChangedInPlace(t *testing.T) {
	e := realSheetEditor(t)
	for _, name := range []string{"everything.xlsx", "script-made.xlsx"} {
		base, err := os.ReadFile("../sheetpatch/testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		r, err := sheetedit.Parse(json.RawMessage(`{"sheets":[{"sheet":"Data","freeze":"B2","widths":[{"columns":"A:C","chars":17}],"formats":[{"range":"A1:C1","bold":true,"fill":"#1F4E79","color":"#FFFFFF","border":"all"},{"range":"B2:B9","number":"#,##0.00 \"Kč\"","font":"Georgia","size":12},{"range":"J20:K22","fill":"#FFE699"}],"filter":{"range":"A1:C7"}}]}`), goapi.CraftAgentFormulaRefusal)
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.ApplyInPlace(t.Context(), e, base)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		// What the engine itself reads: its own save shows the same cells.
		read := func(file []byte) sheetproof.Outline {
			t.Helper()
			made, err := e.Run(t.Context(), file, nil)
			if err != nil {
				t.Fatal(err)
			}
			book, err := sheetproof.Read(t.Context(), made)
			if err != nil {
				t.Fatal(err)
			}
			return book
		}
		was, is := read(base), read(out.File)
		for i, s := range was.Sheets {
			for row := 1; row <= 30; row++ {
				for col := 1; col <= 12; col++ {
					if a, b := s.Shows(col, row), is.Sheets[i].Shows(col, row); a != b {
						t.Errorf("%s, %s row %d column %d: %q became %q", name, s.Name, row, col, a, b)
					}
				}
			}
		}
	}
}
