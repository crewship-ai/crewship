package sheetresults

import (
	"strings"
	"testing"
)

// Naming says yes only where the text of the formulas shows it.
func TestNaming(t *testing.T) {
	const cells = `<row r="1"><c r="A1"><v>1</v></c><c r="B1"><f>A2*2</f><v>1</v></c><c r="C1"><f>B1+1</f><v>1</v></c><c r="D1"><f>OFFSET(A1,1,0)</f><v>1</v></c><c r="E1"><f>D1+1</f><v>1</v></c><c r="F1"><f>SUM(T[n])</f><v>1</v></c>` +
		`<c r="G1"><f>SUM(T[m])</f><v>1</v></c><c r="H1"><f>SUM(T[[#All],[n]])</f><v>1</v></c><c r="I1"><f>D1+B1</f><v>1</v></c><c r="J1"><f>F1</f><v>1</v></c></row>`
	yes, err := Naming(t.Context(), testFile(t, "", cells), []Cell{{Sheet: "Q4 & more", Column: 1, Row: 2}}, []Column{
		{Table: "T", Name: "n", Sheet: "Q4 & more", Left: 1, Top: 2, Right: 1, Bottom: 9}, {Table: "T", Name: "m", Sheet: "Q4 & more", Left: 2, Top: 2, Right: 2, Bottom: 9},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, at := range strings.Fields("A1 B1 C1 D1 E1 F1 G1 H1 I1 J1") {
		if yes("Q4 & more", at) {
			got = append(got, at)
		}
	}
	if s := strings.Join(got, " "); s != "B1 C1 F1 I1 J1" {
		t.Errorf("found %s", s)
	}
}
