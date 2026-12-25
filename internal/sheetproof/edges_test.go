package sheetproof

import (
	"strings"
	"testing"
)

// What a line at the edge of something changes, or would change if it passed.
func TestLinesAtTheEdgeOfWhatIsRead(t *testing.T) {
	escape := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	// B2:B4 is a list with its total in B5; C5 holds the formula tried, and A1
	// of the other sheet when at says so.
	for name, c := range map[string]struct {
		formula string
		other   bool
		l       Lines
		short   string
		check   string
		refused string
	}{
		"a balance goes on":            {formula: "C4+B5", l: Lines{At: 5, Count: 1}, check: "'Data'!C6"},
		"a balance behind a column":    {formula: "B5+1", l: Lines{Columns: true, At: 3, Count: 1}, check: "'Data'!D5"},
		"the row above, fixed":         {formula: "C$1+B5", l: Lines{At: 5, Count: 1}},
		"a total on another sheet":     {formula: "SUM(Data!B2:B4)", other: true, l: Lines{At: 5, Count: 1}},
		"beside each other, both grow": {formula: `SUMIF(A2:A4,"x",B2:B4)`, l: Lines{At: 5, Count: 1}},
		"only one grows":               {formula: "SUMPRODUCT(B2:B3,B3:B4)", l: Lines{At: 5, Count: 1}, refused: "ranges side by side"},
		"only one sheet moves":         {formula: `SUMIF(Data!B2:B4,"x",B2:B4)`, other: true, l: Lines{At: 3, Count: 1}, refused: "ranges side by side"},
		"only one sheet loses":         {formula: `INDEX(B2:B4,MATCH("x",Data!B2:B4,0))`, other: true, l: Lines{Delete: true, At: 3, Count: 1}, refused: "ranges side by side"},
		"two totals":                   {formula: "SUM(Data!B2:B4)+SUM(B2:B4)", other: true, l: Lines{At: 3, Count: 1}},
		"a column by number":           {formula: "VLOOKUP(1,A2:C4,3,FALSE)", l: Lines{Columns: true, At: 2, Count: 1}, check: "'Data'!D5"},
		"a column that is looked up":   {formula: "INDEX(A2:C4,1,MATCH(2,A1:C1,0))", l: Lines{Columns: true, At: 2, Count: 1}},
		"a row by number":              {formula: "INDEX(A2:C4,2,3)", l: Lines{At: 3, Count: 1}, check: "'Data'!C6"},
	} {
		edits := []string{s1, `<f>1+6</f>`, `<f>` + escape.Replace(c.formula) + `</f>`}
		if c.other {
			edits = []string{s2, `<f>Data!B5*2</f>`, `<f>` + escape.Replace(c.formula) + `</f>`}
		}
		b, err := readBook(t.Context(), pack(t, edit(t, listBook(t), edits...)))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		moved, err := b.shift(t.Context(), map[string][]Lines{"Data": {c.l}})
		if c.refused != "" {
			if err == nil || !strings.Contains(err.Error(), c.refused) {
				t.Errorf("%s: %v, want %s", name, err, c.refused)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var short, check []string
		for _, s := range moved["Data"][0].Short {
			short = append(short, s.String())
		}
		for _, s := range moved["Data"][0].Check {
			check = append(check, s.String())
		}
		if got := strings.Join(short, "; "); got != c.short {
			t.Errorf("%s: not counted %q, want %q", name, got, c.short)
		}
		if got := strings.Join(check, "; "); c.check == "" && got != "" || !strings.HasSuffix(got, c.check) {
			t.Errorf("%s: check %q, want %q", name, got, c.check)
		}
	}
}

func TestRangesThatEndBeforeNewLines(t *testing.T) {
	// Nothing under the list adds it up, so no range takes the new rows in.
	book := edit(t, listBook(t), s1, `<f>SUM(B2:B4)</f>`, `<f>1</f>`, s2, `<f>Data!B5*2</f>`, `<f>SUM(Data!B2:B4)</f>`)
	b, err := readBook(t.Context(), pack(t, book))
	if err != nil {
		t.Fatal(err)
	}
	moved, err := b.shift(t.Context(), map[string][]Lines{"Data": {{At: 5, Count: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	var said []string
	for _, s := range moved["Data"][0].Short {
		said = append(said, s.String())
	}
	if got := strings.Join(said, "; "); !strings.Contains(got, "'Přehled'!A1") || !strings.Contains(got, `the name "Trzby"`) || !strings.Contains(got, `chart "Tržby"`) {
		t.Errorf("not counted: %s", got)
	}
}

func TestMergedAreasAndArraysAreNotCut(t *testing.T) {
	merged := edit(t, listBook(t), s1, `<pageSetup orientation="landscape"/>`, `<pageSetup orientation="landscape"/>`)
	for name, c := range map[string]struct {
		edits []string
		l     Lines
		want  string
	}{
		"the first row of a merged area": {nil, Lines{Delete: true, At: 2, Count: 1}, "would lose what it shows"},
		"another of its rows":            {nil, Lines{Delete: true, At: 3, Count: 1}, ""},
		"all of it":                      {nil, Lines{Delete: true, At: 2, Count: 2}, ""},
	} {
		b, err := readBook(t.Context(), pack(t, merged))
		if err != nil {
			t.Fatal(err)
		}
		s := b.sheets[0]
		s.rest["mergeCells"] = []*node{{space: nsMain, name: "mergeCells", kids: []*node{{space: nsMain, name: "mergeCell", attrs: []attr{{name: "ref", value: "H2:H3"}}}}}}
		s.cells[ref{8, 2}] = &cell{value: "n:1", format: b.xfs[0]}
		_, err = b.shift(t.Context(), map[string][]Lines{"Data": {c.l}})
		if c.want == "" && err != nil && strings.Contains(err.Error(), "merged") || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	// A name that does not say on which sheet it is.
	b, err := readBook(t.Context(), pack(t, edit(t, listBook(t), wb, `Data!$B$2:$B$4`, `$B$2:$B$4`)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.shift(t.Context(), map[string][]Lines{"Data": {{At: 3, Count: 1}}}); err == nil || !strings.Contains(err.Error(), "does not say on which sheet") {
		t.Errorf("%v", err)
	}
}
