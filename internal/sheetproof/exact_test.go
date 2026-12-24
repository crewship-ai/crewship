package sheetproof

import (
	"strings"
	"testing"
)

// A plan that wrote one thing accepts no other, whatever is beside it.
func TestLossesInsideTheChange(t *testing.T) {
	data := func(s Sheet) Change {
		s.From = "Data"
		if s.Name == "" {
			s.Name = "Data"
		}
		return Change{Sheets: []Sheet{s, {Name: "Přehled", From: "Přehled"}}}
	}
	b2 := data(Sheet{Cells: []Cell{{2, 2, 100.0}}})
	shared := []string{s1, `<c r="C5"><f>[1]List1!A1</f><v>7</v></c>`, `<c r="C5"><f t="shared" si="0"/><v>7</v></c>`,
		s1, `<c r="B5" s="1"><f>SUM(B2:B4)</f>`, `<c r="B5" s="1"><f t="shared" ref="B5:C5" si="0">SUM(B2:B4)</f>`}
	array := []string{s1, `<c r="B5" s="1"><f>SUM(B2:B4)</f>`, `<c r="B5" s="1"><f t="array" ref="B5:B6">SUM(B2:B4)</f>`}
	phonetic := []string{s1, `<pageMargins`, `<phoneticPr fontId="2"/><pageMargins`}
	for _, c := range []struct {
		name   string
		change Change
		before []string // how the workbook differs from full
		loses  []string
	}{
		{"the first cell of a shared formula", data(Sheet{Cells: []Cell{{2, 5, 1.0}}}), shared, []string{s1, `<f t="shared" ref="B5:C5" si="0">SUM(B2:B4)</f><v>220.5</v>`, `<v>1</v>`}},
		{"the same, the group moved on", data(Sheet{Cells: []Cell{{2, 5, 1.0}}}), shared, []string{s1, `<f t="shared" ref="B5:C5" si="0">SUM(B2:B4)</f><v>220.5</v>`, `<v>1</v>`, s1, `<f t="shared" si="0"/>`, `<f t="shared" ref="C5" si="0">SUM(C2:C4)</f>`}},
		{"a part of an array formula", data(Sheet{Cells: []Cell{{2, 6, 1.0}}}), array, []string{s1, `</sheetData>`, `<row r="6"><c r="B6" s="1"><v>1</v></c></row></sheetData>`}},
		{"the results of a formula nothing reaches", data(Sheet{Cells: []Cell{{4, 4, 1.0}}}), nil, []string{s1, `<c r="B4" s="0"/>`, `<c r="B4" s="0"/><c r="D4"><v>1</v></c>`, s1, `<v>220.5</v>`, `<v>999</v>`, onLoad[0], onLoad[1], onLoad[2]}},
		{"the points of an untouched chart", b2, nil, []string{"xl/charts/chart1.xml", `<c:v>100</c:v>`, `<c:v>7</c:v>`}},
		{"an extended number format", Change{}, []string{st, `&quot;Kč&quot;"/>`, `&quot;Kč&quot;"><extLst><ext uri="x"/></extLst></numFmt>`}, []string{st, `<extLst><ext uri="x"/></extLst>`, ``}},
		{"a font only phonetics use", Change{}, phonetic, []string{st, `<font><i/></font>`, `<font><i/><b/></font>`}},
		{"a type declared twice", Change{}, nil, []string{ct, `</Types>`, `<Default Extension="PNG" ContentType="image/png"/></Types>`}},
		{"a part declared twice", Change{}, nil, []string{ct, `</Types>`, `<Override PartName="/XL/styles.xml" ContentType="application/xml"/></Types>`}},
		{"text hidden by merging", data(Sheet{Merge: []Area{{1, 2, 2, 2}}}), nil, []string{s1, `<mergeCells count="1">`, `<mergeCells count="2"><mergeCell ref="A2:B2"/>`}},
		{"merged areas over each other", data(Sheet{Merge: []Area{{2, 6, 2, 7}}}), nil, []string{s1, `<mergeCells count="1">`, `<mergeCells count="2"><mergeCell ref="B6:B7"/>`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			book := func() map[string]string { return edit(t, full(), c.before...) }
			base := pack(t, book())
			if err := Compare(t.Context(), base, base, Change{}); err != nil {
				t.Fatal(err)
			}
			if Compare(t.Context(), base, pack(t, edit(t, book(), c.loses...)), c.change) == nil {
				t.Error("nobody noticed")
			}
		})
	}
	// Writing a table's heading would leave the table's own copy behind.
	base := pack(t, full())
	heading := Change{Sheets: []Sheet{{Name: "Data", From: "Data"}, {Name: "Přehled", From: "Přehled", Cells: []Cell{{2, 1, 5.0}}}}}
	if Compare(t.Context(), base, pack(t, edit(t, full(), s2, `<c r="B1" t="str"><f>IF(1,"Data!B5","")</f><v>Data!B5</v></c>`, `<c r="B1"><v>5</v></c>`)), heading) == nil {
		t.Error("a table's heading was written")
	}
}

func TestSheetsStayWhereReferencesAreNotUnderstood(t *testing.T) {
	names := func(list ...string) (out []Sheet) {
		for _, n := range list {
			from, to, renamed := strings.Cut(n, ">")
			if !renamed {
				to = from
			}
			out = append(out, Sheet{Name: to, From: from})
		}
		return out
	}
	rename := []string{wb, `name="Přehled"`, `name="Souhrn"`}
	renamed := Change{Sheets: names("Data", "Přehled>Souhrn")}
	base := pack(t, simpleBook(t))
	if err := Compare(t.Context(), base, pack(t, edit(t, simpleBook(t), rename...)), renamed); err != nil {
		t.Fatalf("a simple workbook: %v", err)
	}
	for name, with := range map[string][]string{
		"an extension":     {s1, `</worksheet>`, `<extLst><ext uri="x"/></extLst></worksheet>`},
		"an unknown part":  {wr, `</Relationships>`, `<Relationship Id="rId77" Type="` + ro + `pivotCacheDefinition" Target="pivot.xml"/></Relationships>`, "xl/pivot.xml", "", `<x><worksheetSource sheet="Přehled"/></x>`},
		"locked structure": {wb, `<bookViews>`, `<workbookProtection lockStructure="1"/><bookViews>`},
		"INDIRECT":         {s2, `<f>IF(1,"Data!B5","")</f>`, `<f>INDIRECT ("Přehled!B5")</f>`},
		"HYPERLINK":        {s2, `<f>IF(1,"Data!B5","")</f>`, `<f>HYPERLINK("#Přehled!B5")</f>`},
		"a linked shape":   {"xl/drawings/drawing1.xml", `<xdr:graphicFrame>`, `<xdr:graphicFrame textlink="Přehled!A1">`},
		"titles of parts":  {"docProps/app.xml", "", `<Properties><TitlesOfParts>Přehled</TitlesOfParts></Properties>`, "_rels/.rels", `</Relationships>`, `<Relationship Id="rId8" Type="` + ro + `extended-properties" Target="docProps/app.xml"/></Relationships>`},
	} {
		base := pack(t, edit(t, simpleBook(t), with...))
		if err := Compare(t.Context(), base, base, Change{}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if Compare(t.Context(), base, pack(t, edit(t, edit(t, simpleBook(t), with...), rename...)), renamed) == nil {
			t.Errorf("%s: a sheet was renamed", name)
		}
	}
	// SUM(Leden:Březen!A1) also reads the sheet between them.
	third := addSheet(newSheet)
	reads := append(third[:len(third):len(third)], s1, `<f>SUM(B2:B4)</f>`, `<f>SUM(Data:Nový!B2)</f>`)
	list := func(order ...string) string {
		id := map[string]string{"Data": `sheetId="1" r:id="rId1"`, "Přehled": `sheetId="2" r:id="rId2"`, "Nový": `sheetId="3" r:id="rId30"`}
		out := ""
		for _, n := range order {
			out += `<sheet name="` + n + `" ` + id[n] + `/>`
		}
		return out
	}
	book := func() map[string]string { return edit(t, simpleBook(t), reads...) }
	base = pack(t, book())
	move := func(order ...string) error {
		local := "0"
		for i, n := range order {
			if n == "Data" {
				local = string(rune('0' + i))
			}
		}
		return Compare(t.Context(), base, pack(t, edit(t, book(), wb, list("Data", "Přehled", "Nový"), list(order...), wb, `localSheetId="0"`, `localSheetId="`+local+`"`)), Change{Sheets: names(order...)})
	}
	if err := move("Nový", "Přehled", "Data"); err != nil {
		t.Errorf("the same sheets between the two: %v", err)
	}
	if move("Data", "Nový", "Přehled") == nil {
		t.Error("a sheet left the range a formula reads")
	}
}

func TestWrittenValues(t *testing.T) {
	number := func(s string) *cell { return &cell{value: "n:" + s} }
	formula := func(s string, attrs ...attr) *cell {
		return &cell{value: "n:1", formula: &node{space: nsMain, name: "f", text: s, attrs: attrs}}
	}
	item := func(s string) *cell { return &cell{value: textItem(s)} }
	for _, c := range []struct {
		name string
		want any
		now  *cell
		ok   bool
	}{
		{"number", 0.1, number("0.1"), true}, {"exponent", 1e21, number("1E+21"), true}, {"close", 0.1, number("0.10000001"), false},
		{"text for a number", 1.0, item("1"), false}, {"number for a text", "001", number("1"), false}, {"text", "001", item("001"), true},
		{"blanks", " a  b ", item(" a  b "), true}, {"blanks lost", " a  b ", item("a b"), false}, {"escape", "_x0041_", &cell{value: strings.Replace(textItem("A"), "A", "_x0041_", 1)}, false},
		{"yes", true, &cell{value: "b:1"}, true}, {"yes for no", false, &cell{value: "b:1"}, false}, {"yes for one", true, number("1"), false},
		{"empty", nil, &cell{}, true}, {"not empty", nil, number("0"), false}, {"empty text", "", &cell{}, false},
		{"formula", Formula("sum( 'Data'!b2 , 1.50 )"), formula("SUM(Data!B2,1.5)"), true}, {"new function", Formula("XLOOKUP(1,A1:A2,B1:B2)"), formula("_xlfn.XLOOKUP(1,A1:A2,B1:B2)"), true},
		{"other cell", Formula("SUM(B2)"), formula("SUM(B3)"), false}, {"text in it", Formula(`IF(A1,"ano","ne")`), formula(`IF(A1,"Ano","ne")`), false},
		{"only its result", Formula("SUM(B2)"), number("1"), false}, {"as an array", Formula("SUM(B2)"), formula("SUM(B2)", attr{name: "t", value: "array"}), false}, {"a formula for a value", 1.0, formula("1"), false},
	} {
		if got := wrongValue(c.want, c.now) == ""; got != c.ok {
			t.Errorf("%s: %v", c.name, got)
		}
	}
	if a, _ := canonical("A1:B2 B1:C2"); a != "A1:B2 B1:C2" {
		t.Errorf("an intersection became %q", a)
	}
}
