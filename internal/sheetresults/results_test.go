package sheetresults

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	testRels  = `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`
	testTypes = "http://schemas.openxmlformats.org/officeDocument/2006/relationships/"
	flagged   = `<calcPr calcId="124519" fullCalcOnLoad="1" />`
)

func testFile(t *testing.T, calc, cells string) []byte {
	t.Helper()
	parts := []struct{ name, body string }{
		{"_rels/.rels", testRels + `<Relationship Id="rId1" Type="` + testTypes + `officeDocument" Target="xl/workbook.xml"/></Relationships>`},
		{"xl/workbook.xml", `<workbook xmlns="` + mainNS + `" xmlns:r="` + testTypes[:len(testTypes)-1] + `"><sheets><sheet name="Q4 &amp; more" sheetId="1" r:id="rId1"/><sheet name="Chart" sheetId="2" r:id="rId2"/></sheets>` + calc + `</workbook>`},
		{"xl/_rels/workbook.xml.rels", testRels + `<Relationship Id="rId1" Type="` + testTypes + `worksheet" Target="/xl/worksheets/sheet1.xml"/><Relationship Id="rId2" Type="` + testTypes + `chartsheet" Target="chartsheets/sheet1.xml"/></Relationships>`},
		{"xl/worksheets/sheet1.xml", `<worksheet xmlns="` + mainNS + `"><sheetData>` + cells + `</sheetData></worksheet>`},
		{"xl/vbaProject.bin", "kept as it is"},
	}
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for _, part := range parts {
		w, err := zw.Create(part.name)
		if err == nil {
			_, err = io.WriteString(w, part.body)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// testReplace is the file with one text replaced in every part.
func testReplace(t *testing.T, file []byte, old, new string) []byte {
	t.Helper()
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for name, body := range testParts(t, file) {
		w, err := zw.Create(name)
		if err == nil {
			_, err = io.WriteString(w, strings.ReplaceAll(body, old, new))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func testParts(t *testing.T, file []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, part := range zr.File {
		body, err := read(part)
		if err != nil {
			t.Fatal(err)
		}
		out[part.Name] = string(body)
	}
	return out
}

func testCells(t *testing.T, file []byte) string {
	t.Helper()
	body := testParts(t, file)["xl/worksheets/sheet1.xml"]
	_, body, _ = strings.Cut(body, "<sheetData>")
	body, _, _ = strings.Cut(body, "</sheetData>")
	return body
}

func from(values map[string]Value) func(string, string) (Value, bool) {
	return func(sheet, ref string) (Value, bool) {
		v, ok := values[ref]
		return v, ok && sheet == "Q4 & more"
	}
}

func number(n float64) Value { return Value{Kind: Number, Number: n} }

func TestScan(t *testing.T) {
	const cells = `<row r="1"><c r="A1"><v>2</v></c><c r="B1" s="3"><f>A1*3</f><v /></c><c r="C1"><f>A1</f></c><c r="D1"><f>A1</f><v>2</v></c><c r="E1" t="str"><f>""</f><v></v></c></row>`
	for name, tc := range map[string]struct {
		calc, cells string
		want        Report
	}{
		"missing results":       {`<calcPr calcId="191029"/>`, cells, Report{Formulas: 4, Missing: 2, Sheets: []Sheet{{"Q4 & more", []string{"B1", "C1"}}}}},
		"asks to be calculated": {flagged, cells, Report{Requested: true, Formulas: 4, Missing: 2, Sheets: []Sheet{{"Q4 & more", []string{"B1", "C1", "D1", "E1"}}}}},
		"zeros":                 {flagged, `<row r="1"><c r="A1"><f>1+1</f><v>0</v></c></row>`, Report{Requested: true, Formulas: 1, Sheets: []Sheet{{"Q4 & more", []string{"A1"}}}}},
		"nothing to do":         {"", `<row r="1"><c r="A1"><f>1+1</f><v>2</v></c><c r="B1" s="2"/></row>`, Report{Formulas: 1}},
		"no formulas":           {flagged, `<row r="1"><c r="A1"><v>2</v></c></row>`, Report{Requested: true}},
		"without addresses":     {"", `<row><c><v>2</v></c><c><f>A1</f></c></row><row><c><f>A1</f></c></row>`, Report{Formulas: 2, Missing: 2, Sheets: []Sheet{{"Q4 & more", []string{"B1", "A2"}}}}},
		"array and shared":      {"", `<row r="1"><c r="A1"><f t="array" ref="A1:A2">B1:B2</f><v>1</v></c><c r="C1"><f t="shared" ref="C1:C2" si="0">B1</f><v>1</v></c></row><row r="2"><c r="A2"/><c r="C2"><f t="shared" si="0"/><v/></c></row>`, Report{Formulas: 4, Missing: 2, Sheets: []Sheet{{"Q4 & more", []string{"A2", "C2"}}}}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Scan(testFile(t, tc.calc, tc.cells))
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("%+v %v, want %+v", got, err, tc.want)
			}
			if got.Needed() != (len(tc.want.Sheets) > 0) {
				t.Fatalf("needed: %t", got.Needed())
			}
		})
	}
}

func TestWriteFillsOnlyMissingResults(t *testing.T) {
	file := testFile(t, `<calcPr calcId="191029"/>`, `<row r="1"><c r="A1"><v>2</v></c><c r="B1" s="3"><f>A1*3</f><v /></c><c r="C1" t="n"><f>A1&gt;1</f></c><c r="D1"><f>NOW()</f><v>45000</v></c><c r="E1" s="1" t="e"><f>1/0</f><v/></c></row>`)
	out, done, err := Write(file, from(map[string]Value{"B1": number(6), "C1": {Kind: Bool, Bool: true}, "D1": number(46000), "E1": {Kind: Error, Text: "#DIV/0!"}}))
	if err != nil || !reflect.DeepEqual(done, Written{Changed: 3}) {
		t.Fatalf("%+v %v", done, err)
	}
	const want = `<row r="1"><c r="A1"><v>2</v></c><c r="B1" s="3"><f>A1*3</f><v>6</v></c><c r="C1" t="b"><f>A1&gt;1</f><v>1</v></c><c r="D1"><f>NOW()</f><v>45000</v></c><c r="E1" s="1" t="e"><f>1/0</f><v>#DIV/0!</v></c></row>`
	if got := testCells(t, out); got != want {
		t.Fatalf("cells:\n%s\nwant\n%s", got, want)
	}
	before, after := testParts(t, file), testParts(t, out)
	delete(before, "xl/worksheets/sheet1.xml")
	delete(after, "xl/worksheets/sheet1.xml")
	if !maps.Equal(before, after) {
		t.Fatal("another part changed")
	}
	if report, err := Scan(out); err != nil || report.Needed() {
		t.Fatalf("after: %+v %v", report, err)
	}
}

func TestWriteReplacesEveryResultOnRequest(t *testing.T) {
	file := testFile(t, flagged, `<row r="1"><c r="A1"><f>1+1</f><v>0</v></c><c r="B1"><f>2+2</f><v>4.0</v></c><c r="C1"><f>"a&amp;b"</f><v>0</v></c></row>`)
	values := map[string]Value{"A1": number(2), "B1": number(4), "C1": {Kind: Text, Text: "a&b"}}
	out, done, err := Write(file, from(values))
	if err != nil || !reflect.DeepEqual(done, Written{Changed: 2}) {
		t.Fatalf("%+v %v", done, err)
	}
	if got := testCells(t, out); got != `<row r="1"><c r="A1"><f>1+1</f><v>2</v></c><c r="B1"><f>2+2</f><v>4.0</v></c><c r="C1" t="str"><f>"a&amp;b"</f><v>a&amp;b</v></c></row>` {
		t.Fatalf("cells: %s", got)
	}
	if book := testParts(t, out)["xl/workbook.xml"]; !strings.Contains(book, `<calcPr calcId="124519" />`) {
		t.Fatalf("workbook: %s", book)
	}

	// A function without a result keeps its stored value, and the request stays.
	delete(values, "A1")
	out, done, err = Write(file, from(values))
	if err != nil || !reflect.DeepEqual(done, Written{Changed: 1, Kept: []string{"'Q4 & more'!A1"}}) {
		t.Fatalf("%+v %v", done, err)
	}
	if got := testCells(t, out); !strings.Contains(got, `<c r="A1"><f>1+1</f><v>0</v></c>`) {
		t.Fatalf("cells: %s", got)
	}
	if report, err := Scan(out); err != nil || !report.Requested || !report.Needed() {
		t.Fatalf("after: %+v %v", report, err)
	}
}

func TestWriteArrayResultsAndPrefixes(t *testing.T) {
	file := testFile(t, "", `<row r="1"><c r="A1"><f t="array" ref="A1:A3">B1:B3</f></c></row><row r="2"><c r="A2" s="1" /></row><row r="3"><c r="A3" s="1"></c></row><x:row xmlns:x="`+mainNS+`" r="4"><x:c r="A4"><x:f>1</x:f></x:c></x:row>`)
	out, done, err := Write(file, from(map[string]Value{"A1": number(1), "A2": number(2), "A3": number(3), "A4": number(4)}))
	if err != nil || done.Changed != 4 {
		t.Fatalf("%+v %v", done, err)
	}
	if got := testCells(t, out); got != `<row r="1"><c r="A1"><f t="array" ref="A1:A3">B1:B3</f><v>1</v></c></row><row r="2"><c r="A2" s="1"><v>2</v></c></row><row r="3"><c r="A3" s="1"><v>3</v></c></row><x:row xmlns:x="`+mainNS+`" r="4"><x:c r="A4"><x:f>1</x:f><x:v>4</x:v></x:c></x:row>` {
		t.Fatalf("cells: %s", got)
	}
}

func TestUnreadable(t *testing.T) {
	for name, file := range map[string][]byte{"not an archive": []byte("PK"), "damaged sheet": testFile(t, "", `<row r="1"><c r="A1"><f>`), "bad address": testFile(t, "", `<row r="1"><c r="1A"><f>1</f></c></row>`),
		"unknown namespace":  testReplace(t, testFile(t, flagged, `<row r="1"><c r="A1"><f>1</f></c></row>`), mainNS, "urn:other"),
		"rows out of order":  testFile(t, "", `<row r="2"><c r="A2"><f>1</f></c></row><row r="1"><c r="A1"><f>1</f></c></row>`),
		"overlapping arrays": testFile(t, "", `<row r="1"><c r="A1"><f t="array" ref="A1:C3">1</f></c></row><row r="2"><c r="B2"><f t="array" ref="B2:B4">1</f></c></row>`)} {
		if _, err := Scan(file); err != ErrUnreadable {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestStrictWorkbook(t *testing.T) {
	file := testFile(t, flagged, `<row r="1"><c r="A1"><f>1+1</f><v>0</v></c></row>`)
	file = testReplace(t, testReplace(t, file, mainNS, strictNS), testTypes, "http://purl.oclc.org/ooxml/officeDocument/relationships/")
	report, err := Scan(file)
	if err != nil || !report.Requested || !report.Needed() || report.Formulas != 1 {
		t.Fatalf("%+v %v", report, err)
	}
	out, done, err := Write(file, from(map[string]Value{"A1": number(2)}))
	if err != nil || !reflect.DeepEqual(done, Written{Changed: 1}) {
		t.Fatalf("%+v %v", done, err)
	}
	if got := testCells(t, out); got != `<row r="1"><c r="A1"><f>1+1</f><v>2</v></c></row>` {
		t.Fatalf("cells: %s", got)
	}
}

func TestWriteKeepsWhatTheEngineDoesNotKnow(t *testing.T) {
	file := testFile(t, flagged, `<row r="1"><c r="A1"><f>NEWFN(1)</f><v>7</v></c><c r="B1" t="e"><f>typo(1)</f><v>#NAME?</v></c></row>`)
	out, done, err := Write(file, from(map[string]Value{"A1": {Kind: Unknown}, "B1": {Kind: Unknown}}))
	if err != nil || !reflect.DeepEqual(done, Written{Kept: []string{"'Q4 & more'!A1", "'Q4 & more'!B1"}, Unsaved: []string{"'Q4 & more'!A1"}}) || !bytes.Equal(out, file) {
		t.Fatalf("%+v %v", done, err)
	}
}

func TestArrayAreas(t *testing.T) {
	var l arrayAreas
	for _, a := range []area{{5, 1, 6, 3}, {1, 1, 2, 1}} {
		if !l.add(a, 1) {
			t.Fatalf("%v refused", a)
		}
	}
	if l.add(area{4, 2, 5, 2}, 2) || !l.cover(6, 3) || l.cover(3, 1) || l.cover(1, 2) {
		t.Fatal("wrong cover")
	}
	// The first two columns are free again below row 1.
	if !l.add(area{1, 2, 4, 9}, 2) || !l.cover(4, 9) || !l.cover(5, 2) || l.cover(5, 4) || len(l) != 2 {
		t.Fatalf("after reuse: %v", l)
	}
}

// Many array formulas in a file from somebody else must not hold the server.
// The bound is far above the measured time, which the log shows.
func TestScanManyArrays(t *testing.T) {
	var cells strings.Builder
	const rows, columns = 1000, 100
	for row := 1; row <= rows; row++ {
		fmt.Fprintf(&cells, `<row r="%d">`, row)
		for column := 1; column <= columns; column++ {
			ref := address(column, row)
			fmt.Fprintf(&cells, `<c r="%s"><f t="array" ref="%s">1</f><v>1</v></c>`, ref, ref)
		}
		cells.WriteString(`</row>`)
	}
	file := testFile(t, "", cells.String())
	start := time.Now()
	report, err := Scan(file)
	if err != nil || report.Formulas != rows*columns {
		t.Fatalf("%d formulas, %v", report.Formulas, err)
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Fatalf("scan took %s", took)
	} else {
		t.Logf("%d array formulas in %s", rows*columns, took)
	}
}

func TestBlocks(t *testing.T) {
	got := Blocks([]string{"A1", "C1", "B2", "A9", "XFD9", "B10"}, 6)
	want := []Block{{"A1:C2", 1, 1}, {"A9", 1, 9}, {"XFD9", 16384, 9}, {"B10", 2, 10}}
	if !reflect.DeepEqual(got, want) || Blocks(nil, 6) != nil {
		t.Fatalf("%v", got)
	}
}

// uncalculated lists the cells of A1:Z30 on the first sheet that cannot be
// trusted, when BAD is the one function nobody knows.
func uncalculated(t *testing.T, file []byte, without ...string) string {
	t.Helper()
	test, err := Uncalculated(t.Context(), file, func(formula string, names bool) bool {
		return !strings.Contains(formula, "BAD(") && (names || !strings.Contains(formula, "Rate"))
	}, func(_, ref string) bool { return slices.Contains(without, ref) })
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for row := 1; row <= 30; row++ {
		for column := 1; column <= 26; column++ {
			if ref := address(column, row); test("Q4 & more", ref) {
				out = append(out, ref)
			}
		}
	}
	return strings.Join(out, " ")
}

func TestUncalculatedFollowsReferences(t *testing.T) {
	for formula, reads := range map[string]bool{
		`A1`: true, `$A$1+1`: true, `a1`: true, `SUM(A1:A9)`: true, `SUM($A:$B)`: true, `SUM(1:3)`: true, `SUM(A1:XFD1048576)`: true,
		`IFERROR(A1,0)`: true, `'Q4 &amp; more'!A1`: true, `SUMIF(D1:E1,1,Z1)`: false, `SUMIF(D1:D3,1,A1)`: true, `A2`: false, `B1+$B$2`: false,
		`SUM(A2:A9)`: false, `SUM(B:C)`: false, `"A1"`: false, `"a""A1"`: false, `Total`: true, `Rate*2`: false, `Q4!A1`: true,
		// It is not worked out what these read.
		`INDIRECT("A"&amp;1)`: true, `OFFSET(B1,0,-1)`: true, `SUM(B1:INDEX(B1:B9,2))`: true, `SUM(Table1[Qty])`: true, `[1]Data!B1`: true,
		`SUM('Q4 &amp; more:Chart'!B1)`: true, `Missing`: true, `Moving`: true, `Twice`: true, `_xlfn.MAP(B1:B2,_xleta.INDIRECT)`: true,
		// Nothing outside a formula's own words.
		`1.5E+10*TRUE`: false, `{1,2;"x",#N/A}`: false, `_xlfn.LET(_xlpm.x,B1,_xlpm.x*2)`: false, `LOG10(B1)`: false, `#REF!+B1`: false, `B1#`: false, `A1#`: true, `NOW()`: false,
	} {
		file := testFile(t, `<definedNames><definedName name="Total">'Q4 &amp; more'!$A$1:$A$2</definedName><definedName name="Rate">0.2</definedName><definedName name="Moving">'Q4 &amp; more'!B1</definedName><definedName name="Twice">1</definedName><definedName name="Twice" localSheetId="0">2</definedName></definedNames>`,
			`<row r="1"><c r="A1"><f>IFERROR(BAD(C1),0)</f></c></row><row r="20"><c r="T20"><f>`+formula+`</f></c><c r="U20"><f>T20</f></c></row>`)
		want := "A1"
		if reads {
			want = "A1 T20 U20"
		}
		if got := uncalculated(t, file); got != want {
			t.Errorf("%s: %q, want %q", formula, got, want)
		}
	}
}

func TestUncalculatedCells(t *testing.T) {
	const names = `<definedNames><definedName name="Rate">BAD(1)</definedName></definedNames>`
	for name, tc := range map[string]struct {
		calc, cells, want string
		without           []string
	}{
		"everything known": {cells: `<row r="1"><c r="A1"><f>IFERROR(B1/C1,0)</f></c><c r="B1"><f>INDIRECT("A1")</f></c><c r="C1"><f>SUM(Table1[Qty])</f></c></row>`},
		// B2 and B3 are copies of B1 one and two rows down.
		"shared":         {cells: `<row r="1"><c r="B1"><f t="shared" ref="B1:B3" si="0">A1+$C$9</f></c></row><row r="2"><c r="A2"><f>BAD(1)</f></c><c r="B2"><f t="shared" si="0"/></c></row><row r="3"><c r="B3"><f t="shared" si="0"/></c></row>`, want: "A2 B2"},
		"shared unknown": {cells: `<row r="1"><c r="B1"><f t="shared" ref="B1:B2" si="0">BAD(A1)</f></c></row><row r="2"><c r="B2"><f t="shared" si="0"/></c></row>`, want: "B1 B2"},
		"array":          {cells: `<row r="1"><c r="A1"><f t="array" ref="A1:A3">BAD(D1:D3)</f></c><c r="B1"><f>A3</f></c></row><row r="3"><c r="A3"/></row>`, want: "A1 B1 A2 A3"},
		"a chain":        {cells: `<row r="1"><c r="A1"><f>B1</f></c><c r="B1"><f>C1</f></c><c r="C1"><f>SUM(D1:D30)</f></c><c r="E1"><f>D1</f></c></row><row r="9"><c r="D9"><f>BAD(1)</f></c></row>`, want: "A1 B1 C1 D9"},
		"a circle":       {cells: `<row r="1"><c r="A1"><f>B1+BAD(1)</f></c><c r="B1"><f>A1</f></c></row>`, want: "A1 B1"},
		"no result":      {cells: `<row r="1"><c r="A1"><f>1+1</f></c><c r="B1"><f>IFERROR(A1,0)</f></c><c r="C1"><f>2</f></c></row>`, without: []string{"A1"}, want: "A1 B1"},
		"unknown name":   {calc: names, cells: `<row r="1"><c r="A1"><f>IFERROR(Rate,0)</f></c><c r="B1"><f>2</f></c></row>`, want: "A1"},
	} {
		if got := uncalculated(t, testFile(t, tc.calc, tc.cells), tc.without...); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// A running total over a column of formulas nobody can calculate.
func TestUncalculatedLargeWorkbook(t *testing.T) {
	var cells strings.Builder
	const rows = 10000
	for row := 1; row <= rows; row++ {
		fmt.Fprintf(&cells, `<row r="%[1]d"><c r="A%[1]d"><f>BAD(%[1]d)</f></c><c r="B%[1]d"><f>SUM(A$1:A%[1]d)</f></c><c r="C%[1]d"><f>SUM(D$1:D%[1]d)</f></c></row>`, row)
	}
	start := time.Now()
	test, err := Uncalculated(t.Context(), testFile(t, "", cells.String()), func(f string, _ bool) bool { return !strings.HasPrefix(f, "BAD") }, func(string, string) bool { return false })
	if err != nil || !test("Q4 & more", "B10000") || test("Q4 & more", "C10000") {
		t.Fatal(err)
	}
	limit := 20 * time.Second
	if raceEnabled {
		// The race detector makes this many times slower on a shared runner.
		limit = 2 * time.Minute
	}
	if took := time.Since(start); took > limit {
		t.Fatalf("took %s", took)
	} else {
		t.Log(took)
	}
}

func TestReached(t *testing.T) {
	file := testFile(t, "", `<row r="1"><c r="A1"><v>1</v></c><c r="B1"><f>A1*2</f><v>2</v></c><c r="C1"><f>SUM(B1:B9)</f><v>2</v></c><c r="D1"><f>E1</f><v>0</v></c><c r="F1"><f>TODAY()</f><v>1</v></c></row>`)
	for name, c := range map[string]struct {
		changed []Cell
		want    string
	}{
		"a value":     {[]Cell{{"q4 & MORE", 1, 1}}, "A1 B1 C1 F1"},
		"an empty":    {[]Cell{{"Q4 & more", 5, 1}}, "D1 E1 F1"},
		"nothing":     {nil, "F1"},
		"other sheet": {[]Cell{{"Chart", 1, 1}}, "F1"},
	} {
		reached, err := Reached(t.Context(), file, c.changed)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, ref := range []string{"A1", "B1", "C1", "D1", "E1", "F1"} {
			if reached("Q4 & more", ref) {
				got = append(got, ref)
			}
		}
		if s := strings.Join(got, " "); s != c.want {
			t.Errorf("%s: %s, want %s", name, s, c.want)
		}
	}
}

func TestRequestCalculation(t *testing.T) {
	file := testFile(t, `<calcPr calcId="1"/>`, `<row r="1"><c r="A1"><f>1+1</f><v>2</v></c></row>`)
	out, err := RequestCalculation(file)
	if err != nil {
		t.Fatal(err)
	}
	was, is := testParts(t, file), testParts(t, out)
	for name, body := range was {
		if name == "xl/workbook.xml" {
			body = strings.Replace(body, `calcId="1"`, `calcId="1" fullCalcOnLoad="1"`, 1)
		}
		if is[name] != body {
			t.Errorf("%s: %s", name, is[name])
		}
	}
	if again, err := RequestCalculation(out); err != nil || !bytes.Equal(again, out) {
		t.Errorf("asked twice: %v", err)
	}
}
