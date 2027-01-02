package sheetresults

import (
	"archive/zip"
	"bytes"
	"testing"
)

func TestReadersAndStoredCells(t *testing.T) {
	var out bytes.Buffer
	z := zip.NewWriter(&out)
	for name, text := range map[string]string{
		"_rels/.rels":                `<Relationships><Relationship Id="r" Type="x/officeDocument" Target="xl/workbook.xml"/></Relationships>`,
		"xl/workbook.xml":            `<workbook xmlns:r="r"><sheets><sheet name="It's" r:id="a"/><sheet name="Sum" r:id="b"/></sheets><definedNames><definedName name="Ceny">'It''s'!$C$1:$C$9</definedName></definedNames></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships><Relationship Id="a" Type="x/worksheet" Target="worksheets/a.xml"/><Relationship Id="b" Type="x/worksheet" Target="worksheets/b.xml"/></Relationships>`,
		"xl/worksheets/a.xml":        `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1" t="s"><v>0</v></c><c><v>1500</v></c><c r="C1" t="inlineStr"><is><t>1,5</t></is></c><c r="D1"><f t="shared" si="0" ref="D1:D3">A1*2</f><v>0</v></c></row><row r="3"><c r="A3"/><c r="D3"><f t="shared" si="0"/><v>0</v></c></row></sheetData></worksheet>`,
		"xl/worksheets/b.xml":        `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1"><f>SUM('It''s'!B:B)+INDIRECT("A9")</f><v>0</v></c><c r="B1"><f>SUM(Ceny)</f><v>0</v></c></row></sheetData></worksheet>`,
	} {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	at := func(column, row int) Cell { return Cell{"it's", column, row} }
	cells := []Cell{at(1, 1), at(1, 3), at(2, 7), at(3, 1), at(9, 9)}
	got, err := Readers(t.Context(), out.Bytes(), cells, func(Cell, string) bool { return true })
	if err != nil || len(got) != 4 {
		t.Fatalf("%v %v", got, err)
	}
	for c, want := range map[Cell]Cell{at(1, 1): {"It's", 4, 1}, at(1, 3): {"It's", 4, 3}, at(2, 7): {"Sum", 1, 1}, at(3, 1): {"Sum", 2, 1}} {
		if got[c].Cell != want {
			t.Errorf("%v is read by %v, want %v", c, got[c], want)
		}
	}
	if none, err := Readers(t.Context(), out.Bytes(), cells, func(Cell, string) bool { return false }); err != nil || len(none) != 0 {
		t.Errorf("%v %v", none, err)
	}
	stored, err := StoredIn(out.Bytes(), append(cells, at(2, 1), at(4, 1)))
	if err != nil || len(stored) != 3 || !stored[at(1, 1)].Text || !stored[at(3, 1)].Text || stored[at(2, 1)] != (Stored{Value: "1500"}) {
		t.Errorf("%v %v", stored, err)
	}
}
