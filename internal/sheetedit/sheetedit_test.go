package sheetedit

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/sheetproof"
	"github.com/crewship-ai/crewship/internal/sheetresults"
)

func anyFormula(string) string { return "" }

func outline() sheetproof.Outline {
	return sheetproof.Outline{Sheets: []sheetproof.SheetOutline{
		{Name: "Data", Merged: []sheetproof.Area{{Col1: 1, Row1: 9, Col2: 2, Row2: 9}}, Objects: []sheetproof.Object{{Chart: true, Title: "Old"}, {}, {Chart: true, Title: "Other"}}},
		{Name: "Hidden", Hidden: true, Objects: []sheetproof.Object{{Chart: true, Title: "Far"}}},
		{Name: "Table", Tables: true}}}
}

func planOf(t *testing.T, book sheetproof.Outline, request string) (Plan, error) {
	t.Helper()
	r, err := Parse(json.RawMessage(request), anyFormula)
	if err != nil {
		return Plan{}, err
	}
	return r.Plan(book, nil)
}

// Every refusal names the parameter and says what to do instead.
func TestRefusalsNameTheParameter(t *testing.T) {
	for request, want := range map[string]string{
		`{}`:                                                        "sheets: 1 to 50",
		`{"sheets":[{}]}`:                                           "sheets[0].name: name is required",
		`{"sheets":[{"name":""}]}`:                                  "sheets[0].name: name is required",
		`{"sheets":[{"nme":"x"}]}`:                                  `sheets[0]: it has no field "nme"; it takes sheet, name`,
		`{"sheets":[{"name":5}]}`:                                   "sheets[0].name: a string is needed here, not a number",
		`{"sheets":[{"name":"a/b"}]}`:                               "sheets[0].name: a sheet's name can't hold",
		`{"sheets":[{"name":"data"}]}`:                              `sheets[0].name: there is a sheet "data" already; to change it give its name in sheet`,
		`{"sheets":[{"name":"X"},{"name":"x"}]}`:                    `sheets[1].name: there is a sheet "x" already`,
		`{"sheets":[{"sheet":"Nope"}]}`:                             `sheets[0].sheet: there is no sheet "Nope"; the workbook has "Data", "Hidden", "Table"`,
		`{"sheets":[{"sheet":"Data"},{"sheet":"data"}]}`:            "sheets[1].sheet: this sheet has two entries",
		`{"sheets":[{"sheet":"Data","delete":true,"freeze":"A2"}]}`: "sheets[0].delete: a deleted sheet",
		`{"sheets":[{"sheet":"Table","delete":true}]}`:              "sheets[0].delete: this sheet holds a table",
		`{"sheets":[{"sheet":"Data","delete":true},{"sheet":"Table","hidden":true}]}`:                               "sheets: a workbook needs at least one sheet that is not hidden",
		`{"sheets":[{"sheet":"Data","hidden":true}]}`:                                                               `sheets: "Data" is the sheet the workbook opens on`,
		`{"sheets":[{"sheet":"Data","position":9}]}`:                                                                "sheets[0].position: there will be 3 sheets",
		`{"sheets":[{"sheet":"Data","cells":[{"at":"A:A","values":[[1]]}]}]}`:                                       "sheets[0].cells[0].at: one cell",
		`{"sheets":[{"sheet":"Data","cells":[{"at":"A1","values":[[{}]]}]}]}`:                                       "sheets[0].cells[0].values[0][0]: a number, text",
		`{"sheets":[{"sheet":"Data","cells":[{"at":"A1","values":[[1234567890123456]]}]}]}`:                         "sheets[0].cells[0].values[0][0]: a workbook keeps 15 significant digits",
		`{"sheets":[{"sheet":"Data","cells":[{"at":"B9","values":[[1]]}]}]}`:                                        "sheets[0].cells[0].values[0][0]: this cell is hidden in the merged area A9:B9",
		`{"sheets":[{"sheet":"Data","name":"New","cells":[{"at":"A1","values":[["=Data!B1"]]}]}]}`:                  `sheets[0].cells[0].values[0][0]: there is no sheet "Data" after this change; there will be "New"`,
		`{"sheets":[{"sheet":"Data","unmerge":["A1:B1"]}]}`:                                                         "sheets[0].unmerge[0]: A1:B1 is not one merged area",
		`{"sheets":[{"sheet":"Data","formats":[{"range":"A1"}]}]}`:                                                  "sheets[0].formats[0]: it changes nothing",
		`{"sheets":[{"sheet":"Data","formats":[{"range":"A1","color":"red"}]}]}`:                                    "sheets[0].formats[0].color: a colour is written #RRGGBB",
		`{"sheets":[{"sheet":"Data","formats":[{"range":"A:B","bold":true}]}]}`:                                     "sheets[0].formats[0].range: an area",
		`{"sheets":[{"sheet":"Data","charts":[{"type":"scatter","title":"x","data":"A1:B2","at":"D1"}]}]}`:          "sheets[0].charts[0].type: it is one of column, bar",
		`{"sheets":[{"sheet":"Data","charts":[{"type":"bar","data":"A1:B2","at":"D1"}]}]}`:                          "sheets[0].charts[0].title: title is required",
		`{"sheets":[{"sheet":"Data","charts":[{"type":"bar","title":"x","data":"A1:B2","at":"'Table'!D1"}]}]}`:      `sheets[0].charts[0].at: it is a cell of this entry's sheet, "Data"; to place a chart on "Table"`,
		`{"sheets":[{"sheet":"Data","charts":[{"type":"bar","title":"x","data":"Hidden!A1:B2","at":"D1"}]}]}`:       "sheets[0].charts[0].data: a chart can't be made on or from a hidden sheet",
		`{"sheets":[{"sheet":"Data","charts":[{"chart":3,"title":"x"}]}]}`:                                          `sheets[0].charts[0].chart: sheet "Data" has 2 charts, in this order: "Old", "Other"`,
		`{"sheets":[{"sheet":"Data","charts":[{"chart":1,"type":"pie"}]}]}`:                                         "sheets[0].charts[0].type: the type of an existing chart",
		`{"sheets":[{"sheet":"Data","charts":[{"type":"bar","title":"x","data":"A1:A6,D1:D5","at":"D1"}]}]}`:        "sheets[0].charts[0].data: the areas must be columns of the same rows",
		`{"sheets":[{"sheet":"Data","charts":[{"type":"bar","title":"x","data":"D1:D6,A1:A6","at":"D1"}]}]}`:        "sheets[0].charts[0].data: the areas must be columns of the same rows",
		`{"sheets":[{"sheet":"Data","charts":[{"type":"bar","title":"x","data":"A1:A6,Hidden!D1:D6","at":"D1"}]}]}`: "sheets[0].charts[0].data: an area is needed",
		`{"sheets":[{"sheet":"Data","charts":[{"type":"bar","title":"x","data":"A1:A6,","at":"D1"}]}]}`:             "sheets[0].charts[0].data: an area of this sheet is needed",
		`{"sheets":[{"name":"New","insert_rows":[{"before":1}]}]}`:                                                  "sheets[0].insert_rows[0]: a new sheet has nothing to move",
		`{"sheets":[{"sheet":"Data","delete":true,"delete_rows":["1"]}]}`:                                           "sheets[0].delete: a deleted sheet takes no other change",
		`{"sheets":[{"sheet":"Data","insert_rows":[{"before":"C"}]}]}`:                                              "sheets[0].insert_rows[0].before: say what they go in before",
		`{"sheets":[{"sheet":"Data","insert_rows":[{}]}]}`:                                                          "sheets[0].insert_rows[0].before: say what they go in before",
		`{"sheets":[{"sheet":"Data","insert_columns":[{"before":"C","count":0}]}]}`:                                 "sheets[0].insert_columns[0].count: 1 to 200",
		`{"sheets":[{"sheet":"Data","insert_columns":[{"before":3}]}]}`:                                             "sheets[0].insert_columns[0].before: say what they go in before",
		`{"sheets":[{"sheet":"Data","delete_rows":["7:5"]}]}`:                                                       "sheets[0].delete_rows[0]: rows are written 5 or 5:7",
		`{"sheets":[{"sheet":"Data","delete_rows":["1:2000"]}]}`:                                                    "sheets[0].delete_rows[0]: at most 1000",
		`{"sheets":[{"sheet":"Data","delete_columns":[null]}]}`:                                                     "sheets[0].delete_columns[0]: rows are written 5 or 5:7, columns C",
		`{"sheets":[{"sheet":"Data","delete_rows":["3:5","5:6"]}]}`:                                                 "sheets[0].delete_rows[1]: rows 5:6 are named in sheets[0].delete_rows[0] too",
		`{"sheets":[{"sheet":"Data","insert_rows":[{"before":4}],"delete_rows":["3:5"]}]}`:                          "sheets[0].insert_rows[0]: this place is deleted by sheets[0].delete_rows[0]",
		`{"sheets":[{"sheet":"Data","insert_rows":[{"before":4},{"before":4}]}]}`:                                   "sheets[0].insert_rows[0]: sheets[0].insert_rows[1] puts something in at the same place",
		`{"sheets":[{"sheet":"Hidden","charts":[{"chart":1,"delete":true}]}]}`:                                      "sheets[0].charts[0].chart: its sheet is hidden",
	} {
		_, err := planOf(t, outline(), request)
		var p *Problem
		if !errors.As(err, &p) || !strings.HasPrefix(p.Error(), want) {
			t.Errorf("%s\n got %v\nwant %s", request, err, want)
		}
	}
	fixed := outline()
	fixed.Fixed = "a pivot table"
	for _, request := range []string{`{"sheet":"Data","name":"X"}`, `{"sheet":"Data","position":2}`, `{"sheet":"Data","delete":true}`} {
		if _, err := planOf(t, fixed, `{"sheets":[`+request+`]}`); err == nil || !strings.Contains(err.Error(), "a pivot table") {
			t.Errorf("%s: %v", request, err)
		}
	}
}

// Only these commands ever reach the engine, whatever the request says.
func TestCommandsAreTheListedOnes(t *testing.T) {
	allowed := " home.insertSheet home.deleteSheet sheet.activate sheet.rename sheet.move sheet.hide sheet.unhide sheet.tabColor range.setValues view.freezePanes home.columnWidth " +
		"home.mergeCells home.unmergeCells home.numberFormat home.bold home.italic home.underline home.fontColor home.fillColor home.fontName home.fontSize home.alignLeft home.alignCenter " +
		"home.alignRight home.alignTop home.alignMiddle home.alignBottom home.wrapText home.borders insert.chart chart.set chart.selectData chart.move chart.delete "
	plan, err := planOf(t, outline(), `{"sheets":[
	 {"sheet":"Data","name":"D","position":2,"tab_color":"#112233","freeze":"B2","unmerge":["A9:B9"],"merge":["A20:B20"],"widths":[{"columns":"A","chars":9}],"cells":[{"at":"A1","values":[["=file.save()","--out"],[1]]}],
	  "formats":[{"range":"A1:B2","number":"0","bold":true,"italic":false,"underline":true,"color":"#000000","fill":"none","font":"Arial","size":10,"align":"center","valign":"center","wrap":true,"border":"all"},{"range":"A1","align":"left","valign":"top"},{"range":"A1","align":"right","valign":"bottom"}],
	  "charts":[{"chart":1,"delete":true},{"chart":2,"title":"T","at":"F1","move_to":"New"},{"type":"pie","title":"P","data":"A1:B3","at":"H1"}]},
	 {"sheet":"Hidden","hidden":false},{"sheet":"Table","hidden":true},{"name":"New"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Deleted) != 1 || plan.Deleted[0] != `chart "Old" on sheet "Data"` {
		t.Errorf("deleted %q", plan.Deleted)
	}
	gone, err := planOf(t, outline(), `{"sheets":[{"sheet":"Data","delete":true},{"sheet":"Hidden","hidden":false}]}`)
	if err != nil || strings.Join(gone.Deleted, "; ") != `sheet "Data"; chart "Old" on sheet "Data"; picture on sheet "Data"; chart "Other" on sheet "Data"` {
		t.Errorf("deleted %q, %v", gone.Deleted, err)
	}
	var ids []string
	for _, c := range plan.Commands {
		if !strings.Contains(allowed, " "+c.ID+" ") {
			t.Errorf("command %s", c.ID)
		}
		ids = append(ids, c.ID)
	}
	if last := strings.Join(ids[len(ids)-2:], " "); last != "sheet.activate sheet.hide" {
		t.Errorf("ends with %s", last)
	}
	// Charts are numbered as the workbook opens, across its sheets.
	if n := plan.Commands[4].Params["chart"]; plan.Commands[4].ID != "chart.set" || n != 2 {
		t.Errorf("%+v", plan.Commands[4])
	}
	s := plan.Change.Sheets
	if len(s) != 4 || s[0].Name != "Hidden" || s[1].Name != "D" || s[1].From != "Data" || s[3].Name != "New" || len(s[3].Charts) != 1 || s[3].Charts[0].Index != 2 || len(s[1].Charts) != 2 || s[1].Charts[0].Index != 1 {
		t.Errorf("%+v", s)
	}
}

type fakeEngine struct {
	run  func([]Command) ([]byte, error)
	kept []string
	busy error
}

func (f fakeEngine) Turn(context.Context) (func(), error) {
	if f.busy != nil {
		return nil, f.busy
	}
	return func() {}, nil
}

func (f fakeEngine) Run(_ context.Context, file []byte, commands []Command) ([]byte, error) {
	if f.run != nil {
		return f.run(commands)
	}
	return file, nil
}

func (f fakeEngine) Calculate(_ context.Context, file []byte, _ sheetresults.Report) ([]byte, sheetresults.Written, error) {
	return file, sheetresults.Written{Kept: f.kept}, nil
}

// An engine that did nothing, and one that refuses a command.
func TestApplyTrustsNoEngine(t *testing.T) {
	base := blankWorkbook(t)
	r, err := Parse(json.RawMessage(`{"sheets":[{"sheet":"Sheet1","freeze":"A2","cells":[{"at":"A1","values":[[1]]}]}]}`), anyFormula)
	if err != nil {
		t.Fatal(err)
	}
	busy := errors.New("busy")
	if _, err := r.Apply(t.Context(), fakeEngine{busy: busy, run: func([]Command) ([]byte, error) { t.Error("it ran out of turn"); return nil, nil }}, base); !errors.Is(err, busy) {
		t.Errorf("busy: %v", err)
	}
	var differs sheetproof.Differences
	if _, err := r.Apply(t.Context(), fakeEngine{}, base); !errors.As(err, &differs) {
		t.Errorf("nothing done: %v", err)
	}
	var p *Problem
	if _, err := r.Apply(t.Context(), fakeEngine{run: func([]Command) ([]byte, error) { return nil, &StepError{2, "no"} }}, base); !errors.As(err, &p) || p.Param != "sheets[0].freeze" || p.Why != "the engine refused it: no" {
		t.Errorf("refused: %v", err)
	}
	if _, err := r.Apply(t.Context(), fakeEngine{run: func([]Command) ([]byte, error) { return []byte("x"), nil }}, base); err == nil {
		t.Error("a file that is no workbook")
	}
}

// A change that is cancelled while the engine works is an error, never an empty
// success, also when nothing is sorted and when the sort has no result to check.
func TestApplyCancelled(t *testing.T) {
	base := blankWorkbook(t)
	for _, sheet := range []string{
		`{"sheet":"Sheet1","cells":[{"at":"A1","values":[[1]]}]}`,
		`{"sheet":"Sheet1","freeze":"A2"}`,
	} {
		r, err := Parse(json.RawMessage(`{"sheets":[`+sheet+`]}`), anyFormula)
		if err != nil {
			t.Fatal(err)
		}
		why := errors.New("the person stopped it")
		ctx, cancel := context.WithCancelCause(t.Context())
		out, err := r.Apply(ctx, fakeEngine{run: func([]Command) ([]byte, error) { cancel(why); return base, nil }}, base)
		if !errors.Is(err, why) || out.File != nil {
			t.Errorf("%s: %v, %d bytes", sheet, err, len(out.File))
		}
	}
	book := withSheetData(t, base, `<row r="1"><c r="A1"><v>7</v></c><c r="B1"><v>8</v></c></row><row r="2"><c r="A2"><v>1</v></c><c r="B2"><v>5</v></c></row><row r="3"><c r="A3"><v>2</v></c><c r="B3"><v>4</v></c></row>`)
	sorts, err := Parse(json.RawMessage(`{"sheets":[{"sheet":"Sheet1","sort":{"range":"A1:B3","header":false,"by":[{"column":"B"}]}}]}`), anyFormula)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	out, err := sorts.Apply(ctx, fakeEngine{run: func([]Command) ([]byte, error) { cancel(); return book, nil }}, book)
	if !errors.Is(err, context.Canceled) || out.File != nil {
		t.Errorf("a sort: %v, %d bytes", err, len(out.File))
	}
}

// Emptying the hidden cells of a merged area leaves its first cell, which shows.
func TestEmptyingInsideAMergedAreaKeepsItsFirstCell(t *testing.T) {
	plan, err := planOf(t, outline(), `{"sheets":[{"sheet":"Data","cells":[{"at":"B9","values":[[null,5]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	want := []sheetproof.Cell{{Col: 2, Row: 9}, {Col: 3, Row: 9, Value: 5.0}}
	if got := plan.Change.Sheets[0].Cells; !reflect.DeepEqual(got, want) {
		t.Errorf("%+v", got)
	}
	if len(plan.Areas) != 1 || plan.Areas[0] != "'Data'!B9:C9" {
		t.Errorf("written %q", plan.Areas)
	}
	if _, err := planOf(t, outline(), `{"sheets":[{"sheet":"Data","cells":[{"at":"B9","values":[[5]]}]}]}`); err == nil || !strings.Contains(err.Error(), "hidden in the merged area A9:B9") {
		t.Errorf("a value in a hidden cell: %v", err)
	}
}

// Agents put a field of an entry beside sheets.
func TestAFieldBesideSheetsGoesIntoTheOnlyEntry(t *testing.T) {
	want, err := planOf(t, outline(), `{"sheets":[{"sheet":"Data","cells":[{"at":"A1","values":[[12345678901234.5]]}],"formats":[{"range":"A1","bold":true}],"freeze":"A2"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, request := range []string{
		`{"sheets":[{"sheet":"Data","cells":[{"at":"A1","values":[[12345678901234.5]]}]}],"formats":[{"range":"A1","bold":true}],"freeze":"A2"}`,
		`{"charts":[],"widths":null,"merge":[ ],"sheets":[{"sheet":"Data","cells":[{"at":"A1","values":[[12345678901234.5]]}],"formats":[{"range":"A1","bold":true}],"freeze":"A2"}]}`,
	} {
		got, err := planOf(t, outline(), request)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v\n got %+v\nwant %+v", request, err, got, want)
		}
	}
	for request, why := range map[string]string{
		`{"sheets":[{"sheet":"Data"},{"sheet":"Table"}],"formats":[{"range":"A1","bold":true}]}`:                      `formats: it belongs into the entry of its sheet`,
		`{"formats":[{"range":"A1","bold":true}]}`:                                                                    `formats: it belongs into the entry of its sheet`,
		`{"sheets":[{"sheet":"Data","formats":[{"range":"A1","bold":true}]}],"formats":[{"range":"B1","bold":true}]}`: `formats: sheets[0] has it too`,
		`{"sheets":[{"sheet":"Data"}],"delete":true}`:                                                                 `it has no field "delete"`,
		`{"sheets":[{"sheet":"Data"}],"charts":[{"chart":1,"delete":true}]}`:                                          `charts: it is not read here`,
		`{"sheets":[{"sheet":"Data"}],"charts":[{"chart":2,"title":"x"},{"chart":1,"DELETE":true}]}`:                  `charts: it is not read here`,
		`{"sheets":[{"sheet":"Data"}],"charts":[{"chart":1,"delete":"yes"}]}`:                                         `charts: it is not read here`,
		`{"sheets":[{"delete":true}],"sheet":"Data"}`:                                                                 `sheet: it is not read here`,
		`{"sheets":[{"sheet":"Data"}],"name":"X"}`:                                                                    `name: it is not read here`,
		`{"sheets":[{"sheet":"Data"}],"position":2}`:                                                                  `position: it is not read here`,
		`{"sheets":[{"sheet":"Data"}],"hidden":true}`:                                                                 `hidden: it is not read here`,
		`{"sheets":[{"sheet":"Data"}],"unmerge":["A9:B9"]}`:                                                           `unmerge: it is not read here`,
		`{"sheets":[{"sheet":"Data"}],"cells":[{"at":"A1","values":[[null]]}]}`:                                       `cells: it is not read here`,
		`{"sheets":[{"sheet":"Data","Formats":[{"range":"A1","bold":true}]}],"formats":[{"range":"B1","bold":true}]}`: `formats: sheets[0] has it too`,
		`{"sheets":[{"sheet":"Data","delete":true}],"formats":[{"range":"A1","bold":true}]}`:                          `a deleted sheet takes no other change`,
		`{"sheets":[{"sheet":"Data"}],"delete_rows":["3"]}`:                                                           `delete_rows: it is not read here`,
		`{"sheets":[{"sheet":"Data"}],"DELETE_ROWS":["3"]}`:                                                           `it has no field "DELETE_ROWS"`,
		`{"sheets":[{"sheet":"Data"}],"insert_rows":[{"before":3}]}`:                                                  `insert_rows: it is not read here`,
		`{"sheets":[{"sheet":"Data"}],"colour":"red"}`:                                                                `it has no field "colour"`,
	} {
		if _, err := planOf(t, outline(), request); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v, want %s", request, err, why)
		}
	}
}

// Runs go from the end of the sheet to its start, rows before columns, so that
// each one's numbers still hold when its turn comes.
func TestLinesGoFromTheEnd(t *testing.T) {
	r, err := Parse(json.RawMessage(`{"sheets":[{"sheet":"Data","insert_columns":[{"before":"b"}],"insert_rows":[{"before":3},{"before":9,"count":2}],"delete_rows":["$9",5],"delete_columns":["D:E"]}]}`), anyFormula)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range r.sheets[0].lines {
		what := "+"
		if l.Delete {
			what = "-"
		}
		got = append(got, what+l.Range())
	}
	if s := strings.Join(got, " "); s != "-9:9 +9:10 -5:5 +3:3 -D:E +B:B" {
		t.Error(s)
	}
}
