//go:build (linux || darwin) && real_gridcraft_engine

package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/sheetedit"
	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// printedAs is how a sheet of the file prints, read from the file.
func printedAs(t *testing.T, file []byte, sheet string) sheetproof.Printed {
	t.Helper()
	book, err := sheetproof.Read(t.Context(), file)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range book.Sheets {
		if s.Name == sheet {
			return s.Printed()
		}
	}
	t.Fatalf("no sheet %q", sheet)
	return sheetproof.Printed{}
}

// Each setting is saved, alone and with the others, on sheets whose names need
// quotes, and stays when something else changes.
func TestRealEnginePrintsAsAsked(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	const odd = `O'Brien & syn (2026)`
	base, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","name":"Data","tab_color":"#00AA55","cells":[{"at":"A1","values":[["a","b","c"],[1,2,3],[4,5,"=SUM(A2:C2)"]]}]},
	 {"name":"`+odd+`","cells":[{"at":"A1","values":[["x","y"],[1,2],[3,4]]}]},{"name":"Můj list","cells":[{"at":"A1","values":[["=Data!C3"]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	all := `{"orientation":"landscape","paper":"A4","fit":"width","area":"A1:B3","repeat_rows":"1"}`
	full := sheetproof.Printed{Landscape: true, Paper: "9", Fit: sheetproof.FitWidth, Area: "A1:B3", Titles: "1:1"}
	plain := sheetproof.Printed{Fit: sheetproof.FitOff}
	for name, tc := range map[string]struct {
		print string
		want  func(*sheetproof.Printed)
	}{
		"orientation": {`{"orientation":"landscape"}`, func(p *sheetproof.Printed) { p.Landscape = true }},
		"A3":          {`{"paper":"A3"}`, func(p *sheetproof.Printed) { p.Paper = "8" }},
		"A5":          {`{"paper":"A5"}`, func(p *sheetproof.Printed) { p.Paper = "11" }},
		"columns":     {`{"area":"A:A"}`, func(p *sheetproof.Printed) { p.Area, p.Outside = "A:A", true }},
		"Legal":       {`{"paper":"Legal"}`, func(p *sheetproof.Printed) { p.Paper = "5" }},
		"one page":    {`{"fit":"page"}`, func(p *sheetproof.Printed) { p.Fit = sheetproof.FitPage }},
		"one cell":    {`{"area":"B2"}`, func(p *sheetproof.Printed) { p.Area, p.Outside = "B2", true }},
		"rows":        {`{"repeat_rows":"1:2"}`, func(p *sheetproof.Printed) { p.Titles = "1:2" }},
		"all":         {all, func(p *sheetproof.Printed) { *p = full }},
	} {
		for _, sheet := range []string{odd, "Můj list"} {
			t.Run(name+" on "+sheet, func(t *testing.T) {
				out, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"`+sheet+`","print":`+tc.print+`}]}`)
				if err != nil {
					t.Fatal(err)
				}
				want := plain
				tc.want(&want)
				if name == "columns" {
					want.Outside = sheet == odd // the other one holds nothing beside A
				}
				got := printedAs(t, out.File, sheet)
				if want.Paper == "" {
					want.Paper = got.Paper
				}
				if got != want {
					t.Errorf("%+v, want %+v", got, want)
				}
				if other := printedAs(t, out.File, "Data"); other != printedAs(t, base.File, "Data") {
					t.Errorf("another sheet prints as %+v", other)
				}
			})
		}
	}

	set, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"`+odd+`","print":`+all+`},{"sheet":"Data","print":{"paper":"A4","repeat_rows":"1:2"}},{"name":"Nový","cells":[{"at":"A1","values":[[1]]}],"print":`+all+`}]}`)
	if err != nil {
		t.Fatal(err)
	}
	said, _ := json.Marshal(set.Saved.Sheets)
	t.Logf("%s", said)
	for name, tc := range map[string]struct{ request, sheet, area, titles string }{
		"rename":            {`{"sheet":"` + odd + `","name":"Jiný 'list' 2"}`, "Jiný 'list' 2", "A1:B3", "1:1"},
		"move":              {`{"sheet":"` + odd + `","position":1}`, odd, "A1:B3", "1:1"},
		"delete the first":  {`{"sheet":"Můj list","delete":true},{"sheet":"Data","delete":true}`, odd, "A1:B3", "1:1"},
		"write":             {`{"sheet":"` + odd + `","cells":[{"at":"D9","values":[[1]]}]}`, odd, "A1:B3", "1:1"},
		"a row inside":      {`{"sheet":"` + odd + `","insert_rows":[{"before":3}]}`, odd, "A1:B4", "1:1"},
		"a row under it":    {`{"sheet":"` + odd + `","insert_rows":[{"before":5}]}`, odd, "A1:B3", "1:1"},
		"a row goes":        {`{"sheet":"` + odd + `","delete_rows":["2"]}`, odd, "A1:B2", "1:1"},
		"a column inside":   {`{"sheet":"` + odd + `","insert_columns":[{"before":"B"}]}`, odd, "A1:C3", "1:1"},
		"a column goes":     {`{"sheet":"` + odd + `","delete_columns":["B"]}`, odd, "A1:A3", "1:1"},
		"a row over it":     {`{"sheet":"` + odd + `","insert_rows":[{"before":1}]}`, odd, "A2:B4", "2:2"},
		"the heading goes":  {`{"sheet":"` + odd + `","delete_rows":["1"]}`, odd, "refused", ""},
		"everything goes":   {`{"sheet":"` + odd + `","delete_rows":["1:3"]}`, odd, "refused", ""},
		"a row and an area": {`{"sheet":"` + odd + `","insert_rows":[{"before":3}],"print":{"area":"A1:B2"}}`, odd, "A1:B2", "1:1"},
		"off":               {`{"sheet":"` + odd + `","print":{"area":"none","repeat_rows":"none"}}`, odd, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := editWorkbook(t, e, set.File, `{"sheets":[`+tc.request+`]}`)
			if err != nil {
				var p *sheetedit.Problem
				if t.Log(err); tc.area != "refused" || !errors.As(err, &p) {
					t.Fail()
				}
				return
			}
			got := printedAs(t, out.File, tc.sheet)
			if got.Area != tc.area || got.Titles != tc.titles || !got.Landscape || got.Paper != "9" || got.Fit != sheetproof.FitWidth {
				t.Errorf("%+v", got)
			}
		})
	}

	// A comma in the name would lose the area later.
	var p *sheetedit.Problem
	if _, err := editWorkbook(t, e, set.File, `{"sheets":[{"sheet":"`+odd+`","name":"a, b"}]}`); !errors.As(err, &p) || p.Param != "sheets[0].name" {
		t.Errorf("a comma: %v", err)
	}

	// Not when the same call takes the area off.
	bare, err := editWorkbook(t, e, set.File, `{"sheets":[{"sheet":"`+odd+`","name":"a, b","print":{"area":"none"}}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if bare, err = editWorkbook(t, e, bare.File, `{"sheets":[{"sheet":"a, b","cells":[{"at":"A5","values":[[1]]}]}]}`); err != nil {
		t.Fatal(err)
	}
	if got := printedAs(t, bare.File, "a, b"); got.Area != "" || got.Titles != "1:1" || !got.Landscape {
		t.Errorf("%+v", got)
	}

	// Whole columns take in rows added later, and the paper goes back.
	columns, err := editWorkbook(t, e, set.File, `{"sheets":[{"sheet":"`+odd+`","print":{"area":"A:B","paper":"default"}}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if columns, err = editWorkbook(t, e, columns.File, `{"sheets":[{"sheet":"`+odd+`","insert_rows":[{"before":4,"count":2}],"insert_columns":[{"before":"B"}]}]}`); err != nil {
		t.Fatal(err)
	}
	if got := printedAs(t, columns.File, odd); got.Area != "A:C" || got.Titles != "1:1" || got.Paper != "" {
		t.Errorf("%+v", got)
	}

	// Back to its own scale, and what an agent did not ask for stays.
	made, err := e.Run(t.Context(), set.File, []sheetedit.Command{{ID: "pageLayout.pageSetup", Params: map[string]any{"sheet": odd, "titleCols": "A:A", "header": "&CNadpis", "footer": "&P / &N", "centerH": true, "gridlines": true,
		"margins": map[string]any{"left": 1, "right": 1, "top": 1, "bottom": 1}, "pageOrder": "overThenDown"}}})
	if err != nil {
		t.Fatal(err)
	}
	moved, err := editWorkbook(t, e, made, `{"sheets":[{"sheet":"`+odd+`","insert_columns":[{"before":"A"}],"insert_rows":[{"before":1,"count":2}]}]}`)
	if err != nil {
		t.Error(err)
	} else if got := printedAs(t, moved.File, odd); got.Titles != "B:B,3:3" || got.Area != "B3:C5" {
		t.Errorf("%+v", got)
	}
	for _, print := range []string{all, `{"fit":"off"}`, `{"fit":"page","orientation":"portrait"}`, `{"repeat_rows":"1:2","area":"none"}`, `{"repeat_rows":"none"}`} {
		out, err := editWorkbook(t, e, made, `{"sheets":[{"sheet":"`+odd+`","print":`+print+`}]}`)
		if err != nil {
			t.Errorf("%s: %v", print, err)
			continue
		}
		if got := printedAs(t, out.File, odd); !strings.HasPrefix(got.Titles, "A:A") {
			t.Errorf("%s: %+v", print, got)
		}
	}
}

// A long list to look at in print preview in another program: the owner opens
// it. SHEET_SAMPLES_DIR keeps the file.
func TestRealEnginePrintSample(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	rows := [][]any{{"Datum", "Doklad", "Dodavatel", "Popis", "Bez DPH", "DPH", "S DPH", "Uhrazeno"}}
	for i := 2; i <= 121; i++ {
		rows = append(rows, []any{fmt.Sprintf("=DATE(2026,1,%d)", i-1), fmt.Sprintf("FP-2026-%03d", i-1), fmt.Sprintf("Dodavatel %d s.r.o.", i%7+1), "Kancelářské potřeby a služby", 1000 + i, fmt.Sprintf("=E%d*21%%", i), fmt.Sprintf("=E%d+F%d", i, i), i%3 != 0})
	}
	rows = append(rows, []any{"Celkem", nil, nil, nil, "=SUM(E2:E121)", "=SUM(F2:F121)", "=SUM(G2:G121)"})
	values, _ := json.Marshal(rows)
	out, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","name":"Faktury 'přijaté' 2026","freeze":"A2","cells":[{"at":"A1","values":`+string(values)+`},{"at":"K2","values":[["Poznámka mimo tisk"]]}],
	 "widths":[{"columns":"A:B","chars":14},{"columns":"C:D","chars":30},{"columns":"E:H","chars":16}],"formats":[{"range":"A1:H1","bold":true,"fill":"#1F4E79","color":"#FFFFFF"},{"range":"A2:A121","number":"d.m.yyyy"},{"range":"E2:G122","number":"#,##0.00 \"Kč\""},{"range":"A122:H122","bold":true,"border":"top"}],
	 "print":{"orientation":"landscape","paper":"A4","fit":"width","area":"A1:H122","repeat_rows":"1"}},
	 {"name":"Na jednu stránku","cells":[{"at":"A1","values":[["Součet s DPH","='Faktury ''přijaté'' 2026'!G122"]]}],"widths":[{"columns":"A:B","chars":24}],"print":{"orientation":"portrait","paper":"A4","fit":"page"}}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := printedAs(t, out.File, "Faktury 'přijaté' 2026"); got != (sheetproof.Printed{Landscape: true, Paper: "9", Fit: sheetproof.FitWidth, Area: "A1:H122", Titles: "1:1", Outside: true}) {
		t.Errorf("%+v", got)
	}
	// Worked out by hand: 120 × 1000 + (2 + … + 121) = 127380, and 21 % more.
	for at, want := range map[string]string{"'Faktury ''přijaté'' 2026'!E122": "127380", "'Faktury ''přijaté'' 2026'!G122": "154129.8", "'Na jednu stránku'!B1": "154129.8"} {
		if got := out.Saved.Results[at]; got != "" && got != want {
			t.Errorf("%s is %s, want %s", at, got, want)
		}
	}
	if dir := os.Getenv("SHEET_SAMPLES_DIR"); dir != "" {
		if err := os.WriteFile(filepath.Join(dir, "TEST-h-tisk.xlsx"), out.File, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// The repeated rows and columns lose what is deleted out of them, and those of
// another sheet stay. Rows put in between them may make them more than can be
// asked for.
func TestRealEngineRepeatedRowsChangeWithTheSheet(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	base, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","name":"A","cells":[{"at":"A1","values":[["a","b","c","d"],[1,2,3,4],[1,2,3,4],[1,2,3,4],[1,2,3,4],[1,2,3,4]]}]},{"name":"B","cells":[{"at":"A1","values":[["a","b","c","d"],[1,2,3,4]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	var commands []sheetedit.Command
	for _, sheet := range []string{"A", "B"} {
		commands = append(commands, sheetedit.Command{ID: "pageLayout.pageSetup", Params: map[string]any{"sheet": sheet, "titleRows": "2:5", "titleCols": "A:C"}})
	}
	made, err := e.Run(t.Context(), base.File, commands)
	if err != nil {
		t.Fatal(err)
	}
	out, err := editWorkbook(t, e, made, `{"sheets":[{"sheet":"A","delete_rows":["3:4"],"delete_columns":["B"]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := printedAs(t, out.File, "A"), printedAs(t, out.File, "B"); a.Titles != "A:B,2:3" || b.Titles != "A:C,2:5" {
		t.Errorf("%+v %+v", a, b)
	}
	if out, err = editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"A","print":{"repeat_rows":"1:20"}}]}`); err != nil {
		t.Fatal(err)
	}
	if out, err = editWorkbook(t, e, out.File, `{"sheets":[{"sheet":"A","insert_rows":[{"before":10,"count":5}]}]}`); err != nil {
		t.Fatal(err)
	}
	if got := printedAs(t, out.File, "A"); got.Titles != "1:25" {
		t.Errorf("%+v", got)
	}
}

// Cells written where nothing is printed are named, on whatever sheet, and what
// lay there before is not.
func TestRealEngineSaysWhatIsNotPrinted(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	var sheets []string
	for i := 1; i <= 21; i++ {
		first := fmt.Sprintf(`"name":"L%d"`, i)
		if i == 1 {
			first = `"sheet":"Sheet1",` + first
		}
		sheets = append(sheets, `{`+first+`,"cells":[{"at":"A1","values":[["a","b"],[1,2]]},{"at":"H1","values":[["old note"]]}],"print":{"area":"A1:F40"}}`)
	}
	base, err := editWorkbook(t, e, blank, `{"sheets":[`+strings.Join(sheets, ",")+`]}`)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(base.Saved.Unprinted); n != 20 || !strings.Contains(base.Saved.More, "1 more in not_printed") {
		t.Errorf("%d, %s", n, base.Saved.More)
	}
	for name, tc := range map[string]struct{ request, want string }{
		"under it":         {`{"sheet":"L1","cells":[{"at":"A41","values":[["x",1],["y","=B41"]]}]}`, "'L1'!A41:B42"},
		"on the last one":  {`{"sheet":"L21","cells":[{"at":"A41","values":[["x"]]}]}`, "'L21'!A41"},
		"inside":           {`{"sheet":"L1","cells":[{"at":"A3","values":[["x"]]}]}`, ""},
		"emptied":          {`{"sheet":"L1","cells":[{"at":"H1","values":[[null]]}]}`, ""},
		"whole columns":    {`{"sheet":"L1","print":{"area":"A:F"},"cells":[{"at":"A41","values":[["x"]]}]}`, ""},
		"no area":          {`{"sheet":"L1","print":{"area":"none"},"cells":[{"at":"H41","values":[["x"]]}]}`, ""},
		"after a row more": {`{"sheet":"L1","insert_rows":[{"before":3}],"cells":[{"at":"A41","values":[["x"]]},{"at":"A42","values":[["y"]]}]}`, "'L1'!A42"},
	} {
		out, err := editWorkbook(t, e, base.File, `{"sheets":[`+tc.request+`]}`)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got := strings.Join(out.Saved.Unprinted, " "); got != tc.want || strings.Contains(out.Saved.Tell, "not_printed") != (tc.want != "") {
			t.Errorf("%s: %q, want %q; %s", name, got, tc.want, out.Saved.Tell)
		}
	}
}
