package sheetproof

import (
	"regexp"
	"slices"
	"strconv"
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

	// A new first item, or a row under an empty one, is not counted either. The
	// total in B5 reads B2:B3 or B2:B4; what the row above it holds decides.
	empty := func(parts map[string]string) map[string]string {
		return edit(t, parts, s1, `<c r="B4" s="0"><v>1</v></c>`, `<c r="B4" s="0"/>`)
	}
	for name, c := range map[string]struct {
		parts   map[string]string
		formula string
		at      int
		want    string
	}{
		"first item":         {listBook(t), "SUM(B2:B4)", 2, "'Data'!B6"},
		"inside the list":    {listBook(t), "SUM(B2:B4)", 3, ""},
		"under an empty row": {empty(listBook(t)), "SUM(B2:B3)", 5, `'Data'!B6; chart "Tržby" on sheet "Přehled"; the name "Trzby"`},
		"a part of a list":   {listBook(t), "SUM(B2:B3)", 5, `chart "Tržby" on sheet "Přehled"; the name "Trzby"`},
		"one cell":           {listBook(t), "B2*2", 2, ""},
	} {
		_, moved, err := shift(edit(t, c.parts, s1, "<f>SUM(B2:B4)</f>", "<f>"+c.formula+"</f>"), Lines{At: c.at, Count: 1})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var short []string
		for _, s := range moved[0].Short {
			short = append(short, s.String())
		}
		if got := strings.Join(short, "; "); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}

	// A new column right before a total of the row: the total does not count it,
	// and the answer says so. A total further right is not
	// found; the guide says that too.
	for formula, want := range map[string]string{`SUM(A5:B5)`: "'Data'!D5", `SUM($A$5:$B5)`: "'Data'!D5", `SUM(A5,B5)`: "'Data'!D5", `SUM(B2:B3)`: "", `SUM(A5:A5)`: ""} {
		_, moved, err := shift(edit(t, listBook(t), s1, `<f>1+6</f>`, `<f>`+formula+`</f>`), Lines{Columns: true, At: 3, Count: 1})
		got := ""
		if err == nil && len(moved[0].Short) > 0 {
			got = moved[0].Short[0].String()
		}
		if err != nil || got != want {
			t.Errorf("%s: %v, %q, want %q", formula, err, got, want)
		}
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
		"printed heading": {Lines{Columns: true, Delete: true, At: 1, Count: 1}, []string{wb, `<definedName name="Trzby">`, `<definedName name="_xlnm.Print_Titles" localSheetId="0">Data!$A:$A</definedName><definedName name="Trzby">`}, "printed on every page"},
		"link to a cell":  {Lines{At: 3, Count: 1}, []string{s1, `<hyperlink ref="D1" r:id="rId2"/>`, `<hyperlink ref="D1" r:id="rId2"/><hyperlink ref="A9" location="Data!B5"/>`}, "leads to Data!B5"},
		"list and total":  {Lines{Delete: true, At: 2, Count: 4}, nil, "it would lose the cells it reads"},
		"several sheets":  {Lines{At: 3, Count: 1}, []string{s1, `<f>1+6</f>`, `<f>SUM(Data:Přehled!A1)</f>`}, "over several sheets"},
		"no such line":    {Lines{At: 1048576, Count: 2}, nil, "no such lines"},
	} {
		if _, _, err := shift(edit(t, listBook(t), c.edits...), c.lines); err == nil || !strings.Contains(err.Error(), c.why) {
			t.Errorf("%s: %v, want %s", name, err, c.why)
		}
	}
	// A rule that compares each cell with one beside it is written once for all
	// of them, from the first cell.
	for name, c := range map[string]struct {
		area, rule string
		l          Lines
		refused    bool
	}{
		"between the first cell and the one above": {"B2:B4", "B2=B1", Lines{At: 2, Count: 1}, true},
		"between it and the one below":             {"B2:B4", "B2=B3", Lines{At: 3, Count: 1}, true},
		"further down":                             {"B2:B4", "B2=B1", Lines{At: 4, Count: 1}, false},
		"above both":                               {"B3:B4", "B3=B2", Lines{At: 2, Count: 1}, false},
		"the same row":                             {"A2:C4", "$C2>1", Lines{At: 2, Count: 1}, false},
		"a fixed cell":                             {"B2:B4", "B2>$B$1", Lines{At: 2, Count: 1}, false},
		"one cell":                                 {"B2", "B2=B1", Lines{At: 2, Count: 1}, false},
		"the first cell goes":                      {"B2:B4", "B2>1", Lines{Delete: true, At: 2, Count: 1}, true},
		"between two columns":                      {"B2:C4", "B2=A2", Lines{Columns: true, At: 2, Count: 1}, true},
	} {
		book := edit(t, listBook(t), s1, `<pageSetup orientation="landscape"/>`, `<conditionalFormatting sqref="`+c.area+`"><cfRule type="expression" dxfId="0" priority="9"><formula>`+strings.ReplaceAll(c.rule, ">", "&gt;")+`</formula></cfRule></conditionalFormatting><pageSetup orientation="landscape"/>`)
		if _, _, err := shift(book, c.l); (err != nil) != c.refused || err != nil && !strings.Contains(err.Error(), "the same distance apart") && name != "the first cell goes" {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The same when the rule reads another sheet, and with several areas.
	for name, c := range map[string]struct {
		area, rule string
		at         int
		why        string
	}{
		"another sheet":       {"B2:B4", "B2='Přehled'!B2", 2, "the same distance apart"},
		"another sheet, once": {"B2:B4", "B2='Přehled'!$B$2", 2, ""},
		"areas out of order":  {"B4:B5 B2", "$B4>1", 3, "the same distance apart"},
	} {
		book := edit(t, listBook(t), s1, `<pageSetup orientation="landscape"/>`, `<conditionalFormatting sqref="`+c.area+`"><cfRule type="expression" dxfId="0" priority="9"><formula>`+strings.ReplaceAll(c.rule, ">", "&gt;")+`</formula></cfRule></conditionalFormatting><pageSetup orientation="landscape"/>`)
		if _, _, err := shift(book, Lines{At: c.at, Count: 1}); (err != nil) != (c.why != "") || err != nil && !strings.Contains(err.Error(), c.why) {
			t.Errorf("%s: %v, want %q", name, err, c.why)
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

var marked = regexp.MustCompile(`\{([rcde])([0-9A-Z]+)\}`)

// markedBook holds an address in every place a workbook can have one. {r5} is
// row 5, {cC} column C, {d5} and {e5} the row and column 5 counted from 0.
func markedBook(t *testing.T) map[string]string {
	corner := func(name, col, row string) string {
		return `<xdr:` + name + `><xdr:col>` + col + `</xdr:col><xdr:colOff>0</xdr:colOff><xdr:row>` + row + `</xdr:row><xdr:rowOff>0</xdr:rowOff></xdr:` + name + `>`
	}
	return edit(t, listBook(t),
		s1, "", head+`<worksheet `+xm+`><sheetViews><sheetView tabSelected="1" workbookViewId="0"><selection activeCell="B9" sqref="B9"/></sheetView></sheetViews><cols><col min="{e4}" max="{e4}" width="20" customWidth="1"/></cols><sheetData>`+
			`<row r="1"><c r="A1"><v>1</v></c></row><row r="{r5}" ht="30" customHeight="1"><c r="{cD}{r5}"><f>SUM({cC}{r3}:{cC}{r4})+Přehled!A1+Data!${cC}${r7}</f><v>0</v></c></row>`+
			`<row r="{r6}"><c r="{cD}{r6}"><f t="array" ref="{cD}{r6}:{cE}{r6}">{cC}{r4}*2</f><v>0</v></c></row></sheetData><autoFilter ref="{cC}{r20}:{cD}{r23}"/><mergeCells count="1"><mergeCell ref="{cC}{r8}:{cD}{r9}"/></mergeCells>`+
			`<conditionalFormatting sqref="{cC}{r4}:{cC}{r5} {cE}{r9}"><cfRule type="expression" dxfId="0" priority="1"><formula>{cC}{r4}&gt;$A$1+{cD}{r9}</formula></cfRule></conditionalFormatting>`+
			`<conditionalFormatting sqref="A1"><cfRule type="colorScale" priority="2"><colorScale><cfvo type="min"/><cfvo type="formula" val="${cC}${r5}"/><color rgb="FFA10000"/><color rgb="FF00FF00"/></colorScale></cfRule></conditionalFormatting>`+
			`<conditionalFormatting sqref="A2"><cfRule type="dataBar" priority="3"><dataBar><cfvo type="num" val="${cC}${r6}"/><cfvo type="max"/><color rgb="FF00FF00"/></dataBar></cfRule></conditionalFormatting>`+
			`<conditionalFormatting sqref="B1"><cfRule type="iconSet" priority="4"><iconSet iconSet="3Arrows"><cfvo type="percent" val="0"/><cfvo type="num" val="33"/><cfvo type="formula" val="SUM({cC}{r5},{cD}{r7})"/></iconSet></cfRule></conditionalFormatting>`+
			`<conditionalFormatting sqref="B2"><cfRule type="top10" dxfId="0" priority="5" rank="3"/></conditionalFormatting>`+
			`<dataValidations count="1"><dataValidation type="whole" sqref="{cC}{r9} {cE}{r10}:{cE}{r11}" prompt="Q1"><formula1>{cC}{r5}</formula1><formula2>{cD}{r6}+Data!{cC}{r7}</formula2></dataValidation></dataValidations>`+
			`<hyperlinks><hyperlink ref="{cD}{r9}" r:id="rId2"/><hyperlink ref="{cE}{r8}" location="Data!A1"/></hyperlinks><drawing r:id="rId3"/><tableParts count="1"><tablePart r:id="rId4"/></tableParts></worksheet>`,
		"xl/worksheets/_rels/sheet1.xml.rels", "", relsXML("rId2|hyperlink|https://example.com/a|x", "rId3|drawing|../drawings/drawing2.xml", "rId4|table|../tables/table2.xml"),
		"xl/drawings/drawing2.xml", "", head+`<xdr:wsDr xmlns:xdr="`+nsDraw+`"><xdr:twoCellAnchor>`+corner("from", "{e3}", "{d5}")+corner("to", "{e6}", "{d9}")+`<xdr:sp macro="" textlink=""/></xdr:twoCellAnchor>`+
			`<xdr:oneCellAnchor>`+corner("from", "{e4}", "{d12}")+`<xdr:sp macro="" textlink=""/></xdr:oneCellAnchor></xdr:wsDr>`,
		"xl/tables/table2.xml", "", head+`<table `+xm+` id="2" name="T2" displayName="T2" ref="{cH}{r11}:{cI}{r14}"><autoFilter ref="{cH}{r11}:{cI}{r14}"/><tableColumns count="2"><tableColumn id="1" name="Q1"/><tableColumn id="2" name="b" totalsRowLabel="R2"><calculatedColumnFormula>{cC}{r5}*2</calculatedColumnFormula><totalsRowFormula>SUM({cI}{r12}:{cI}{r14})</totalsRowFormula></tableColumn></tableColumns></table>`,
		ct, `</Types>`, `<Override PartName="/xl/tables/table2.xml" ContentType="`+cs+`table+xml"/><Override PartName="/xl/drawings/drawing2.xml" ContentType="application/vnd.openxmlformats-officedocument.drawing+xml"/></Types>`,
		s2, `<f>Data!B5*2</f>`, `<f>'Data'!{cC}{r5}*2</f>`,
		"xl/tables/table1.xml", `Data!B2`, `Data!{cC}{r4}`, "xl/charts/chart1.xml", `Data!$B$1`, `Data!${cD}$1`, "xl/charts/chart1.xml", `Data!$B$2:$B$4`, `Data!${cC}${r4}:${cC}${r6}`,
		wb, `Data!$A$1:$C$5`, `Data!$A$1:${cC}${r5}`, wb, `Data!$B$2:$B$4`, `Data!${cD}${r5},Data!${cE}${r6}`,
		"xl/calcChain.xml", `B5`, `{cC}{r5}`)
}

// render writes the addresses as they are after n lines came in before at, but
// for the one numbered skip. at is 0 for the workbook before.
func render(parts map[string]string, columns bool, at, skip int) (map[string]string, []string) {
	names := make([]string, 0, len(parts))
	for name := range parts {
		names = append(names, name)
	}
	slices.Sort(names)
	out, all := map[string]string{}, []string{}
	for _, name := range names {
		out[name] = marked.ReplaceAllStringFunc(parts[name], func(m string) string {
			kind, text := m[1], m[2:len(m)-1]
			n := atoi(text)
			if kind == 'c' {
				n = columnNumber(text)
			}
			if kind == 'e' && name == s1 { // the numbers of cols count from 1
				n--
			}
			line := n
			if kind == 'd' || kind == 'e' {
				line++
			}
			if (kind == 'c' || kind == 'e') == columns && at > 0 && line >= at {
				if all = append(all, name+" "+m); len(all)-1 != skip {
					n++
				}
			}
			if kind == 'c' {
				return ColumnName(n)
			}
			if kind == 'e' && name == s1 {
				n++
			}
			return strconv.Itoa(n)
		})
	}
	return out, all
}

// An engine that leaves any one address where it was does not pass.
func TestEveryAddressIsChecked(t *testing.T) {
	for _, columns := range []bool{false, true} {
		before, _ := render(markedBook(t), columns, 0, -1)
		base := pack(t, before)
		change := Change{Sheets: []Sheet{{Name: "Data", From: "Data", Lines: []Lines{{Columns: columns, At: 3, Count: 1}}}, {Name: "Přehled", From: "Přehled"}}}
		without := func(parts map[string]string) map[string]string { // the order of calculation is left out
			return edit(t, parts, "xl/calcChain.xml", "", "", wr, `<Relationship Id="rId6" Type="`+ro+`calcChain" Target="calcChain.xml"/>`, ``, ct, `<Override PartName="/xl/calcChain.xml" ContentType="`+cs+`calcChain+xml"/>`, ``)
		}
		after, all := render(markedBook(t), columns, 3, -1)
		if err := Compare(t.Context(), base, pack(t, without(after)), change); err != nil {
			t.Fatalf("columns %v: %v", columns, err)
		}
		stale, _ := render(markedBook(t), columns, 3, slices.IndexFunc(all, func(s string) bool { return strings.HasPrefix(s, "xl/calcChain") }))
		if Compare(t.Context(), base, pack(t, stale), change) == nil {
			t.Error("a stale order of calculation passes")
		}
		checked := 0
		for i, where := range all {
			if strings.HasPrefix(where, "xl/calcChain") {
				continue
			}
			wrong, _ := render(markedBook(t), columns, 3, i)
			if Compare(t.Context(), base, pack(t, without(wrong)), change) == nil {
				t.Errorf("columns %v: %s, address %d, stayed and nobody noticed", columns, where, i)
			}
			checked++
		}
		if checked < 40 {
			t.Errorf("only %d addresses", checked)
		}
	}
}

// An address in a place nobody knows, and a formula that can be read in more
// than one way, stop the change.
func TestUnknownPlacesStopTheChange(t *testing.T) {
	for name, c := range map[string]struct {
		edits []string
		why   string
	}{
		"attribute":     {[]string{s1, `<mergeCells count="1">`, `<mergeCells count="1" near="B5">`}, "mergeCells near"},
		"other space":   {[]string{s1, `<mergeCells count="1">`, `<mergeCells count="1" xmlns:q="urn:q" q:description="B5">`}, "mergeCells description"},
		"foreign uid":   {[]string{s1, `<mergeCells count="1">`, `<mergeCells count="1" xmlns:q="urn:q" q:uid="B5">`}, "mergeCells uid"},
		"known uid":     {[]string{s1, `<mergeCells count="1">`, `<mergeCells count="1" xmlns:q="http://schemas.microsoft.com/office/spreadsheetml/2014/revision" q:uid="{00B5A1C0-0001-0000-0000-000000000000}">`}, ""},
		"root":          {[]string{s1, `<worksheet `, `<worksheet near="B5" `}, "worksheet near"},
		"workbook root": {[]string{wb, `<workbook `, `<workbook near="B5" `}, "workbook near"},
		"chart":         {[]string{"xl/charts/chart1.xml", `<c:chartSpace `, `<c:chartSpace near="Data!B5" `}, "chartSpace near"},
		// The limit the comment in places.go names: this could be a colour.
		"chart, bare":   {[]string{"xl/charts/chart1.xml", `<c:chartSpace `, `<c:chartSpace near="B5" `}, ""},
		"synchronised":  {[]string{s1, `<sheetPr>`, `<sheetPr syncRef="B5">`}, "sheetPr syncRef"},
		"text":          {[]string{s1, `<pageSetup orientation="landscape"/>`, `<pageSetup orientation="landscape">Data!B5</pageSetup>`}, "pageSetup"},
		"data table":    {[]string{s1, `<f>1+6</f>`, `<f t="dataTable" ref="C5" dt2D="0" dtr="0" r1="B2"/>`}, "formula"},
		"input cell":    {[]string{s1, `<f>1+6</f>`, `<f t="array" ref="C5" r1="B2">1</f>`}, "formula r1"},
		"range apart":   {[]string{s2, `<f>Data!B5*2</f>`, `<f>SUM(Data!B2 : B5)</f>`}, "several ways"},
		"threshold":     {[]string{s1, `<cfRule type="cellIs" dxfId="0" priority="1" operator="greaterThan"><formula>100</formula></cfRule>`, `<cfRule type="colorScale" priority="1"><colorScale><cfvo type="formula" val="Data!B2 : B5"/></colorScale></cfRule>`}, "several ways"},
		"link":          {[]string{s1, `<hyperlink ref="D1" r:id="rId2"/>`, `<hyperlink ref="D1" r:id="rId2"/><hyperlink ref="A1" location="Data!B2 : B5"/>`}, "leads to"},
		"link to lines": {[]string{s1, `<hyperlink ref="D1" r:id="rId2"/>`, `<hyperlink ref="D1" r:id="rId2"/><hyperlink ref="A1" location="Data!$B:$B"/>`}, ""},
	} {
		b, err := readBook(t.Context(), pack(t, edit(t, listBook(t), c.edits...)))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		_, err = b.shift(t.Context(), map[string][]Lines{"Data": {{At: 9, Count: 1}, {At: 3, Count: 1}}})
		if c.why == "" && err != nil || c.why != "" && (err == nil || !strings.Contains(err.Error(), c.why)) {
			t.Errorf("%s: %v, want %q", name, err, c.why)
		}
	}
}

// New lines are as large as the ones before them. They are not hidden with them.
func TestNewLinesTakeTheSize(t *testing.T) {
	parts := edit(t, listBook(t), s1, "", head+`<worksheet `+xm+`><cols><col min="2" max="3" width="20" hidden="1" customWidth="1"/></cols><sheetData><row r="2" s="1" customFormat="1" ht="40" hidden="1" customHeight="1"><c r="A2"><v>1</v></c></row></sheetData></worksheet>`,
		"xl/worksheets/_rels/sheet1.xml.rels", "", relsXML())
	for _, l := range []Lines{{At: 3, Count: 2}, {Columns: true, At: 4, Count: 2}, {Columns: true, At: 3, Count: 1}} {
		b, err := readBook(t.Context(), pack(t, parts))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.shift(t.Context(), map[string][]Lines{"Data": {l}}); err != nil {
			t.Fatal(err)
		}
		s := b.sheets[0]
		for n := l.At; n < l.At+l.Count; n++ {
			if l.Columns {
				if c := s.col(n); !strings.Contains(c.width, `"20"`) || c.attrs != "" {
					t.Errorf("%s: %+v", l, c)
				}
			} else if r := s.rows[n]; r == nil || !strings.Contains(r.height, `"40"`) || r.attrs != "" || !r.styled || r.format != s.rows[2].format {
				t.Errorf("%s: %+v", l, r)
			}
		}
		if l.Columns && s.col(l.At-1).attrs == "" || l.Columns && l.At == 3 && s.col(4).attrs == "" || s.col(l.At+l.Count+1).width != "" {
			t.Errorf("%s: the old columns: %+v", l, s.cols)
		}
	}
}

// A row with a look of its own counts even when that look is the plain one: it
// hides the look of a column.
func TestAPlainRowLookIsCompared(t *testing.T) {
	plain := listBook(t)
	looks := edit(t, listBook(t), s1, `</row></sheetData>`, `</row><row r="8" s="0" customFormat="1"/></sheetData>`)
	same := Change{Sheets: []Sheet{{Name: "Data", From: "Data"}, {Name: "Přehled", From: "Přehled"}}}
	for name, c := range map[string]struct {
		a, b map[string]string
		ok   bool
	}{"kept": {looks, looks, true}, "lost": {looks, plain, false}, "added": {plain, looks, false}} {
		if err := Compare(t.Context(), pack(t, c.a), pack(t, c.b), same); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A reference without $ in a name counts from the cell that uses the name.
func TestNamesThatCountFromTheirCell(t *testing.T) {
	rows, columns := Lines{At: 3, Count: 1}, Lines{Columns: true, At: 1, Count: 1}
	for _, c := range []struct {
		text    string
		l       Lines
		refused bool
	}{
		{`Data!A$5`, columns, true}, {`Data!A$5`, rows, false},
		{`Data!$B3`, rows, true}, {`Data!$B3`, columns, false},
		{`Data!B3`, rows, true}, {`Data!B3`, columns, true},
		{`Data!$B$2:$B4`, rows, true}, {`Data!$B2:$B$4`, rows, true}, {`Data!$B$2:$B$4`, rows, false}, {`Data!$B$2:C$4`, columns, true},
		{`Data!B:B`, rows, false}, {`Data!B:B`, columns, true}, {`Data!3:3`, rows, true}, {`Data!3:3`, columns, false}, {`Data!$3:$3`, rows, false},
		{`Přehled!$B3`, rows, true}, {`SUM(Data!$A$1,Přehled!B$1)`, columns, true},
		{`0.21`, rows, false},
	} {
		for _, attrs := range []string{``, ` localSheetId="1"`, ` hidden="1"`} {
			b, err := readBook(t.Context(), pack(t, edit(t, listBook(t), wb, `</definedNames>`, `<definedName name="Sazba"`+attrs+`>`+c.text+`</definedName></definedNames>`)))
			if err != nil {
				t.Fatal(err)
			}
			_, err = b.shift(t.Context(), map[string][]Lines{"Data": {c.l}})
			if c.refused && (err == nil || !strings.Contains(err.Error(), `the name "Sazba"`) || !strings.Contains(err.Error(), "counted from its own place")) || !c.refused && err != nil {
				t.Errorf("%s%s, %+v: %v", c.text, attrs, c.l, err)
			}
		}
	}
}

// In a table column an apostrophe escapes the next sign and opens no text.
func TestAddressesFromTextAreFound(t *testing.T) {
	for formula, want := range map[string]bool{
		`Tab1['# ks]*INDIRECT("B"&'Data'!A1)`: true, `Tab1[[#All],['[a'']]]+indirect (A1)`: true,
		`Tab1['# ks]*2`: false, `"INDIRECT("&A1`: false, `Tab1[INDIRECT(]`: false, `HYPERLINK("#Data!A1",'Data'!B1)`: true,
	} {
		if got := movesAddresses(formula); got != want {
			t.Errorf("%s: %v", formula, got)
		}
	}
}

// Where a sheet hides the rows it does not list, an empty one it lists is seen.
func TestListedRowsCountWhereTheRestIsHidden(t *testing.T) {
	zero := []string{s1, `<sheetFormatPr defaultRowHeight="15"/>`, `<sheetFormatPr defaultRowHeight="15" zeroHeight="1"/>`}
	shown := append([]string{s1, `</row></sheetData>`, `</row><row r="8"/></sheetData>`}, zero...)
	a, b := pack(t, edit(t, full(), shown...)), pack(t, edit(t, full(), zero...))
	if Compare(t.Context(), a, b, Change{}) == nil || Compare(t.Context(), b, a, Change{}) == nil {
		t.Error("a row shows or is hidden, and nobody noticed")
	}
	if err := Compare(t.Context(), a, a, Change{}); err != nil {
		t.Error(err)
	}
	book, err := readBook(t.Context(), pack(t, edit(t, listBook(t), zero...)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := book.shift(t.Context(), map[string][]Lines{"Data": {{At: 3, Count: 1}}}); err == nil || !strings.Contains(err.Error(), "hides every row") {
		t.Errorf("%v", err)
	}
}

// The rows and columns of every page move with the lines, and the engine has to
// be told where they are.
func TestPrintedHeadingsMove(t *testing.T) {
	book := func(text string) map[string]string {
		return edit(t, listBook(t), wb, `<definedName name="Trzby">`, `<definedName name="_xlnm.Print_Titles" localSheetId="0">`+text+`</definedName><definedName name="Trzby">`)
	}
	for name, c := range map[string]struct {
		text string
		l    Lines
		want string
	}{
		"a column before them": {`Data!$A:$A,Data!$1:$2`, Lines{Columns: true, At: 1, Count: 1}, "1:2 B:B"},
		"rows between them":    {`Data!$1:$4`, Lines{At: 3, Count: 2}, "1:6 "},
		"a row under them":     {`Data!$1:$2`, Lines{At: 4, Count: 1}, "stay"},
		"a row further down":   {`Data!$A:$A`, Lines{At: 4, Count: 1}, "stay"},
	} {
		b, err := readBook(t.Context(), pack(t, book(c.text)))
		if err != nil {
			t.Fatal(err)
		}
		all, err := b.shift(t.Context(), map[string][]Lines{"Data": {c.l}})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		got := "stay"
		if m := all["Data"][0].Titles; m != nil {
			got = m[0] + " " + m[1]
		}
		if got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// What is deleted out of the repeated rows is out of them, on the
// sheet it was deleted from.
func TestPrintedHeadingsShrink(t *testing.T) {
	b, err := readBook(t.Context(), pack(t, edit(t, listBook(t), wb, `<definedName name="Trzby">`,
		`<definedName name="_xlnm.Print_Titles" localSheetId="0">Data!$A:$C,Data!$6:$9</definedName><definedName name="_xlnm.Print_Titles" localSheetId="1">Přehled!$A:$C,Přehled!$6:$9</definedName><definedName name="Trzby">`)))
	if err != nil {
		t.Fatal(err)
	}
	moved, err := b.shift(t.Context(), map[string][]Lines{"Data": {{Delete: true, At: 7, Count: 2}}})
	if err != nil {
		t.Fatal(err)
	}
	if m := moved["Data"]; *m[0].Titles != [2]string{"6:7", "A:C"} {
		t.Errorf("%v", m[0].Titles)
	}
	for _, d := range b.names {
		if want := map[string]string{"Data": "Data!$A:$C,Data!$6:$7", "Přehled": "Přehled!$A:$C,Přehled!$6:$9"}[d.sheet]; strings.EqualFold(d.name, printTitles) && d.text != want {
			t.Errorf("%s: %s", d.sheet, d.text)
		}
	}
}
