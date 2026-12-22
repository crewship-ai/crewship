package craftsession

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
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

func TestRecalculate(t *testing.T) {
	m := NewManager(Config{Launch: fakeLauncher(1 << 20), TempRoot: t.TempDir(), MaxSessions: 1, OpenTimeout: 20 * time.Second})
	defer m.Close()

	file := recalculateBook(t, "Sheet1", recalculateRow("0+1", "1+1"))
	report, err := sheetresults.Scan(file)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // the worker of one call is gone before the next
		out, done, err := m.Recalculate(t.Context(), file, report)
		if err != nil || !reflect.DeepEqual(done, sheetresults.Written{Changed: 2}) {
			t.Fatalf("%+v %v", done, err)
		}
		if got := recalculateCells(t, out); !strings.Contains(got, `<f>0+1</f><v>1</v>`) || !strings.Contains(got, `<f>1+1</f><v>2</v>`) {
			t.Fatal(got)
		}
	}

	file = recalculateBook(t, "It's", recalculateRow("text", "logical", "1/0", "held", "unknown"))
	if report, err = sheetresults.Scan(file); err != nil {
		t.Fatal(err)
	}
	out, done, err := m.Recalculate(t.Context(), file, report)
	if err != nil || !reflect.DeepEqual(done, sheetresults.Written{Changed: 3, Kept: []string{"'It''s'!D1", "'It''s'!E1"}}) {
		t.Fatalf("%+v %v", done, err)
	}
	got := recalculateCells(t, out)
	for _, want := range []string{`t="str"><f>text</f><v>a&amp;b</v>`, `t="b"><f>logical</f><v>1</v>`, `t="e"><f>1/0</f><v>#DIV/0!</v>`, `<f>held</f><v>0</v>`, `<f>unknown</f><v>0</v>`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}

	// An answer for another range must not land in the wrong cells.
	report.Sheets[0].Cells = []string{"C3"}
	if _, _, err = m.Recalculate(t.Context(), file, report); !errors.Is(err, ErrRefused) {
		t.Fatalf("another range: %v", err)
	}
}

func TestRecalculateRealEngine(t *testing.T) {
	path := os.Getenv("GRIDCRAFT_ENGINE_WASM")
	if path == "" {
		t.Skip("GRIDCRAFT_ENGINE_WASM is not set")
	}
	module, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(module)
	m := NewManager(Config{Launch: ExecLauncher("gridcraft", path, hex.EncodeToString(sum[:]), 2048), TempRoot: t.TempDir(), MaxSessions: 1})
	defer m.Close()
	file := recalculateBook(t, "It's", recalculateRow("20+1", "A1*2", `"a"&amp;"b"`, "1&gt;0", "1/0"))
	report, err := sheetresults.Scan(file)
	if err != nil {
		t.Fatal(err)
	}
	out, done, err := m.Recalculate(t.Context(), file, report)
	if err != nil || !reflect.DeepEqual(done, sheetresults.Written{Changed: 5}) {
		t.Fatalf("%+v %v", done, err)
	}
	got := recalculateCells(t, out)
	for _, want := range []string{`<f>20+1</f><v>21</v>`, `<f>A1*2</f><v>42</v>`, `<v>ab</v>`, `<f>1&gt;0</f><v>1</v>`, `<v>#DIV/0!</v>`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
	if after, err := sheetresults.Scan(out); err != nil || after.Needed() {
		t.Fatalf("after: %+v %v", after, err)
	}
}
