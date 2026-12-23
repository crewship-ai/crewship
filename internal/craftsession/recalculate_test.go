package craftsession

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// recalculateBook is a workbook that asks to be calculated, with one sheet.
func recalculateBook(t *testing.T, sheet, cells string) []byte {
	t.Helper()
	const main, rels, pkg = "http://schemas.openxmlformats.org/spreadsheetml/2006/main", "http://schemas.openxmlformats.org/officeDocument/2006/relationships", "http://schemas.openxmlformats.org/package/2006/"
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for _, part := range [][2]string{
		{"[Content_Types].xml", `<Types xmlns="` + pkg + `content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/><Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/></Types>`},
		{"_rels/.rels", `<Relationships xmlns="` + pkg + `relationships"><Relationship Id="rId1" Type="` + rels + `/officeDocument" Target="xl/workbook.xml"/></Relationships>`},
		{"xl/workbook.xml", `<workbook xmlns="` + main + `" xmlns:r="` + rels + `"><sheets><sheet name="` + sheet + `" sheetId="1" r:id="rId1"/></sheets><calcPr calcId="1" fullCalcOnLoad="1"/></workbook>`},
		{"xl/_rels/workbook.xml.rels", `<Relationships xmlns="` + pkg + `relationships"><Relationship Id="rId1" Type="` + rels + `/worksheet" Target="worksheets/sheet1.xml"/></Relationships>`},
		{"xl/worksheets/sheet1.xml", `<worksheet xmlns="` + main + `"><sheetData>` + cells + `</sheetData></worksheet>`},
	} {
		w, err := zw.Create(part[0])
		if err == nil {
			_, err = io.WriteString(w, part[1])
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

func recalculateCells(t *testing.T, file []byte) string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		t.Fatal(err)
	}
	r, err := zr.Open("xl/worksheets/sheet1.xml")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	body, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func recalculateRow(formulas ...string) string {
	var out strings.Builder
	out.WriteString(`<row r="1">`)
	for i, f := range formulas {
		out.WriteString(`<c r="` + sheetresults.Address(i+1, 1) + `"><f>` + f + `</f><v>0</v></c>`)
	}
	return out.String() + `</row>`
}

func everyFormula(string, bool) bool { return true }

func noFunction(string) bool { return false }

func TestRecalculate(t *testing.T) {
	m := NewManager(Config{Launch: fakeLauncher(1 << 20), TempRoot: t.TempDir(), MaxSessions: 1, OpenTimeout: 20 * time.Second})
	defer m.Close()

	file := recalculateBook(t, "Sheet1", recalculateRow("0+1", "1+1"))
	report, err := sheetresults.Scan(file)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // the worker of one call is gone before the next
		out, done, err := m.Recalculate(t.Context(), file, report, everyFormula, everyFormula, noFunction)
		if err != nil || !reflect.DeepEqual(done, sheetresults.Written{Changed: 2}) {
			t.Fatalf("%+v %v", done, err)
		}
		if got := recalculateCells(t, out); !strings.Contains(got, `<f>0+1</f><v>1</v>`) || !strings.Contains(got, `<f>1+1</f><v>2</v>`) {
			t.Fatal(got)
		}
	}

	file = recalculateBook(t, "It's", recalculateRow("LOWER(1)", "NOT(0)", "1/0", "held", "unknown"))
	if report, err = sheetresults.Scan(file); err != nil {
		t.Fatal(err)
	}
	out, done, err := m.Recalculate(t.Context(), file, report, everyFormula, everyFormula, noFunction)
	if err != nil || !reflect.DeepEqual(done, sheetresults.Written{Changed: 3, Kept: []string{"'It''s'!D1", "'It''s'!E1"}, Unsaved: []string{"'It''s'!E1"}}) {
		t.Fatalf("%+v %v", done, err)
	}
	got := recalculateCells(t, out)
	for _, want := range []string{`t="str"><f>LOWER(1)</f><v>a&amp;b</v>`, `t="b"><f>NOT(0)</f><v>1</v>`, `t="e"><f>1/0</f><v>#DIV/0!</v>`, `<f>held</f><v>0</v>`, `<f>unknown</f><v>0</v>`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}

	// An answer for another range must not land in the wrong cells.
	report.Sheets[0].Cells = []string{"C3"}
	if _, _, err = m.Recalculate(t.Context(), file, report, everyFormula, everyFormula, noFunction); !errors.Is(err, ErrRefused) {
		t.Fatalf("another range: %v", err)
	}
}

// The engine answers 1 and 2. The first is what IFERROR says about a function
// it does not know, and the second is made from it.
func TestRecalculateDoesNotTrustAHiddenFailure(t *testing.T) {
	m := NewManager(Config{Launch: fakeLauncher(1 << 20), TempRoot: t.TempDir(), MaxSessions: 1, OpenTimeout: 20 * time.Second})
	defer m.Close()
	known := func(formula string, _ bool) bool { return !strings.Contains(formula, "MYUDF") }
	for _, tc := range []struct {
		formulas []string
		want     sheetresults.Written
	}{
		{[]string{"IFERROR(MYUDF(C1),0)", "SUM(A1:A1)"}, sheetresults.Written{Kept: []string{"Sheet1!A1", "Sheet1!B1"}}},
		{[]string{"IFERROR(MYUDF(C1),0)", "SUM(C1:C9)"}, sheetresults.Written{Changed: 1, Kept: []string{"Sheet1!A1"}}},
		{[]string{"IFERROR(C1/D1,0)", "SUM(A1:A1)"}, sheetresults.Written{Changed: 2}},
	} {
		file := recalculateBook(t, "Sheet1", recalculateRow(tc.formulas...))
		report, err := sheetresults.Scan(file)
		if err != nil {
			t.Fatal(err)
		}
		if _, done, err := m.Recalculate(t.Context(), file, report, known, everyFormula, noFunction); err != nil || !reflect.DeepEqual(done, tc.want) {
			t.Errorf("%v: %+v %v, want %+v", tc.formulas, done, err, tc.want)
		}
	}
}

// The engine answers 1 and 2. An answer for a function nobody can be sure of is
// no result, and neither is what is made from it. A stored one is not touched.
func TestRecalculateDoesNotTrustAnUnsureFunction(t *testing.T) {
	m := NewManager(Config{Launch: fakeLauncher(1 << 20), TempRoot: t.TempDir(), MaxSessions: 1, OpenTimeout: 20 * time.Second})
	defer m.Close()
	unsure := func(name string) bool { return name == "GETPIVOTDATA" }
	for stored, tc := range map[string]struct {
		show  bool
		cells string
		want  sheetresults.Written
	}{
		"none":              {false, ``, sheetresults.Written{Kept: []string{"Sheet1!A1", "Sheet1!B1"}}},
		"none, to be shown": {true, ``, sheetresults.Written{Changed: 2, Kept: []string{"Sheet1!A1", "Sheet1!B1"}}},
		"all":               {false, `<v>30</v>`, sheetresults.Written{}},
	} {
		file := recalculateBook(t, "Sheet1", `<row r="1"><c r="A1"><f>GETPIVOTDATA(D1,C1)</f>`+tc.cells+`</c><c r="B1"><f>A1*2</f>`+tc.cells+`</c></row>`)
		if stored == "all" {
			file = withoutCalculationRequest(t, file)
		}
		scan := sheetresults.Scan
		if tc.show {
			scan = sheetresults.ScanToShow
		}
		report, err := scan(file)
		if err != nil {
			t.Fatal(err)
		}
		out, done, err := m.Recalculate(t.Context(), file, report, everyFormula, everyFormula, unsure)
		if err != nil || !reflect.DeepEqual(done, tc.want) {
			t.Errorf("%s: %+v %v, want %+v", stored, done, err, tc.want)
		}
		if stored == "all" && !bytes.Equal(out, file) {
			t.Error("a workbook with its results was changed")
		}
	}
}

// Every cell an unsure array fills is in doubt, also when only a part of it has
// no result.
func TestRecalculateDoubtsAWholeArray(t *testing.T) {
	m := NewManager(Config{Launch: fakeLauncher(1 << 20), TempRoot: t.TempDir(), MaxSessions: 1, OpenTimeout: 20 * time.Second})
	defer m.Close()
	unsure := func(name string) bool { return name == "GETPIVOTDATA" }
	for name, tc := range map[string]struct {
		first string
		want  []string
	}{
		"no results":      {``, []string{"Sheet1!A1", "Sheet1!B1", "Sheet1!C1"}},
		"only the others": {`<v>5</v>`, []string{"Sheet1!B1", "Sheet1!C1"}},
	} {
		file := withoutCalculationRequest(t, recalculateBook(t, "Sheet1", `<row r="1"><c r="A1"><f t="array" ref="A1:B1">IFERROR(GETPIVOTDATA(D1,E1),0)</f>`+tc.first+`</c><c r="B1"/><c r="C1"><f>SUM(B1:B1)</f></c></row>`))
		report, err := sheetresults.Scan(file)
		if err != nil {
			t.Fatal(err)
		}
		if _, done, err := m.Recalculate(t.Context(), file, report, everyFormula, everyFormula, unsure); err != nil || !reflect.DeepEqual(done, sheetresults.Written{Kept: tc.want}) {
			t.Errorf("%s: %+v %v", name, done, err)
		}
	}
}

func withoutCalculationRequest(t *testing.T, file []byte) []byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for _, part := range zr.File {
		r, err := part.Open()
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		w, err := zw.Create(part.Name)
		if err == nil {
			_, err = w.Write(bytes.Replace(body, []byte(` fullCalcOnLoad="1"`), nil, 1))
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
