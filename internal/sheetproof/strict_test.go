package sheetproof

import (
	"strings"
	"testing"
)

// seriesXML is one series as the engine writes it.
func seriesXML(name, nameText, labels string, labelTexts []string, values string, points []string) string {
	pts := func(list []string) string {
		out := `<c:ptCount val="` + string(rune('0'+len(list))) + `"/>`
		for i, p := range list {
			if p != "" {
				out += `<c:pt idx="` + string(rune('0'+i)) + `"><c:v>` + p + `</c:v></c:pt>`
			}
		}
		return out
	}
	out := `<c:ser>`
	if name != "" {
		out += `<c:tx><c:strRef><c:f>` + name + `</c:f><c:strCache>` + pts([]string{nameText}) + `</c:strCache></c:strRef></c:tx>`
	}
	if labels != "" {
		out += `<c:cat><c:strRef><c:f>` + labels + `</c:f><c:strCache>` + pts(labelTexts) + `</c:strCache></c:strRef></c:cat>`
	}
	return out + `<c:val><c:numRef><c:f>` + values + `</c:f><c:numCache><c:formatCode>General</c:formatCode>` + pts(points) + `</c:numCache></c:numRef></c:val></c:ser>`
}

// newChartOn says what is wrong with a new column chart over 'S'!A1:C3.
func newChartOn(t *testing.T, cells map[ref]*cell, series ...string) string {
	t.Helper()
	doc, err := parseXML([]byte(`<c:chartSpace xmlns:c="` + nsChart + `" xmlns:a="` + nsDrawing + `"><c:chart><c:title><c:tx><c:rich><a:p><a:r><a:t>T</a:t></a:r></a:p></c:rich></c:tx></c:title><c:plotArea><c:barChart><c:barDir val="col"/>` + strings.Join(series, "") + `</c:barChart></c:plotArea></c:chart></c:chartSpace>`))
	if err != nil {
		t.Fatal(err)
	}
	b := &book{sheets: []*sheet{{name: "S", cells: cells}}, looks: []look{{number: "General"}, {number: "0"}, {number: "d.m.yyyy"}}}
	c := &comparer{ctx: t.Context(), a: b, b: b}
	return c.newChart(&part{doc: doc}, Chart{Title: text("T"), Type: "column", DataSheet: "S", Data: Area{1, 1, 3, 3}})
}

func chartCells() map[ref]*cell {
	word := func(s string) *cell { return &cell{value: textItem(s), text: s} }
	return map[ref]*cell{{1, 1}: word("K"), {2, 1}: word("x"), {3, 1}: word("y"), {1, 2}: word("a"), {1, 3}: word("b"),
		{2, 2}: {value: "n:1"}, {2, 3}: {value: "n:2"}, {3, 2}: {value: "n:3"}, {3, 3}: {value: "n:4"}}
}

// Each series is checked by itself: its name, its labels, its values.
func TestNewChartSeriesBySeries(t *testing.T) {
	labels, words := "S!$A$2:$A$3", []string{"a", "b"}
	x := seriesXML("S!$B$1", "x", labels, words, "S!$B$2:$B$3", []string{"1", "2"})
	y := seriesXML("S!$C$1", "y", labels, words, "S!$C$2:$C$3", []string{"3", "4"})
	if why := newChartOn(t, chartCells(), x, y); why != "" {
		t.Fatalf("the chart asked for: %s", why)
	}
	across := []string{"x", "y"}
	if why := newChartOn(t, chartCells(), seriesXML("S!$A$2", "a", "S!$B$1:$C$1", across, "S!$B$2:$C$2", []string{"1", "3"}), seriesXML("S!$A$3", "b", "S!$B$1:$C$1", across, "S!$B$3:$C$3", []string{"2", "4"})); why != "" {
		t.Errorf("a series for each row: %s", why)
	}
	for name, series := range map[string][]string{
		"values changed places": {seriesXML("S!$B$1", "x", labels, words, "S!$C$2:$C$3", []string{"3", "4"}), seriesXML("S!$C$1", "y", labels, words, "S!$B$2:$B$3", []string{"1", "2"})},
		"names changed places":  {seriesXML("S!$C$1", "y", labels, words, "S!$B$2:$B$3", []string{"1", "2"}), seriesXML("S!$B$1", "x", labels, words, "S!$C$2:$C$3", []string{"3", "4"})},
		"another order":         {y, x},
		"one twice":             {x, x, y},
		"one missing":           {x},
		"no labels on one":      {x, seriesXML("S!$C$1", "y", "", nil, "S!$C$2:$C$3", []string{"3", "4"})},
		"labels as values":      {seriesXML("S!$A$1", "K", "", nil, labels, []string{"", ""}), seriesXML("S!$B$1", "x", "", nil, "S!$B$2:$B$3", []string{"1", "2"}), seriesXML("S!$C$1", "y", "", nil, "S!$C$2:$C$3", []string{"3", "4"})},
		"headings as values":    {seriesXML("", "", "S!$A$1:$A$3", []string{"K", "a", "b"}, "S!$B$1:$B$3", []string{"", "1", "2"}), seriesXML("", "", "S!$A$1:$A$3", []string{"K", "a", "b"}, "S!$C$1:$C$3", []string{"", "3", "4"})},
		"shorter values":        {seriesXML("S!$B$1", "x", labels, words, "S!$B$2:$B$2", []string{"1"}), y},
	} {
		if newChartOn(t, chartCells(), series...) == "" {
			t.Errorf("%s: nobody noticed", name)
		}
	}
}

// The points a chart keeps: a label is what the cell holds, and an empty,
// logical or broken cell has no point.
func TestPointsOfAChart(t *testing.T) {
	labels, words := "S!$A$2:$A$3", []string{"a", "b"}
	y := seriesXML("S!$C$1", "y", labels, words, "S!$C$2:$C$3", []string{"3", "4"})
	for name, value := range map[string]string{"empty": "", "logical": "b:1", "an error": "e:#N/A", "a text": textItem("z")} {
		cells := chartCells()
		cells[ref{2, 3}] = &cell{value: value}
		if why := newChartOn(t, cells, seriesXML("S!$B$1", "x", labels, words, "S!$B$2:$B$3", []string{"1", ""}), y); why != "" {
			t.Errorf("%s without a point: %s", name, why)
		}
		if newChartOn(t, cells, seriesXML("S!$B$1", "x", labels, words, "S!$B$2:$B$3", []string{"1", "0"}), y) == "" {
			t.Errorf("%s shown as 0", name)
		}
	}
	cells := chartCells()
	cells[ref{1, 2}] = &cell{value: "n:46027", format: 1}
	dated := chartCells()
	dated[ref{1, 2}] = &cell{value: "n:46027", format: 2}
	w := []string{"46027", "b"}
	if why := newChartOn(t, dated, seriesXML("S!$B$1", "x", labels, w, "S!$B$2:$B$3", []string{"1", "2"}), seriesXML("S!$C$1", "y", labels, w, "S!$C$2:$C$3", []string{"3", "4"})); !strings.Contains(why, "without its format") {
		t.Errorf("a date as a bare number: %q", why)
	}
	for label, ok := range map[string]bool{"46027": true, "anything": false} {
		w := []string{label, "b"}
		got := newChartOn(t, cells, seriesXML("S!$B$1", "x", labels, w, "S!$B$2:$B$3", []string{"1", "2"}), seriesXML("S!$C$1", "y", labels, w, "S!$C$2:$C$3", []string{"3", "4"}))
		if (got == "") != ok {
			t.Errorf("label %q: %q", label, got)
		}
	}
}

// A chart nobody asked to change shows the cells as they are now.
func TestPointsLeftFromBefore(t *testing.T) {
	want := Change{Sheets: []Sheet{{Name: "Data", From: "Data", Cells: []Cell{{2, 2, 200.0}}}, {Name: "Přehled", From: "Přehled"}}}
	does := []string{onLoad[0], onLoad[1], onLoad[2], s1, `<v>100</v>`, `<v>200</v>`}
	base := pack(t, plainBook(t))
	if err := Compare(t.Context(), base, pack(t, edit(t, plainBook(t), does...)), want); err == nil || !strings.Contains(err.Error(), "points of a chart") {
		t.Errorf("points of the cells before: %v", err)
	}
	if err := Compare(t.Context(), base, pack(t, edit(t, plainBook(t), append(does, "xl/charts/chart1.xml", `<c:v>100</c:v>`, `<c:v>200</c:v>`)...)), want); err != nil {
		t.Errorf("points of the cells now: %v", err)
	}
}

// Only a formula that gives a date brings the format of a date.
func TestFormatAFormulaBrings(t *testing.T) {
	for formula, want := range map[string]string{
		"DATE(2026,1,5)": "14", "TODAY()": "14", "EDATE(A1,1)": "14", "EOMONTH(A1,0)": "14", "WORKDAY(A1,5)": "14", "DATE(2026,1,5)+3": "14", "today()-30": "14", "NOW()": "22", "TIME(1,2,3)": "18",
		"SUM(B1:B2)": "", "DATE(2026,1,5)-DATE(2026,1,1)": "", "DATE(2026,1,5)*2": "", "YEAR(TODAY())": "", "A1": "", "DATE(2026,1,5)&\"x\"": "", "DATE(1,2,3)+SUM(1,2)": "",
	} {
		if got := broughtFormat(formula); got != want {
			t.Errorf("%s brings %q, want %q", formula, got, want)
		}
	}
}

// Rows held in view that no sheet view records are not held.
func TestFreezeNeedsAView(t *testing.T) {
	bare := func() map[string]string { return bareBook() }
	want := Change{Sheets: []Sheet{{Name: "Sheet1", From: "Sheet1", Freeze: &Freeze{Rows: 1}}}}
	if Compare(t.Context(), pack(t, bare()), pack(t, bare()), want) == nil {
		t.Error("nothing is kept in view and it passed")
	}
}

// A font leaves the theme only when it is the theme's font.
func TestFontOfTheTheme(t *testing.T) {
	themed := func(font string) map[string]string {
		m := bareBook()
		m = edit(t, m, "xl/theme/theme1.xml", "", strings.ReplaceAll(engineTheme, "Calibri", font), ct, `</Types>`, `<Override PartName="/xl/theme/theme1.xml" ContentType="application/vnd.openxmlformats-officedocument.theme+xml"/></Types>`,
			wr, `</Relationships>`, `<Relationship Id="rId3" Type="`+ro+`theme" Target="theme/theme1.xml"/></Relationships>`,
			st, `<name val="Calibri"/><family val="2"/>`, `<name val="Calibri"/><family val="2"/><scheme val="minor"/>`, s1, `<sheetData/>`, `<sheetData><row r="1"><c r="A1"><v>1</v></c></row></sheetData>`)
		return m
	}
	bold := []string{st, `<fonts count="1">`, `<fonts count="2">`, st, `</fonts>`, `<font><b/><sz val="11"/><name val="Calibri"/><family val="2"/></font></fonts>`, st, `</cellXfs>`, `<xf numFmtId="0" fontId="1" fillId="0" borderId="0" xfId="0" applyFont="1"/></cellXfs>`, s1, `<c r="A1">`, `<c r="A1" s="1">`}
	want := Change{Sheets: []Sheet{{Name: "Sheet1", From: "Sheet1", Formats: []Format{{Area: Area{1, 1, 1, 1}, Bold: yes()}}}}}
	if err := Compare(t.Context(), pack(t, themed("Calibri")), pack(t, edit(t, themed("Calibri"), bold...)), want); err != nil {
		t.Errorf("the theme's own font: %v", err)
	}
	if Compare(t.Context(), pack(t, themed("Aptos")), pack(t, edit(t, themed("Aptos"), bold...)), want) == nil {
		t.Error("the text lost the font of its theme")
	}
}

// Rows and columns nobody sized grow for a reason, and so much.
func TestSizesNobodyAskedFor(t *testing.T) {
	want := Change{Sheets: []Sheet{{Name: "Sheet1", From: "Sheet1", Cells: []Cell{{1, 1, 5.0}}}}}
	with := func(row, cols string) []byte {
		return pack(t, edit(t, bareBook(), s1, `<sheetData/>`, cols+`<sheetData><row r="1"`+row+`><c r="A1"><v>5</v></c></row></sheetData>`))
	}
	base := pack(t, bareBook())
	for _, c := range []struct {
		name, row, cols string
		ok              bool
	}{
		{"as it was", ``, ``, true},
		{"a flat row", ` ht="1"`, ``, false},
		{"a tall row", ` ht="300"`, ``, false},
		{"a wide column", ``, `<cols><col min="1" max="1" width="200" customWidth="1"/></cols>`, false},
		{"a column for a number", ``, `<cols><col min="1" max="1" width="10.7109375" customWidth="1"/></cols>`, true},
	} {
		if err := Compare(t.Context(), base, with(c.row, c.cols), want); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// To empty a cell is to leave nothing in it: ISBLANK then says so. A text of
// no length is something else and can't be asked for.
func TestEmptyTextIsNotAnEmptyCell(t *testing.T) {
	if wrongValue(nil, &cell{}) != "" || wrongValue(nil, &cell{value: textItem("")}) == "" || wrongValue("", &cell{}) == "" {
		t.Error("an empty text passed for an empty cell")
	}
}

func TestRefreshCharts(t *testing.T) {
	stale := edit(t, plainBook(t), s1, `<v>100</v>`, `<v>200</v>`, "xl/charts/chart1.xml", `Tržby`, `A &amp; B`)
	got, err := RefreshCharts(t.Context(), pack(t, stale))
	if err != nil {
		t.Fatal(err)
	}
	fresh := pack(t, edit(t, stale, "xl/charts/chart1.xml", `<c:v>100</c:v>`, `<c:v>200</c:v>`))
	if err := Compare(t.Context(), fresh, got, Change{}); err != nil {
		t.Error(err)
	}
	if again, err := RefreshCharts(t.Context(), got); err != nil || &again[0] != &got[0] {
		t.Errorf("a workbook with its points was written again: %v", err)
	}
}

// The simplest request there is: a value on the one sheet of a new workbook.
func TestTheOpenSheetSaysSo(t *testing.T) {
	want := Change{Sheets: []Sheet{{Name: "Sheet1", From: "Sheet1", Cells: []Cell{{1, 1, 5.0}}}}}
	does := func(tab string) []byte {
		return pack(t, edit(t, bareBook(), s1, `<sheetData/>`, `<sheetViews><sheetView`+tab+` workbookViewId="0"/></sheetViews><sheetData><row r="1"><c r="A1"><v>5</v></c></row></sheetData>`))
	}
	if err := Compare(t.Context(), pack(t, bareBook()), does(` tabSelected="1"`), want); err != nil {
		t.Error(err)
	}
	if Compare(t.Context(), pack(t, bareBook()), does(` tabSelected="1" showFormulas="1"`), want) == nil {
		t.Error("another view passed with it")
	}
}

// A sheet keeps its number as long as it exists: an open editor knows it by it.
func TestASheetKeepsItsNumber(t *testing.T) {
	want := Change{Sheets: []Sheet{{Name: "Data", From: "Data"}, {Name: "Přehled", From: "Přehled"}}}
	base := pack(t, plainBook(t))
	if err := Compare(t.Context(), base, base, want); err != nil {
		t.Fatal(err)
	}
	if Compare(t.Context(), base, pack(t, edit(t, plainBook(t), wb, `sheetId="2"`, `sheetId="7"`)), want) == nil {
		t.Error("another number passed")
	}
}

// A chart of some columns shows those, in their order, and no other.
func TestChartOfColumnsApart(t *testing.T) {
	a := shownSeries{Area{2, 1, 2, 1}, Area{1, 2, 1, 3}, Area{2, 2, 2, 3}}
	d := shownSeries{Area{4, 1, 4, 1}, Area{1, 2, 1, 3}, Area{4, 2, 4, 3}}
	c := shownSeries{Area{3, 1, 3, 1}, Area{1, 2, 1, 3}, Area{3, 2, 3, 3}}
	want := Chart{Data: Area{1, 1, 4, 3}, Skip: []int{3}}
	if why := wrongSeries([]shownSeries{a, d}, want); why != "" {
		t.Error(why)
	}
	for name, got := range map[string][]shownSeries{"all": {a, c, d}, "the wrong one": {a, c}, "one": {d}, "changed places": {d, a}} {
		if wrongSeries(got, want) == "" {
			t.Errorf("%s: nobody noticed", name)
		}
	}
}

// Which cells of a protected sheet a person may write. A format that opens the
// cell counts only where nothing contradicts it, and an unknown value locks.
func TestOnlyACertainFormatUnlocksACell(t *testing.T) {
	const locked, open = `<protection locked="1"/>`, `<protection locked="0"/>`
	for _, c := range []struct {
		name                         string
		styleApply, style, apply, xf string
		open                         bool
	}{
		{"nothing said", "", "", "", "", false},
		{"its own", "", "", `applyProtection="1"`, open, true},
		{"its own, nothing about applying", "", "", "", open, true},
		{"written as false", "", "", `applyProtection="true"`, `<protection locked="false"/>`, true},
		{"locked style, open cell", "", locked, `applyProtection="1"`, open, true},
		{"open style, locked cell", "", open, `applyProtection="1"`, locked, false},
		{"open style, the cell says nothing", "", open, "", "", false},
		{"open style, the cell applies nothing and says locked", "", open, `applyProtection="0"`, locked, false},
		{"locked style, the cell says it doesn't apply", "", locked, `applyProtection="0"`, open, false},
		{"plain style, the cell says it doesn't apply", "", "", `applyProtection="false"`, open, false},
		{"both open, the cell doesn't apply its own", "", open, `applyProtection="0"`, open, true},
		{"both open, neither applies", `applyProtection="0"`, open, `applyProtection="0"`, open, false},
		{"hidden formulas only", "", "", `applyProtection="1"`, `<protection hidden="1"/>`, false},
		{"unknown value", "", "", `applyProtection="1"`, `<protection locked="maybe"/>`, false},
		{"empty value", "", "", `applyProtection="1"`, `<protection locked=""/>`, false},
		{"unknown apply", "", "", `applyProtection="maybe"`, open, false},
		{"unknown value of the style", "", `<protection locked="maybe"/>`, `applyProtection="0"`, open, false},
	} {
		parts := edit(t, full(),
			st, `<xf numFmtId="0" fontId="1" fillId="0" borderId="0"/></cellStyleXfs>`, `<xf numFmtId="0" fontId="1" fillId="0" borderId="0" `+c.styleApply+`>`+c.style+`</xf></cellStyleXfs>`,
			// Two formats share the style; the second one is locked by itself.
			st, `<cellXfs count="5">`, `<cellXfs count="7">`,
			st, `</cellXfs>`, `<xf numFmtId="0" fontId="1" fillId="0" borderId="0" xfId="1" `+c.apply+`>`+c.xf+`</xf><xf numFmtId="0" fontId="1" fillId="0" borderId="0" xfId="1" applyProtection="1"><protection locked="1"/></xf></cellXfs>`,
			s1, `<c r="A4"/><c r="B4" s="0"/>`, `<c r="A4" s="5"/><c r="B4" s="6"/>`)
		book, err := Read(t.Context(), pack(t, parts))
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if l := book.Sheets[0].Locks; l.Cell(1, 4) == c.open || !l.Cell(2, 4) || l.Cell(3, 2) {
			t.Errorf("%s: locked %v, want %v; its neighbour %v, C2 %v", c.name, l.Cell(1, 4), !c.open, l.Cell(2, 4), l.Cell(3, 2))
		}
	}
}

// A protection written with a value nobody knows protects.
func TestAnUnknownProtectionProtects(t *testing.T) {
	for value, want := range map[string]bool{"1": true, "true": true, "maybe": true, "": true, "0": false, "false": false} {
		book, err := Read(t.Context(), pack(t, edit(t, full(), s1, `<sheetProtection sheet="1" password="C7B2"/>`, `<sheetProtection sheet="`+value+`" objects="`+value+`" formatCells="`+value+`"/>`, wb, `lockStructure="1"`, `lockStructure="`+value+`"`)))
		if err != nil {
			t.Fatal(err)
		}
		if l := book.Sheets[0].Locks; l.On != want || l.Objects != want || l.Formats != want || book.Locked != want {
			t.Errorf("%q: %+v, structure %v", value, l, book.Locked)
		}
	}
}
