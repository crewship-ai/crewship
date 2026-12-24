package sheetproof

import (
	"strings"
	"testing"
)

func yes() *bool { v := true; return &v }

func calculated(string) bool { return true }

// plainBook is full without what holds a sheet in place, so sheets can be
// renamed, moved and deleted in it.
func plainBook(t *testing.T) map[string]string {
	return edit(t, full(),
		"xl/worksheets/_rels/sheet2.xml.rels", `<Relationship Id="rId3" Type="`+ro+`pivotTable" Target="../pivotTables/pivotTable1.xml"/>`, ``,
		"xl/pivotTables/pivotTable1.xml", "", "", "xl/pivotTables/_rels/pivotTable1.xml.rels", "", "",
		wb, `<pivotCaches><pivotCache cacheId="1" r:id="rId8"/></pivotCaches>`, ``,
		wr, `<Relationship Id="rId8" Type="`+ro+`pivotCacheDefinition" Target="pivotCache/pivotCacheDefinition1.xml"/>`, ``,
		"xl/pivotCache/pivotCacheDefinition1.xml", "", "", "xl/pivotCache/_rels/pivotCacheDefinition1.xml.rels", "", "", "xl/pivotCache/pivotCacheRecords1.xml", "", "",
		ct, `<Override PartName="/xl/pivotTables/pivotTable1.xml" ContentType="`+cs+`pivotTable+xml"/>`, ``)
}

const newSheet = head + `<worksheet ` + xm + `><dimension ref="A1"/><sheetData></sheetData></worksheet>`

func addSheet(xml string) []string {
	return []string{"xl/worksheets/sheet3.xml", "", xml, ct, `</Types>`, `<Override PartName="/xl/worksheets/sheet3.xml" ContentType="` + cs + `worksheet+xml"/></Types>`,
		wr, `</Relationships>`, `<Relationship Id="rId30" Type="` + ro + `worksheet" Target="worksheets/sheet3.xml"/></Relationships>`,
		wb, `</sheets>`, `<sheet name="Nový" sheetId="3" r:id="rId30"/></sheets>`}
}

func TestOnlyTheChangeAskedForPasses(t *testing.T) {
	data := func(s Sheet) []Sheet {
		s.From = "Data"
		if s.Name == "" {
			s.Name = "Data"
		}
		return []Sheet{s, {Name: "Přehled", From: "Přehled"}}
	}
	renamed := []string{wb, `name="Data"`, `name="Zdroj dat"`, wb, `>Data!$A$1`, `>'Zdroj dat'!$A$1`, wb, `>Data!$B$2`, `>'Zdroj dat'!$B$2`,
		s1, `Data!C2&gt;1`, `'Zdroj dat'!C2&gt;1`, s1, `location="Data!A1"`, `location="'Zdroj dat'!A1"`, s2, `<f>Data!B5*2</f>`, `<f>'Zdroj dat'!B5*2</f>`,
		"xl/tables/table1.xml", `Data!B2`, `'Zdroj dat'!B2`, "xl/charts/chart1.xml", `Data!$B$1`, `'Zdroj dat'!$B$1`, "xl/charts/chart1.xml", `Data!$B$2`, `'Zdroj dat'!$B$2`}
	anchors := `<xdr:oneCellAnchor><xdr:from><xdr:col>9</xdr:col></xdr:from><xdr:pic><a:blip r:embed="rId2"/></xdr:pic></xdr:oneCellAnchor>`
	const dr, drels = "xl/drawings/drawing1.xml", "xl/drawings/_rels/drawing1.xml.rels"
	overview := func(charts ...Chart) []Sheet {
		return []Sheet{{Name: "Data", From: "Data"}, {Name: "Přehled", From: "Přehled", Charts: charts, ChangesCharts: true}}
	}
	chart, picture := Chart{Sheet: "Přehled"}, Chart{Sheet: "Přehled", Index: 1}
	for _, c := range []struct {
		name   string
		change Change
		does   []string
		beside map[string][]string // what must not pass together with it
	}{
		{"cells", Change{Sheets: data(Sheet{Cells: []Area{{2, 2, 2, 3}}}), Calculated: calculated},
			[]string{s1, `<v>120.5</v>`, `<v>200</v>`, s1, `<v>220.5</v>`, `<v>300</v>`, s2, `<v>441</v>`, `<v>600</v>`, "xl/charts/chart1.xml", `<c:v>100</c:v>`, `<c:v>200</c:v>`},
			map[string][]string{
				"another cell":             {s1, `<c r="D3" t="b"><v>1</v></c>`, `<c r="D3" t="b"><v>0</v></c>`},
				"another formula":          {s1, `<f>SUM(B2:B4)</f>`, `<f>SUM(B2:B9)</f>`},
				"a font":                   {s1, `<c r="B3" s="1">`, `<c r="B3" s="3">`},
				"a chart's title":          {"xl/charts/chart1.xml", `Tržby`, `Jiné`},
				"a chart's cells":          {"xl/charts/chart1.xml", `$B$4`, `$B$9`},
				"the width somebody chose": {s1, `width="14"`, `width="20"`},
			}},
		{"a font", Change{Sheets: data(Sheet{Formats: []Format{{Area: Area{2, 2, 2, 2}, Font: true}}})},
			[]string{s1, `<c r="B2" s="1">`, `<c r="B2" s="5">`, st, `</cellXfs>`, `<xf numFmtId="164" fontId="1" fillId="0" borderId="0" xfId="0" applyNumberFormat="1" applyFont="1"/></cellXfs>`},
			map[string][]string{
				"its value":         {s1, `<v>100</v>`, `<v>1</v>`},
				"its number format": {st, `<xf numFmtId="164" fontId="1"`, `<xf numFmtId="0" fontId="1"`},
				"a neighbour":       {s1, `<c r="B3" s="1">`, `<c r="B3" s="5">`},
				"a result":          {s1, `<v>220.5</v>`, `<v>1</v>`},
			}},
		{"merging", Change{Sheets: data(Sheet{Merge: []Area{{1, 8, 3, 8}}, Unmerge: []Area{{1, 6, 3, 6}}})},
			[]string{s1, `<mergeCell ref="A6:C6"/>`, `<mergeCell ref="A8:C8"/>`},
			map[string][]string{"a third area": {s1, `<mergeCell ref="A8:C8"/>`, `<mergeCell ref="A8:C8"/><mergeCell ref="A9:C9"/>`}}},
		{"keeping rows in view", Change{Sheets: data(Sheet{Freeze: &Freeze{Rows: 2, Cols: 1}})},
			[]string{s1, `<pane ySplit="1" topLeftCell="A2"`, `<pane xSplit="1" ySplit="2" topLeftCell="B3"`},
			map[string][]string{"other rows": {s1, `ySplit="2"`, `ySplit="3"`}, "grid lines": {s1, ` showGridLines="0"`, ``}}},
		{"a tab colour", Change{Sheets: data(Sheet{TabColor: true})}, []string{s1, `FFFF0000`, `FF00FF00`},
			map[string][]string{"the other sheet's": {s2, `<dimension ref="A1:B3"/>`, `<sheetPr><tabColor rgb="FF00FF00"/></sheetPr><dimension ref="A1:B3"/>`}}},
		{"a width", Change{Sheets: data(Sheet{Widths: []Span{{3, 3}}})},
			[]string{s1, `<col min="2" max="3" width="14" style="1" customWidth="1"/>`, `<col min="2" max="2" width="14" style="1" customWidth="1"/><col min="3" max="3" width="30" style="1" customWidth="1"/>`},
			map[string][]string{"the column's format": {s1, `width="30" style="1"`, `width="30"`}, "the next column": {s1, `max="2" width="14"`, `max="2" width="15"`}}},
		{"hiding", Change{Sheets: []Sheet{{Name: "Data", From: "Data"}, {Name: "Přehled", From: "Přehled", Hidden: yes()}}},
			[]string{wb, `name="Přehled"`, `name="Přehled" state="hidden"`},
			map[string][]string{"hidden for good": {wb, `state="hidden"`, `state="veryHidden"`}, "the other too": {wb, `name="Data"`, `name="Data" state="hidden"`}}},
		{"renaming", Change{Sheets: data(Sheet{Name: "Zdroj dat"})}, renamed,
			map[string][]string{
				"a formula left behind":         {s2, `<f>'Zdroj dat'!B5*2</f>`, `<f>Data!B5*2</f>`},
				"a formula made something else": {s2, `'Zdroj dat'!B5*2`, `'Zdroj dat'!B5*3`},
				"a text that looks like one":    {s2, `"Data!B5"`, `"Zdroj!B5"`},
				"a chart left behind":           {"xl/charts/chart1.xml", `'Zdroj dat'!$B$2`, `Data!$B$2`},
				"a name left behind":            {wb, `'Zdroj dat'!$B$2`, `Data!$B$2`},
				"another name":                  {wb, `name="Přehled"`, `name="Prehled"`},
				"another workbook's sheet":      {s1, `[1]List1!A1`, `[2]List1!A1`},
			}},
		{"moving", Change{Sheets: []Sheet{{Name: "Přehled", From: "Přehled"}, {Name: "Data", From: "Data"}}},
			[]string{wb, `<sheet name="Data" sheetId="1" r:id="rId1"/><sheet name="Přehled" sheetId="2" r:id="rId2"/>`, `<sheet name="Přehled" sheetId="2" r:id="rId2"/><sheet name="Data" sheetId="1" r:id="rId1"/>`, wb, `localSheetId="0"`, `localSheetId="1"`, wb, `activeTab="0"`, `activeTab="1"`},
			map[string][]string{"a name that stayed": {wb, `localSheetId="1"`, `localSheetId="0"`}, "a value": {s1, `<v>100</v>`, `<v>1</v>`}}},
		{"a new sheet", Change{Sheets: []Sheet{{Name: "Data", From: "Data"}, {Name: "Přehled", From: "Přehled"}, {Name: "Nový", Cells: []Area{{1, 1, 2, 2}}}}}, addSheet(strings.Replace(newSheet, `<sheetData>`, `<sheetData><row r="1"><c r="A1"><v>1</v></c></row>`, 1)),
			map[string][]string{
				"a cell nobody asked for": {"xl/worksheets/sheet3.xml", `<c r="A1"><v>1</v></c>`, `<c r="A1"><v>1</v></c><c r="C1"><v>1</v></c>`, "xl/worksheets/sheet3.xml", `<dimension ref="A1"/>`, ``},
				"a hidden one":            {wb, `name="Nový"`, `name="Nový" state="hidden"`},
				"links in it":             {"xl/worksheets/sheet3.xml", `</worksheet>`, `<hyperlinks><hyperlink ref="A1" location="Data!A1"/></hyperlinks></worksheet>`},
				"a program in it":         {"xl/worksheets/sheet3.xml", `</worksheet>`, `<oleObjects/></worksheet>`},
			}},
		{"a chart less", Change{Sheets: overview(picture)},
			[]string{dr, anchor("1", "rId1"), ``, drels, `<Relationship Id="rId1" Type="` + ro + `chart" Target="../charts/chart1.xml"/>`, ``, "xl/charts/chart1.xml", "", "", ct, `<Override PartName="/xl/charts/chart1.xml" ContentType="application/vnd.openxmlformats-officedocument.drawingml.chart+xml"/>`, ``},
			map[string][]string{"the picture": {"xl/media/image1.png", `picture`, `other`}}},
		{"a chart moved on its sheet", Change{Sheets: overview(Chart{Sheet: "Přehled", Moved: true}, picture)}, []string{dr, `<xdr:col>1</xdr:col>`, `<xdr:col>5</xdr:col>`},
			map[string][]string{"its title": {"xl/charts/chart1.xml", `Tržby`, `Jiné`}, "the picture": {dr, `<xdr:col>9</xdr:col>`, `<xdr:col>7</xdr:col>`}}},
		{"a chart's look", Change{Sheets: overview(Chart{Sheet: "Přehled", Edited: true}, picture)},
			[]string{"xl/charts/chart1.xml", `Tržby`, `Nový název`, "xl/charts/chart1.xml", `<c:barChart>`, `<c:lineChart>`, "xl/charts/chart1.xml", `</c:barChart>`, `</c:lineChart>`},
			map[string][]string{"its data": {"xl/charts/chart1.xml", `$B$4`, `$B$3`}, "its place": {dr, `<xdr:col>1</xdr:col>`, `<xdr:col>5</xdr:col>`}}},
		{"a new chart", Change{Sheets: overview(chart, picture, Chart{})},
			[]string{dr, `</xdr:wsDr>`, anchor("12", "rId3") + `</xdr:wsDr>`, drels, `</Relationships>`, `<Relationship Id="rId3" Type="` + ro + `chart" Target="../charts/chart2.xml"/></Relationships>`,
				"xl/charts/chart2.xml", "", chartXML("B", "Data!$C$2:$C$4", "1"), ct, `</Types>`, `<Override PartName="/xl/charts/chart2.xml" ContentType="application/vnd.openxmlformats-officedocument.drawingml.chart+xml"/></Types>`},
			map[string][]string{
				"in place of the old one": {dr, anchor("1", "rId1"), anchor("1", "rId3")},
				"a picture instead":       {dr, anchor("12", "rId3"), strings.Replace(anchors, "9", "12", 1)},
				"data from outside":       {"xl/charts/_rels/chart2.xml.rels", "", relsXML("rId1|externalLinkPath|http://example.com/x|x")},
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			base := pack(t, plainBook(t))
			if err := Compare(base, pack(t, edit(t, plainBook(t), c.does...)), c.change); err != nil {
				t.Errorf("the change asked for: %v", err)
			}
			if c.change.Sheets != nil && Compare(base, pack(t, edit(t, plainBook(t), c.does...)), Change{Calculated: c.change.Calculated}) == nil {
				t.Error("the change passed without being asked for")
			}
			for name, more := range c.beside {
				if Compare(base, pack(t, edit(t, edit(t, plainBook(t), c.does...), more...)), c.change) == nil {
					t.Errorf("%s changed too, and nobody noticed", name)
				}
			}
		})
	}
}

// A deleted sheet may leave nothing behind that read it.
func TestDeletingASheet(t *testing.T) {
	drop := []string{s2, "", "", "xl/worksheets/_rels/sheet2.xml.rels", "", "", "xl/tables/table1.xml", "", "", "xl/drawings/drawing1.xml", "", "", "xl/drawings/_rels/drawing1.xml.rels", "", "",
		"xl/charts/chart1.xml", "", "", "xl/media/image1.png", "", "", wr, `<Relationship Id="rId2" Type="` + ro + `worksheet" Target="worksheets/sheet2.xml"/>`, ``, wb, `<sheet name="Přehled" sheetId="2" r:id="rId2"/>`, ``}
	change := Change{Sheets: []Sheet{{Name: "Data", From: "Data"}}}
	base := pack(t, plainBook(t))
	if err := Compare(base, pack(t, edit(t, plainBook(t), drop...)), change); err != nil {
		t.Error(err)
	}
	// The same, but a formula on the sheet that stays read the deleted one.
	reads := []string{s1, `<f>SUM(B2:B4)</f>`, `<f>SUM(Přehled!B2:B4)</f>`}
	base = pack(t, edit(t, plainBook(t), reads...))
	if Compare(base, pack(t, edit(t, edit(t, plainBook(t), reads...), drop...)), change) == nil {
		t.Error("a formula that read the deleted sheet passed")
	}
}

func TestRenamingRefusesIndirect(t *testing.T) {
	uses := []string{s2, `<f>IF(1,"Data!B5","")</f>`, `<f>INDIRECT("Data!B5")</f>`}
	base := pack(t, edit(t, plainBook(t), uses...))
	change := Change{Sheets: []Sheet{{Name: "Data", From: "Data"}, {Name: "Souhrn", From: "Přehled"}}}
	if Compare(base, pack(t, edit(t, edit(t, plainBook(t), uses...), wb, `name="Přehled"`, `name="Souhrn"`)), change) == nil {
		t.Error("a sheet was renamed under INDIRECT")
	}
}
