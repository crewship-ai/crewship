package sheetpatch

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

const bookPart = "xl/workbook.xml"

func filterOf(a string, show ...sheetproof.Shown) sheetproof.Sheet {
	return sheetproof.Sheet{Filter: &sheetproof.Filter{Area: area(a), Show: show}}
}

// between is the piece of s from the first to and including the last.
func between(s, from, to string) string {
	i := strings.Index(s, from)
	if i < 0 {
		return ""
	}
	return s[i : i+strings.Index(s[i:], to)+len(to)]
}

// A filter is set, set to other rows and taken off. Only the sheet and the hidden
// name in the workbook part change, and taken off it leaves but an empty row that
// was not listed.
func TestAFilterInAWorkbookOfAnotherProgram(t *testing.T) {
	file, err := os.ReadFile("testdata/script-made.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	apply := func(file []byte, s sheetproof.Sheet) []byte {
		t.Helper()
		out, err := Apply(t.Context(), file, on(t, file, s))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := partsOfFile(t, file)
	one := apply(file, filterOf("A1:C8", sheetproof.Shown{Col: 1, Values: []any{"M2", "M5"}}, sheetproof.Shown{Col: 3, Values: []any{"ok"}}))
	after := partsOfFile(t, one)
	for name, body := range before {
		if changed := after[name] != body; changed != (name == sheet1 || name == bookPart) {
			t.Errorf("%s changed: %v", name, changed)
		}
	}
	want := `<autoFilter ref="A1:C8"><filterColumn colId="0"><filters><filter val="M2"/><filter val="M5"/></filters></filterColumn><filterColumn colId="2"><filters><filter val="ok"/></filters></filterColumn></autoFilter>`
	if !strings.Contains(after[sheet1], `</sheetData>`+want+`<mergeCells`) {
		t.Errorf("the filter: %s", between(after[sheet1], "</sheetData>", "<mergeCells"))
	}
	for row, hidden := range map[int]bool{1: false, 2: true, 3: false, 4: true, 5: true, 6: false, 7: true, 8: true} {
		if got := strings.Contains(between(after[sheet1], fmt.Sprintf(`<row r="%d"`, row), ">"), `hidden="1"`); got != hidden {
			t.Errorf("row %d hidden: %v", row, got)
		}
	}
	if !strings.Contains(after[bookPart], `<definedNames><definedName name="_xlnm._FilterDatabase" localSheetId="0" hidden="1">&#39;Data&#39;!$A$1:$C$8</definedName></definedNames>`) {
		t.Errorf("the name: %s", after[bookPart])
	}
	two := apply(one, filterOf("A1:C7", sheetproof.Shown{Col: 1, Values: []any{"M1"}}))
	if got := partsOfFile(t, two)[sheet1]; strings.Count(got, "<autoFilter") != 1 || strings.Contains(between(got, `<row r="2"`, ">"), "hidden") {
		t.Errorf("another filter: %s", got)
	}
	all := partsOfFile(t, apply(two, filterOf("A1:C7")))
	if strings.Contains(all[sheet1], "hidden=") || !strings.Contains(all[sheet1], `<autoFilter ref="A1:C7"/>`) {
		t.Errorf("a filter that shows all: %s", all[sheet1])
	}
	off := partsOfFile(t, apply(two, sheetproof.Sheet{Filter: &sheetproof.Filter{Off: true}}))
	if off[sheet1] != strings.Replace(before[sheet1], `</row><row r="10">`, `</row><row r="8"/><row r="10">`, 1) {
		t.Errorf("without a filter: %s", off[sheet1])
	}
	if strings.Contains(off[bookPart], "definedName") {
		t.Errorf("the name is left: %s", off[bookPart])
	}
}

// The names a workbook has stay, byte for byte; the one of the filter follows it.
func TestTheNameOfAFilterThatWasThere(t *testing.T) {
	file, err := os.ReadFile("testdata/everything.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	old := partsOfFile(t, file)[bookPart]
	had := between(old, `<definedName name="_xlnm._FilterDatabase"`, `</definedName>`)
	for name, c := range map[string]struct {
		s    sheetproof.Sheet
		want string
	}{
		"the same cells": {filterOf("A1:D8", sheetproof.Shown{Col: 1, Blanks: true}), old},
		"other cells":    {filterOf("A1:D7"), strings.Replace(old, had, `<definedName name="_xlnm._FilterDatabase" localSheetId="0" hidden="1">&#39;Data&#39;!$A$1:$D$7</definedName>`, 1)},
		"off":            {sheetproof.Sheet{Filter: &sheetproof.Filter{Off: true}}, strings.Replace(old, had, "", 1)},
	} {
		out, err := Apply(t.Context(), file, on(t, file, c.s))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got := partsOfFile(t, out)[bookPart]; got != c.want {
			t.Errorf("%s: %s", name, got)
		}
	}
}

func TestAFilterInOddPlaces(t *testing.T) {
	file, err := os.ReadFile("testdata/script-made.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	pick := filterOf("A1:C8", sheetproof.Shown{Col: 1, Values: []any{"M3"}})
	formats := pick
	formats.Formats = []sheetproof.Format{{Area: area("A1:D9"), Bold: p(true)}}
	formats.Widths = []sheetproof.Width{{First: 1, Last: 2, Chars: 20}}
	formats.Freeze = &sheetproof.Freeze{Rows: 1}
	for _, c := range []struct {
		name string
		does []string
		s    sheetproof.Sheet
		want string // "" for one that is saved
	}{
		{"formats in the same call", nil, formats, ""},
		{"no names in the workbook", []string{bookPart, `<definedNames />`, ``}, pick, ""},
		{"a protection switched off", []string{sheet1, `</sheetData>`, `</sheetData><sheetProtection objects="1"/>`}, pick, ""},
		{"a sheet with an apostrophe", []string{bookPart, `name="Data"`, `name="Q&amp;A 'x'"`}, filterOf("A1:C7"), ""},
		{"a row hidden by hand", []string{sheet1, `<row r="4"`, `<row hidden="1" r="4"`}, pick, "row 4 is hidden by hand"},
		{"unlisted rows hidden", []string{sheet1, `defaultRowHeight="15" />`, `defaultRowHeight="15" zeroHeight="1" />`}, pick, "row 8 of the filter"},
		{"a value nobody has", nil, filterOf("A1:C7", sheetproof.Shown{Col: 1, Values: []any{"M9"}}), "no cell of column A holds"},
		{"none to take off", nil, sheetproof.Sheet{Filter: &sheetproof.Filter{Off: true}}, "has no filter"},
	} {
		odd := edited(t, file, c.does...)
		_, err := Apply(t.Context(), odd, on(t, odd, c.s))
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

// large is a workbook of invoices with a list of n rows: a text with a leading
// zero, a town, a date in its format, and a number.
func large(t *testing.T, n int) []byte {
	t.Helper()
	file, err := os.ReadFile("testdata/invoices-plain.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	var rows strings.Builder
	rows.WriteString(`<sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>Kód</t></is></c><c r="B1" t="inlineStr"><is><t>Město</t></is></c><c r="C1" t="inlineStr"><is><t>Den</t></is></c><c r="D1" t="inlineStr"><is><t>Kusy</t></is></c></row>`)
	for i := range n {
		r := i + 2
		fmt.Fprintf(&rows, `<row r="%d"><c r="A%d" t="inlineStr"><is><t>%05d</t></is></c><c r="B%d" t="inlineStr"><is><t>%s</t></is></c><c r="C%d" s="1"><v>%d</v></c>`,
			r, r, i, r, []string{"Brno", "Praha", "Olomouc"}[i%3], r, 46000+i*7919%n)
		if i%10 != 0 {
			fmt.Fprintf(&rows, `<c r="D%d"><v>%d</v></c>`, r, i*7919%1000)
		}
		rows.WriteString(`</row>`)
	}
	rows.WriteString(`</sheetData>`)
	body := partsOfFile(t, file)[sheet1]
	return edited(t, file, sheet1, body[strings.Index(body, "<sheetData>"):strings.Index(body, "<pageMargins")], rows.String(),
		sheet1, `<dimension ref="A1:D7"`, fmt.Sprintf(`<dimension ref="A1:D%d"`, n+1))
}

func TestAFilterOfALongList(t *testing.T) {
	const n = 5000
	file := large(t, n)
	out, err := Apply(t.Context(), file, on(t, file, filterOf(fmt.Sprintf("A1:D%d", n+1), sheetproof.Shown{Col: 2, Values: []any{"Brno"}})))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Count(partsOfFile(t, out)[sheet1], ` hidden="1"`), n-(n+2)/3; got != want {
		t.Errorf("%d rows are hidden, not %d", got, want)
	}
}
