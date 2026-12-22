package contentpreview

import (
	"math"
	"strings"
	"testing"
)

func TestFormatNumber(t *testing.T) {
	for _, tc := range []struct {
		v          float64
		code, want string
	}{
		{0.25, "0%", "25%"},
		{0.125, "0%", "13%"},
		{0.1234, "0.0 %", "12.3 %"},
		{1.005, "0.00", "1.01"},
		{2.5, "0", "3"},
		{99.995, "0.00", "100.00"},
		{0.004, "0.00", "0.00"},
		{0, "0.00", "0.00"},
		{5, "0.0#", "5.0"},
		{0.5, "#.0", ".5"},
		{7, "000", "007"},
		{1234567.891, "#,##0.00", "1,234,567.89"},
		{999, "#,##0", "999"},
		{-1234.5, "#,##0.0", "-1,234.5"},
		{-1234.5, "#,##0.0_);(#,##0.0)", "(1,234.5)"},
		{1234567, `0.0,,"M"`, "1.2M"},
		{1234.5, `#,##0.00\ "Kč"`, "1,234.50 Kč"},
		{-3, `[$€-407]#,##0.00`, "-€3.00"},
		{-3, `0;[Red]-0`, "-3"},
		{12, `_-"$"* #,##0.00_-;\-"$"* #,##0.00_-;_-"$"* "-"??_-`, "$ 12.00"},
		{0, `_-"$"* #,##0.00_-;\-"$"* #,##0.00_-;_-"$"* "-"??_-`, "$ -"},
		{5, ";;;", ""},
		{-0.001, "0.00", "0.00"},
		{math.Copysign(0, -1), "0.0", "0.0"},
		{-0.001, "0.00;(0.00)", "(0.00)"},
		{1e300, "0%", "1" + strings.Repeat("0", 302) + "%"},

		{46013, "yyyy-mm-dd", "2025-12-22"},
		{46013, "d.m.yyyy", "22.12.2025"},
		{46013.75, "dd/mm/yy hh:mm", "22/12/25 18:00"},
		{46013, "[$-409]dddd, mmmm d, yyyy;@", "Monday, December 22, 2025"},
		{46013, "ddd d-mmm-yy", "Mon 22-Dec-25"},
		{0, "yyyy-mm-dd", "1900-01-00"},
		{59, "yyyy-mm-dd", "1900-02-28"},
		{60, "yyyy-mm-dd", "1900-02-29"},
		{61, "yyyy-mm-dd", "1900-03-01"},
		{0.5, "h:mm AM/PM", "12:00 PM"},
		{0, "h:mm AM/PM", "12:00 AM"},
		{0.75, "h:mm:ss a/p", "6:00:00 P"},
		{1.5, "[h]:mm", "36:00"},
		{0.0010420139, "mm:ss.0", "01:30.0"},
		{46013.9999999, "yyyy-mm-dd hh:mm", "2025-12-23 00:00"},
		{0.9999999, "hh:mm:ss", "00:00:00"},
		{0.9999999, "[h]:mm", "24:00"},
		{0.99999, "hh:mm", "23:59"},
	} {
		got, ok := formatNumber(tc.v, tc.code, false)
		if got = clip(got, 400); !ok || got != tc.want {
			t.Errorf("%v as %s: %q %v, want %q", tc.v, tc.code, got, ok, tc.want)
		}
	}
	if got, ok := formatNumber(44551, "yyyy-mm-dd", true); !ok || got != "2025-12-22" {
		t.Errorf("counted from 1904: %q %v", got, ok)
	}
	for _, tc := range []struct {
		v    float64
		code string
	}{
		{5, ""}, {5, "General"}, {5, "0.00E+00"}, {5, "# ?/?"}, {5, "[>100]0;0.0"}, {5, "000-0000"},
		{5, "@"}, {5, `0"open`}, {5, "[Red"}, {5, strings.Repeat("0", 256)}, {-1, "yyyy"}, {1e9, "yyyy"}, {5, "yyyy 0"}, {5, "[]0"},
	} {
		if got, ok := formatNumber(tc.v, tc.code, false); ok {
			t.Errorf("%v as %q is not known, got %q", tc.v, tc.code, got)
		}
	}
	for id, code := range builtinFormats {
		for _, v := range []float64{0, 1.5, 46013} {
			if _, ok := formatNumber(v, code, false); !ok {
				t.Errorf("built-in %d (%s) does not write %v", id, code, v)
			}
		}
	}
}

func FuzzFormatNumber(f *testing.F) {
	f.Add(46013.5, `[$-409]d.m.yyyy h:mm:ss.000;"x"0`, true)
	f.Add(-0.5, "#,##0.00_);(#,##0.00%);?", false)
	for _, damaged := range []string{
		"", ";", ";;;;;;;;", `"`, `\`, "_", "*", "[", "]", "[]", "[$", "[$]", "[$-", "[h", "[é]", "[hé]", "\xff", "\\\xff", "0\xff0", ".", ",", ",,,", ".,.", "0.0.0", "%", "%%%%0",
		"?/?", "A/", "am/pm", "a/p", ".0", "s.", "s.0000", "[s].000", "mmmmmmmm", "yyyyyyyyy", strings.Repeat("%", 255), strings.Repeat("0", 255), strings.Repeat("0,", 127),
	} {
		for _, v := range []float64{0, -1, 0.9999999, 60, 46013.5, 2958465.9999999, 1e308, -1e-308} {
			f.Add(v, damaged, v > 1)
		}
	}
	f.Fuzz(func(t *testing.T, v float64, code string, date1904 bool) {
		if !math.IsNaN(v) && !math.IsInf(v, 0) { // as the caller makes sure
			formatNumber(v, code, date1904)
		}
	})
}

func TestRenderSheetUsesNumberFormats(t *testing.T) {
	const styles = `<styleSheet><numFmts count="2"><numFmt numFmtId="164" formatCode="d\.m\.yyyy"/><numFmt numFmtId="165" formatCode="# ??/??"/></numFmts>` +
		`<cellStyleXfs><xf numFmtId="9"/></cellStyleXfs><cellXfs><xf numFmtId="0"/><xf numFmtId="164"/><xf numFmtId="9"/><xf numFmtId="165"/><xf numFmtId="14"/></cellXfs></styleSheet>`
	parts := map[string]string{
		"xl/_rels/workbook.xml.rels": `<Relationships><Relationship Id="rId1" Type="` + testRel + `worksheet" Target="worksheets/sheet1.xml"/><Relationship Id="rId2" Type="` + testRel + `styles" Target="styles.xml"/></Relationships>`,
		"xl/worksheets/sheet1.xml":   testSheet(`<row r="1"><c r="A1"><v>46013</v></c><c r="B1" s="1"><v>46013</v></c><c r="C1" s="2"><v>0.25</v></c><c r="D1" s="3"><v>0.5</v></c><c r="E1" s="4"><v>46013</v></c><c r="F1" s="99"><v>7</v></c></row>`),
		"xl/styles.xml":              styles,
	}
	check := func(want string) {
		t.Helper()
		if got := strings.Join(rendered(t, testBook(t, parts)).Rows[0], "|"); got != want {
			t.Errorf("%s, want %s", got, want)
		}
	}
	check("46013|22.12.2025|25%|0.5|2025-12-22|7")
	parts["xl/workbook.xml"] = `<workbook ` + testMain + `><workbookPr date1904="1"/><sheets><sheet name="Budget" sheetId="1" r:id="rId1"/></sheets></workbook>`
	check("46013|23.12.2029|25%|0.5|2029-12-23|7")
	parts["xl/styles.xml"] = `<styleSheet><numFmts`
	check("46013|46013|0.25|0.5|46013|7")
}
