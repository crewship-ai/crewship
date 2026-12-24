package sheetproof

import (
	"strings"
	"testing"
)

// listBook is a list with a total, and what reads it.
func listBook(t *testing.T) map[string]string {
	return edit(t, simpleBook(t),
		s1, `<sheetProtection sheet="1" password="C7B2"/><autoFilter ref="A1:C4"/>`, ``,
		s1, `<hyperlink ref="D2" location="Data!A1"/>`, ``,
		s1, `<legacyDrawing r:id="rId1"/>`, ``, "xl/worksheets/_rels/sheet1.xml.rels", "", relsXML("rId2|hyperlink|https://example.com/a|x"),
		"xl/comments1.xml", "", "", "xl/drawings/vmlDrawing1.vml", "", "",
		ct, `<Override PartName="/xl/comments1.xml" ContentType="`+cs+`comments+xml"/>`, ``,
		s1, `<row r="4"><c r="A4"/><c r="B4" s="0"/></row>`, `<row r="4"><c r="B4" s="0"><v>1</v></c></row>`)
}

func TestShift(t *testing.T) {
	shift := func(parts map[string]string, l ...Lines) (*book, []Moved, error) {
		b, err := readBook(t.Context(), pack(t, parts))
		if err != nil {
			t.Fatal(err)
		}
		moved, err := b.shift(t.Context(), map[string][]Lines{"Data": l})
		return b, moved["Data"], err
	}
	formula := func(b *book, sheet int, at string) string {
		r, _ := parseRef(at)
		if c := b.sheets[sheet].cells[r]; c != nil && c.formula != nil {
			return c.formula.text
		}
		return ""
	}

	// Two rows above the total: whatever ends in the last item takes them in.
	b, moved, err := shift(listBook(t), Lines{At: 5, Count: 2})
	if err != nil {
		t.Fatal(err)
	}
	if formula(b, 0, "B7") != "SUM(B2:B6)" || formula(b, 1, "A1") != "Data!B7*2" || b.sheets[0].cells[ref{2, 4}].value != "n:1" || b.sheets[0].cells[ref{2, 6}] != nil && b.sheets[0].cells[ref{2, 6}].value != "" {
		t.Errorf("%s, %s", formula(b, 0, "B7"), formula(b, 1, "A1"))
	}
	var said []string
	for _, s := range moved[0].Extended {
		said = append(said, s.String())
	}
	if got := strings.Join(said, "; "); moved[0].Last != 4 || !strings.Contains(got, "the formula in 'Data'!B7") || !strings.Contains(got, `the name "Trzby"`) || !strings.Contains(got, `chart "Tržby" on sheet "Přehled"`) || !strings.Contains(got, "the conditional format of 'Data'!B2:B6") {
		t.Errorf("last %d, %s", moved[0].Last, got)
	}
	for _, d := range b.names {
		if d.name == "Trzby" && d.text != "Data!$B$2:$B$6" || d.name == "_xlnm.Print_Area" && d.text != "Data!$A$1:$C$7" {
			t.Errorf("%s is %s", d.name, d.text)
		}
	}
	// One of them put in elsewhere is no part of the list.
	for _, l := range []Lines{{At: 6, Count: 1}, {At: 3, Count: 1}, {Columns: true, At: 3, Count: 1}} {
		if _, moved, err := shift(listBook(t), l); err != nil || moved[0].Last != 0 || len(moved[0].Extended) > 0 {
			t.Errorf("%s: %v %+v", l, err, moved)
		}
	}
	// Later runs move what the earlier ones named.
	if _, moved, err := shift(listBook(t), Lines{At: 5, Count: 1}, Lines{At: 3, Count: 2}, Lines{Columns: true, At: 2, Count: 1}); err != nil || moved[0].Extended[0].String() != "the formula in 'Data'!C8" {
		t.Errorf("%v %+v", err, moved)
	}

	for name, c := range map[string]struct {
		lines Lines
		edits []string
		why   string
	}{
		"total":           {Lines{Delete: true, At: 5, Count: 1}, nil, "'Přehled'!A1 reads cells that would be gone"},
		"whole list":      {Lines{Delete: true, At: 2, Count: 3}, nil, "reads cells that would be gone"},
		"frozen":          {Lines{At: 1, Count: 1}, nil, "kept in view"},
		"text address":    {Lines{At: 9, Count: 1}, []string{s1, `<f>1+6</f>`, `<f>INDIRECT("A1")</f>`}, "builds an address from text"},
		"page break":      {Lines{At: 3, Count: 1}, []string{s1, `<pageSetup orientation="landscape"/>`, `<pageSetup orientation="landscape"/><rowBreaks count="1"><brk id="4" man="1"/></rowBreaks>`}, "page break"},
		"printed heading": {Lines{Columns: true, At: 1, Count: 1}, []string{wb, `<definedName name="Trzby">`, `<definedName name="_xlnm.Print_Titles" localSheetId="0">Data!$A:$A</definedName><definedName name="Trzby">`}, "printed on every page"},
		"link to a cell":  {Lines{At: 3, Count: 1}, []string{s1, `<hyperlink ref="D1" r:id="rId2"/>`, `<hyperlink ref="D1" r:id="rId2"/><hyperlink ref="A9" location="Data!B5"/>`}, "leads to Data!B5"},
		"list and total":  {Lines{Delete: true, At: 2, Count: 4}, nil, "it would lose the cells it reads"},
		"several sheets":  {Lines{At: 3, Count: 1}, []string{s1, `<f>1+6</f>`, `<f>SUM(Data:Přehled!A1)</f>`}, "over several sheets"},
		"no such line":    {Lines{At: 1048576, Count: 2}, nil, "no such lines"},
	} {
		if _, _, err := shift(edit(t, listBook(t), c.edits...), c.lines); err == nil || !strings.Contains(err.Error(), c.why) {
			t.Errorf("%s: %v, want %s", name, err, c.why)
		}
	}
	// A note, and what holds a sheet in place.
	noted := edit(t, simpleBook(t), s1, `<autoFilter ref="A1:C4"/>`, ``, s1, `<hyperlink ref="D2" location="Data!A1"/>`, ``)
	if _, _, err := shift(noted, Lines{At: 2, Count: 1}); err == nil || !strings.Contains(err.Error(), "cell B2 has a note") {
		t.Errorf("note: %v", err)
	}
	pivot := edit(t, full(), wb, `<workbookProtection lockStructure="1"/>`, ``, wb, `<externalReferences><externalReference r:id="rId7"/></externalReferences>`, ``)
	if _, _, err := shift(pivot, Lines{At: 9, Count: 1}); err == nil || !strings.Contains(err.Error(), "a pivot table") {
		t.Errorf("pivot: %v", err)
	}
}
