package sheetproof

import (
	_ "embed"
	"testing"
)

// engineTheme is the theme the Sheet engine gives a workbook without one.
//
//go:embed testdata/theme1.xml
var engineTheme string

// The workbook Crewship starts with, and the same one after its first full save.
func bareBook() map[string]string {
	return map[string]string{
		ct: head + `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/>` +
			`<Override PartName="/xl/worksheets/sheet1.xml" ContentType="` + cs + `worksheet+xml"/><Override PartName="/xl/styles.xml" ContentType="` + cs + `styles+xml"/></Types>`,
		"_rels/.rels": relsXML("rId1|officeDocument|xl/workbook.xml"),
		wb:            head + `<workbook ` + xm + `><sheets><sheet name="Sheet1" sheetId="1" r:id="rId1"/></sheets></workbook>`,
		wr:            relsXML("rId1|worksheet|worksheets/sheet1.xml", "rId2|styles|styles.xml"),
		s1:            head + `<worksheet ` + xm + `><sheetData/></worksheet>`,
		st: head + `<styleSheet ` + xm + `><fonts count="1"><font><sz val="11"/><name val="Calibri"/><family val="2"/></font></fonts><fills count="2"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill></fills>` +
			`<borders count="1"><border><left/><right/><top/><bottom/><diagonal/></border></borders><cellStyleXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs><cellXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0"/></cellXfs>` +
			`<cellStyles count="1"><cellStyle name="Normal" xfId="0" builtinId="0"/></cellStyles></styleSheet>`,
	}
}

var firstSave = []string{
	"xl/theme/theme1.xml", "", engineTheme,
	ct, `</Types>`, `<Override PartName="/xl/theme/theme1.xml" ContentType="application/vnd.openxmlformats-officedocument.theme+xml"/><Override PartName="/docProps/core.xml" ContentType="application/vnd.openxmlformats-package.core-properties+xml"/><Override PartName="/docProps/app.xml" ContentType="application/vnd.openxmlformats-officedocument.extended-properties+xml"/></Types>`,
	"docProps/core.xml", "", `<cp:coreProperties xmlns:cp="http://schemas.openxmlformats.org/package/2006/metadata/core-properties"></cp:coreProperties>`,
	"docProps/app.xml", "", `<Properties xmlns="http://schemas.openxmlformats.org/officeDocument/2006/extended-properties"><Application>GridCraft</Application></Properties>`,
	"_rels/.rels", `</Relationships>`, `<Relationship Id="rId2" Type="` + relCore + `" Target="docProps/core.xml"/><Relationship Id="rId3" Type="` + ro + `extended-properties" Target="docProps/app.xml"/></Relationships>`,
	wr, `</Relationships>`, `<Relationship Id="rId3" Type="` + ro + `theme" Target="theme/theme1.xml"/></Relationships>`,
	wb, `<sheets>`, `<fileVersion appName="gridcraft"/><workbookPr/><bookViews><workbookView activeTab="0"/></bookViews><sheets>`, wb, `</sheets>`, `</sheets><calcPr calcId="191029" fullCalcOnLoad="1"/>`,
	st, `<sz val="11"/><name val="Calibri"/><family val="2"/>`, `<sz val="11"/><color theme="1"/><name val="Calibri"/><family val="2"/><scheme val="minor"/>`,
	st, `<patternFill patternType="gray125"/>`, `<patternFill patternType="gray125"><bgColor indexed="64"/></patternFill>`,
	st, `</cellStyles>`, `</cellStyles><dxfs count="0"></dxfs><tableStyles count="0" defaultTableStyle="TableStyleMedium2" defaultPivotStyle="PivotStyleLight16"/>`,
}

func TestFirstSaveOfABareWorkbook(t *testing.T) {
	base := pack(t, bareBook())
	if err := Compare(t.Context(), base, pack(t, edit(t, bareBook(), firstSave...)), Change{}); err != nil {
		t.Fatal(err)
	}
	for name, more := range map[string][]string{
		"a theme with white text":  {"xl/theme/theme1.xml", `000000`, `FFFFFF`},
		"a theme with a font":      {"xl/theme/theme1.xml", `Calibri"/><a:ea typeface=""/><a:cs typeface=""/></a:minorFont>`, `Arial"/><a:ea typeface=""/><a:cs typeface=""/></a:minorFont>`},
		"another accent":           {"xl/theme/theme1.xml", `<a:accent1><a:srgbClr val="`, `<a:accent1><a:srgbClr val="0`},
		"another text colour":      {st, `<color theme="1"/>`, `<color theme="4"/>`},
		"another font":             {st, `name val="Calibri"`, `name val="Arial"`},
		"an author":                {"docProps/core.xml", `</cp:coreProperties>`, `<cp:author>x</cp:author></cp:coreProperties>`},
		"other properties":         {"docProps/app.xml", `</Properties>`, `<Company>x</Company></Properties>`},
		"another calculation mode": {wb, `<calcPr calcId="191029"`, `<calcPr calcId="191029" calcMode="manual"`},
		"the 1904 calendar":        {wb, `<workbookPr/>`, `<workbookPr date1904="1"/>`},
		"a conditional style":      {st, `<dxfs count="0"></dxfs>`, `<dxfs count="1"><dxf/></dxfs>`},
		"a value":                  {s1, `<sheetData/>`, `<sheetData><row r="1"><c r="A1"><v>1</v></c></row></sheetData>`},
	} {
		if Compare(t.Context(), base, pack(t, edit(t, edit(t, bareBook(), firstSave...), more...)), Change{}) == nil {
			t.Errorf("%s came along unnoticed", name)
		}
	}
	// A workbook with a theme of its own gets no such exception.
	if Compare(t.Context(), pack(t, full()), pack(t, edit(t, full(), st, `<font><b/><sz val="11"/></font>`, `<font><b/><sz val="11"/><color theme="1"/></font>`)), Change{}) == nil {
		t.Error("a colour was added to a workbook with a theme")
	}
}
