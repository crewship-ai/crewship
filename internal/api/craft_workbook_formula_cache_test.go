package api

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// formulaCacheBook is a real xlsx package: Inputs feeds Calc, Calc feeds Summary, so a person's
// edit of Inputs!B2 changes cached results on two other sheets. cells maps sheet name to the
// cells of its row 2; rate is the defined name Rate.
func formulaCacheBook(t *testing.T, rate string, cells map[string]string) []byte {
	t.Helper()
	const rel = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
	sheets := []string{"Inputs", "Calc", "Summary"}
	types := `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/><Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/>`
	book := `<workbook xmlns="` + craftSpreadsheetNS + `" xmlns:r="` + rel + `"><sheets>`
	rels := `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`
	parts := map[string]string{}
	for i, name := range sheets {
		n := string(rune('1' + i))
		types += `<Override PartName="/xl/worksheets/sheet` + n + `.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>`
		book += `<sheet name="` + name + `" sheetId="` + n + `" r:id="rId` + n + `"/>`
		rels += `<Relationship Id="rId` + n + `" Type="` + rel + `/worksheet" Target="worksheets/sheet` + n + `.xml"/>`
		parts["xl/worksheets/sheet"+n+".xml"] = `<worksheet xmlns="` + craftSpreadsheetNS + `"><dimension ref="A1:H2"/><sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>` + name + `</t></is></c></row><row r="2">` + cells[name] + `</row></sheetData><pageMargins left="0.7" right="0.7" top="0.75" bottom="0.75" header="0.3" footer="0.3"/></worksheet>`
	}
	book += `</sheets><definedNames><definedName name="Rate">` + rate + `</definedName></definedNames></workbook>`
	rels += `<Relationship Id="rId9" Type="` + rel + `/styles" Target="styles.xml"/></Relationships>`
	parts["[Content_Types].xml"] = types + `</Types>`
	parts["_rels/.rels"] = `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="` + rel + `/officeDocument" Target="xl/workbook.xml"/></Relationships>`
	parts["xl/workbook.xml"] = book
	parts["xl/_rels/workbook.xml.rels"] = rels
	parts["xl/styles.xml"] = `<styleSheet xmlns="` + craftSpreadsheetNS + `"><cellXfs count="2"><xf numFmtId="0"/><xf numFmtId="10"/></cellXfs></styleSheet>`
	var buf bytes.Buffer
	archive := zip.NewWriter(&buf)
	for _, name := range []string{"[Content_Types].xml", "_rels/.rels", "xl/workbook.xml", "xl/_rels/workbook.xml.rels", "xl/styles.xml", "xl/worksheets/sheet1.xml", "xl/worksheets/sheet2.xml", "xl/worksheets/sheet3.xml"} {
		w, err := archive.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, parts[name]); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// The cells of one version. Calc!C2..H2 and Summary!B2 hold formulas; only Inputs is edited.
type formulaCacheCells struct {
	input, c2, d2, e2, f2, g2, h2, summary string
}

func (cells formulaCacheCells) book(t *testing.T, rate string) []byte {
	t.Helper()
	return formulaCacheBook(t, rate, map[string]string{
		"Inputs":  cells.input,
		"Calc":    cells.c2 + cells.d2 + cells.e2 + cells.f2 + cells.g2 + cells.h2,
		"Summary": cells.summary,
	})
}

// The first version, as Excel saved it.
var formulaCacheExcel = formulaCacheCells{
	input:   `<c r="B2"><v>2</v></c>`,
	c2:      `<c r="C2" s="1"><f>Inputs!B2*2</f><v>4</v></c>`,
	d2:      `<c r="D2"><f>IF(Inputs!B2="","",Inputs!B2)</f><v>2</v></c>`,
	e2:      `<c r="E2"><f>Inputs!C2</f><v>0</v></c>`,
	f2:      `<c r="F2"><f>_xlfn.WEBSERVICE("https://example.invalid/rate")</f><v>5</v></c>`,
	g2:      `<c r="G2"><f>Rate*Inputs!B2</f><v>0.4</v></c>`,
	h2:      `<c r="H2"><f>SUM(Inputs!B2,'Calc'!C2)</f><v>6</v></c>`,
	summary: `<c r="B2"><f>Calc!C2+1</f><v>5</v></c>`,
}

func formulaCacheEdits() craftWorkbookEdits {
	var edits craftWorkbookEdits
	edits.add("'Inputs'!B2")
	return edits
}

func assertFormulaCacheSave(t *testing.T, name string, base, candidate []byte, accepted bool) {
	t.Helper()
	lost := craftWorkbookPartsLost(t.Context(), base, candidate, formulaCacheEdits())
	if accepted && len(lost) != 0 {
		t.Fatalf("%s: refused %+v", name, lost)
	}
	if !accepted && (len(lost) != 1 || lost[0].Code != "worksheet") {
		t.Fatalf("%s: want a worksheet refusal, got %+v", name, lost)
	}
}

// number → error → number, across three sheets, with each version the base of the next (reopen).
func TestCraftWorkbookFormulaCacheTurnsErrorAndBack(t *testing.T) {
	v1 := formulaCacheExcel
	v2 := v1
	v2.input = `<c r="B2" t="inlineStr"><is><t>x</t></is></c>`
	v2.c2 = `<c r="C2" s="1" t="e"><f>Inputs!B2*2</f><v>#VALUE!</v></c>`
	v2.d2 = `<c r="D2" t="str"><f>IF(Inputs!B2="","",Inputs!B2)</f><v>x</v></c>`
	v2.h2 = `<c r="H2" t="e"><f>SUM(Inputs!B2,'Calc'!C2)</f><v>#VALUE!</v></c>`
	v2.summary = `<c r="B2" t="e"><f>Calc!C2+1</f><v>#VALUE!</v></c>`
	v3 := v1
	v3.input = `<c r="B2"><v>3</v></c>`
	v3.c2 = `<c r="C2" s="1" t="n"><f>Inputs!B2*2</f><v>6</v></c>`
	v3.d2 = `<c r="D2" t="n"><f>IF(Inputs!B2="","",Inputs!B2)</f><v>3</v></c>`
	v3.g2 = `<c r="G2"><f>Rate*Inputs!B2</f><v>0.6</v></c>`
	v3.h2 = `<c r="H2" t="n"><f>SUM(Inputs!B2,'Calc'!C2)</f><v>9</v></c>`
	v3.summary = `<c r="B2" t="n"><f>Calc!C2+1</f><v>7</v></c>`
	b1, b2, b3 := v1.book(t, "0.2"), v2.book(t, "0.2"), v3.book(t, "0.2")
	assertFormulaCacheSave(t, "number to error", b1, b2, true)
	assertFormulaCacheSave(t, "error to number", b2, b3, true)
	// Another error, and every literal Excel and the engine share.
	for _, literal := range []string{"#NULL!", "#DIV/0!", "#REF!", "#NUM!", "#N/A"} {
		v := v2
		v.c2 = strings.Replace(v2.c2, "#VALUE!", literal, 1)
		assertFormulaCacheSave(t, literal, b2, v.book(t, "0.2"), true)
	}
}

// number → empty text → number, a reference to an empty cell, and the difference between an
// empty result, an empty text and a zero.
func TestCraftWorkbookFormulaCacheTurnsEmptyTextAndBack(t *testing.T) {
	v1 := formulaCacheExcel
	empty := v1
	empty.input = ``
	empty.c2 = `<c r="C2" s="1"><f>Inputs!B2*2</f><v>0</v></c>`
	empty.d2 = `<c r="D2" t="str"><f>IF(Inputs!B2="","",Inputs!B2)</f><v></v></c>`
	empty.h2 = `<c r="H2"><f>SUM(Inputs!B2,'Calc'!C2)</f><v>0</v></c>`
	empty.summary = `<c r="B2"><f>Calc!C2+1</f><v>1</v></c>`
	b1, b2 := v1.book(t, "0.2"), empty.book(t, "0.2")
	assertFormulaCacheSave(t, "number to empty text", b1, b2, true)
	assertFormulaCacheSave(t, "empty text to number", b2, b1, true)
	selfClosed := empty
	selfClosed.d2 = strings.Replace(empty.d2, "<v></v>", "<v/>", 1)
	assertFormulaCacheSave(t, "self-closed empty text to number", selfClosed.book(t, "0.2"), b1, true)

	// =Inputs!C2 reads an empty cell: Excel caches 0, the engine writes an empty text.
	blank := v1
	blank.e2 = `<c r="E2" t="str"><f>Inputs!C2</f><v></v></c>`
	assertFormulaCacheSave(t, "zero to empty result", b1, blank.book(t, "0.2"), true)
	assertFormulaCacheSave(t, "empty result to zero", blank.book(t, "0.2"), b1, true)

	// An empty result is not a missing cache, an empty number or text in another shape.
	for name, e2 := range map[string]string{
		"cache removed":        `<c r="E2"><f>Inputs!C2</f></c>`,
		"empty number":         `<c r="E2"><f>Inputs!C2</f><v></v></c>`,
		"empty error":          `<c r="E2" t="e"><f>Inputs!C2</f><v></v></c>`,
		"inline text":          `<c r="E2" t="inlineStr"><f>Inputs!C2</f><is><t></t></is></c>`,
		"shared string":        `<c r="E2" t="s"><f>Inputs!C2</f><v>0</v></c>`,
		"value with attribute": `<c r="E2" t="str"><f>Inputs!C2</f><v xml:space="preserve"></v></c>`,
	} {
		v := v1
		v.e2 = e2
		assertFormulaCacheSave(t, name, b1, v.book(t, "0.2"), false)
	}
}

// A shared group keeps its formula bytes; only a member's result type and value change.
func TestCraftWorkbookFormulaCacheSharedGroupTurnsError(t *testing.T) {
	group := func(master, follower string) formulaCacheCells {
		v := formulaCacheExcel
		v.c2 = `<c r="C2"><f t="shared" si="0" ref="C2:D2">Inputs!B2*2</f>` + master + `</c>`
		v.d2 = `<c r="D2"><f t="shared" si="0"/>` + follower + `</c>`
		return v
	}
	before := group(`<v>4</v>`, `<v>0</v>`)
	after := before
	after.c2 = strings.Replace(before.c2, `<c r="C2">`, `<c r="C2" t="e">`, 1)
	after.c2 = strings.Replace(after.c2, `<v>4</v>`, `<v>#VALUE!</v>`, 1)
	after.d2 = strings.Replace(before.d2, `<c r="D2">`, `<c r="D2" t="e">`, 1)
	after.d2 = strings.Replace(after.d2, `<v>0</v>`, `<v>#DIV/0!</v>`, 1)
	assertFormulaCacheSave(t, "shared group to errors", before.book(t, "0.2"), after.book(t, "0.2"), true)
	assertFormulaCacheSave(t, "shared group back to numbers", after.book(t, "0.2"), before.book(t, "0.2"), true)
	moved := after
	moved.d2 = strings.Replace(after.d2, `si="0"`, `si="1"`, 1)
	assertFormulaCacheSave(t, "shared group changed", before.book(t, "0.2"), moved.book(t, "0.2"), false)

	// A group whose formula calls a function the engine does not calculate keeps its caches.
	unsupported := func(v formulaCacheCells) formulaCacheCells {
		v.c2 = strings.Replace(v.c2, "Inputs!B2*2", `_xlfn.WEBSERVICE("https://example.invalid/")`, 1)
		return v
	}
	assertFormulaCacheSave(t, "unsupported shared group", unsupported(before).book(t, "0.2"), unsupported(after).book(t, "0.2"), false)
	follower := unsupported(before)
	follower.d2 = `<c r="D2"><f t="shared" si="0"/><v>7</v></c>`
	assertFormulaCacheSave(t, "unsupported shared follower, same type", unsupported(before).book(t, "0.2"), follower.book(t, "0.2"), false)
}

// A formula the engine does not calculate keeps the result its file holds: a new cache, in
// any valid shape, is refused, while an unchanged one passes.
func TestCraftWorkbookFormulaCacheKeepsUnsupportedFunctionResults(t *testing.T) {
	v1 := formulaCacheExcel
	b1 := v1.book(t, "0.2")
	unchanged := v1
	unchanged.input = `<c r="B2"><v>3</v></c>`
	unchanged.c2 = `<c r="C2" s="1"><f>Inputs!B2*2</f><v>6</v></c>`
	assertFormulaCacheSave(t, "unsupported cache kept", b1, unchanged.book(t, "0.2"), true)
	for name, f2 := range map[string]string{
		"number":            `<c r="F2"><f>_xlfn.WEBSERVICE("https://example.invalid/rate")</f><v>6</v></c>`,
		"value error":       `<c r="F2" t="e"><f>_xlfn.WEBSERVICE("https://example.invalid/rate")</f><v>#VALUE!</v></c>`,
		"name error":        `<c r="F2" t="e"><f>_xlfn.WEBSERVICE("https://example.invalid/rate")</f><v>#NAME?</v></c>`,
		"empty text":        `<c r="F2" t="str"><f>_xlfn.WEBSERVICE("https://example.invalid/rate")</f><v></v></c>`,
		"text":              `<c r="F2" t="str"><f>_xlfn.WEBSERVICE("https://example.invalid/rate")</f><v>5</v></c>`,
		"boolean":           `<c r="F2" t="b"><f>_xlfn.WEBSERVICE("https://example.invalid/rate")</f><v>1</v></c>`,
		"in a computed one": `<c r="F2"><f>ROUND(_xlfn.WEBSERVICE("https://example.invalid/rate"),0)</f><v>6</v></c>`,
	} {
		v := unchanged
		v.f2 = f2
		base := v1
		if name == "in a computed one" {
			base.f2 = `<c r="F2"><f>ROUND(_xlfn.WEBSERVICE("https://example.invalid/rate"),0)</f><v>5</v></c>`
		}
		assertFormulaCacheSave(t, name, base.book(t, "0.2"), v.book(t, "0.2"), false)
	}
	// Functions the engine lacks (held from the file), stands in for, or that the workbook
	// defines itself.
	for _, formula := range []string{
		`RTD("prog","","topic")`, `CUBEVALUE("Sales","[Measures].[Total]")`, `INFO("osversion")`, `FILTERXML("<a/>","//a")`,
		`_xludf.MYFUNCTION(1)`, `MYLAMBDA(2)`, `_xlfn.LAMBDA(_xlpm.x,_xlpm.x+1)(2)`, `_xlfn.STOCKHISTORY("MSFT",1)`,
	} {
		before, after := v1, unchanged
		before.f2 = `<c r="F2"><f>` + formulaCacheXMLText(formula) + `</f><v>5</v></c>`
		after.f2 = `<c r="F2"><f>` + formulaCacheXMLText(formula) + `</f><v>6</v></c>`
		assertFormulaCacheSave(t, formula, before.book(t, "0.2"), after.book(t, "0.2"), false)
	}

	// A formula that reads a defined name takes a new result only when no defined name calls
	// such a function.
	named := unchanged
	named.g2 = `<c r="G2" t="e"><f>Rate*Inputs!B2</f><v>#VALUE!</v></c>`
	assertFormulaCacheSave(t, "trusted name", b1, named.book(t, "0.2"), true)
	untrusted := `IFERROR(_xlfn.WEBSERVICE(&quot;https://example.invalid/&quot;),0.2)`
	for _, g2 := range []string{named.g2, `<c r="G2"><f>Rate*Inputs!B2</f><v>0.6</v></c>`} {
		v := unchanged
		v.g2 = g2
		assertFormulaCacheSave(t, "untrusted name", v1.book(t, untrusted), v.book(t, untrusted), false)
	}
	// A formula that reads no name does not depend on them.
	assertFormulaCacheSave(t, "untrusted name, unrelated formula", v1.book(t, untrusted), unchanged.book(t, untrusted), true)
}

func formulaCacheXMLText(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// A cache in a valid shape is no proof of a recalculation; anything else is refused.
func TestCraftWorkbookFormulaCacheRejectsForgedResults(t *testing.T) {
	v1 := formulaCacheExcel
	b1 := v1.book(t, "0.2")
	for name, c2 := range map[string]string{
		"unknown error":      `<c r="C2" s="1" t="e"><f>Inputs!B2*2</f><v>#FOO</v></c>`,
		"name error":         `<c r="C2" s="1" t="e"><f>Inputs!B2*2</f><v>#NAME?</v></c>`,
		"spill error":        `<c r="C2" s="1" t="e"><f>Inputs!B2*2</f><v>#SPILL!</v></c>`,
		"engine error":       `<c r="C2" s="1" t="e"><f>Inputs!B2*2</f><v>#CIRC!</v></c>`,
		"error with text":    `<c r="C2" s="1" t="e"><f>Inputs!B2*2</f><v>#VALUE! forged</v></c>`,
		"formula changed":    `<c r="C2" s="1" t="e"><f>Inputs!B2*3</f><v>#VALUE!</v></c>`,
		"formula removed":    `<c r="C2" s="1" t="e"><v>#VALUE!</v></c>`,
		"style changed":      `<c r="C2" t="e"><f>Inputs!B2*2</f><v>#VALUE!</v></c>`,
		"metadata":           `<c r="C2" s="1" t="e" cm="1"><f>Inputs!B2*2</f><v>#VALUE!</v></c>`,
		"array formula":      `<c r="C2" s="1" t="e"><f t="array" ref="C2">Inputs!B2*2</f><v>#VALUE!</v></c>`,
		"invalid boolean":    `<c r="C2" s="1" t="b"><f>Inputs!B2*2</f><v>2</v></c>`,
		"invalid number":     `<c r="C2" s="1" t="n"><f>Inputs!B2*2</f><v>NaN</v></c>`,
		"rich value":         `<c r="C2" s="1" t="e" vm="1"><f>Inputs!B2*2</f><v>#VALUE!</v></c>`,
		"second cache":       `<c r="C2" s="1" t="e"><f>Inputs!B2*2</f><v>#VALUE!</v><v>4</v></c>`,
		"duplicate type":     `<c r="C2" s="1" t="e" t="n"><f>Inputs!B2*2</f><v>#VALUE!</v></c>`,
		"error type of text": `<c r="C2" s="1" t="e"><f>Inputs!B2*2</f><v>4</v></c>`,
	} {
		v := v1
		v.c2 = c2
		assertFormulaCacheSave(t, name, b1, v.book(t, "0.2"), false)
	}
	// Formulas and caches outside the edited cells, and every other part, keep their bytes.
	moved := v1
	moved.summary = `<c r="B2"><f>Calc!C2+2</f><v>6</v></c>`
	assertFormulaCacheSave(t, "formula outside the edit", b1, moved.book(t, "0.2"), false)
	lost := craftWorkbookPartsLost(t.Context(), b1, workbookEdited(t, b1, "", map[string]string{"xl/styles.xml": `<styleSheet xmlns="` + craftSpreadsheetNS + `"/>`}), formulaCacheEdits())
	if len(lost) != 1 || lost[0].Code != "styles" {
		t.Fatalf("styles changed: %+v", lost)
	}
	renamed := v1.book(t, "0.3")
	if lost := craftWorkbookPartsLost(t.Context(), b1, renamed, formulaCacheEdits()); len(lost) != 1 || lost[0].Code != "workbook" {
		t.Fatalf("defined name changed: %+v", lost)
	}
}

func TestCraftFormulaComputedScansFormulaText(t *testing.T) {
	for formula, computed := range map[string]bool{
		`Inputs!B2*2`: true,
		`SUM($A$1:B2,Sheet2!C:C,3:$5,'My Sheet'!$XFD$1)*2`: true,
		`_xlfn.XLOOKUP(1,A:A,B:B)`:                         true,
		`_xlfn._xlws.FILTER(A1:A3,B1:B3>0)`:                true,
		`_xlfn.LET(_xlpm.x,1,_xlpm.x+1)`:                   true,
		`_xlfn.GROUPBY(A1:A3,B1:B3,_xleta.SUM)`:            true,
		`IF(A1="WEBSERVICE(",1,2)`:                         true,
		`'WEBSERVICE('!A1+1`:                               true,
		`Table1[[#This Row],[Qty]]*2`:                      true,
		`[1]Sheet1!$A$1*2`:                                 true,
		`#REF!+1`:                                          true,
		`1.5E+10*TRUE`:                                     true,
		`A1#`:                                              true,
		`Rate*2`:                                           false,
		`Sheet1:Sheet3!A1`:                                 false,
		`WEBSERVICE("x")`:                                  false,
		`_xlfn.WEBSERVICE("x")`:                            false,
		`sum(1)+rtd("a","b")`:                              false,
		`__xludf.DUMMYFUNCTION("x")`:                       false,
		`_xlfn.LAMBDA(_xlpm.x,_xlpm.x)(1)`:                 false,
		`_xlfn.GROUPBY(A1:A3,B1:B3,_xleta.WEBSERVICE)`:     false,
		`"unterminated`:                                    false,
		`Table1[Qty`:                                       false,
	} {
		if got := CraftFormulaComputed(formula, false); got != computed {
			t.Errorf("%s: computed=%t, want %t", formula, got, computed)
		}
	}
	if !CraftFormulaComputed(`Rate*2`, true) || !CraftFormulaComputed(`Sheet1:Sheet3!A1`, true) {
		t.Fatal("a name is trusted when every defined name is")
	}
}

// The mirror of the engine's computed functions is the list its own test pins.
func TestCraftComputedFunctionsMirrorTheEngine(t *testing.T) {
	sum := sha256.Sum256([]byte(craftComputedFunctionList))
	if got := hex.EncodeToString(sum[:]); got != craftComputedFunctionsSHA256 {
		t.Fatalf("craft_workbook_computed_functions.txt is %s, the engine pins %s", got, craftComputedFunctionsSHA256)
	}
	patch, err := os.ReadFile(filepath.Join(repoRoot(t), "tools/craft-components/candidate/patches/gridcraft-wasi.patch"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(patch), `const COMPUTED_FUNCTIONS_SHA256: &str = "`+craftComputedFunctionsSHA256+`";`) {
		t.Fatal("the GridCraft patch pins another list of computed functions")
	}
	for _, name := range []string{"SUM", "IF", "LET", "XLOOKUP", "GETPIVOTDATA", "NA"} {
		if !craftComputedFunction(name) {
			t.Errorf("%s is calculated by the engine", name)
		}
	}
	for _, name := range []string{"WEBSERVICE", "FILTERXML", "CUBEVALUE", "INFO", "RTD", "STOCKHISTORY", "COPILOT", "_XLUDF.SUM"} {
		if craftComputedFunction(name) {
			t.Errorf("%s is not calculated by the engine", name)
		}
	}
}

// A result that hides a function the engine lacks is not a calculated one, nor
// is anything made from it. Ordinary error handling is.
func TestSheetResultsHiddenByErrorHandling(t *testing.T) {
	for formula, trusted := range map[string]bool{
		`IFERROR(CUBEVALUE("c","m"),0)`: false,
		`IFERROR(MYUDF(A1),0)`:          false,
		`IFERROR(A1/D1,0)`:              true,
		`IFERROR(VLOOKUP(A1,A:A,1),"")`: true,
	} {
		book := migrationTestWorkbook(t, `<row r="1"><c r="A1"><v>21</v></c><c r="B1"><f>`+formula+`</f></c><c r="C1"><f>SUM(B1:B1)</f></c></row>`)
		uncalculated, err := sheetresults.Uncalculated(t.Context(), book, CraftFormulaComputed, func(string, string) bool { return false })
		if err != nil {
			t.Fatal(err)
		}
		if uncalculated("Sheet1", "B1") == trusted || uncalculated("Sheet1", "C1") == trusted {
			t.Errorf("%s: want trusted=%t for it and for the sum", formula, trusted)
		}
	}
}
