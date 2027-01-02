package sheetproof

import (
	"fmt"
	"math/rand/v2"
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
		cells = slices.Clone(cells)
		slices.SortStableFunc(cells, func(x, y string) int {
			p, _ := parseRef(strings.Fields(x)[0])
			q, _ := parseRef(strings.Fields(y)[0])
			return p.row - q.row
		})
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
			} else if strings.HasSuffix(value, "xyz") || strings.HasSuffix(value, "xy") {
				kind = ` t="str"`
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
		right         []string // S1 of what is expected
		found         string
	}{
		"the same":                          {before: []string{"A1 1", "B1 =A1*2 2"}, after: []string{"A1 1", "B1 =A1*2 2"}},
		"one written another way":           {before: []string{"B1 =1/4 0.25"}, after: []string{"B1 =1/4 2.5E-1"}},
		"a random formula that breaks":      {before: []string{"B1 =IF(RAND()>=0,1,0) 1"}, after: []string{"B1 =IF(RAND()>=0,1,0) #REF!"}, found: "B1 from 1 to #REF!"},
		"a random formula left empty":       {before: []string{"B1 =RAND() 0.5"}, after: []string{"B1 =RAND() "}, found: "B1 from 0.5 to nothing"},
		"another random number":             {before: []string{"B1 =RAND() 0.5"}, after: []string{"B1 =RAND() 0.6"}},
		"what reads a random number":        {before: []string{"A1 =RAND() 0.5", "B1 =SUM(A1:A3)+1 1.5"}, after: []string{"A1 =RAND() 0.6", "B1 =SUM(A1:A3)+1 1.6"}},
		"one in a thousand million":         {before: []string{"B1 =A1 1000000000"}, after: []string{"B1 =A1 1000000001"}, found: "B1 from 1000000000 to 1000000001"},
		"next to nothing":                   {before: []string{"B1 =A1 0"}, after: []string{"B1 =A1 1E-13"}, found: "B1 from 0 to 1E-13"},
		"an offset, random elsewhere":       {before: []string{"B1 =OFFSET(A1,1,0) 4", "C1 =B1*2 8"}, after: []string{"B1 =OFFSET(A1,1,0) 2", "C1 =B1*2 4"}, other: []string{"A1 =RAND() 0.5"}, found: "B1 from 4 to 2; C1 from 8 to 4"},
		"an offset, ROW elsewhere":          {before: []string{"B1 =OFFSET(A1,1,0) 4"}, after: []string{"B1 =OFFSET(A1,1,0) 2"}, other: []string{"A1 =ROW() 1"}, found: "B1 from 4 to 2"},
		"ROW itself and its reader":         {before: []string{"A6 =ROW() 6", "B6 =A6*2 12"}, after: []string{"A7 =ROW() 7", "B7 =A7*2 14"}, right: []string{"A6 =(7) 7", "B6 =A6*2 14"}},
		"ROW without what is expected":      {before: []string{"A6 =ROW() 6"}, after: []string{"A7 =ROW() 7"}, found: "A7 from 6 to 7"},
		"ROW in a place that did not move":  {before: []string{"C1 =42+0*ROW() 42"}, after: []string{"C1 =42+0*ROW() 43"}, right: []string{"C1 =42+0*(1) 42"}, found: "C1 from 42 to 43"},
		"ROW that did not change":           {before: []string{"A6 =ROW() 6"}, after: []string{"A7 =ROW() 6"}, right: []string{"A6 =7 7"}, found: "A7 stays 6 instead of 7"},
		"what reads it did not change":      {before: []string{"A6 =ROW() 6", "B6 =A6*2 12"}, after: []string{"A7 =ROW() 7", "B7 =A7*2 12"}, right: []string{"A6 =7 7", "B6 =A6*2 14"}, found: "B7 stays 12 instead of 14"},
		"ROW and another mistake":           {before: []string{"A6 =ROW()+B1 6"}, after: []string{"A7 =ROW()+B1 9"}, right: []string{"A6 =(7)+B1 7"}, found: "A7 from 6 to 9 instead of 7"},
		"the last digit of a number":        {before: []string{"B1 =A1 1"}, after: []string{"B1 =A1 1.0000000000000002"}, found: "B1 from 1 to 1.0000000000000002"},
		"a name of another sheet":           {names: rate, before: []string{"A1 1", "B1 =Rate 1"}, after: []string{"A1 1", "B1 =Rate 2"}, found: "B1 from 1 to 2"},
		"a name of the sheet":               {names: strings.Replace(rate, `localSheetId="1"`, `localSheetId="0"`, 1), before: []string{"A1 1", "B1 =Rate 1"}, after: []string{"A1 1", "B1 =Rate 2"}},
		"a sheet's name from another one":   {names: rate, before: []string{"B1 =S2!Rate 1"}, after: []string{"B1 =S2!Rate 2"}, found: "B1 from 1 to 2"},
		"a value of LET called like a name": {names: strings.Replace(rate, `localSheetId="1"`, `localSheetId="0"`, 1), before: []string{"B1 =_xlfn.LET(Rate,A1,Rate*2) 1"}, after: []string{"B1 =_xlfn.LET(Rate,A1,Rate*2) 2"}, found: "B1 from 1 to 2"},
		"a LAMBDA called like a function":   {before: []string{"B1 =_xlfn.LET(NOW,_xlfn.LAMBDA(1),NOW()) 1"}, after: []string{"B1 =_xlfn.LET(NOW,_xlfn.LAMBDA(1),NOW()) 2"}, found: "B1 from 1 to 2"},
		"another sheet's name like NOW":     {names: `<definedName name="NOW" localSheetId="1">S1!$A$1</definedName>`, before: []string{"B1 =NOW() 1"}, after: []string{"B1 =NOW() 2"}},
		"a name called like a function":     {names: `<definedName name="NOW">_xlfn.LAMBDA(S1!$A$1)</definedName>`, before: []string{"B1 =NOW() 1"}, after: []string{"B1 =NOW() 2"}, found: "B1 from 1 to 2"},
		"cells that two ranges share":       {before: []string{"A1 =RAND() 0.5", "B1 =SUM(A1:A2 A2:B2) 1"}, after: []string{"A1 =RAND() 0.6", "B1 =SUM(A1:A2 A2:B2) 2"}, found: "B1 from 1 to 2"},
		"a value that is no formula":        {before: []string{"A1 1"}, after: []string{"A1 2"}, found: "A1 from 1 to 2"},
	} {
		if c.other == nil {
			c.other = []string{"A1 1"}
		}
		var right []byte
		if c.right != nil {
			right = resultsBook(t, c.names, c.right, c.other)
		}
		all, err := Drift(t.Context(), resultsBook(t, c.names, c.before, c.other), resultsBook(t, c.names, c.after, c.other), right, map[string][]Moved{"S1": {{Lines: Lines{At: 5, Count: 1}}}})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got := drifted(all); got != c.found {
			t.Errorf("%s: %q, want %q", name, got, c.found)
		}
	}
}

func drifted(all []Drifted) string {
	var found []string
	for _, d := range all {
		found = append(found, strings.TrimPrefix(d.String(), "'S1'!"))
	}
	return strings.Join(found, "; ")
}

// Row 2 of S1 goes. Every formula must give what it gives with the row emptied.
func TestDriftOfDeletions(t *testing.T) {
	const twins = `<definedName name="Rate" localSheetId="0">S1!$A$2</definedName><definedName name="Rate" localSheetId="1">S2!$A$1</definedName>`
	list := func(more ...string) []string { return append([]string{"A1 1", "A2 2", "A3 4", "A4 8"}, more...) }
	emptied := func(more ...string) []string { return append([]string{"A1 1", "A3 4", "A4 8"}, more...) }
	gone := func(more ...string) []string { return append([]string{"A1 1", "A2 4", "A3 8"}, more...) }
	for name, c := range map[string]struct {
		names                           string
		before, after, right            []string // S1
		other, otherAfter, otherEmptied []string // S2
		found                           string
	}{
		"a total of it":                        {before: list("C1 =SUM(A1:A4) 15", "D1 =C1*2 30"), after: gone("C1 =SUM(A1:A3) 13", "D1 =C1*2 26"), right: emptied("C1 =SUM(A1:A4) 13", "D1 =C1*2 26")},
		"a total that stays":                   {before: list("C1 =SUM(A1:A4) 15"), after: gone("C1 =SUM(A1:A3) 15"), right: emptied("C1 =SUM(A1:A4) 13"), found: "C1 stays 15 instead of 13"},
		"a total on another sheet":             {before: list(), after: gone(), right: emptied(), other: []string{"A1 =SUM(S1!A1:A4) 15"}, otherAfter: []string{"A1 =SUM(S1!A1:A3) 13"}, otherEmptied: []string{"A1 =SUM(S1!A1:A4) 13"}},
		"no part in it":                        {before: list(), after: gone(), right: emptied(), other: []string{"A1 =1+1 2"}, otherAfter: []string{"A1 =1+1 3"}, found: "'S2'!A1 from 2 to 3"},
		"the same with an empty row":           {before: []string{"A1 1"}, after: []string{"A1 1"}, other: []string{"A1 =1+1 2"}, otherAfter: []string{"A1 =1+1 3"}, found: "'S2'!A1 from 2 to 3"},
		"an empty row under a total":           {before: []string{"A1 1", "A3 =SUM(A1:A2) 1"}, after: []string{"A1 1", "A2 =SUM(A1:A1) 2"}, found: "A2 from 1 to 2"},
		"another column of the list":           {before: list("C1 =A1*5 5"), after: gone("C1 =A1*5 6"), right: emptied("C1 =A1*5 5"), found: "C1 from 5 to 6"},
		"an offset to another cell":            {before: list("C1 =OFFSET(A1,1,0) 2", "D1 =C1*2 4"), after: gone("C1 =OFFSET(A1,1,0) 4", "D1 =C1*2 8"), right: emptied("C1 =OFFSET(A1,1,0) 0", "D1 =C1*2 0"), found: "C1 from 2 to 4; D1 from 4 to 8"},
		"an offset that adds up":               {before: list("C1 =SUM(OFFSET(A1,0,0,4)) 15"), after: gone("C1 =SUM(OFFSET(A1,0,0,4)) 13"), right: emptied("C1 =SUM(OFFSET(A1,0,0,4)) 13")},
		"another item by its number":           {before: list("C1 =INDEX(A1:A4,2) 2", "D1 =C1+1 3"), after: gone("C1 =INDEX(A1:A3,2) 4", "D1 =C1+1 5"), right: emptied("C1 =INDEX(A1:A4,2) 0", "D1 =C1+1 1"), found: "C1 from 2 to 4; D1 from 3 to 5"},
		"the first item, which stayed":         {before: list("C1 =INDEX(A1:A4,1) 1"), after: gone("C1 =INDEX(A1:A3,1) 4"), right: emptied("C1 =INDEX(A1:A4,1) 1"), found: "C1 from 1 to 4"},
		"looked up by what it is":              {before: list("C1 =VLOOKUP(8,A1:A4,1,FALSE) 8"), after: gone("C1 =VLOOKUP(8,A1:A3,1,FALSE) 8"), right: emptied("C1 =VLOOKUP(8,A1:A4,1,FALSE) 8")},
		"pairs that shift":                     {before: list("B3 10", "C1 =SUMPRODUCT(A1:A2,B2:B3) 20", "D1 =C1*2 40"), after: gone("B2 10", "C1 =SUMPRODUCT(A1:A1,B2:B2) 10", "D1 =C1*2 20"), right: emptied("B3 10", "C1 =SUMPRODUCT(A1:A2,B2:B3) 0", "D1 =C1*2 0"), found: "C1 from 20 to 10; D1 from 40 to 20"},
		"a count of empty cells too":           {before: list("C1 =COUNTIFS(A1:A4,\"<>8\",A1:A4,\"<>1\") 2", "D1 =C1*2 4"), after: gone("C1 =COUNTIFS(A1:A3,\"<>8\",A1:A3,\"<>1\") 1", "D1 =C1*2 2"), right: emptied("C1 =COUNTIFS(A1:A4,\"<>8\",A1:A4,\"<>1\") 2", "D1 =C1*2 4"), found: "C1 from 2 to 1; D1 from 4 to 2"},
		"random elsewhere excuses none":        {before: list("C1 =OFFSET(A1,1,0) 2", "D1 =RAND() 0.5"), after: gone("C1 =OFFSET(A1,1,0) 4", "D1 =RAND() 0.6"), right: emptied("C1 =OFFSET(A1,1,0) 0", "D1 =RAND() 0.5"), found: "C1 from 2 to 4"},
		"an error in what reads it":            {before: list("C1 =A1/A2 0.5"), after: gone("C1 =A1/#REF! #REF!"), right: emptied("C1 =A1/A2 #DIV/0!"), found: "C1 from 0.5 to #REF!"},
		"another sheet's name called the same": {names: twins, before: list(), after: gone(), right: emptied(), other: []string{"A1 5", "C1 =Rate*2 10", "D1 =C1+1 11"}, otherAfter: []string{"A1 5", "C1 =Rate*2 12", "D1 =C1+1 13"}, found: "'S2'!C1 from 10 to 12; 'S2'!D1 from 11 to 13"},
	} {
		if c.other == nil {
			c.other, c.otherAfter = []string{"A1 1"}, []string{"A1 1"}
		}
		if c.otherEmptied == nil {
			c.otherEmptied = c.other
		}
		var right []byte
		if c.right != nil {
			right = resultsBook(t, c.names, c.right, c.otherEmptied)
		}
		all, err := Drift(t.Context(), resultsBook(t, c.names, c.before, c.other), resultsBook(t, c.names, c.after, c.otherAfter), right, map[string][]Moved{"S1": {{Lines: Lines{Delete: true, At: 2, Count: 1}}}})
		if got := drifted(all); err != nil || got != c.found {
			t.Errorf("%s: %q %v, want %q", name, got, err, c.found)
		}
	}
}

// What goes is emptied as far as the sheet is used, where it holds something.
func TestPlacesEmptied(t *testing.T) {
	book := resultsBook(t, "", []string{"A1 1", "C2 =1+1 2", "B6 3", "B9 4"}, []string{"A1 1"})
	for want, moved := range map[string][]Moved{
		"[A2:C2]":       {{Lines: Lines{Delete: true, At: 2, Count: 1}}},
		"[A2:C3 A6:C6]": {{Lines: Lines{Delete: true, At: 6, Count: 1}}, {Lines: Lines{Delete: true, At: 2, Count: 2}}},
		"[A8:C9]":       {{Lines: Lines{Delete: true, At: 8, Count: 5}}},
		"[]":            {{Lines: Lines{Delete: true, At: 3, Count: 2}}},
		"[B1:B9]":       {{Lines: Lines{Columns: true, Delete: true, At: 2, Count: 1}}},
		"[A6:C6 C1:C9]": {{Lines: Lines{At: 1, Count: 3}}, {Lines: Lines{Delete: true, At: 9, Count: 1}}, {Lines: Lines{Columns: true, Delete: true, At: 3, Count: 1}}},
	} {
		got, err := Places(t.Context(), book, map[string][]Moved{"S1": moved})
		if s := fmt.Sprint(got.Empty["S1"]); err != nil || s != want || len(got.Empty["S2"]) > 0 {
			t.Errorf("%s: %s %v", want, s, err)
		}
	}
}

func TestPlaces(t *testing.T) {
	const at = "D9"
	in := Lines{At: 5, Count: 2}
	places := func(names, formula string, moved ...Moved) string {
		t.Helper()
		out, err := Places(t.Context(), resultsBook(t, names, []string{at + " =" + formula + " 1"}, []string{"A1 1"}), map[string][]Moved{"S1": moved})
		got, unsure := out.Cells, out.Unsure
		switch {
		case err != nil:
			t.Fatalf("%s: %v", formula, err)
		case len(unsure) == 1 && len(got["S1"]) == 0:
			return "unsure"
		case len(unsure) == 0 && len(got["S1"]) == 1:
			f, _ := got["S1"][0].Value.(Formula)
			return string(f)
		case len(unsure)+len(got) > 0:
			t.Fatalf("%s: %v %v", formula, got, unsure)
		}
		return ""
	}
	for formula, want := range map[string]string{
		"ROW()-1": "11-1", "row( )": "11", "COLUMN()": "4", "ROW(A4)": "4", "ROW(A5)": "7", "ROW($A$5)*2": "7*2", "COLUMN(S1!B2)": "2", "ROW('S1'!A5)": "7", "ROW(S2!A5)": "5",
		"ROWS(A1:A9)": "11", "ROWS(A1:A4)": "4", "ROWS(S2!A1:A9)": "9", "COLUMNS(A1:C9)": "3", "ROWS(A:A)": "1048576",
		"COUNTBLANK(A1:B9)": "(COUNTBLANK(A1:B9)+(4))", `"ROW()"&ROW()`: `"ROW()"&11`, "INDEX(A1:A9,ROW()-1)": "INDEX(A1:A9,11-1)", "'ROW(1)'!A1+ROW()": "'ROW(1)'!A1+11",
		"SUM(ROW(A1:A3))": "SUM(ROW(A1:A3))", "SUM(ROW(A5:A6))": "SUM(ROW(A7:A8))", "SUM(COLUMN(B5:C6))": "SUM(COLUMN(B1:C1))",
		"42+1": "", "MYROW()": "", `CELL("filename",A5)`: "", `"CELL(""row"")"`: "", "_xlfn.LET(x,1,x)": "", "SUM(T[n])": "", "OFFSET(A1,1,0)": "",
		"SUM(ROW(A4:A5))": "unsure", "ROW(Name)": "unsure", "ROW(INDEX(A1:A3,2))": "unsure", "S2!ROW()": "unsure", "ROWS(T[n])": "unsure", "ROW()+ROW(A4:A5)": "unsure", "_xlfn.LET(ROW,1,ROW)+ROW()": "unsure", `ROW("A1")`: "unsure", "ROWS()": "unsure",
		`CELL("row",A5)`: "unsure", `CELL( "Address" ,A5)`: "unsure", "CELL(A1,A5)": "unsure", `CELL("ro"&"w",A5)`: "unsure",
	} {
		if got := places("", formula, Moved{Lines: in}); got != want {
			t.Errorf("%s gives %q, want %q", formula, got, want)
		}
	}
	// The lines alone make no range longer that ends above them.
	if got := places("", "ROWS(A1:A4)+ROW(A1)", Moved{Lines: Lines{At: 5, Count: 1}, Last: 4}); got != "4+1" {
		t.Errorf("a range above the lines: %q", got)
	}
	if got := places("", "ROW(A1)", Moved{Lines: Lines{Delete: true, At: 1, Count: 1}}); got != "unsure" {
		t.Errorf("a cell that is gone: %q", got)
	}
	const names = `<definedName name="Number">ROW()-1</definedName><definedName name="Twice">Number*2</definedName><definedName name="Rate">S1!$A$1</definedName>`
	for formula, want := range map[string]string{"Number": "unsure", "twice+1": "unsure", "Rate*2": "", "Rate+ROW()": "Rate+11", `"Number"`: ""} {
		if got := places(names, formula, Moved{Lines: in}); got != want {
			t.Errorf("with names, %s gives %q, want %q", formula, got, want)
		}
	}
	if got := places(`<definedName name="Row">S1!$A$1</definedName>`, "ROW()", Moved{Lines: in}); got != "unsure" {
		t.Errorf("a name called ROW: %q", got)
	}
}

// The list a person hears about: from the workbook as it was to the one saved,
// by the names and places of the saved one.
func TestResults(t *testing.T) {
	long := strings.Repeat("0123456789", 8)
	before := resultsBook(t, "", []string{"A1 1", "A2 2", "B3 =SUM(A1:A2) 3", "B4 =A1+4 5", "B5 =NOW() 1", "B6 =0.1+0.2 0.30000000000000004", "B7 =A1 1", "C1 =IF(FALSE,B5,42) 42", "D1 =A1&B3 " + long + "xyz"}, []string{"A1 =S1!B3 3"}, []string{"A1 =S1!B3 3"})
	after := resultsBook(t, "", []string{"A1 1", "A2 2", "A3 9", "B4 =SUM(A1:A3) 12", "B5 =A1+4 5", "B6 =NOW() 2", "B7 =0.1+0.2 0.3", "B8 =A1+1 2", "C1 =IF(FALSE,B6,42) 43", "D1 =A1&B4 " + long + "xy"}, []string{"A1 =S1!B4 12"})
	got, err := Results(t.Context(), before, after, map[string][]Moved{"S1": {{Lines: Lines{At: 3, Count: 1}}}}, map[string]string{"S1": "S1", "S2": "S2"}, func(p Place) bool { return p.Row == 8 })
	if err != nil {
		t.Fatal(err)
	}
	var said []string
	for _, d := range got {
		text := d.String()
		if d.Timed {
			text += " perhaps"
		}
		said = append(said, text)
	}
	if !slices.Equal(said, []string{"'S1'!C1 from 42 to 43 perhaps", `'S1'!D1 from "...234567890123456789xyz" to "...234567890123456789xy"`, "'S1'!B4 from 3 to 12", "'S1'!B6 from 1 to 2 perhaps", "'S1'!B7 from 0.30000000000000004 to 0.3", "'S2'!A1 from 3 to 12"}) {
		t.Errorf("%q", said)
	}
	swapped, err := Results(t.Context(), before, resultsBook(t, "", []string{"A1 =S2!B4 12"}, []string{"A1 1", "A2 2", "A3 9", "B4 =SUM(A1:A3) 12"}), map[string][]Moved{"S1": {{Lines: Lines{At: 3, Count: 1}}}}, map[string]string{"S1": "S2", "S2": "S1"}, func(p Place) bool { return p.Row > 4 || p.Col > 2 })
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

// A count of one range is right without the emptied cells, whatever they are to it.
func TestPlacesCounts(t *testing.T) {
	const names = `<definedName name="Number">ROW()-1</definedName><definedName name="Rate">S1!$A$1</definedName>`
	rows := func(at, count int) Moved { return Moved{Lines: Lines{Delete: true, At: at, Count: count}} }
	for _, c := range []struct {
		formula, want string
		moved         []Moved
	}{
		{`COUNTIF(A2:A9,"<>x")`, `(COUNTIF(A2:A9,"<>x")-COUNTIF(A4:A5,"<>x"))`, []Moved{rows(4, 2)}},
		{`COUNTIF( $A$2:$B$9 , C1 )*2`, `(COUNTIF( $A$2:$B$9 , C1 )-COUNTIF(A4:B4, C1 ))*2`, []Moved{rows(4, 1)}},
		{`COUNTIF('S1'!A2:A9,"a),(")+COUNTIFS(A2:A9,"")`, `(COUNTIF('S1'!A2:A9,"a),(")-COUNTIF('S1'!A2:A3,"a),(")-COUNTIF('S1'!A8:A9,"a),("))+(COUNTIFS(A2:A9,"")-COUNTIFS(A2:A3,"")-COUNTIFS(A8:A9,""))`, []Moved{rows(8, 3), rows(1, 3)}},
		{`COUNTIF(A2:C9,Rate)`, `(COUNTIF(A2:C9,Rate)-COUNTIF(B2:B9,Rate))`, []Moved{{Lines: Lines{Columns: true, Delete: true, At: 2, Count: 1}}}},
		{`COUNTIF(A2:A9,"<>x")+ROW()`, `(COUNTIF(A2:A9,"<>x")-COUNTIF(A4,"<>x"))+19`, []Moved{rows(4, 1)}},
		{`COUNTIF(A2:A3,"<>x")`, "", []Moved{rows(4, 1)}},
		{`COUNTIF(S2!A2:A9,"<>x")`, "", []Moved{rows(4, 1)}},
		{`COUNTIF(A:A,"<>x")`, "", []Moved{rows(4, 1)}},
		{`COUNTIF(T[n],"<>x")`, "", []Moved{rows(4, 1)}},
		{`COUNTIF(A2:A9,Number)`, "unsure", []Moved{rows(4, 1)}},
		{`COUNTIF(A2:A9,LEFT(C1,1))`, "", []Moved{rows(4, 1)}},
		{`COUNTIF(A2:A9,{"a","b"})`, "", []Moved{rows(4, 1)}},
		{`COUNTIFS(A2:A9,"x",B2:B9,"y")`, "", []Moved{rows(4, 1)}},
		{`SUMPRODUCT(A2:A9,B2:B9)`, "", []Moved{rows(4, 1)}},
		{`_xlfn.LET(x,1,COUNTIF(A2:A9,x))`, "", []Moved{rows(4, 1)}},
		{`"COUNTIF(A2:A9,1)"`, "", []Moved{rows(4, 1)}},
		{`COUNTIF(A2:B9,"<>x")`, "", []Moved{rows(4, 1), {Lines: Lines{Columns: true, Delete: true, At: 2, Count: 1}}}},
	} {
		out, err := Places(t.Context(), resultsBook(t, names, []string{"D20 =" + c.formula + " 1"}, []string{"A1 1"}), map[string][]Moved{"S1": c.moved})
		got := ""
		if len(out.Cells["S1"]) == 1 {
			f, _ := out.Cells["S1"][0].Value.(Formula)
			got = string(f)
		} else if len(out.Unsure) > 0 {
			got = "unsure"
		}
		if err != nil || got != c.want {
			t.Errorf("%s gives %q, want %q (%v)", c.formula, got, c.want, err)
		}
	}
}

// The runs that go are the same as when every line is followed by itself.
func TestGoneRuns(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	for range 3000 {
		var list []Moved
		for range 1 + random.IntN(5) {
			list = append(list, Moved{Lines: Lines{Columns: random.IntN(4) == 0, Delete: random.IntN(3) > 0, At: 1 + random.IntN(20), Count: 1 + random.IntN(4)}})
		}
		for _, columns := range []bool{false, true} {
			var one []Moved
			for _, m := range list {
				if m.Columns == columns {
					one = append(one, m)
				}
			}
			var want [][2]int
			for n := 1; n <= 60; n++ {
				if _, stays := after(ref{n, n}, one); stays {
					continue
				}
				if k := len(want); k > 0 && want[k-1][1] == n-1 {
					want[k-1][1] = n
				} else {
					want = append(want, [2]int{n, n})
				}
			}
			if got := goneRuns(list, columns); !slices.Equal(got, want) {
				t.Fatalf("%+v, columns %t: %v, want %v", list, columns, got, want)
			}
		}
	}
}
