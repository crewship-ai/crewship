package sheetresults

import (
	"fmt"
	"maps"
	"slices"
	"testing"
)

// Naming says yes only where the text of the formulas shows that the cell is read.
func TestNaming(t *testing.T) {
	const names = `<definedNames><definedName name="Prices">'Q4 &amp; more'!$A$2:$A$9</definedName><definedName name="Third">INDEX('Q4 &amp; more'!$A$2:$A$9,3)</definedName><definedName name="All">SUM(Prices)</definedName></definedNames>`
	formulas := map[string]bool{
		"A2*2": true, "SUM(A1:A9)": true, "SUM(T[n])": true, "SUM(Prices)": true, "All+1": true, "ROUND(SUM(A1:A9)/3,2)": true, `COUNTIF(A1:A9,"&lt;&gt;x")`: true, "SUMPRODUCT((MOD(A1:A9,2)=0)*1)": true, "SUM((A1:A9))": true, "SUM(A1,A2)": true,
		"SUM(T[m])": false, "SUM(T[[#All],[n]])": false, "OFFSET(A2,1,0)": false, "INDEX(T[n],3)": false, "INDEX(Prices,3)": false, "INDEX(A1:A9,3)": false, "INDEX(A1:A9,1)": false, "Third": false, "SUM(Third)": false,
		"VLOOKUP(1,A1:B9,2)": false, "HLOOKUP(1,A1:B9,2)": false, "XLOOKUP(1,A1:A9,B1:B9)": false, "LOOKUP(1,A1:A9)": false, "MATCH(1,A1:A9,0)": false, "CHOOSE(1,A1,A2)": false, "FILTER(A1:A9,A1:A9)": false, "SUM(INDEX(A1:A9,3))": false,
		"SUM(A1:A9)+INDEX(A1:A9,3)": false, "IF(A2,1,2)": false, "SUM(A1:A9)+IF(TRUE,1,2)": false, "NEWFUNCTION(A2)": false, "A1:A9": false, "A1:A9*2": false, "Prices": false, "ABS(A1:A9)": false, "SUM(1)+A1:A9": false, "SUM(1)+(A1:A9)": false,
	}
	list := slices.Sorted(maps.Keys(formulas))
	cells := ""
	for i, f := range list {
		cells += fmt.Sprintf(`<row r="%d"><c r="D%d"><f>%s</f><v>1</v></c><c r="E%d"><f>D%d+1</f><v>1</v></c></row>`, i+20, i+20, f, i+20, i+20)
	}
	yes, err := Naming(t.Context(), testFile(t, names, cells), []Cell{{Sheet: "Q4 & more", Column: 1, Row: 2}}, []Column{
		{Table: "T", Name: "n", Sheet: "Q4 & more", Left: 1, Top: 2, Right: 1, Bottom: 9}, {Table: "T", Name: "m", Sheet: "Q4 & more", Left: 2, Top: 2, Right: 2, Bottom: 9},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, f := range list {
		if own, reader := yes("Q4 & more", fmt.Sprint("D", i+20)), yes("Q4 & more", fmt.Sprint("E", i+20)); own != formulas[f] || reader != own {
			t.Errorf("%s: %v, its reader %v", f, own, reader)
		}
	}
}
