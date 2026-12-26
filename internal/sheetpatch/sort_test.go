package sheetpatch

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

func sortOf(a string, keys ...sheetproof.SortKey) sheetproof.Sheet {
	return sheetproof.Sheet{Sort: &sheetproof.Sort{Area: area(a), Header: true, Keys: keys, Language: "cs"}}
}

func invoices(t *testing.T) []byte {
	t.Helper()
	file, err := os.ReadFile("testdata/invoices.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	return file
}

// cellsOf are the cells of a row as the sheet writes them, without their addresses.
func cellsOf(t *testing.T, file []byte, row int) string {
	t.Helper()
	line := between(partsOfFile(t, file)[sheet1], fmt.Sprintf(`<row r="%d"`, row), "</row>")
	for _, col := range []string{"A", "B", "C", "D"} {
		line = strings.Replace(line, fmt.Sprintf(` r="%s%d"`, col, row), "", 1)
	}
	return line[strings.Index(line, ">")+1:]
}

// The rows of a list change places as they are written: a code keeps its zeros, a
// date its format, a coloured cell its colour. Every other byte of the file stays.
func TestASortInAWorkbookOfAnotherProgram(t *testing.T) {
	file := invoices(t)
	out, err := Apply(t.Context(), file, on(t, file, sortOf("A1:D7", sheetproof.SortKey{Col: 3})))
	if err != nil {
		t.Fatal(err)
	}
	for to, from := range map[int]int{1: 1, 2: 5, 3: 4, 4: 2, 5: 3, 6: 6, 7: 7, 8: 8} {
		if got, want := cellsOf(t, out, to), cellsOf(t, file, from); got != want {
			t.Errorf("row %d: %s, want %s", to, got, want)
		}
	}
	if !strings.Contains(cellsOf(t, out, 2), "<t>0215</t>") {
		t.Errorf("the first row: %s", cellsOf(t, out, 2))
	}
	before, after := partsOfFile(t, file), partsOfFile(t, out)
	for name, body := range before {
		if changed := after[name] != body; changed != (name == sheet1) {
			t.Errorf("%s changed: %v", name, changed)
		}
	}
	outside := func(s string) string {
		return s[:strings.Index(s, `<row r="2"`)] + s[strings.Index(s, `<row r="8"`):]
	}
	if outside(before[sheet1]) != outside(after[sheet1]) {
		t.Error("the sheet changed outside the rows of the list")
	}
	// Sorted once more it is the same file.
	again, err := Apply(t.Context(), out, on(t, out, sortOf("A1:D7", sheetproof.SortKey{Col: 3})))
	if err != nil || partsOfFile(t, again)[sheet1] != after[sheet1] {
		t.Errorf("again: %v", err)
	}
}

// Rows the file leaves out are empty and go last; what stands beside the list stays.
func TestASortOfOddRows(t *testing.T) {
	file := invoices(t)
	body := partsOfFile(t, file)[sheet1]
	row := func(n int) string { return between(body, fmt.Sprintf(`<row r="%d"`, n), "</row>") }
	for name, does := range map[string][]string{
		"a missing row":        {sheet1, row(3), ``},
		"an empty row":         {sheet1, row(3), `<row r="3" spans="1:4"/>`},
		"a missing last row":   {sheet1, row(7), ``},
		"a row without a cell": {sheet1, between(row(4), `<c r="A4"`, "</c>"), ``},
		"cells beside it":      {sheet1, `</row><row r="4">`, `<c r="F3" t="n"><v>7</v></c></row><row r="4">`, sheet1, `<dimension ref="A1:D8"`, `<dimension ref="A1:F8"`},
		"only cells beside it": {sheet1, row(3), `<row r="3"><c r="F3" t="n"><v>7</v></c></row>`, sheet1, `<dimension ref="A1:D8"`, `<dimension ref="A1:F8"`},
	} {
		odd := edited(t, file, does...)
		for _, k := range []sheetproof.SortKey{{Col: 3}, {Col: 4, Desc: true}, {Col: 1}} {
			out, err := Apply(t.Context(), odd, on(t, odd, sortOf("A1:D7", k)))
			if err != nil {
				t.Errorf("%s, column %d: %v", name, k.Col, err)
			} else if strings.Contains(name, "beside") && !strings.Contains(partsOfFile(t, out)[sheet1], `<c r="F3" t="n"><v>7</v></c></row>`) {
				t.Errorf("%s: F3 moved", name)
			}
		}
	}
}

func TestASortThatIsRefused(t *testing.T) {
	file := invoices(t)
	byDate := sortOf("A1:D7", sheetproof.SortKey{Col: 3})
	for _, c := range []struct {
		name string
		does []string
		s    sheetproof.Sheet
		want string
	}{
		{"a formula in the list", []string{sheet1, `<v>990</v>`, `<f>2*495</f><v>990</v>`}, byDate, "D5 holds a formula"},
		{"a merged area", []string{sheet1, `</sheetData>`, `</sheetData><mergeCells count="1"><mergeCell ref="B3:C3"/></mergeCells>`}, byDate, "B3:C3 is a merged area"},
		{"a conditional format", []string{sheet1, `</sheetData>`, `</sheetData><conditionalFormatting sqref="D2:D7"><cfRule type="top10" priority="1" rank="1"/></conditionalFormatting>`}, byDate, "D2:D7 has a conditional format"},
		{"one beside the list", []string{sheet1, `</sheetData>`, `</sheetData><conditionalFormatting sqref="H2:H7"><cfRule type="top10" priority="1" rank="1"/></conditionalFormatting>`}, byDate, ""},
		{"a hidden row", []string{sheet1, `<row r="4"`, `<row r="4" hidden="1"`}, byDate, "row 4 is hidden"},
		{"a row of another height", []string{sheet1, `<row r="4"`, `<row r="4" ht="40" customHeight="1"`}, byDate, "row 4 has a height"},
		{"unlisted rows hidden", []string{sheet1, `defaultRowHeight="15"`, `defaultRowHeight="15" zeroHeight="1"`}, byDate, ""},
		{"a total of some rows", []string{sheet1, `SUM(D2:D7)`, `SUM(D2:D4)`}, byDate, "reads the range"},
		{"part of the columns", nil, sortOf("A1:C7", sheetproof.SortKey{Col: 3}), "right beside the range"},
		{"with a filter that shows all", nil, sheetproof.Sheet{Sort: byDate.Sort, Filter: &sheetproof.Filter{Area: area("A1:D7")}}, ""},
		{"with formats", nil, sheetproof.Sheet{Sort: byDate.Sort, Freeze: &sheetproof.Freeze{Rows: 1}}, "in a call of its own"},
	} {
		odd := edited(t, file, c.does...)
		_, err := Apply(t.Context(), odd, on(t, odd, c.s))
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	chart, err := os.ReadFile("testdata/script-made.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	body := partsOfFile(t, chart)[sheet1]
	chart = edited(t, chart, sheet1, between(body, "<conditionalFormatting", "</conditionalFormatting>"), "",
		"xl/comments/comment1.xml", `ref="A2"`, `ref="A20"`)
	if _, err := Apply(t.Context(), chart, on(t, chart, sortOf("A1:C7", sheetproof.SortKey{Col: 2, Desc: true}))); err == nil || !strings.Contains(err.Error(), "a chart shows the rows") {
		t.Errorf("a chart of the list: %v", err)
	}
}

func TestASortOfALongList(t *testing.T) {
	const n = 5000
	file := large(t, n)
	out, err := Apply(t.Context(), file, on(t, file, sortOf(fmt.Sprintf("A1:D%d", n+1), sheetproof.SortKey{Col: 4, Desc: true}, sheetproof.SortKey{Col: 3})))
	if err != nil {
		t.Fatal(err)
	}
	book, err := sheetproof.Read(t.Context(), out)
	if err != nil {
		t.Fatal(err)
	}
	type line struct{ code, town, day, pieces string }
	var want, got []line
	for i := range n {
		pieces := ""
		if i%10 != 0 {
			pieces = fmt.Sprint(i * 7919 % 1000)
		}
		want = append(want, line{fmt.Sprintf("%05d", i), []string{"Brno", "Praha", "Olomouc"}[i%3], fmt.Sprint(46000 + i*7919%n), pieces})
		s := book.Sheets[0]
		got = append(got, line{s.Shows(1, i+2), s.Shows(2, i+2), s.Shows(3, i+2), s.Shows(4, i+2)})
	}
	number := func(s string) (n int) { _, _ = fmt.Sscan(s, &n); return n }
	slices.SortStableFunc(want, func(a, b line) int {
		switch {
		case (a.pieces == "") != (b.pieces == ""):
			return len(b.pieces) - len(a.pieces)
		case a.pieces != b.pieces:
			return number(b.pieces) - number(a.pieces)
		}
		return number(a.day) - number(b.day)
	})
	if !slices.Equal(got, want) {
		t.Error("the rows are in another order, or came apart")
	}
}
