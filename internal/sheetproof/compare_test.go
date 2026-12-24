package sheetproof

import (
	"archive/zip"
	"bytes"
	"strings"
	"testing"
)

const (
	head = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n"
	xm   = `xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"`
	ro   = `http://schemas.openxmlformats.org/officeDocument/2006/relationships/`
	cs   = `application/vnd.openxmlformats-officedocument.spreadsheetml.`
)

func relsXML(lines ...string) string {
	out := head + `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`
	for _, l := range lines {
		f := strings.Split(l, "|")
		kind := f[1]
		if !strings.Contains(kind, ":") {
			kind = ro + kind
		}
		out += `<Relationship Id="` + f[0] + `" Type="` + kind + `" Target="` + f[2] + `"`
		if len(f) > 3 {
			out += ` TargetMode="External"`
		}
		out += `/>`
	}
	return out + `</Relationships>`
}

// full is a workbook with one of nearly everything: styles, rich text, merged
// cells, conditional formats, validation, protection, a filter, names, links, a
// comment, a table, a chart, a picture, a pivot table, macros, another
// workbook, custom data and extensions.
func full() map[string]string {
	return map[string]string{
		"[Content_Types].xml": head + `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
			`<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/>` +
			`<Default Extension="png" ContentType="image/png"/><Default Extension="bin" ContentType="application/vnd.ms-office.vbaProject"/><Default Extension="vml" ContentType="application/vnd.openxmlformats-officedocument.vmlDrawing"/>` +
			`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.ms-excel.sheet.macroEnabled.main+xml"/>` +
			`<Override PartName="/xl/worksheets/sheet1.xml" ContentType="` + cs + `worksheet+xml"/><Override PartName="/xl/worksheets/sheet2.xml" ContentType="` + cs + `worksheet+xml"/>` +
			`<Override PartName="/xl/styles.xml" ContentType="` + cs + `styles+xml"/><Override PartName="/xl/sharedStrings.xml" ContentType="` + cs + `sharedStrings+xml"/>` +
			`<Override PartName="/xl/theme/theme1.xml" ContentType="application/vnd.openxmlformats-officedocument.theme+xml"/>` +
			`<Override PartName="/xl/calcChain.xml" ContentType="` + cs + `calcChain+xml"/><Override PartName="/xl/comments1.xml" ContentType="` + cs + `comments+xml"/>` +
			`<Override PartName="/xl/tables/table1.xml" ContentType="` + cs + `table+xml"/><Override PartName="/xl/drawings/drawing1.xml" ContentType="application/vnd.openxmlformats-officedocument.drawing+xml"/>` +
			`<Override PartName="/xl/charts/chart1.xml" ContentType="application/vnd.openxmlformats-officedocument.drawingml.chart+xml"/><Override PartName="/xl/pivotTables/pivotTable1.xml" ContentType="` + cs + `pivotTable+xml"/>` +
			`<Override PartName="/xl/pivotCache/pivotCacheDefinition1.xml" ContentType="` + cs + `pivotCacheDefinition+xml"/><Override PartName="/xl/pivotCache/pivotCacheRecords1.xml" ContentType="` + cs + `pivotCacheRecords+xml"/>` +
			`<Override PartName="/xl/externalLinks/externalLink1.xml" ContentType="` + cs + `externalLink+xml"/><Override PartName="/docProps/core.xml" ContentType="application/vnd.openxmlformats-package.core-properties+xml"/></Types>`,
		"_rels/.rels": relsXML("rId1|officeDocument|xl/workbook.xml", "rId2|http://schemas.openxmlformats.org/package/2006/relationships/metadata/core-properties|docProps/core.xml", "rId3|customXml|customXml/item1.xml"),
		"docProps/core.xml": head + `<cp:coreProperties xmlns:cp="http://schemas.openxmlformats.org/package/2006/metadata/core-properties" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:dcterms="http://purl.org/dc/terms/" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">` +
			`<dc:creator>Jana</dc:creator><dcterms:created xsi:type="dcterms:W3CDTF">2025-01-02T03:04:05Z</dcterms:created></cp:coreProperties>`,
		"customXml/item1.xml": `<data>keep</data>`,
		"xl/_rels/workbook.xml.rels": relsXML("rId1|worksheet|worksheets/sheet1.xml", "rId2|worksheet|worksheets/sheet2.xml", "rId3|styles|styles.xml", "rId4|sharedStrings|sharedStrings.xml", "rId5|theme|theme/theme1.xml",
			"rId6|calcChain|calcChain.xml", "rId7|externalLink|externalLinks/externalLink1.xml", "rId8|pivotCacheDefinition|pivotCache/pivotCacheDefinition1.xml", "rId9|http://schemas.microsoft.com/office/2006/relationships/vbaProject|vbaProject.bin"),
		"xl/workbook.xml": head + `<workbook ` + xm + `><workbookPr codeName="Sesit"/><workbookProtection lockStructure="1"/><bookViews><workbookView activeTab="0"/></bookViews><sheets><sheet name="Data" sheetId="1" r:id="rId1"/><sheet name="Přehled" sheetId="2" r:id="rId2"/></sheets>` +
			`<externalReferences><externalReference r:id="rId7"/></externalReferences><definedNames><definedName name="_xlnm.Print_Area" localSheetId="0">Data!$A$1:$C$5</definedName><definedName name="Trzby">Data!$B$2:$B$4</definedName></definedNames>` +
			`<calcPr calcId="191029"/><pivotCaches><pivotCache cacheId="1" r:id="rId8"/></pivotCaches></workbook>`,
		"xl/theme/theme1.xml":  head + `<a:theme xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" name="Office"><a:accent val="4472C4"/></a:theme>`,
		"xl/vbaProject.bin":    "\x00\x01macro code",
		"xl/calcChain.xml":     head + `<calcChain ` + xm + `><c r="B5" i="1"/></calcChain>`,
		"xl/sharedStrings.xml": head + `<sst ` + xm + ` count="4" uniqueCount="5"><si><t>Měsíc</t></si><si><t xml:space="preserve"> Tržby  celkem</t></si><si><r><rPr><b/></rPr><t>tučně</t></r><r><t xml:space="preserve"> dál</t></r></si><si><t>unused</t></si><si><t>Leden</t></si></sst>`,
		"xl/styles.xml": head + `<styleSheet ` + xm + `><numFmts count="1"><numFmt numFmtId="164" formatCode="#,##0.00 &quot;Kč&quot;"/></numFmts><fonts count="3"><font><sz val="11"/></font><font><b/><sz val="11"/></font><font><i/></font></fonts>` +
			`<fills count="2"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill></fills><borders count="1"><border><left/><right/></border></borders>` +
			`<cellStyleXfs count="2"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/><xf numFmtId="0" fontId="1" fillId="0" borderId="0"/></cellStyleXfs>` +
			`<cellXfs count="5"><xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0"/><xf numFmtId="164" fontId="0" fillId="0" borderId="0" xfId="0" applyNumberFormat="1"/><xf numFmtId="0" fontId="1" fillId="0" borderId="0" xfId="1" applyFont="1"><alignment horizontal="center"/></xf>` +
			`<xf numFmtId="0" fontId="2" fillId="0" borderId="0" xfId="0"/><xf numFmtId="14" fontId="0" fillId="0" borderId="0" xfId="0" applyProtection="1"><protection locked="0"/></xf></cellXfs>` +
			`<cellStyles count="2"><cellStyle name="Normal" xfId="0" builtinId="0"/><cellStyle name="Nadpis" xfId="1"/></cellStyles><dxfs count="1"><dxf><font><b/></font></dxf></dxfs></styleSheet>`,
		"xl/worksheets/sheet1.xml": head + `<worksheet ` + xm + `><sheetPr><tabColor rgb="FFFF0000"/></sheetPr><dimension ref="A1:D6"/><sheetViews><sheetView showGridLines="0" tabSelected="1" workbookViewId="0"><pane ySplit="1" topLeftCell="A2" activePane="bottomLeft" state="frozen"/><selection pane="bottomLeft" activeCell="A2" sqref="A2"/></sheetView></sheetViews>` +
			`<sheetFormatPr defaultRowHeight="15"/><cols><col min="2" max="3" width="14" style="1" customWidth="1"/></cols><sheetData><row r="1" spans="1:4" ht="24" customHeight="1"><c r="A1" s="2" t="s"><v>0</v></c><c r="B1" s="2" t="s"><v>1</v></c><c r="C1" t="s"><v>2</v></c></row>` +
			`<row r="2"><c r="A2" t="s"><v>4</v></c><c r="B2" s="1"><v>100</v></c><c r="C2" s="4"><v>46023</v></c></row><row r="3"><c r="B3" s="1"><v>120.5</v></c><c r="D3" t="b"><v>1</v></c></row><row r="4"><c r="A4"/><c r="B4" s="0"/></row>` +
			`<row r="5"><c r="B5" s="1"><f>SUM(B2:B4)</f><v>220.5</v></c><c r="C5"><f>[1]List1!A1</f><v>7</v></c></row></sheetData>` +
			`<sheetProtection sheet="1" password="C7B2"/><autoFilter ref="A1:C4"/><mergeCells count="1"><mergeCell ref="A6:C6"/></mergeCells><conditionalFormatting sqref="B2:B4"><cfRule type="cellIs" dxfId="0" priority="1" operator="greaterThan"><formula>100</formula></cfRule></conditionalFormatting>` +
			`<conditionalFormatting sqref="C2:C4"><cfRule type="expression" dxfId="0" priority="2"><formula>Data!C2&gt;1</formula></cfRule></conditionalFormatting>` +
			`<dataValidations count="1"><dataValidation type="list" sqref="D2:D4"><formula1>"Ano,Ne"</formula1></dataValidation></dataValidations><hyperlinks><hyperlink ref="D1" r:id="rId2"/><hyperlink ref="D2" location="Data!A1"/></hyperlinks>` +
			`<pageMargins left="0.7" right="0.7" top="0.75" bottom="0.75" header="0.3" footer="0.3"/><pageSetup orientation="landscape"/><legacyDrawing r:id="rId1"/><extLst><ext uri="{X}"><x14:thing xmlns:x14="http://schemas.microsoft.com/office/spreadsheetml/2009/9/main" v="1"/></ext></extLst></worksheet>`,
		"xl/worksheets/_rels/sheet1.xml.rels": relsXML("rId1|vmlDrawing|../drawings/vmlDrawing1.vml", "rId2|hyperlink|https://example.com/a|x", "rId3|comments|../comments1.xml"),
		"xl/drawings/vmlDrawing1.vml":         `<xml><box size="1"></xml>`,
		"xl/comments1.xml":                    head + `<comments ` + xm + `><authors><author>Jana</author></authors><commentList><comment ref="B2" authorId="0"><text><r><rPr><sz val="8"/></rPr><t>Zkontrolovat</t></r></text></comment></commentList></comments>`,
		"xl/worksheets/sheet2.xml": head + `<worksheet ` + xm + `><dimension ref="A1:B3"/><sheetViews><sheetView workbookViewId="0"><selection activeCell="A1" sqref="A1"/></sheetView></sheetViews><sheetFormatPr defaultRowHeight="15"/><sheetData><row r="1"><c r="A1"><f>Data!B5*2</f><v>441</v></c><c r="B1" t="str"><f>IF(1,"Data!B5","")</f><v>Data!B5</v></c></row><row r="3"><c r="A3" t="inlineStr"><is><t>a</t></is></c></row></sheetData>` +
			`<pageMargins left="0.7" right="0.7" top="0.75" bottom="0.75" header="0.3" footer="0.3"/><pageSetup orientation="portrait"/><drawing r:id="rId1"/><tableParts count="1"><tablePart r:id="rId2"/></tableParts></worksheet>`,
		"xl/worksheets/_rels/sheet2.xml.rels": relsXML("rId1|drawing|../drawings/drawing1.xml", "rId2|table|../tables/table1.xml", "rId3|pivotTable|../pivotTables/pivotTable1.xml"),
		"xl/tables/table1.xml":                head + `<table ` + xm + ` id="1" name="Trzby2" ref="A1:B3"><tableColumns count="2"><tableColumn id="1" name="a"/><tableColumn id="2" name="b"><calculatedColumnFormula>Data!B2</calculatedColumnFormula></tableColumn></tableColumns></table>`,
		"xl/drawings/drawing1.xml": head + `<xdr:wsDr xmlns:xdr="` + nsDraw + `" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:c="` + nsChart + `">` +
			anchor("1", "rId1") + `<xdr:oneCellAnchor><xdr:from><xdr:col>9</xdr:col></xdr:from><xdr:pic><a:blip r:embed="rId2"/></xdr:pic></xdr:oneCellAnchor></xdr:wsDr>`,
		"xl/drawings/_rels/drawing1.xml.rels":                relsXML("rId1|chart|../charts/chart1.xml", "rId2|image|../media/image1.png"),
		"xl/media/image1.png":                                "\x89PNG picture",
		"xl/charts/chart1.xml":                               chartXML("Tržby", "Data!$B$2:$B$4", "100"),
		"xl/pivotTables/pivotTable1.xml":                     head + `<pivotTableDefinition ` + xm + ` name="P" cacheId="1"><location ref="F1:G3"/></pivotTableDefinition>`,
		"xl/pivotTables/_rels/pivotTable1.xml.rels":          relsXML("rId1|pivotCacheDefinition|../pivotCache/pivotCacheDefinition1.xml"),
		"xl/pivotCache/pivotCacheDefinition1.xml":            head + `<pivotCacheDefinition ` + xm + ` r:id="rId1"><cacheSource type="worksheet"><worksheetSource ref="A1:B4" sheet="Data"/></cacheSource></pivotCacheDefinition>`,
		"xl/pivotCache/_rels/pivotCacheDefinition1.xml.rels": relsXML("rId1|pivotCacheRecords|pivotCacheRecords1.xml"),
		"xl/pivotCache/pivotCacheRecords1.xml":               head + `<pivotCacheRecords ` + xm + ` count="1"><r><n v="100"/></r></pivotCacheRecords>`,
		"xl/externalLinks/externalLink1.xml":                 head + `<externalLink ` + xm + `><externalBook r:id="rId1"><sheetNames><sheetName val="List1"/></sheetNames></externalBook></externalLink>`,
		"xl/externalLinks/_rels/externalLink1.xml.rels":      relsXML("rId1|externalLinkPath|other.xlsx|x"),
	}
}

func anchor(col, id string) string {
	return `<xdr:twoCellAnchor><xdr:from><xdr:col>` + col + `</xdr:col><xdr:row>0</xdr:row></xdr:from><xdr:to><xdr:col>8</xdr:col></xdr:to><xdr:graphicFrame><a:graphic><a:graphicData uri="` + nsChart + `"><c:chart r:id="` + id + `"/></a:graphicData></a:graphic></xdr:graphicFrame></xdr:twoCellAnchor>`
}

func chartXML(title, values, point string) string {
	return head + `<c:chartSpace xmlns:c="` + nsChart + `" xmlns:a="` + nsDrawing + `"><c:chart><c:title><a:t>` + title + `</a:t></c:title><c:plotArea><c:barChart><c:barDir val="col"/><c:ser><c:tx><c:strRef><c:f>Data!$B$1</c:f></c:strRef></c:tx><c:val><c:numRef><c:f>` + values + `</c:f><c:numCache><c:ptCount val="3"/><c:pt idx="0"><c:v>` + point + `</c:v></c:pt><c:pt idx="1"><c:v>120.5</c:v></c:pt></c:numCache></c:numRef></c:val></c:ser></c:barChart></c:plotArea></c:chart></c:chartSpace>`
}

func pack(t *testing.T, parts map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for name, text := range parts {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// edit replaces text in the parts: part, old, new, … An empty old drops the part.
func edit(t *testing.T, parts map[string]string, edits ...string) map[string]string {
	t.Helper()
	for i := 0; i+2 < len(edits); i += 3 {
		part, old, new := edits[i], edits[i+1], edits[i+2]
		if old == "" {
			if _, had := parts[part]; had && new == "" {
				delete(parts, part)
			} else {
				parts[part] = new
			}
			continue
		}
		if strings.Count(parts[part], old) != 1 {
			t.Fatalf("%s holds %q %d times", part, old, strings.Count(parts[part], old))
		}
		parts[part] = strings.Replace(parts[part], old, new, 1)
	}
	return parts
}

const (
	s1, s2 = "xl/worksheets/sheet1.xml", "xl/worksheets/sheet2.xml"
	st, wb = "xl/styles.xml", "xl/workbook.xml"
	ss, ct = "xl/sharedStrings.xml", "[Content_Types].xml"
	wr     = "xl/_rels/workbook.xml.rels"
)

// Each way of writing the same thing passes, and right beside it a real loss
// that looks like it does not.
func TestNotationPassesAndTheLossBesideItDoesNot(t *testing.T) {
	for _, c := range []struct {
		name  string
		same  []string // edits that change nothing a workbook holds
		loses []string // edits that do
	}{
		{"xml form",
			[]string{"xl/theme/theme1.xml", head, "", "xl/theme/theme1.xml", `<a:accent val="4472C4"/></a:theme>`, "\n <a:accent val='4472C4'></a:accent>\n</a:theme>"},
			[]string{"xl/theme/theme1.xml", `val="4472C4"`, `val="4472C5"`}},
		{"prefix",
			[]string{"xl/theme/theme1.xml", `<a:accent val="4472C4"/></a:theme>`, `<b:accent xmlns:b="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:unused="u:u" val="4472C4"/></a:theme>`},
			[]string{"xl/theme/theme1.xml", `<a:accent val="4472C4"/>`, `<b:accent xmlns:b="u:other" val="4472C4"/>`}},
		{"attribute order",
			[]string{s1, `<sheetProtection sheet="1" password="C7B2"/>`, `<sheetProtection password="C7B2" sheet="1"/>`},
			[]string{s1, `<sheetProtection sheet="1" password="C7B2"/>`, `<sheetProtection sheet="1"/>`}},
		{"blanks in text",
			[]string{ss, `<si><t>Leden</t></si>`, `<si><t xml:space="preserve">Leden</t></si>`},
			[]string{ss, `<t xml:space="preserve"> Tržby  celkem</t>`, `<t> Tržby  celkem</t>`}},
		{"trimmed text", nil, []string{ss, `<t xml:space="preserve"> Tržby  celkem</t>`, `<t>Tržby celkem</t>`}},
		{"relationship ids",
			[]string{wb, `sheetId="1" r:id="rId1"`, `sheetId="7" r:id="rId12"`, wr, `Id="rId1"`, `Id="rId12"`, wr, `Target="worksheets/sheet1.xml"`, `Target="/xl/worksheets/sheet1.xml"`},
			[]string{"xl/drawings/_rels/drawing1.xml.rels", `charts/chart1.xml`, `media/image1.png`}},
		{"swapped sheets behind the ids", nil, []string{wb, `name="Data" sheetId="1" r:id="rId1"`, `name="Data" sheetId="1" r:id="rId2"`, wb, `name="Přehled" sheetId="2" r:id="rId2"`, `name="Přehled" sheetId="2" r:id="rId1"`}},
		{"content types",
			[]string{ct, `<Default Extension="png" ContentType="image/png"/>`, `<Override PartName="/xl/media/image1.png" ContentType="image/png"/>`},
			[]string{ct, `<Default Extension="png" ContentType="image/png"/>`, `<Default Extension="png" ContentType="image/jpeg"/>`}},
		{"strings",
			[]string{s1, `<c r="A2" t="s"><v>4</v></c>`, `<c r="A2" t="inlineStr"><is><t>Leden</t></is></c>`, ss, `<si><t>unused</t></si><si><t>Leden</t></si>`, ``},
			[]string{s1, `<c r="A2" t="s"><v>4</v></c>`, `<c r="A2" t="s"><v>3</v></c>`}},
		{"formatting inside a text", nil, []string{ss, `<si><r><rPr><b/></rPr><t>tučně</t></r><r><t xml:space="preserve"> dál</t></r></si>`, `<si><t>tučně dál</t></si>`}},
		{"text turned into a number", nil, []string{s1, `<c r="A2" t="s"><v>4</v></c>`, `<c r="A2"><v>4</v></c>`}},
		{"style numbers",
			[]string{s1, `<c r="C2" s="4">`, `<c r="C2" s="3">`, st, `<xf numFmtId="0" fontId="2" fillId="0" borderId="0" xfId="0"/>`, ``, st, `<font><i/></font>`, ``, st, `numFmtId="164" formatCode`, `numFmtId="170" formatCode`, st, `<xf numFmtId="164"`, `<xf numFmtId="170"`},
			[]string{s1, `<c r="C2" s="4">`, `<c r="C2" s="3">`}},
		{"a number format", nil, []string{st, `&quot;Kč&quot;`, `&quot;EUR&quot;`}},
		{"a font", nil, []string{st, `<font><b/><sz val="11"/></font>`, `<font><sz val="11"/></font>`}},
		{"an alignment", nil, []string{st, `<alignment horizontal="center"/>`, ``}},
		{"an unlocked cell", nil, []string{st, `<protection locked="0"/>`, ``}},
		{"a named style", nil, []string{st, `<cellStyle name="Nadpis" xfId="1"/>`, `<cellStyle name="Nadpis" xfId="0"/>`}},
		{"a conditional style", nil, []string{st, `<dxf><font><b/></font></dxf>`, `<dxf/>`}},
		{"row spans and dimension",
			[]string{s1, ` spans="1:4"`, ``, s1, `<dimension ref="A1:D6"/>`, `<dimension ref="A1:D5"/>`},
			[]string{s1, ` ht="24" customHeight="1"`, ``}},
		{"a dimension that leaves out a cell", nil, []string{s1, `<dimension ref="A1:D6"/>`, `<dimension ref="A1:C6"/>`}},
		{"empty cells",
			[]string{s1, `<row r="4"><c r="A4"/><c r="B4" s="0"/></row>`, `<row r="4"><c r="B4" s="0"/></row>`},
			[]string{s1, `<row r="4"><c r="A4"/><c r="B4" s="0"/></row>`, ``}}, // B4 would take its column's format
		{"sheet defaults",
			[]string{s2, `<sheetViews><sheetView workbookViewId="0"><selection activeCell="A1" sqref="A1"/></sheetView></sheetViews><sheetFormatPr defaultRowHeight="15"/>`, ``, s2, `<pageMargins left="0.7" right="0.7" top="0.75" bottom="0.75" header="0.3" footer="0.3"/><pageSetup orientation="portrait"/>`, ``, wb, ` activeTab="0"`, ``},
			[]string{s1, `<pageSetup orientation="landscape"/>`, ``}},
		{"grid lines", nil, []string{s1, ` showGridLines="0"`, ``}},
		{"the open sheet", nil, []string{wb, `activeTab="0"`, `activeTab="1"`}},
		{"calculation order",
			[]string{"xl/calcChain.xml", "", "", wr, `<Relationship Id="rId6" Type="` + ro + `calcChain" Target="calcChain.xml"/>`, ``, ct, `<Override PartName="/xl/calcChain.xml" ContentType="` + cs + `calcChain+xml"/>`, ``},
			[]string{"xl/calcChain.xml", `r="B5"`, `r="B4"`}},
		{"a value", nil, []string{s1, `<v>120.5</v>`, `<v>120.50001</v>`}},
		{"a formula", nil, []string{s1, `<f>SUM(B2:B4)</f>`, `<f>SUM(B2:B3)</f>`}},
		{"a formula turned into its result", nil, []string{s1, `<f>SUM(B2:B4)</f>`, ``}},
		{"a result", nil, []string{s1, `<v>220.5</v>`, `<v>221</v>`}},
		{"a cell", nil, []string{s1, `<c r="D3" t="b"><v>1</v></c>`, ``}},
		{"a new cell", nil, []string{s1, `<c r="A4"/>`, `<c r="A4"><v>1</v></c>`}},
		{"a column width", nil, []string{s1, `max="3" width="14"`, `max="2" width="14"`}},
		{"a merged area", nil, []string{s1, `<mergeCells count="1"><mergeCell ref="A6:C6"/></mergeCells>`, ``}},
		{"a filter", nil, []string{s1, `<autoFilter ref="A1:C4"/>`, ``}},
		{"one conditional format of two", nil, []string{s1, `<conditionalFormatting sqref="C2:C4"><cfRule type="expression" dxfId="0" priority="2"><formula>Data!C2&gt;1</formula></cfRule></conditionalFormatting>`, ``}},
		{"a validation", nil, []string{s1, `"Ano,Ne"`, `"Ano"`}},
		{"sheet protection", nil, []string{s1, `<sheetProtection sheet="1" password="C7B2"/>`, ``}},
		{"workbook protection", nil, []string{wb, `<workbookProtection lockStructure="1"/>`, ``}},
		{"a defined name", nil, []string{wb, `<definedName name="Trzby">Data!$B$2:$B$4</definedName>`, ``}},
		{"a name on another sheet", nil, []string{wb, `localSheetId="0"`, `localSheetId="1"`}},
		{"a hidden sheet", nil, []string{wb, `name="Přehled"`, `name="Přehled" state="hidden"`}},
		{"a link's address", nil, []string{"xl/worksheets/_rels/sheet1.xml.rels", `https://example.com/a`, `https://example.com/b`}},
		{"an extension", nil, []string{s1, `<x14:thing xmlns:x14="http://schemas.microsoft.com/office/spreadsheetml/2009/9/main" v="1"/>`, ``}},
		{"a comment's look", nil, []string{"xl/comments1.xml", `<rPr><sz val="8"/></rPr>`, ``}},
		{"a comment's box", nil, []string{"xl/drawings/vmlDrawing1.vml", `size="1"`, `size="2"`}},
		{"a table column", nil, []string{"xl/tables/table1.xml", `name="b"`, `name="c"`}},
		{"a chart's title", nil, []string{"xl/charts/chart1.xml", `Tržby`, `Trzby`}},
		{"a chart's points", nil, []string{"xl/charts/chart1.xml", `<c:v>100</c:v>`, `<c:v>101</c:v>`}},
		{"a picture", nil, []string{"xl/media/image1.png", `picture`, `pixture`}},
		{"a chart's place", nil, []string{"xl/drawings/drawing1.xml", `<xdr:col>1</xdr:col>`, `<xdr:col>2</xdr:col>`}},
		{"a pivot table's source", nil, []string{"xl/pivotCache/pivotCacheDefinition1.xml", `ref="A1:B4"`, `ref="A1:B3"`}},
		{"a pivot table's records", nil, []string{"xl/pivotCache/pivotCacheRecords1.xml", `<n v="100"/>`, `<n v="99"/>`}},
		{"a pivot table", nil, []string{"xl/worksheets/_rels/sheet2.xml.rels", `<Relationship Id="rId3" Type="` + ro + `pivotTable" Target="../pivotTables/pivotTable1.xml"/>`, ``}},
		{"macros", nil, []string{"xl/vbaProject.bin", `macro`, `Macro`}},
		{"macros left out", nil, []string{"xl/vbaProject.bin", "", "", wr, `<Relationship Id="rId9" Type="http://schemas.microsoft.com/office/2006/relationships/vbaProject" Target="vbaProject.bin"/>`, ``}},
		{"another workbook", nil, []string{"xl/externalLinks/_rels/externalLink1.xml.rels", `other.xlsx`, `evil.xlsx`}},
		{"a new outside address", nil, []string{"xl/worksheets/_rels/sheet2.xml.rels", `</Relationships>`, `<Relationship Id="rId9" Type="` + ro + `hyperlink" Target="https://example.com" TargetMode="External"/></Relationships>`}},
		{"custom data", nil, []string{"customXml/item1.xml", `keep`, `lost`}},
		{"when it was made", nil, []string{"docProps/core.xml", `<dcterms:created xsi:type="dcterms:W3CDTF">2025-01-02T03:04:05Z</dcterms:created>`, ``}},
		{"a theme", nil, []string{wr, `<Relationship Id="rId5" Type="` + ro + `theme" Target="theme/theme1.xml"/>`, ``, "xl/theme/theme1.xml", "", ""}},
		{"a part nothing leads to", nil, []string{"xl/extra.xml", "", "<x/>"}},
		{"an unknown element", nil, []string{s1, `<pageSetup orientation="landscape"/>`, `<pageSetup orientation="landscape"/><surprise/>`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			base := pack(t, full())
			if c.same != nil {
				if err := Compare(t.Context(), base, pack(t, edit(t, full(), c.same...)), Change{}); err != nil {
					t.Errorf("the same workbook written another way: %v", err)
				}
			}
			for name, change := range map[string]Change{"no change": {}, "another sheet's change": {Sheets: []Sheet{{Name: "Data", From: "Data"}, {Name: "Přehled", From: "Přehled", Cells: []Cell{{30, 30, nil}}}}}} {
				if Compare(t.Context(), base, pack(t, edit(t, full(), c.loses...)), change) == nil {
					t.Errorf("%s: the loss was not found", name)
				}
			}
		})
	}
}

func TestUnreadableWorkbooksAreRefused(t *testing.T) {
	base := pack(t, full())
	if err := Compare(t.Context(), base, base, Change{}); err != nil {
		t.Fatal(err)
	}
	for name, edits := range map[string][]string{
		"doctype":                 {st, head, head + `<!DOCTYPE x [<!ENTITY a "b">]>`},
		"comment":                 {st, `<dxfs count="1">`, `<!-- x --><dxfs count="1">`},
		"undeclared prefix":       {s1, `<autoFilter ref="A1:C4"/>`, `<q:autoFilter ref="A1:C4"/>`},
		"attribute twice":         {s1, `<autoFilter ref="A1:C4"/>`, `<autoFilter ref="A1:C4" ref="A1:C5"/>`},
		"element twice":           {s1, `<autoFilter ref="A1:C4"/>`, `<autoFilter ref="A1:C4"/><autoFilter ref="A1:C4"/>`},
		"missing target":          {wr, `styles.xml`, `gone.xml`},
		"cell out of order":       {s1, `<c r="B2" s="1">`, `<c r="A2" s="1">`},
		"no such string":          {s1, `<v>4</v>`, `<v>40</v>`},
		"no such format":          {s1, `<c r="C2" s="4">`, `<c r="C2" s="44">`},
		"two sheets of one name":  {wb, `name="Přehled"`, `name="data"`},
		"two sheets of one part":  {wb, `sheetId="2" r:id="rId2"`, `sheetId="2" r:id="rId1"`},
		"an unknown sheet option": {wb, `sheetId="2"`, `sheetId="2" extra="1"`},
		"not utf-8":               {st, `encoding="UTF-8"`, `encoding="windows-1250"`},
	} {
		if Compare(t.Context(), base, pack(t, edit(t, full(), edits...)), Change{}) == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	twice := bytes.ReplaceAll(pack(t, map[string]string{ct: "x", "xl/aa": "1", "xl/ab": "2"}), []byte("xl/ab"), []byte("xl/AA"))
	if _, err := open(t.Context(), twice); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Errorf("a part given twice: %v", err)
	}
	big := full()
	big["xl/media/image1.png"] = strings.Repeat("a", maxBytes)
	if err := Compare(t.Context(), base, pack(t, big), Change{}); err == nil || !strings.Contains(err.Error(), ErrTooLarge.Error()) {
		t.Errorf("large: %v", err)
	}
}

func TestSheetRefs(t *testing.T) {
	name := func(s string) string {
		if strings.EqualFold(s, "Data") {
			return "Zdroj dat"
		}
		return s
	}
	for in, want := range map[string]string{
		`Data!B2+data!$C$3`:           `'Zdroj dat'!B2+'Zdroj dat'!$C$3`,
		`'Data'!A1&"Data!A1"`:         `'Zdroj dat'!A1&"Data!A1"`,
		`'It''s'!A1`:                  `'It''s'!A1`,
		`[1]Data!A1+'[2]Data'!A1`:     `[1]Data!A1+'[2]Data'!A1`,
		`SUM(Data:Konec!A1)`:          `SUM('Zdroj dat'!:'Konec'!A1)`,
		`SUM('Data:Konec'!A1)`:        `SUM('Zdroj dat'!:'Konec'!A1)`,
		`Trzby[[#This Row],[Data!A]]`: `Trzby[[#This Row],[Data!A]]`,
		`Data2!A1+MojeData!A1`:        `'Data2'!A1+'MojeData'!A1`,
		`Přehled!A1`:                  `'Přehled'!A1`,
		`#REF!A1`:                     `#REF!A1`,
	} {
		if got, ok := sheetRefs(in, name); !ok || got != want {
			t.Errorf("%s: %s %v, want %s", in, got, ok, want)
		}
	}
	for _, in := range []string{`"open`, `'open`, `a[open`} {
		if _, ok := sheetRefs(in, name); ok {
			t.Errorf("%s was read", in)
		}
	}
}
