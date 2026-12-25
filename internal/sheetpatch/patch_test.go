package sheetpatch

import (
	"archive/zip"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

func p[T any](v T) *T { return &v }

func partsOfFile(t *testing.T, file []byte) map[string]string {
	t.Helper()
	z, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range z.File {
		body, err := read(f)
		if err != nil {
			t.Fatal(err)
		}
		out[f.Name] = string(body)
	}
	return out
}

// edited is the workbook with pieces of its parts replaced: part, old, new.
func edited(t *testing.T, file []byte, does ...string) []byte {
	t.Helper()
	z, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		t.Fatal(err)
	}
	all, changed := partsOfFile(t, file), map[string][]byte{}
	for i := 0; i < len(does); i += 3 {
		body := all[does[i]]
		if !strings.Contains(body, does[i+1]) {
			t.Fatalf("%s has no %s", does[i], does[i+1])
		}
		all[does[i]] = strings.Replace(body, does[i+1], does[i+2], 1)
		changed[does[i]] = []byte(all[does[i]])
	}
	out, err := pack(z, changed)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// on is a change of the first sheet of a workbook.
func on(t *testing.T, file []byte, s sheetproof.Sheet) sheetproof.Change {
	t.Helper()
	book, err := sheetproof.Read(t.Context(), file)
	if err != nil {
		t.Fatal(err)
	}
	var out sheetproof.Change
	for i, x := range book.Sheets {
		one := sheetproof.Sheet{}
		if i == 0 {
			one = s
		}
		one.Name, one.From = x.Name, x.Name
		out.Sheets = append(out.Sheets, one)
	}
	return out
}

func area(s string) sheetproof.Area { a, _ := sheetproof.ParseArea(s); return a }

// changes are one of each kind, alone and together.
func changes() map[string]sheetproof.Sheet {
	formats := []sheetproof.Format{
		{Area: area("A1:D1"), Bold: p(true), Color: p("FFFFFF"), Fill: p("1F4E79"), Horizontal: p("center"), Border: &sheetproof.Border{Edges: "all", Style: "thin"}},
		{Area: area("B2:B9"), Number: p(`#,##0.00 "Kč"`)},
		{Area: area("A2:B3"), FontName: p("Georgia"), Size: p(13.5), Italic: p(true), Underline: p(true)},
		{Area: area("A2:A2"), Bold: p(false), Italic: p(false), Fill: p("")},
		{Area: area("C3:F12"), Border: &sheetproof.Border{Edges: "outside", Style: "medium", Color: "FF0000"}, Vertical: p("top"), Wrap: p(true)},
		{Area: area("H40:J41"), Number: p("0%")}}
	out := map[string]sheetproof.Sheet{
		"widths":  {Widths: []sheetproof.Width{{First: 2, Last: 5, Chars: 21}, {First: 3, Last: 3, Chars: 9.5}, {First: 30, Last: 31, Chars: 4}}},
		"freeze":  {Freeze: &sheetproof.Freeze{Rows: 3, Cols: 2}},
		"rows":    {Freeze: &sheetproof.Freeze{Rows: 1}},
		"nothing": {Freeze: &sheetproof.Freeze{}},
		"formats": {Formats: formats}}
	for i, f := range formats {
		out["format "+string(rune('1'+i))] = sheetproof.Sheet{Formats: []sheetproof.Format{f}}
	}
	out["all"] = sheetproof.Sheet{Formats: formats, Widths: out["widths"].Widths, Freeze: out["freeze"].Freeze}
	return out
}

// Workbooks other programs made. Apply proves each result itself; here is what
// it must not have touched, compared by bytes.
func TestWorkbooksOfOtherPrograms(t *testing.T) {
	files, _ := filepath.Glob("testdata/*.xlsx")
	if more := os.Getenv("SHEETPATCH_MORE"); more != "" {
		others, _ := filepath.Glob(more)
		files = append(files, others...)
	}
	for _, name := range files {
		file, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sheetproof.Read(t.Context(), file); err != nil {
			t.Logf("%s: %v", name, err)
			continue
		}
		for what, s := range changes() {
			out, err := Apply(t.Context(), file, on(t, file, s))
			var no *Refused
			if errors.As(err, &no) && !strings.HasPrefix(name, "testdata") {
				t.Logf("%s, %s: %v", filepath.Base(name), what, err)
				continue
			}
			if err != nil {
				t.Errorf("%s, %s: %v", filepath.Base(name), what, err)
				continue
			}
			before, after := partsOfFile(t, file), partsOfFile(t, out)
			for part, body := range before {
				if part != "xl/styles.xml" && !strings.HasPrefix(part, "xl/worksheets/sheet1.xml") && after[part] != body {
					t.Errorf("%s, %s: %s changed", filepath.Base(name), what, part)
				}
			}
			// The formats there were keep their bytes and their numbers.
			list := func(s, name string) string {
				_, s, _ = strings.Cut(s, "<"+name+" ")
				_, s, _ = strings.Cut(s, ">")
				s, _, _ = strings.Cut(s, "</"+name+">")
				return s
			}
			for _, name := range []string{"fonts", "fills", "borders", "cellXfs"} {
				if !strings.HasPrefix(list(after["xl/styles.xml"], name), list(before["xl/styles.xml"], name)) {
					t.Errorf("%s: %s of before changed", what, name)
				}
			}
			// The same change again finds everything as it should be.
			again, err := Apply(t.Context(), out, on(t, out, s))
			if err != nil {
				t.Errorf("%s, %s again: %v", filepath.Base(name), what, err)
			} else if a, b := len(partsOfFile(t, again)["xl/styles.xml"]), len(after["xl/styles.xml"]); a > b+2500 {
				t.Errorf("%s, %s again: the styles grew from %d to %d bytes", filepath.Base(name), what, b, a)
			}
		}
	}
}

const sheet1 = "xl/worksheets/sheet1.xml"

func TestOddWaysToWriteAWorkbook(t *testing.T) {
	file, err := os.ReadFile("testdata/script-made.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	body := partsOfFile(t, file)[sheet1]
	row := body[strings.Index(body, "<row r=\"3\""):]
	row = row[:strings.Index(row, "</row>")+6]
	for name, does := range map[string][]string{
		"an empty row":              {sheet1, row, `<row r="3"/>`},
		"a styled row":              {sheet1, row, `<row r="3" s="1" customFormat="1"/>`},
		"a missing row":             {sheet1, row, ``},
		"an empty sheet":            {sheet1, body[strings.Index(body, "<sheetData>") : strings.Index(body, "</sheetData>")+12], `<sheetData/>`},
		"blanks and quotes":         {sheet1, `<row r="3"`, "<row\n  ht='30'\tcustomHeight = '1' r=\"3\""},
		"columns of its own format": {sheet1, `<sheetData>`, `<cols><col min="1" max="4" width="12" style="1" customWidth="1"/><col min="9" max="16384" width="9"/></cols><sheetData>`},
		"a scrolled view":           {sheet1, ` workbookViewId="0"`, ` topLeftCell="A40" workbookViewId="0"`},
	} {
		if name == "columns of its own format" && strings.Contains(body, "<cols>") {
			t.Fatal("it has columns already")
		}
		odd := edited(t, file, does...)
		for what, s := range changes() {
			if name == "a scrolled view" && what == "nothing" {
				continue
			}
			if _, err := Apply(t.Context(), odd, on(t, odd, s)); err != nil {
				t.Errorf("%s, %s: %v", name, what, err)
			}
		}
	}
}

func TestRefusals(t *testing.T) {
	file, err := os.ReadFile("testdata/everything.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	const lock = `</sheetData><sheetProtection sheet="1"`
	all := changes()
	for _, c := range []struct {
		name string
		does []string
		s    sheetproof.Sheet
		want string // "" for one that is saved
	}{
		{"locked formats", []string{sheet1, `</sheetData>`, lock + `/>`}, all["format 1"], "locks the format of cells"},
		{"locked widths", []string{sheet1, `</sheetData>`, lock + `/>`}, all["widths"], "locks column widths"},
		{"open formats", []string{sheet1, `</sheetData>`, lock + ` formatCells="0"/>`}, all["format 1"], ""},
		{"open widths", []string{sheet1, `</sheetData>`, lock + ` formatColumns="0"/>`}, all["widths"], ""},
		{"rows in view of a locked sheet", []string{sheet1, `</sheetData>`, lock + `/>`}, all["freeze"], ""},
		{"protection switched off", []string{sheet1, `</sheetData>`, `</sheetData><sheetProtection objects="1"/>`}, all["all"], ""},
		{"shown as pages", []string{sheet1, `<sheetView `, `<sheetView view="pageLayout" `}, all["freeze"], "shown as pages"},
		{"values", nil, sheetproof.Sheet{Cells: []sheetproof.Cell{{Col: 1, Row: 1, Value: 1.0}}}, "only formats"},
		{"a merge", nil, sheetproof.Sheet{Merge: []sheetproof.Area{area("A20:B20")}}, "only formats"},
	} {
		odd := edited(t, file, c.does...)
		_, err := Apply(t.Context(), odd, on(t, odd, c.s))
		var no *Refused
		if c.want == "" && err != nil || c.want != "" && (!errors.As(err, &no) || !strings.Contains(no.Why, c.want)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	for part, want := range map[string]string{"xl/vbaProject.bin": "macros", "_xmlsignatures/sig1.xml": "signed"} {
		var out bytes.Buffer
		z, _ := zip.NewReader(bytes.NewReader(file), int64(len(file)))
		w := zip.NewWriter(&out)
		for _, f := range z.File {
			_ = w.Copy(f)
		}
		_, _ = w.Create(part)
		_ = w.Close()
		if _, err := Apply(t.Context(), out.Bytes(), on(t, file, all["freeze"])); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", part, err)
		}
	}
	// What the proof can't read is not changed either.
	odd := edited(t, file, sheet1, `</sheetData>`, `<!-- a remark --></sheetData>`)
	if out, err := Apply(t.Context(), odd, on(t, file, all["freeze"])); err == nil || out != nil {
		t.Errorf("a workbook the proof can't read: %v", err)
	}
	if _, err := Apply(t.Context(), []byte("\xd0\xcf\x11\xe0 encrypted"), sheetproof.Change{}); !errors.Is(err, ErrUnreadable) {
		t.Error(err)
	}
}
