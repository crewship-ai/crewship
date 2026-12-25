package sheetproof

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// resultsBook is a workbook of sheets named S1, S2 … with names; a cell is
// "A1 value" or "A1 =formula value".
func resultsBook(t *testing.T, names string, sheets ...[]string) []byte {
	t.Helper()
	parts := map[string]string{}
	list, rels, types := "", "", ""
	for i, cells := range sheets {
		n := i + 1
		list += fmt.Sprintf(`<sheet name="S%d" sheetId="%d" r:id="rId%d"/>`, n, n, n)
		rels += fmt.Sprintf(`<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet%d.xml"/>`, n, n)
		types += fmt.Sprintf(`<Override PartName="/xl/worksheets/sheet%d.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>`, n)
		body, row := "", 0
		for _, c := range cells {
			at, value, _ := strings.Cut(c, " ")
			formula := ""
			if strings.HasPrefix(value, "=") {
				k := strings.LastIndex(value, " ")
				formula, value = "<f>"+strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(value[1:k])+"</f>", value[k+1:]
			}
			r, _ := parseRef(at)
			if r.row != row {
				if row > 0 {
					body += "</row>"
				}
				row = r.row
				body += fmt.Sprintf(`<row r="%d">`, row)
			}
			kind := ""
			if strings.HasPrefix(value, "#") {
				kind = ` t="e"`
			}
			if value != "" {
				value = "<v>" + value + "</v>"
			}
			body += `<c r="` + at + `"` + kind + `>` + formula + value + `</c>`
		}
		if row > 0 {
			body += "</row>"
		}
		parts[fmt.Sprintf("xl/worksheets/sheet%d.xml", n)] = `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>` + body + `</sheetData></worksheet>`
	}
	if names != "" {
		names = "<definedNames>" + names + "</definedNames>"
	}
	parts["xl/workbook.xml"] = `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets>` + list + `</sheets>` + names + `</workbook>`
	parts["xl/_rels/workbook.xml.rels"] = `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` + rels + `<Relationship Id="rId99" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/></Relationships>`
	parts["xl/styles.xml"] = `<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><fonts count="1"><font/></fonts><fills count="1"><fill/></fills><borders count="1"><border/></borders><cellStyleXfs count="1"><xf/></cellStyleXfs><cellXfs count="1"><xf/></cellXfs></styleSheet>`
	parts["_rels/.rels"] = `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/></Relationships>`
	parts["[Content_Types].xml"] = `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>` + types + `<Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/></Types>`
	return pack(t, parts)
}

// One row comes in as row 5 of S1, under everything: no result may change.
func TestDrift(t *testing.T) {
	const rate = `<definedName name="Rate" localSheetId="1">RAND()</definedName><definedName name="Rate">S1!$A$1</definedName>`
	for name, c := range map[string]struct {
		names         string
		before, after []string // of S1
		other         []string // S2, the same before and after
		found         string
		excused       bool // Placed
		unchecked     int
	}{
		"the same":                          {before: []string{"A1 1", "B1 =A1*2 2"}, after: []string{"A1 1", "B1 =A1*2 2"}},
		"one written another way":           {before: []string{"B1 =1/4 0.25"}, after: []string{"B1 =1/4 2.5E-1"}},
		"a random formula that breaks":      {before: []string{"B1 =IF(RAND()>=0,1,0) 1"}, after: []string{"B1 =IF(RAND()>=0,1,0) #REF!"}, found: "B1 from 1 to #REF!", unchecked: 1},
		"a random formula left empty":       {before: []string{"B1 =RAND() 0.5"}, after: []string{"B1 =RAND() "}, found: "B1 from 0.5 to nothing", unchecked: 1},
		"another random number":             {before: []string{"B1 =RAND() 0.5"}, after: []string{"B1 =RAND() 0.6"}, unchecked: 1},
		"what reads a random number":        {before: []string{"A1 =RAND() 0.5", "B1 =SUM(A1:A3)+1 1.5"}, after: []string{"A1 =RAND() 0.6", "B1 =SUM(A1:A3)+1 1.6"}, unchecked: 2},
		"one in a thousand million":         {before: []string{"B1 =A1 1000000000"}, after: []string{"B1 =A1 1000000001"}, found: "B1 from 1000000000 to 1000000001"},
		"next to nothing":                   {before: []string{"B1 =A1 0"}, after: []string{"B1 =A1 1E-13"}, found: "B1 from 0 to 1E-13"},
		"an offset, random elsewhere":       {before: []string{"B1 =OFFSET(A1,1,0) 4", "C1 =B1*2 8"}, after: []string{"B1 =OFFSET(A1,1,0) 2", "C1 =B1*2 4"}, other: []string{"A1 =RAND() 0.5"}, found: "B1 from 4 to 2; C1 from 8 to 4", unchecked: 0},
		"an offset, ROW elsewhere":          {before: []string{"B1 =OFFSET(A1,1,0) 4"}, after: []string{"B1 =OFFSET(A1,1,0) 2"}, other: []string{"A1 =ROW() 1"}, found: "B1 from 4 to 2"},
		"ROW itself and its reader":         {before: []string{"A6 =ROW() 6", "B6 =A6*2 12"}, after: []string{"A7 =ROW() 7", "B7 =A7*2 14"}, found: "A7 from 6 to 7; B7 from 12 to 14", excused: true},
		"a name of another sheet":           {names: rate, before: []string{"A1 1", "B1 =Rate 1"}, after: []string{"A1 1", "B1 =Rate 2"}, found: "B1 from 1 to 2"},
		"a name of the sheet":               {names: strings.Replace(rate, `localSheetId="1"`, `localSheetId="0"`, 1), before: []string{"A1 1", "B1 =Rate 1"}, after: []string{"A1 1", "B1 =Rate 2"}, unchecked: 1},
		"a sheet's name from another one":   {names: rate, before: []string{"B1 =S2!Rate 1"}, after: []string{"B1 =S2!Rate 2"}, found: "B1 from 1 to 2"},
		"a value of LET called like a name": {names: strings.Replace(rate, `localSheetId="1"`, `localSheetId="0"`, 1), before: []string{"B1 =_xlfn.LET(Rate,A1,Rate*2) 1"}, after: []string{"B1 =_xlfn.LET(Rate,A1,Rate*2) 2"}, found: "B1 from 1 to 2"},
		"a LAMBDA called like a function":   {before: []string{"B1 =_xlfn.LET(NOW,_xlfn.LAMBDA(1),NOW()) 1"}, after: []string{"B1 =_xlfn.LET(NOW,_xlfn.LAMBDA(1),NOW()) 2"}, found: "B1 from 1 to 2"},
		"a name called like a function":     {names: `<definedName name="NOW">_xlfn.LAMBDA(S1!$A$1)</definedName>`, before: []string{"B1 =NOW() 1"}, after: []string{"B1 =NOW() 2"}, found: "B1 from 1 to 2"},
		"cells that two ranges share":       {before: []string{"A1 =RAND() 0.5", "B1 =SUM(A1:A2 A2:B2) 1"}, after: []string{"A1 =RAND() 0.6", "B1 =SUM(A1:A2 A2:B2) 2"}, found: "B1 from 1 to 2", unchecked: 1},
		"a value that is no formula":        {before: []string{"A1 1"}, after: []string{"A1 2"}, found: "A1 from 1 to 2"},
	} {
		if c.other == nil {
			c.other = []string{"A1 1"}
		}
		all, unchecked, err := Drift(t.Context(), resultsBook(t, c.names, c.before, c.other), resultsBook(t, c.names, c.after, c.other), map[string][]Moved{"S1": {{Lines: Lines{At: 5, Count: 1}}}})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var found []string
		for _, d := range all {
			if d.Placed != c.excused {
				t.Errorf("%s: %s may change: %v", name, d, d.Placed)
			}
			found = append(found, strings.TrimPrefix(d.String(), "'S1'!"))
		}
		if c.other[0] == "A1 =RAND() 0.5" {
			unchecked--
		}
		if got := strings.Join(found, "; "); got != c.found || unchecked != c.unchecked {
			t.Errorf("%s: %q and %d unchecked, want %q and %d", name, got, unchecked, c.found, c.unchecked)
		}
	}
}

// The list a person hears about: from the workbook as it was to the one saved,
// by the names and places of the saved one.
func TestResults(t *testing.T) {
	before := resultsBook(t, "", []string{"A1 1", "A2 2", "B3 =SUM(A1:A2) 3", "B4 =A1+4 5", "B5 =NOW() 1", "B6 =0.1+0.2 0.30000000000000004", "B7 =A1 1"}, []string{"A1 =S1!B3 3"}, []string{"A1 =S1!B3 3"})
	after := resultsBook(t, "", []string{"A1 1", "A2 2", "A3 9", "B4 =SUM(A1:A3) 12", "B5 =A1+4 5", "B6 =NOW() 2", "B7 =0.1+0.2 0.3", "B8 =A1+1 2"}, []string{"A1 =S1!B4 12"})
	got, err := Results(t.Context(), before, after, map[string][]Moved{"S1": {{Lines: Lines{At: 3, Count: 1}}}}, map[string]string{"S1": "S1", "S2": "S2"}, func(p Place) bool { return p.Row == 8 })
	if err != nil {
		t.Fatal(err)
	}
	var said []string
	for _, d := range got {
		said = append(said, d.String())
	}
	if !slices.Equal(said, []string{"'S1'!B4 from 3 to 12", "'S2'!A1 from 3 to 12"}) {
		t.Errorf("%q", said)
	}
	swapped, err := Results(t.Context(), before, resultsBook(t, "", []string{"A1 =S2!B4 12"}, []string{"A1 1", "A2 2", "A3 9", "B4 =SUM(A1:A3) 12"}), map[string][]Moved{"S1": {{Lines: Lines{At: 3, Count: 1}}}}, map[string]string{"S1": "S2", "S2": "S1"}, func(p Place) bool { return p.Row > 4 })
	if err != nil || len(swapped) != 2 || swapped[0].String() != "'S2'!B4 from 3 to 12" || swapped[1].String() != "'S1'!A1 from 3 to 12" {
		t.Errorf("renamed: %v %v", swapped, err)
	}
}

func TestReads(t *testing.T) {
	for formula, want := range map[string][2]bool{
		"SUM(B2:B6)": {true, true}, "SUM(B2:B5)": {false, true}, "B6*2": {true, true}, "SUM(B:B)": {true, true}, "SUM(5:5)": {false, true}, `"B6"&A1`: {false, true},
		"SUM(Other!B6)": {false, true}, "SUM(Rate)": {false, false}, "SUM(T1[n])": {false, false}, "OFFSET(B1,5,0)": {false, false}, "IF(TRUE,B2,1.5)": {false, true}, "SUM($B$2:$B$6)": {true, true}, "'Data'!B6": {true, true},
	} {
		if reads, ok := Reads(formula, "Data", "Data", Lines{At: 6, Count: 1}); reads != want[0] && ok || ok != want[1] {
			t.Errorf("%s: %v %v, want %v", formula, reads, ok, want)
		}
	}
}
