package sheetproof

import (
	"strings"
	"testing"
)

// What was asked for of printing has to be in the file, and nothing else about
// printing may differ: other settings, the other sheets, the other names.
func TestPrintIsWhatWasAskedFor(t *testing.T) {
	yes, a4, width := true, "A4", FitWidth
	area, rows := Area{1, 1, 3, 9}, [2]int{1, 2}
	const (
		setup = `<pageSetup orientation="landscape"/>`
		tab   = `<sheetPr>`
		names = `<definedName name="_xlnm.Print_Area" localSheetId="0">Data!$A$1:$C$5</definedName>`
	)
	titles := func(text string) string {
		return `<definedName name="_xlnm.Print_Titles" localSheetId="0">` + text + `</definedName>`
	}
	base := func() map[string]string {
		return edit(t, simpleBook(t), s1, setup, `<pageSetup orientation="portrait" scale="80" pageOrder="overThenDown"/>`, wb, names, names+titles(`Data!$A:$A,Data!$1:$1`))
	}
	const was, good = `<pageSetup orientation="portrait" scale="80" pageOrder="overThenDown"/>`, `<pageSetup paperSize="9" orientation="landscape" scale="80" pageOrder="overThenDown" fitToHeight="0"/>`
	all := []string{s1, was, good, s1, tab, tab, wb, names, strings.Replace(names, "$C$5", "$C$9", 1), wb, titles(`Data!$A:$A,Data!$1:$1`), titles(`'Data'!$A:$A,'Data'!$1:$2`)}
	fit := func(parts map[string]string) map[string]string {
		if s := parts[s1]; strings.Contains(s, `<pageSetUpPr`) {
			t.Fatal("the book fits its pages already")
		}
		at := strings.Index(parts[s1], `</sheetPr>`)
		if at < 0 {
			t.Fatal("no sheetPr")
		}
		parts[s1] = parts[s1][:at] + `<pageSetUpPr fitToPage="1"/>` + parts[s1][at:]
		return parts
	}
	asked := Print{Landscape: &yes, Paper: &a4, Fit: &width, Area: &area, Rows: &rows, Ref: "print"}
	check := func(p Print, parts map[string]string) error {
		change := Change{Sheets: []Sheet{{Name: "Data", From: "Data", Print: &p}, {Name: "Přehled", From: "Přehled"}}}
		return Compare(t.Context(), pack(t, base()), pack(t, parts), change)
	}
	if err := check(asked, fit(edit(t, base(), all...))); err != nil {
		t.Fatal(err)
	}
	for name, more := range map[string][]string{
		"the orientation":    {s1, `orientation="landscape" scale`, `orientation="portrait" scale`},
		"the paper":          {s1, `paperSize="9"`, `paperSize="8"`},
		"the pages":          {s1, `fitToHeight="0"`, `fitToHeight="1"`},
		"not fitted":         {s1, `<pageSetUpPr fitToPage="1"/>`, ``},
		"the scale":          {s1, `scale="80"`, `scale="90"`},
		"the order":          {s1, ` pageOrder="overThenDown"`, ``},
		"a margin":           {s1, `<pageMargins left="0.7"`, `<pageMargins left="0.8"`},
		"the tab's colour":   {s1, `<pageSetUpPr fitToPage="1"/>`, `<outlinePr summaryBelow="0"/><pageSetUpPr fitToPage="1"/>`},
		"another sheet":      {s2, `<pageSetup orientation="portrait"/>`, `<pageSetup orientation="landscape"/>`},
		"the area":           {wb, `$C$9`, `$C$8`},
		"the area without $": {wb, `$C$9`, `C9`},
		"more than the area": {wb, `Data!$A$1:$C$9`, `Data!$A$1:$C$9,Data!$E$1:$E$2`},
		"an area elsewhere":  {wb, `Data!$A$1:$C$9`, `Přehled!$A$1:$C$9`},
		"no area":            {wb, strings.Replace(names, "$C$5", "$C$9", 1), ``},
		"the area's sheet":   {wb, `name="_xlnm.Print_Area" localSheetId="0"`, `name="_xlnm.Print_Area" localSheetId="1"`},
		"the rows":           {wb, `$1:$2`, `$1:$3`},
		"the columns":        {wb, `'Data'!$A:$A,`, ``},
		"other columns":      {wb, `$A:$A`, `$A:$B`},
		"another name":       {wb, `<definedName name="Trzby">Data!$B$2:$B$4`, `<definedName name="Trzby">Data!$B$2:$B$5`},
		"a new name":         {wb, `<definedName name="Trzby">`, `<definedName name="Nove">Data!$B$2</definedName><definedName name="Trzby">`},
		"a cell":             {s1, `<v>120.5</v>`, `<v>121.5</v>`},
	} {
		if err := check(asked, edit(t, fit(edit(t, base(), all...)), more...)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Taking them off, and asking for one of them only.
	none, no := Area{}, [2]int{}
	off := edit(t, base(), wb, names, ``, wb, titles(`Data!$A:$A,Data!$1:$1`), titles(`Data!$A:$A`))
	if err := check(Print{Area: &none, Rows: &no}, off); err != nil {
		t.Error(err)
	}
	if err := check(Print{Area: &none}, off); err == nil {
		t.Error("the repeated rows went unasked")
	}
	if err := check(Print{Rows: &no}, base()); err == nil {
		t.Error("the repeated rows stayed")
	}
	if err := check(Print{Landscape: &yes}, fit(edit(t, base(), all...))); err == nil {
		t.Error("more changed than the orientation")
	}
	columns := Area{1, 1, 3, lastRow}
	if err := check(Print{Area: &columns}, edit(t, base(), wb, names, strings.Replace(names, `$A$1:$C$5`, `$A:$C`, 1))); err != nil {
		t.Error(err)
	}
	if err := check(Print{Area: &columns}, edit(t, base(), wb, names, strings.Replace(names, `$A$1:$C$5`, `$A:$B`, 1))); err == nil {
		t.Error("other columns were accepted")
	}
	book, err := Read(t.Context(), pack(t, fit(edit(t, base(), all...))))
	if err != nil {
		t.Fatal(err)
	}
	if got := book.Sheets[0].Printed(); got != (Printed{Landscape: true, Paper: "9", Fit: FitWidth, Area: "A1:C9", Titles: "A:A,1:2", Outside: true}) {
		t.Errorf("%+v", got)
	}
	if got := book.Sheets[1].Printed(); got != (Printed{Fit: FitOff}) {
		t.Errorf("%+v", got)
	}
}

func TestPrintNamesAreRead(t *testing.T) {
	const own = `O'Brien, a syn`
	for text, want := range map[string]string{
		`'O''Brien, a syn'!$A$1:$C$5`:                        "$A$1:$C$5",
		`'O''Brien, a syn'!$A:$B,'O''Brien, a syn'!$1:$2`:    "$A:$B $1:$2",
		`'o''brien, a syn'!$A$1,'O''Brien, a syn'!$C$2:$D$3`: "$A$1 $C$2:$D$3",
		`Data!$A$1`: "refused", `$A$1`: "refused", `#REF!`: "refused", ``: "refused", `OFFSET('O''Brien, a syn'!$A$1,1,1)`: "refused",
		`'O''Brien, a syn'!$A$1:'O''Brien, a syn'!$B$2`: "refused", `Rate`: "refused",
	} {
		list, err := printSpans(text, own)
		var got []string
		for _, x := range list {
			got = append(got, x.String())
		}
		if said := strings.Join(got, " "); err == nil && said != want || err != nil && want != "refused" {
			t.Errorf("%s: %q %v, want %s", text, said, err, want)
		}
	}
}
