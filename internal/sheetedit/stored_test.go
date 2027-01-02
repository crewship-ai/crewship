package sheetedit

import (
	"archive/zip"
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

func TestStoredEntries(t *testing.T) {
	// The blank workbook with cells as the engine would have saved them.
	blank := blankWorkbook(t)
	file := withSheetData(t, blank, `<row r="1"><c r="A1"><v>46148</v></c><c r="B1"><v>1500</v></c><c r="C1" t="inlineStr"><is><t>1,5</t></is></c><c r="D1" t="inlineStr"><is><t>99.90 Kč</t></is></c><c r="E1"><f>SUM(C1:C9)</f><v>0</v></c></row>`)
	at := func(col int, text string) []Text {
		return []Text{{Place: sheetproof.Place{Sheet: "Sheet1", Col: col, Row: 1}, Text: text}}
	}
	for _, c := range []struct {
		written       []Text
		refused, told string
	}{
		{at(1, "5.6.2026"), "as 6 May 2026; send =DATE(2026,6,5)", ""},
		{at(1, "6.5.2026"), "", ""},
		{at(1, "46148"), "", ""},
		{at(2, "1,500"), "", `"1,500" was saved as the number 1500`},
		{at(3, "1,5"), "send 1.5 without quotes", ""},
		{at(3, "'1,5"), "send 1.5 without quotes", ""},
		{at(4, "99.90 Kč"), "", "send 99.90 without quotes"},
	} {
		refusal, told, err := StoredEntries(t.Context(), file, c.written)
		all := strings.Join(told, "; ")
		if err != nil || (refusal == "") != (c.refused == "") || !strings.Contains(refusal, c.refused) || (all == "") != (c.told == "") || !strings.Contains(all, c.told) {
			t.Errorf("%q: %q, %q, %v", c.written[0].Text, refusal, all, err)
		}
	}
	if _, told, err := StoredEntries(t.Context(), []byte("not read without need"), at(1, "Celkem")); told != nil || err != nil {
		t.Errorf("%v %v", told, err)
	}
}

// withSheetData is the blank workbook with these rows on its sheet.
func withSheetData(t *testing.T, blank []byte, rows string) []byte {
	t.Helper()
	in, err := zip.NewReader(bytes.NewReader(blank), int64(len(blank)))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	z, put := zip.NewWriter(&out), false
	for _, f := range in.File {
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		if f.Name == "xl/worksheets/sheet1.xml" {
			now := bytes.Replace(raw, []byte("<sheetData/>"), []byte(`<sheetData>`+rows+`</sheetData>`), 1)
			put, raw = !bytes.Equal(now, raw), now
		}
		w, err := z.Create(f.Name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil || !put {
		t.Fatalf("no cells: %v", err)
	}
	return out.Bytes()
}
