//go:build real_gridcraft_engine

package server

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
)

// Every kind of rule, saved by the engine and compared with the saved file by
// the edit itself; then changed, moved by rows and taken off.
func TestRealEngineConditionalFormatsAndValidations(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	base, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","name":"Data","cells":[{"at":"A1","values":[["Stav","Kč","Kdy","Jméno"],["Hotovo",100,45000,"Žaneta"],["Čeká",250,45100,"Čeněk"],["Hotovo",900,45200,"Žaneta"],["Čeká",40,45300,"Ota"]]}]},{"name":"Seznam","cells":[{"at":"A1","values":[["Hotovo"],["Čeká"]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{
		`"range":"B2:B5","when":"greater","value":200,"fill":"#FFC7CE"`,
		`"range":"B2:B5","when":"between","value":50,"to":300,"bold":true`,
		`"range":"B2:B5","when":"not_equal","value":100,"color":"#9C0006"`,
		`"range":"A2:A5","when":"contains","value":"Ček","fill":"#FFEB9C"`,
		`"range":"D2:D5","when":"duplicate","italic":true`,
		`"range":"B2:B5","when":"top","value":2,"fill":"#C6EFCE"`,
		`"range":"B2:B5","when":"bottom","value":10,"percent":true,"fill":"#C6EFCE"`,
		`"range":"A2:D5","when":"formula","value":"=$B2>200","fill":"#C6EFCE"`,
		`"range":"B2:B5","when":"scale","colors":["#FFFFFF","#63BE7B"]`,
	} {
		if _, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Data","conditional_formats":[{`+rule+`}]}]}`); err != nil {
			t.Errorf("%s: %v", rule, err)
		}
	}
	for _, limit := range []string{
		`"range":"A2:A5","allow":"list","items":["Hotovo","Čeká"]`,
		`"range":"A2:A5","allow":"list","items":["Ano"]`,
		`"range":"A2:A5","allow":"list","from":"Seznam!A1:A2","error":"Vyberte ze seznamu."`,
		`"range":"B2:B5","allow":"whole","is":"between","value":1,"to":1000,"message":"Celé koruny"`,
		`"range":"B2:B5","allow":"decimal","is":"greater","value":0.5`,
		`"range":"C2:C5","allow":"date","is":"greater_or_equal","value":"2023-01-01"`,
		`"range":"D2:D5","allow":"text_length","is":"less_or_equal","value":30`,
	} {
		if _, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Data","validations":[{`+limit+`}]}]}`); err != nil {
			t.Errorf("%s: %v", limit, err)
		}
	}
	both, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Data","conditional_formats":[{"range":"B2:B5","when":"greater","value":200,"fill":"#FFC7CE"},{"range":"B2:B5","when":"greater","value":50,"bold":true}],"validations":[{"range":"A2:A5","allow":"list","items":["Hotovo","Čeká"]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	// Rows put into the list take its rules along, and a value is written there.
	more, err := editWorkbook(t, e, both.File, `{"sheets":[{"sheet":"Data","insert_rows":[{"before":4}],"cells":[{"at":"A4","values":[["Čeká",300,45150,"Eva"]]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if sheet := zipParts(t, more.File, "xl/worksheets/sheet1"); strings.Count(sheet, "<cfRule ") != 2 || !strings.Contains(sheet, `sqref="B2:B6"`) || !strings.Contains(sheet, "A2:A6") {
		t.Errorf("after a row: %s", sheet)
	}
	gone, err := editWorkbook(t, e, more.File, `{"sheets":[{"sheet":"Data","conditional_formats":[{"range":"B2:B6","clear":true}],"validations":[{"range":"A2:A6","clear":true}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if sheet := zipParts(t, gone.File, "xl/worksheets/sheet1"); strings.Contains(sheet, "<cfRule") || strings.Contains(sheet, "<dataValidation ") {
		t.Errorf("not taken off: %s", sheet)
	}
}

// A rule over several columns whose formula names its column without a dollar: each
// cell is judged by its own column, also after a column and a row are put in.
func TestRealEngineRuleWithARelativeColumn(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	base, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","name":"Data","cells":[{"at":"A1","values":[["Q1","Q2","Q3"],[100,200,300],[10,250,30]]}],"conditional_formats":[{"range":"A2:C3","when":"formula","value":"=A2>150","fill":"#FFC7CE"}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	for change, want := range map[string]string{
		"":                                  `sqref="A2:C3" A2`,
		`"insert_columns":[{"before":"B"}]`: `sqref="A2:D3" A2`,
		`"insert_columns":[{"before":"A"}]`: `sqref="B2:D3" B2`,
		`"insert_rows":[{"before":3}]`:      `sqref="A2:C4" A2`,
		`"delete_columns":["B"]`:            `sqref="A2:B3" A2`,
	} {
		file := base.File
		if change != "" {
			out, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Data",`+change+`}]}`)
			if err != nil {
				t.Errorf("%s: %v", change, err)
				continue
			}
			file = out.File
		}
		area, first, _ := strings.Cut(want, " ")
		if sheet := zipParts(t, file, "xl/worksheets/sheet1"); strings.Count(sheet, "<cfRule ") != 1 || !strings.Contains(sheet, area+"><cfRule ") || !strings.Contains(sheet, "<formula>"+first+"&gt;150</formula>") {
			t.Errorf("%s: want %s, %s", change, want, sheet)
		}
	}
	if _, err := editWorkbook(t, e, base.File, `{"sheets":[{"sheet":"Data","conditional_formats":[{"range":"B2:B3","clear":true}]}]}`); err == nil {
		t.Error("the rule was taken off one of its columns")
	}
}
