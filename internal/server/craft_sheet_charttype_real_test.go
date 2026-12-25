//go:build real_gridcraft_engine

package server

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
)

// A chart becomes every other type and keeps its data, title and place, also
// together with other data, and in a second change of the saved file.
func TestRealEngineChangesTheTypeOfAChart(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	made, err := editWorkbook(t, e, blank, `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[["Měsíc","Tržby","Náklady"],["Leden",10,7],["Únor",20,11],["Březen",15,9]]}],"charts":[{"type":"column","title":"Tržby","data":"A1:B4","at":"E2"}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	file := made.File
	for _, step := range []struct{ change, holds string }{
		{`"type":"line"`, "<c:lineChart>"},
		{`"type":"bar"`, `<c:barDir val="bar"/>`},
		{`"type":"area","data":"A1:C4"`, "$C$2:$C$4"},
		{`"type":"column","title":"Tržby a náklady"`, "Tržby a náklady"},
	} {
		out, err := editWorkbook(t, e, file, `{"sheets":[{"sheet":"Sheet1","charts":[{"chart":1,`+step.change+`}]}]}`)
		if err != nil {
			t.Fatalf("%s: %v", step.change, err)
		}
		if parts := chartParts(t, out.File); !strings.Contains(parts, step.holds) {
			t.Errorf("%s: no %s", step.change, step.holds)
		}
		file = out.File
	}
	if _, err := editWorkbook(t, e, file, `{"sheets":[{"sheet":"Sheet1","charts":[{"chart":1,"type":"pie"}]}]}`); err == nil || !strings.Contains(err.Error(), "sheets[0].charts[0].type") {
		t.Errorf("two series as a pie: %v", err)
	}
	for _, kind := range []string{"pie", "doughnut"} {
		if _, err := editWorkbook(t, e, made.File, `{"sheets":[{"sheet":"Sheet1","charts":[{"chart":1,"type":"`+kind+`"}]}]}`); err != nil {
			t.Errorf("%s: %v", kind, err)
		}
	}
}
