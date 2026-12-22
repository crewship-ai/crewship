package contentpreview

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

const (
	testMain = `xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"`
	testRel  = "http://schemas.openxmlformats.org/officeDocument/2006/relationships/"
)

func testBook(t *testing.T, parts map[string]string) []byte {
	t.Helper()
	return testBookAs(t, zip.Deflate, parts)
}

func testBookAs(t *testing.T, method uint16, parts map[string]string) []byte {
	t.Helper()
	all := map[string]string{
		"xl/workbook.xml":            `<workbook ` + testMain + `><sheets><sheet name="Budget" sheetId="1" r:id="rId1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships><Relationship Id="rId1" Type="` + testRel + `worksheet" Target="worksheets/sheet1.xml"/><Relationship Id="rId2" Type="` + testRel + `sharedStrings" Target="sharedStrings.xml"/></Relationships>`,
	}
	for name, text := range parts {
		all[name] = text
	}
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for name, text := range all {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: method})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, text); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func testSheet(rows string) string {
	return `<worksheet ` + testMain + `><sheetData>` + rows + `</sheetData></worksheet>`
}

func rendered(t *testing.T, data []byte) Sheet {
	t.Helper()
	body, err := RenderSheet(t.Context(), data)
	if err != nil {
		t.Fatal(err)
	}
	var out Sheet
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRenderSheetShowsStoredValues(t *testing.T) {
	out := rendered(t, testBook(t, map[string]string{
		"xl/sharedStrings.xml": `<sst><si><t>unused</t></si><si><r><t>Total </t></r><r><t>cost</t></r><rPh sb="0" eb="1"><t>hint</t></rPh></si></sst>`,
		"xl/worksheets/sheet1.xml": testSheet(`<row r="1"><c r="A1" t="s"><v>1</v></c><c r="C1"><f>SUM(A2:A9)</f><v>0.30000000000000004</v></c><c r="H1"><v>9</v></c></row>` +
			`<row r="3"><c r="B3" t="b"><v>1</v></c><c r="C3" t="e"><v>#REF!</v></c><c r="D3" t="inlineStr"><is><t>in` + "\n" + `line</t></is></c><c r="E3" s="4"/></row>`),
	}))
	want := [][]string{{"Total cost", "", "0.3", "", "", ""}, {"", "", "", "", "", ""}, {"", "TRUE", "#REF!", "in line", "", ""}}
	if out.Sheet != "Budget" || fmt.Sprint(out.Rows) != fmt.Sprint(want) || !out.Truncated {
		t.Fatalf("%+v", out)
	}
}

func TestRenderSheetShowsAFormulaWithoutAResult(t *testing.T) {
	sheet := rendered(t, testBook(t, map[string]string{"xl/worksheets/sheet1.xml": testSheet(`<row r="1">` +
		`<c r="A1" s="1"><f>SUM(C5:F5)</f><v /></c><c r="B1"><f>A1&amp;"x"</f></c><c r="C1"><f t="shared" si="0"/><v></v></c>` +
		`<c r="D1" t="str"><f>IF(A1,"","")</f><v></v></c><c r="E1"><f>1+1</f><v>2</v></c><c r="F1" s="1"/></row>`)}))
	if got := strings.Join(sheet.Rows[0], "|"); got != `=SUM(C5:F5)|=A1&"x"|=…||2|` {
		t.Fatalf("row: %q", got)
	}
}

func TestRenderSheetWritesNegativeZeroAsZero(t *testing.T) {
	if out := rendered(t, testBook(t, map[string]string{"xl/worksheets/sheet1.xml": testSheet(`<row r="1"><c r="A1"><v>-0</v></c></row>`)})); out.Rows[0][0] != "0" {
		t.Fatalf("%+v", out)
	}
}

func TestRenderSheetStopsBelowTheCorner(t *testing.T) {
	var rows strings.Builder
	for i := 1; i <= 12; i++ {
		fmt.Fprintf(&rows, `<row r="%d"><c r="A%d"><v>%d</v></c></row>`, i, i, i)
	}
	if out := rendered(t, testBook(t, map[string]string{"xl/worksheets/sheet1.xml": testSheet(rows.String())})); len(out.Rows) != 12 || out.Truncated {
		t.Fatalf("exactly the corner: %+v", out)
	}
	// Row 13 names a string that does not exist: it is never looked up.
	rows.WriteString(`<row r="13"><c r="A13" t="s"><v>99</v></c></row>`)
	if out := rendered(t, testBook(t, map[string]string{"xl/worksheets/sheet1.xml": testSheet(rows.String())})); len(out.Rows) != 12 || !out.Truncated {
		t.Fatalf("a longer sheet: %+v", out)
	}
}

func TestRenderSheetSkipsHiddenSheets(t *testing.T) {
	out := rendered(t, testBook(t, map[string]string{
		"xl/workbook.xml":            `<workbook ` + testMain + `><sheets><sheet name="Secret" sheetId="1" state="hidden" r:id="rId1"/><sheet name="Shown" sheetId="2" r:id="rId3"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships><Relationship Id="rId1" Type="` + testRel + `worksheet" Target="worksheets/sheet1.xml"/><Relationship Id="rId3" Type="` + testRel + `worksheet" Target="/xl/worksheets/sheet2.xml"/></Relationships>`,
		"xl/worksheets/sheet1.xml":   testSheet(`<row r="1"><c r="A1"><v>1</v></c></row>`),
		"xl/worksheets/sheet2.xml":   testSheet(`<row r="1"><c r="A1"><v>2</v></c></row>`),
	}))
	if out.Sheet != "Shown" || out.Rows[0][0] != "2" {
		t.Fatalf("%+v", out)
	}
}

func TestRenderSheetBoundsItsOutput(t *testing.T) {
	var rows strings.Builder
	long := strings.Repeat("&lt;\u2028", 5000)
	for r := 1; r <= 12; r++ {
		fmt.Fprintf(&rows, `<row r="%d">`, r)
		for c := 'A'; c <= 'F'; c++ {
			fmt.Fprintf(&rows, `<c r="%c%d" t="inlineStr"><is><t>%s</t></is></c>`, c, r, long)
		}
		rows.WriteString(`</row>`)
	}
	body, err := RenderSheet(t.Context(), testBook(t, map[string]string{"xl/worksheets/sheet1.xml": testSheet(rows.String())}))
	if err != nil || len(body) > MaxBody {
		t.Fatalf("%d bytes, %v", len(body), err)
	}
}

func TestRenderSheetRefusals(t *testing.T) {
	one := testSheet(`<row r="1"><c r="A1"><v>1</v></c></row>`)
	stringCell := testSheet(`<row r="1"><c r="A1" t="s"><v>9999</v></c></row>`)
	for name, tc := range map[string]struct {
		data []byte
		want error
	}{
		"not a zip":             {[]byte(strings.Repeat("no workbook ", 10)), ErrInvalid},
		"cut off":               {testBook(t, map[string]string{"xl/worksheets/sheet1.xml": one})[:300], ErrInvalid},
		"broken xml":            {testBook(t, map[string]string{"xl/worksheets/sheet1.xml": `<worksheet><sheetData><row r="1"><c r="A1"><v>1</c>`}), ErrInvalid},
		"missing shared string": {testBook(t, map[string]string{"xl/worksheets/sheet1.xml": stringCell, "xl/sharedStrings.xml": `<sst></sst>`}), ErrInvalid},
		"no shared strings":     {testBook(t, map[string]string{"xl/worksheets/sheet1.xml": stringCell}), ErrInvalid},
		"empty sheet":           {testBook(t, map[string]string{"xl/worksheets/sheet1.xml": testSheet("")}), ErrUnsupported},
		"external sheet": {testBook(t, map[string]string{"xl/worksheets/sheet1.xml": one,
			"xl/_rels/workbook.xml.rels": `<Relationships><Relationship Id="rId1" TargetMode="External" Type="` + testRel + `worksheet" Target="https://example.test/a.xml"/></Relationships>`}), ErrUnsupported},
		"zip bomb":       {testBook(t, map[string]string{"xl/worksheets/sheet1.xml": one, "xl/media/a.bin": strings.Repeat("\x00", 80<<20)}), ErrTooLarge},
		"strings part":   {testBook(t, map[string]string{"xl/worksheets/sheet1.xml": stringCell, "xl/sharedStrings.xml": `<sst>` + strings.Repeat(`<si><t>`+noise(64<<10)+`</t></si>`, sheetPart>>16) + `</sst>`}), ErrTooLarge},
		"workbook part":  {testBook(t, map[string]string{"xl/worksheets/sheet1.xml": one, "xl/workbook.xml": `<workbook>` + strings.Repeat(`<a>`+noise(1000)+`</a>`, bookPart/1000) + `</workbook>`}), ErrTooLarge},
		"larger than 20": {make([]byte, MaxSource+1), ErrTooLarge},
	} {
		if _, err := RenderSheet(t.Context(), tc.data); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}

// noise is text that does not compress into a suspicious ratio.
func noise(n int) string {
	var b strings.Builder
	b.Grow(n + 16)
	for x := uint64(1); b.Len() < n; {
		x = x*6364136223846793005 + 1442695040888963407
		fmt.Fprintf(&b, "%016x", x)
	}
	return b.String()
}

func TestRenderSheetEndsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := RenderSheet(ctx, testBook(t, map[string]string{"xl/worksheets/sheet1.xml": testSheet(`<row r="1"><c r="A1"><v>1</v></c></row>`)})); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
