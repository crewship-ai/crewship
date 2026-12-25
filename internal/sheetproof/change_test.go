package sheetproof

import (
	"strings"
	"testing"
)

func yes() *bool { v := true; return &v }

func text(s string) *string { return &s }

// onLoad asks for a calculation, as a file with new results must.
var onLoad = []string{wb, `<calcPr calcId="191029"/>`, `<calcPr calcId="191029" fullCalcOnLoad="1"/>`}

// simpleBook is plainBook without what may refer to a sheet in a way nobody
// here reads, so its sheets can be renamed, moved and deleted.
func simpleBook(t *testing.T) map[string]string {
	return edit(t, plainBook(t),
		wb, `<workbookProtection lockStructure="1"/>`, ``, wb, `<externalReferences><externalReference r:id="rId7"/></externalReferences>`, ``,
		wr, `<Relationship Id="rId7" Type="`+ro+`externalLink" Target="externalLinks/externalLink1.xml"/>`, ``,
		wr, `<Relationship Id="rId9" Type="http://schemas.microsoft.com/office/2006/relationships/vbaProject" Target="vbaProject.bin"/>`, ``,
		"xl/vbaProject.bin", "", "", "xl/externalLinks/externalLink1.xml", "", "", "xl/externalLinks/_rels/externalLink1.xml.rels", "", "",
		"_rels/.rels", `<Relationship Id="rId3" Type="`+ro+`customXml" Target="customXml/item1.xml"/>`, ``, "customXml/item1.xml", "", "",
		s1, `<f>[1]List1!A1</f>`, `<f>1+6</f>`, s1, `<extLst><ext uri="{X}"><x14:thing xmlns:x14="http://schemas.microsoft.com/office/spreadsheetml/2009/9/main" v="1"/></ext></extLst>`, ``)
}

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
		simple bool
		does   []string
		beside map[string][]string // what must not pass together with it
	}{
		{"cells", Change{Sheets: data(Sheet{Cells: []Cell{{2, 2, 200.0}, {2, 3, 100.0}}})}, false,
			[]string{onLoad[0], onLoad[1], onLoad[2], s1, `<v>100</v>`, `<v>200</v>`, s1, `<v>120.5</v>`, `<v>100</v>`, s1, `<v>220.5</v>`, `<v>300</v>`, s2, `<v>441</v>`, `<v>600</v>`, "xl/charts/chart1.xml", `<c:ptCount val="3"/><c:pt idx="0"><c:v>100</c:v></c:pt><c:pt idx="1"><c:v>120.5</c:v></c:pt>`, `<c:ptCount val="3"/><c:pt idx="0"><c:v>200</c:v></c:pt><c:pt idx="1"><c:v>100</c:v></c:pt>`},
			map[string][]string{
				"a written cell lost":                {s1, `<c r="B3" s="1"><v>100</v></c>`, `<c r="B3" s="1"/>`},
				"a written cell as text":             {s1, `<c r="B3" s="1"><v>100</v></c>`, `<c r="B3" s="1" t="str"><v>100</v></c>`},
				"its number format":                  {s1, `<c r="B3" s="1">`, `<c r="B3">`},
				"a chart's points":                   {"xl/charts/chart1.xml", `<c:v>200</c:v>`, `<c:v>201</c:v>`},
				"a result nobody will calculate":     {wb, ` fullCalcOnLoad="1"`, ``},
				"a result the change does not reach": {s1, `<v>7</v>`, `<v>8</v>`},
				"another cell":                       {s1, `<c r="D3" t="b"><v>1</v></c>`, `<c r="D3" t="b"><v>0</v></c>`},
				"another formula":                    {s1, `<f>SUM(B2:B4)</f>`, `<f>SUM(B2:B9)</f>`},
				"a font":                             {s1, `<c r="B3" s="1">`, `<c r="B3" s="3">`},
				"a chart's title":                    {"xl/charts/chart1.xml", `Tržby`, `Jiné`},
				"a chart's cells":                    {"xl/charts/chart1.xml", `$B$4`, `$B$9`},
				"the width somebody chose":           {s1, `width="14"`, `width="20"`},
			}},
		{"the format of a cell beside", Change{Sheets: data(Sheet{Cells: []Cell{{4, 4, 1.0}}, Likes: []Like{{4, 4, 2, 3, true}}})}, false,
			[]string{onLoad[0], onLoad[1], onLoad[2], s1, `<c r="B4" s="0"/>`, `<c r="B4" s="0"/><c r="D4" s="1"><v>1</v></c>`},
			map[string][]string{
				"no format":             {s1, `<c r="D4" s="1">`, `<c r="D4">`},
				"another format":        {s1, `<c r="D4" s="1">`, `<c r="D4" s="2">`},
				"the cell it came from": {s1, `<c r="B3" s="1">`, `<c r="B3">`},
			}},
		{"the format of a cell beside but its number format", Change{Sheets: data(Sheet{Cells: []Cell{{4, 4, 1.0}}, Likes: []Like{{4, 4, 2, 3, false}}})}, false,
			[]string{onLoad[0], onLoad[1], onLoad[2], s1, `<c r="B4" s="0"/>`, `<c r="B4" s="0"/><c r="D4"><v>1</v></c>`},
			map[string][]string{"its number format": {s1, `<c r="D4">`, `<c r="D4" s="1">`}}},
		{"a font", Change{Sheets: data(Sheet{Formats: []Format{{Area: Area{2, 2, 2, 2}, Bold: yes()}}})}, false,
			[]string{s1, `<c r="B2" s="1">`, `<c r="B2" s="5">`, st, `</cellXfs>`, `<xf numFmtId="164" fontId="1" fillId="0" borderId="0" xfId="0" applyNumberFormat="1" applyFont="1"/></cellXfs>`},
			map[string][]string{
				"not bold":          {st, `fontId="1" fillId="0" borderId="0" xfId="0" applyNumberFormat="1"`, `fontId="0" fillId="0" borderId="0" xfId="0" applyNumberFormat="1"`},
				"bold and red":      {st, `<font><b/><sz val="11"/></font>`, `<font><b/><sz val="11"/><color rgb="FFFF0000"/></font>`, st, `fontId="1" fillId="0" borderId="0"/></cellStyleXfs>`, `fontId="0" fillId="0" borderId="0"/></cellStyleXfs>`},
				"bold switched off": {st, `applyNumberFormat="1" applyFont="1"`, `applyNumberFormat="1" applyFont="0"`},
				"its value":         {s1, `<v>100</v>`, `<v>1</v>`},
				"its number format": {st, `<xf numFmtId="164" fontId="1"`, `<xf numFmtId="0" fontId="1"`},
				"a neighbour":       {s1, `<c r="B3" s="1">`, `<c r="B3" s="5">`},
				"a result":          {s1, `<v>220.5</v>`, `<v>1</v>`},
			}},
		{"merging", Change{Sheets: data(Sheet{Merge: []Area{{1, 8, 3, 8}}, Unmerge: []Area{{1, 6, 3, 6}}})}, false,
			[]string{s1, `<mergeCell ref="A6:C6"/>`, `<mergeCell ref="A8:C8"/>`},
			map[string][]string{"a third area": {s1, `<mergeCell ref="A8:C8"/>`, `<mergeCell ref="A8:C8"/><mergeCell ref="A9:C9"/>`}}},
		{"keeping rows in view", Change{Sheets: data(Sheet{Freeze: &Freeze{Rows: 2, Cols: 1}})}, false,
			[]string{s1, `<pane ySplit="1" topLeftCell="A2"`, `<pane xSplit="1" ySplit="2" topLeftCell="B3"`},
			map[string][]string{"other rows": {s1, `ySplit="2"`, `ySplit="3"`}, "grid lines": {s1, ` showGridLines="0"`, ``}}},
		{"a tab colour", Change{Sheets: data(Sheet{TabColor: text("00FF00")})}, false, []string{s1, `FFFF0000`, `FF00FF00`},
			map[string][]string{"another colour": {s1, `FF00FF00`, `FF00FF01`}, "the other sheet's": {s2, `<dimension ref="A1:B3"/>`, `<sheetPr><tabColor rgb="FF00FF00"/></sheetPr><dimension ref="A1:B3"/>`}}},
		{"a width", Change{Sheets: data(Sheet{Widths: []Width{{3, 3, 29.5}}})}, false,
			[]string{s1, `<col min="2" max="3" width="14" style="1" customWidth="1"/>`, `<col min="2" max="2" width="14" style="1" customWidth="1"/><col min="3" max="3" width="30.2109375" style="1" customWidth="1"/>`},
			map[string][]string{"another width": {s1, `width="30.2109375"`, `width="30.5"`}, "the column's format": {s1, `width="30.2109375" style="1"`, `width="30.2109375"`}, "the next column": {s1, `max="2" width="14"`, `max="2" width="15"`}}},
		{"hiding", Change{Sheets: []Sheet{{Name: "Data", From: "Data"}, {Name: "Přehled", From: "Přehled", Hidden: yes()}}}, false,
			[]string{wb, `name="Přehled"`, `name="Přehled" state="hidden"`},
			map[string][]string{"hidden for good": {wb, `state="hidden"`, `state="veryHidden"`}, "the other too": {wb, `name="Data"`, `name="Data" state="hidden"`}}},
		{"renaming", Change{Sheets: data(Sheet{Name: "Zdroj dat"})}, true, renamed,
			map[string][]string{
				"a formula left behind":         {s2, `<f>'Zdroj dat'!B5*2</f>`, `<f>Data!B5*2</f>`},
				"a formula made something else": {s2, `'Zdroj dat'!B5*2`, `'Zdroj dat'!B5*3`},
				"a text that looks like one":    {s2, `"Data!B5"`, `"Zdroj!B5"`},
				"a chart left behind":           {"xl/charts/chart1.xml", `'Zdroj dat'!$B$2`, `Data!$B$2`},
				"a name left behind":            {wb, `'Zdroj dat'!$B$2`, `Data!$B$2`},
				"another name":                  {wb, `name="Přehled"`, `name="Prehled"`},
				"a link left behind":            {s1, `location="'Zdroj dat'!A1"`, `location="Data!A1"`},
			}},
		{"moving", Change{Sheets: []Sheet{{Name: "Přehled", From: "Přehled"}, {Name: "Data", From: "Data"}}}, true,
			[]string{wb, `<sheet name="Data" sheetId="1" r:id="rId1"/><sheet name="Přehled" sheetId="2" r:id="rId2"/>`, `<sheet name="Přehled" sheetId="2" r:id="rId2"/><sheet name="Data" sheetId="1" r:id="rId1"/>`, wb, `localSheetId="0"`, `localSheetId="1"`, wb, `activeTab="0"`, `activeTab="1"`},
			map[string][]string{"a name that stayed": {wb, `localSheetId="1"`, `localSheetId="0"`}, "a value": {s1, `<v>100</v>`, `<v>1</v>`}}},
		{"a new sheet", Change{Sheets: []Sheet{{Name: "Data", From: "Data"}, {Name: "Přehled", From: "Přehled"}, {Name: "Nový", Cells: []Cell{{1, 1, 1.0}}}}}, false, addSheet(strings.Replace(newSheet, `<sheetData>`, `<sheetData><row r="1"><c r="A1"><v>1</v></c></row>`, 1)),
			map[string][]string{
				"a cell nobody asked for": {"xl/worksheets/sheet3.xml", `<c r="A1"><v>1</v></c>`, `<c r="A1"><v>1</v></c><c r="C1"><v>1</v></c>`, "xl/worksheets/sheet3.xml", `<dimension ref="A1"/>`, ``},
				"a hidden one":            {wb, `name="Nový"`, `name="Nový" state="hidden"`},
				"links in it":             {"xl/worksheets/sheet3.xml", `</worksheet>`, `<hyperlinks><hyperlink ref="A1" location="Data!A1"/></hyperlinks></worksheet>`},
				"a program in it":         {"xl/worksheets/sheet3.xml", `</worksheet>`, `<oleObjects/></worksheet>`},
			}},
		{"a chart less", Change{Sheets: overview(picture)}, false,
			[]string{dr, anchor("1", "rId1"), ``, drels, `<Relationship Id="rId1" Type="` + ro + `chart" Target="../charts/chart1.xml"/>`, ``, "xl/charts/chart1.xml", "", "", ct, `<Override PartName="/xl/charts/chart1.xml" ContentType="application/vnd.openxmlformats-officedocument.drawingml.chart+xml"/>`, ``},
			map[string][]string{"the picture": {"xl/media/image1.png", `picture`, `other`}}},
		{"a chart moved on its sheet", Change{Sheets: overview(Chart{Sheet: "Přehled", At: &Area{6, 1, 6, 1}}, picture)}, false, []string{dr, `<xdr:col>1</xdr:col>`, `<xdr:col>5</xdr:col>`},
			map[string][]string{"its title": {"xl/charts/chart1.xml", `Tržby`, `Jiné`}, "the picture": {dr, `<xdr:col>9</xdr:col>`, `<xdr:col>7</xdr:col>`}}},
		{"a chart's title", Change{Sheets: overview(Chart{Sheet: "Přehled", Title: text("Nový název")}, picture)}, false,
			[]string{"xl/charts/chart1.xml", `Tržby`, `Nový název`},
			map[string][]string{"another title": {"xl/charts/chart1.xml", `Nový název`, `Nový nazev`}, "its type": {"xl/charts/chart1.xml", `<c:barDir val="col"/>`, `<c:barDir val="bar"/>`}, "its points": {"xl/charts/chart1.xml", `<c:v>120.5</c:v>`, `<c:v>0</c:v>`},
				"its data": {"xl/charts/chart1.xml", `$B$4`, `$B$3`}, "its place": {dr, `<xdr:col>1</xdr:col>`, `<xdr:col>5</xdr:col>`}}},
		{"a new chart", Change{Sheets: overview(chart, picture, Chart{At: &Area{13, 1, 13, 1}, Title: text("B"), Type: "column", DataSheet: "Data", Data: Area{2, 1, 2, 4}})}, false,
			[]string{dr, `</xdr:wsDr>`, anchor("12", "rId3") + `</xdr:wsDr>`, drels, `</Relationships>`, `<Relationship Id="rId3" Type="` + ro + `chart" Target="../charts/chart2.xml"/></Relationships>`,
				"xl/charts/chart2.xml", "", chartXML("B", "Data!$B$2:$B$4", "100"), ct, `</Types>`, `<Override PartName="/xl/charts/chart2.xml" ContentType="application/vnd.openxmlformats-officedocument.drawingml.chart+xml"/></Types>`},
			map[string][]string{
				"other cells":             {"xl/charts/chart2.xml", `$B$4`, `$B$3`},
				"other points":            {"xl/charts/chart2.xml", `<c:v>120.5</c:v>`, `<c:v>12</c:v>`},
				"another type":            {"xl/charts/chart2.xml", `<c:barDir val="col"/>`, `<c:barDir val="bar"/>`},
				"values of its own":       {"xl/charts/chart2.xml", `<c:val>`, `<c:cat><c:numLit><c:pt idx="0"><c:v>1</c:v></c:pt></c:numLit></c:cat><c:val>`},
				"another place":           {dr, `<xdr:col>12</xdr:col>`, `<xdr:col>13</xdr:col>`},
				"in place of the old one": {dr, anchor("1", "rId1"), anchor("1", "rId3")},
				"a picture instead":       {dr, anchor("12", "rId3"), strings.Replace(anchors, "9", "12", 1)},
				"data from outside":       {"xl/charts/_rels/chart2.xml.rels", "", relsXML("rId1|externalLinkPath|http://example.com/x|x")},
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			book := plainBook
			if c.simple {
				book = simpleBook
			}
			base := pack(t, book(t))
			if err := Compare(t.Context(), base, pack(t, edit(t, book(t), c.does...)), c.change); err != nil {
				t.Errorf("the change asked for: %v", err)
			}
			if c.change.Sheets != nil && Compare(t.Context(), base, pack(t, edit(t, book(t), c.does...)), Change{}) == nil {
				t.Error("the change passed without being asked for")
			}
			for name, more := range c.beside {
				if Compare(t.Context(), base, pack(t, edit(t, edit(t, book(t), c.does...), more...)), c.change) == nil {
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
	base := pack(t, simpleBook(t))
	if Compare(t.Context(), base, pack(t, edit(t, simpleBook(t), drop...)), change) == nil {
		t.Error("a sheet with a table was deleted, though formulas may name the table")
	}
	table := []string{s2, `<tableParts count="1"><tablePart r:id="rId2"/></tableParts>`, ``, "xl/worksheets/_rels/sheet2.xml.rels", `<Relationship Id="rId2" Type="` + ro + `table" Target="../tables/table1.xml"/>`, ``, "xl/tables/table1.xml", "", ""}
	bare := func() map[string]string { return edit(t, simpleBook(t), table...) }
	drop = append(drop[:6:6], drop[9:]...)
	base = pack(t, bare())
	if err := Compare(t.Context(), base, pack(t, edit(t, bare(), drop...)), change); err != nil {
		t.Error(err)
	}
	// The same, but a formula on the sheet that stays read the deleted one.
	reads := []string{s1, `<f>SUM(B2:B4)</f>`, `<f>SUM(Přehled!B2:B4)</f>`}
	base = pack(t, edit(t, bare(), reads...))
	if Compare(t.Context(), base, pack(t, edit(t, edit(t, bare(), reads...), drop...)), change) == nil {
		t.Error("a formula that read the deleted sheet passed")
	}
	// The same for the limit of a colour scale that finds the sheet by a text.
	for limit, ok := range map[string]bool{"$B$5": true, "Přehled!$B$3": false, `INDIRECT(&quot;Přehled!$B$3&quot;)`: false} {
		scale := []string{s1, `<pageSetup orientation="landscape"/>`, colourScale(limit)}
		base = pack(t, edit(t, bare(), scale...))
		if err := Compare(t.Context(), base, pack(t, edit(t, edit(t, bare(), scale...), drop...)), change); (err == nil) != ok {
			t.Errorf("a colour scale up to %s: %v", limit, err)
		}
	}
}

func TestRenamingRefusesIndirect(t *testing.T) {
	uses := []string{s2, `<f>IF(1,"Data!B5","")</f>`, `<f>INDIRECT("Data!B5")</f>`}
	base := pack(t, edit(t, simpleBook(t), uses...))
	change := Change{Sheets: []Sheet{{Name: "Data", From: "Data"}, {Name: "Souhrn", From: "Přehled"}}}
	if Compare(t.Context(), base, pack(t, edit(t, edit(t, simpleBook(t), uses...), wb, `name="Přehled"`, `name="Souhrn"`)), change) == nil {
		t.Error("a sheet was renamed under INDIRECT")
	}
}

// colourScale is a rule for B2:B4 that ends at limit, and what follows it in the sheet.
func colourScale(limit string) string {
	return `<conditionalFormatting sqref="B2:B4"><cfRule type="colorScale" priority="9"><colorScale><cfvo type="min"/><cfvo type="formula" val="` + limit + `"/><color rgb="FFA10000"/><color rgb="FF00FF00"/></colorScale></cfRule></conditionalFormatting><pageSetup orientation="landscape"/>`
}

// The limit of a colour scale, data bar or icon set is a formula in an
// attribute. It follows its sheet, or the change does not pass.
func TestLimitsOfScalesFollowTheirSheet(t *testing.T) {
	const wasNamed, isNamed = `name="Přehled"`, `name="Souhrn"`
	book := func(limit, name string) []byte {
		return pack(t, edit(t, simpleBook(t), s1, `<pageSetup orientation="landscape"/>`, colourScale(limit), wb, wasNamed, name))
	}
	renamed := Change{Sheets: []Sheet{{Name: "Data", From: "Data"}, {Name: "Souhrn", From: "Přehled"}}}
	for name, c := range map[string]struct {
		before, after string
		ok            bool
	}{
		"follows":               {"Přehled!$B$3", "Souhrn!$B$3", true},
		"unchanged INDIRECT":    {`INDIRECT(&quot;Přehled!$B$3&quot;)`, `INDIRECT(&quot;Přehled!$B$3&quot;)`, false},
		"INDIRECT with blanks":  {`INDIRECT  (&quot;Přehled!$B$3&quot;)`, `INDIRECT  (&quot;Přehled!$B$3&quot;)`, false},
		"a text that is a name": {`IF($B$5=&quot;Přehled!&quot;,1,2)`, `IF($B$5=&quot;Přehled!&quot;,1,2)`, true},
		"follows quoted":        {"'Přehled'!$B$3", "'Souhrn'!$B$3", true},
		"left behind":           {"Přehled!$B$3", "Přehled!$B$3", false},
		"another cell":          {"Přehled!$B$3", "Souhrn!$B$4", false},
		"of its own sheet":      {"$B$5", "$B$5", true},
		"of an unchanged sheet": {"Data!$B$5", "Data!$B$5", true},
		"a number":              {"33", "33", true},
		"another number":        {"33", "34", false},
	} {
		if err := Compare(t.Context(), book(c.before, wasNamed), book(c.after, isNamed), renamed); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	same := book("Přehled!$B$3", wasNamed)
	if err := Compare(t.Context(), same, same, Change{}); err != nil {
		t.Errorf("nothing changed: %v", err)
	}
}

// A text can name a sheet wherever the workbook holds a formula. Such a formula
// is as it was after a sheet got another name, and reads nothing.
func TestRenamingRefusesIndirectEverywhere(t *testing.T) {
	renamed := Change{Sheets: []Sheet{{Name: "Data", From: "Data"}, {Name: "Souhrn", From: "Přehled"}}}
	rename := []string{wb, `name="Přehled"`, `name="Souhrn"`}
	const setup = `<pageSetup orientation="landscape"/>`
	// A program may leave blanks before the bracket, and the call is still one.
	for _, reads := range []string{`INDIRECT("Přehled!$B$3")`, `INDIRECT  ("Přehled!$B$3")`} {
		for name, with := range map[string][]string{
			"a cell":                {s2, `<f>IF(1,"Data!B5","")</f>`, `<f>` + reads + `</f>`},
			"a conditional format":  {s1, setup, `<conditionalFormatting sqref="B2:B4"><cfRule type="expression" dxfId="0" priority="9"><formula>` + reads + `</formula></cfRule></conditionalFormatting>` + setup},
			"a limit of a scale":    {s1, setup, colourScale(strings.ReplaceAll(reads, `"`, `&quot;`))},
			"a validation":          {s1, `<dataValidations count="1">`, `<dataValidations count="2">`, s1, `</dataValidations>`, `<dataValidation type="list" sqref="E2:E4"><formula1>` + reads + `</formula1></dataValidation></dataValidations>`},
			"a validation's end":    {s1, `<dataValidations count="1">`, `<dataValidations count="2">`, s1, `</dataValidations>`, `<dataValidation type="whole" sqref="E2:E4"><formula1>1</formula1><formula2>` + reads + `</formula2></dataValidation></dataValidations>`},
			"a defined name":        {wb, `</definedNames>`, `<definedName name="Zdroj">` + reads + `</definedName></definedNames>`},
			"a chart":               {"xl/charts/chart1.xml", `<c:f>Data!$B$1</c:f>`, `<c:f>` + reads + `</c:f>`},
			"a column of a table":   {"xl/tables/table1.xml", `</tableColumns>`, `<tableColumn id="9" name="X"><calculatedColumnFormula>` + reads + `</calculatedColumnFormula></tableColumn></tableColumns>`},
			"the total of a column": {"xl/tables/table1.xml", `</tableColumns>`, `<tableColumn id="9" name="X"><totalsRowFormula>` + reads + `</totalsRowFormula></tableColumn></tableColumns>`},
		} {
			base := pack(t, edit(t, simpleBook(t), with...))
			if err := Compare(t.Context(), base, base, Change{}); err != nil {
				t.Errorf("%s with %s, nothing changed: %v", name, reads, err)
			}
			if Compare(t.Context(), base, pack(t, edit(t, edit(t, simpleBook(t), with...), rename...)), renamed) == nil {
				t.Errorf("%s: a sheet was renamed under %s", name, reads)
			}
		}
	}
}
