package sheetedit

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

func TestPrintIsPlanned(t *testing.T) {
	plan, err := planOf(t, outline(), `{"sheets":[{"sheet":"Data","name":"O'Brien a syn","print":{"orientation":"landscape","paper":"A4","fit":"width","area":"a1:d40","repeat_rows":"$1:$2"}},
	 {"sheet":"Hidden","print":{"orientation":"portrait","fit":"off","area":"none","repeat_rows":"none"}},{"name":"New","print":{"fit":"page","paper":"default","area":"$b:D","repeat_rows":"1"}},{"sheet":"Table","print":{}}]}`)
	if err != nil {
		t.Fatal(err)
	}
	var said []string
	for _, c := range plan.Commands {
		if strings.HasPrefix(c.ID, "pageLayout.") {
			text, _ := json.Marshal(c.Params)
			said = append(said, c.param+" "+c.ID+" "+string(text))
		}
	}
	want := `sheets[0].print.orientation pageLayout.pageSetup {"orientation":"landscape","sheet":"O'Brien a syn"}
sheets[0].print.paper pageLayout.pageSetup {"paper":"A4","sheet":"O'Brien a syn"}
sheets[0].print.fit pageLayout.pageSetup {"fitHeight":0,"fitWidth":1,"sheet":"O'Brien a syn"}
sheets[0].print.area pageLayout.pageSetup {"printArea":"A1:D40","sheet":"O'Brien a syn"}
sheets[0].print.repeat_rows pageLayout.pageSetup {"sheet":"O'Brien a syn","titleRows":"1:2"}
sheets[1].print.orientation pageLayout.pageSetup {"orientation":"portrait","sheet":"Hidden"}
sheets[1].print.fit pageLayout.pageSetup {"fitToPage":false,"sheet":"Hidden"}
sheets[1].print.area pageLayout.pageSetup {"printArea":"","sheet":"Hidden"}
sheets[1].print.repeat_rows pageLayout.pageSetup {"sheet":"Hidden","titleRows":""}
sheets[2].print.paper pageLayout.pageSetup {"paper":"Letter","sheet":"New"}
sheets[2].print.fit pageLayout.pageSetup {"fitHeight":1,"fitWidth":1,"sheet":"New"}
sheets[2].print.area pageLayout.pageSetup {"printArea":"B:D","sheet":"New"}
sheets[2].print.repeat_rows pageLayout.pageSetup {"sheet":"New","titleRows":"1:1"}`
	if got := strings.Join(said, "\n"); got != want {
		t.Errorf("%s", got)
	}
	if s := plan.Change.Sheets; s[0].Print == nil || s[1].Print == nil || s[2].Print != nil || s[3].Print == nil {
		t.Errorf("%+v", s)
	}
}

func TestPrintRefusals(t *testing.T) {
	for print, want := range map[string]string{
		`{"orientation":"sideways"}`: ".orientation",
		`{"paper":"B5"}`:             ".paper",
		`{"fit":"height"}`:           ".fit",
		`{"area":"A1:B2,D1:E2"}`:     ".area",
		`{"area":"Data!A1:B2"}`:      ".area",
		`{"area":"D:A"}`:             ".area: no such columns",
		`{"area":"1:4"}`:             ".area",
		`{"paper":"Letter"}`:         ".paper",
		`{"repeat_rows":"A"}`:        ".repeat_rows: rows are needed",
		`{"repeat_rows":"3:1"}`:      ".repeat_rows: no such rows",
		`{"repeat_rows":"1048577"}`:  ".repeat_rows: no such rows",
		`{"repeat_rows":"1:21"}`:     ".repeat_rows: at most 20",
		`{"margins":1}`:              ": it has no field",
	} {
		_, err := planOf(t, outline(), `{"sheets":[{"sheet":"Data","print":`+print+`}]}`)
		var p *Problem
		if !errors.As(err, &p) || !strings.HasPrefix(p.Error(), "sheets[0].print"+want) {
			t.Errorf("%s: %v", print, err)
		}
	}
	for request, want := range map[string]string{
		`{"sheet":"Data","delete":true,"print":{"fit":"page"}}`: "sheets[0].print: a deleted sheet",
	} {
		if _, err := planOf(t, outline(), `{"sheets":[`+request+`]}`); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%s: %v", request, err)
		}
	}
	_, err := planOf(t, outline(), `{"sheets":[{"name":"a, b","print":{"area":"A:B"}}]}`)
	if err == nil || !strings.HasPrefix(err.Error(), "sheets[0].print.area: a sheet with a comma") {
		t.Errorf("a comma: %v", err)
	}
	protected := outline()
	protected.Sheets[0].Locks.On = true
	_, err = planOf(t, protected, `{"sheets":[{"sheet":"Data","print":{"fit":"page"}}]}`)
	var p *Problem
	if !errors.As(err, &p) || !p.Locked || p.Param != "sheets[0].print" {
		t.Errorf("a protected sheet: %v", err)
	}
}

func TestPrintedInWords(t *testing.T) {
	for want, s := range map[string]sheetproof.Printed{
		"portrait, on the paper of the program that prints":                                                                         {Fit: sheetproof.FitOff},
		"landscape, A4, one page wide, only A1:D40, which leaves out cells that hold something: tell the person, on every page 1:1": {Landscape: true, Paper: "9", Fit: sheetproof.FitWidth, Area: "A1:D40", Titles: "1:1", Outside: true},
		"portrait, another paper size, all on one page":                                                                             {Paper: "13", Fit: sheetproof.FitPage},
	} {
		if got := prints(s); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}
