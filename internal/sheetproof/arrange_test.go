package sheetproof

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// gridRows writes rows as the engine does. A string is a text, a Formula has the
// result 0; hidden rows are marked.
func gridRows(hidden []int, rows ...[]any) string {
	var b strings.Builder
	for i, line := range rows {
		mark := ""
		if slices.Contains(hidden, i+1) {
			mark = ` hidden="1"`
		}
		fmt.Fprintf(&b, `<row r="%d"%s>`, i+1, mark)
		for j, v := range line {
			at := ref{j + 1, i + 1}
			switch v := v.(type) {
			case string:
				fmt.Fprintf(&b, `<c r="%s" t="inlineStr"><is><t>%s</t></is></c>`, at, v)
			case Formula:
				fmt.Fprintf(&b, `<c r="%s"><f>%s</f><v>0</v></c>`, at, v)
			case bool:
				fmt.Fprintf(&b, `<c r="%s" t="b"><v>1</v></c>`, at)
			case int, float64:
				fmt.Fprintf(&b, `<c r="%s"><v>%v</v></c>`, at, v)
			}
		}
		b.WriteString(`</row>`)
	}
	return b.String()
}

// gridBook is a saved workbook with one sheet of these rows and elements.
func gridBook(t *testing.T, rows, rest string, more ...string) []byte {
	t.Helper()
	parts := edit(t, bareBook(), firstSave...)
	parts = edit(t, parts, s1, `<sheetData/>`, `<sheetData>`+rows+`</sheetData>`+rest,
		st, `</cellXfs>`, `<xf numFmtId="4" fontId="0" fillId="0" borderId="0" xfId="0" applyNumberFormat="1"/></cellXfs>`)
	return pack(t, edit(t, parts, more...))
}

func onSheet(s Sheet) Change {
	s.Name, s.From = "Sheet1", "Sheet1"
	return Change{Sheets: []Sheet{s}}
}

var cityRows = [][]any{{"Name", "City", "Sum"}, {"Adam", "Brno", 3}, {"Eva", "Praha", 1}, {"Jan", "Brno", 2}, {"Petr", nil, 5}}

const brnoOnly = `<autoFilter ref="A1:C5"><filterColumn colId="1"><filters><filter val="Brno"/></filters></filterColumn></autoFilter>`

func TestFilterHidesExactlyItsRows(t *testing.T) {
	area := Area{1, 1, 3, 5}
	brno := Filter{Area: area, Show: []Shown{{Col: 2, Values: []any{"Brno"}}}, Ref: "f"}
	bare, on, picked := gridBook(t, gridRows(nil, cityRows...), ""), gridBook(t, gridRows(nil, cityRows...), `<autoFilter ref="A1:C5"/>`), gridBook(t, gridRows([]int{3, 5}, cityRows...), brnoOnly)
	name := func(text string) []string {
		return []string{wb, `</sheets>`, `</sheets><definedNames><definedName name="_xlnm._FilterDatabase" localSheetId="0" hidden="1">` + text + `</definedName></definedNames>`}
	}
	for what, c := range map[string]struct {
		base, after []byte
		filter      Filter
	}{
		"on":               {bare, on, Filter{Area: area}},
		"on and named":     {bare, gridBook(t, gridRows(nil, cityRows...), `<autoFilter ref="A1:C5"/>`, name(`Sheet1!$A$1:$C$5`)...), Filter{Area: area}},
		"on and picked":    {bare, picked, brno},
		"picked later":     {on, picked, brno},
		"all shown again":  {picked, on, Filter{Area: area}},
		"off":              {picked, bare, Filter{Off: true}},
		"off with no pick": {on, bare, Filter{Off: true}},
		"empty cells":      {bare, gridBook(t, gridRows([]int{2, 3, 4}, cityRows...), `<autoFilter ref="A1:C5"><filterColumn colId="1"><filters blank="1"/></filterColumn></autoFilter>`), Filter{Area: area, Show: []Shown{{Col: 2, Blanks: true}}}},
		"numbers":          {bare, gridBook(t, gridRows([]int{2, 5}, cityRows...), `<autoFilter ref="A1:C5"><filterColumn colId="2"><filters><filter val="1"/><filter val="2"/></filters></filterColumn></autoFilter>`), Filter{Area: area, Show: []Shown{{Col: 3, Values: []any{2.0, 1.0}}}}},
	} {
		f := c.filter
		if err := Compare(t.Context(), c.base, c.after, onSheet(Sheet{Filter: &f})); err != nil {
			t.Errorf("%s: %v", what, err)
		}
		if Compare(t.Context(), c.base, c.after, Change{}) == nil {
			t.Errorf("%s passed without being asked for", what)
		}
	}
	two := strings.Replace(brnoOnly, `<filter val="Brno"/>`, `<filter val="Brno"/><filter val="Praha"/>`, 1)
	for what, after := range map[string][]byte{
		"a row too many":     gridBook(t, gridRows([]int{2, 3, 5}, cityRows...), brnoOnly),
		"a row too few":      gridBook(t, gridRows([]int{3}, cityRows...), brnoOnly),
		"another value":      gridBook(t, gridRows([]int{3, 5}, cityRows...), strings.Replace(brnoOnly, "Brno", "Praha", 1)),
		"one value more":     gridBook(t, gridRows([]int{3, 5}, cityRows...), two),
		"empty cells too":    gridBook(t, gridRows([]int{3, 5}, cityRows...), strings.Replace(brnoOnly, `<filters>`, `<filters blank="1">`, 1)),
		"another column":     gridBook(t, gridRows([]int{3, 5}, cityRows...), strings.Replace(brnoOnly, `colId="1"`, `colId="0"`, 1)),
		"another range":      gridBook(t, gridRows([]int{3, 5}, cityRows...), strings.Replace(brnoOnly, `A1:C5`, `A1:C4`, 1)),
		"no filter":          gridBook(t, gridRows([]int{3, 5}, cityRows...), ""),
		"a name of others":   gridBook(t, gridRows([]int{3, 5}, cityRows...), brnoOnly, name(`Sheet1!$A$1:$C$4`)...),
		"a name that shows":  gridBook(t, gridRows([]int{3, 5}, cityRows...), brnoOnly, wb, `</sheets>`, `</sheets><definedNames><definedName name="_xlnm._FilterDatabase" localSheetId="0">Sheet1!$A$1:$C$5</definedName></definedNames>`),
		"a cell":             gridBook(t, strings.Replace(gridRows([]int{3, 5}, cityRows...), `<v>5</v>`, `<v>6</v>`, 1), brnoOnly),
		"the height of rows": gridBook(t, strings.Replace(gridRows([]int{3, 5}, cityRows...), `<row r="3"`, `<row r="3" ht="30" customHeight="1"`, 1), brnoOnly),
	} {
		if Compare(t.Context(), bare, after, onSheet(Sheet{Filter: &brno})) == nil {
			t.Errorf("%s: nobody noticed", what)
		}
	}
	// Taking it off shows its rows.
	if Compare(t.Context(), picked, gridBook(t, gridRows([]int{3}, cityRows...), ""), onSheet(Sheet{Filter: &Filter{Off: true}})) == nil {
		t.Error("a row stayed hidden without a filter")
	}
}

func TestFiltersThatAreRefused(t *testing.T) {
	area := Area{1, 1, 1, 4}
	pick := func(v ...any) Filter { return Filter{Area: area, Show: []Shown{{Col: 1, Values: v}}} }
	column := func(v ...any) string {
		rows := [][]any{{"H"}}
		for _, x := range v {
			rows = append(rows, []any{x})
		}
		return gridRows(nil, rows...)
	}
	for what, c := range map[string]struct {
		rows, rest string
		filter     Filter
		why        string
	}{
		"no such value":     {column("a", "b", "c"), "", pick("x"), `no cell of column A holds "x"; others there are "a", "b", "c"`},
		"another case":      {column("a", "A", "c"), "", pick("a"), "write it the same way first"},
		"a blank behind":    {column("a", "a ", "c"), "", pick("a"), "write it the same way first"},
		"a number as text":  {column(10, "10", 3), "", pick(10.0), "write it the same way first"},
		"a fraction":        {column(1, 2, 3), "", pick(1.5), "only texts and whole numbers"},
		"a format":          {strings.Replace(column(1, 2, 3), `<c r="A2">`, `<c r="A2" s="1">`, 1), "", pick(1.0), "a format of its own"},
		"a wildcard":        {column("a*", "b", "c"), "", pick("a*"), "can't be picked"},
		"true":              {column(true, "b", "c"), "", pick("TRUE"), "write it the same way first"},
		"hidden by hand":    {strings.Replace(column("a", "b", "c"), `<row r="3">`, `<row r="3" hidden="1">`, 1), "", pick("a"), "hidden by hand"},
		"counts what shows": {column("a", "b", Formula("SUBTOTAL(9,B2:B3)")), "", pick("a"), "counts only rows that show"},
		"merged rows":       {column("a", "b", "c"), `<mergeCells count="1"><mergeCell ref="A2:A3"/></mergeCells>`, pick("a"), "merged area"},
		"no filter to stop": {column("a", "b", "c"), "", Filter{Off: true}, "has no filter"},
		"one row":           {column("a", "b", "c"), "", Filter{Area: Area{1, 1, 1, 1}}, "at least one row below"},
	} {
		o, err := Read(t.Context(), gridBook(t, c.rows, c.rest))
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if err := o.Sheets[0].Filterable(c.filter, nil, nil, false); err == nil || !strings.Contains(err.Error(), c.why) {
			t.Errorf("%s: %v, want %s", what, err, c.why)
		}
	}
	// What the same change writes is what the filter sees.
	written := []Cell{{1, 1, "H"}, {1, 2, "a"}, {1, 3, 7.0}, {1, 4, Formula("1+1")}}
	if err := (SheetOutline{}).Filterable(pick("a"), written, nil, true); err == nil || !strings.Contains(err.Error(), "not known yet") {
		t.Errorf("a formula written: %v", err)
	}
	if err := (SheetOutline{}).Filterable(pick("a"), written[:3], nil, true); err != nil {
		t.Errorf("written cells: %v", err)
	}
}

func TestSortMovesWholeRows(t *testing.T) {
	before := [][]any{{"K", "L", "N"}, {"x", 2, Formula("B2*2")}, {"y", 1, Formula("B3*2")}, {"x", 1, Formula("B4*2")}, {nil, 7, Formula("B5*$E$1")}, {"y", 2, Formula("B6*2")}}
	after := [][]any{{"K", "L", "N"}, {"y", 1, Formula("B2*2")}, {"y", 2, Formula("B3*2")}, {"x", 1, Formula("B4*2")}, {"x", 2, Formula("B5*2")}, {nil, 7, Formula("B6*$E$1")}}
	// The format goes with the cell: 2 of x in B2, later in B5.
	base := gridBook(t, strings.Replace(gridRows(nil, before...), `<c r="B2">`, `<c r="B2" s="1">`, 1), "")
	good := strings.Replace(gridRows(nil, after...), `<c r="B5">`, `<c r="B5" s="1">`, 1)
	q := Sort{Area: Area{1, 1, 3, 6}, Header: true, Keys: []SortKey{{Col: 1, Desc: true}, {Col: 2}}, Ref: "s"}
	change := onSheet(Sheet{Sort: &q})
	if err := Compare(t.Context(), base, gridBook(t, good, ""), change); err != nil {
		t.Fatal(err)
	}
	for what, rows := range map[string]string{
		"nothing moved":         gridRows(nil, before...),
		"a format stayed":       gridRows(nil, after...),
		"a format elsewhere":    strings.Replace(gridRows(nil, after...), `<c r="B4">`, `<c r="B4" s="1">`, 1),
		"a formula stayed":      strings.Replace(good, `<f>B5*2</f>`, `<f>B2*2</f>`, 1),
		"rows with other cells": strings.Replace(strings.Replace(good, `<c r="B2"><v>1</v>`, `<c r="B2"><v>2</v>`, 1), `<c r="B3"><v>2</v>`, `<c r="B3"><v>1</v>`, 1),
		"the heading":           strings.Replace(good, `<t>K</t>`, `<t>k</t>`, 1),
	} {
		if Compare(t.Context(), base, gridBook(t, rows, ""), change) == nil {
			t.Errorf("%s: nobody noticed", what)
		}
	}
	also := change
	also.Sheets = slices.Clone(change.Sheets)
	also.Sheets[0].Cells = []Cell{{9, 9, "x"}}
	if err := Compare(t.Context(), base, gridBook(t, good, ""), also); err == nil || !strings.Contains(err.Error(), "a call of its own") {
		t.Errorf("a sort beside other changes: %v", err)
	}
}

func TestSortsThatAreRefused(t *testing.T) {
	list := func(v ...any) [][]any {
		rows := [][]any{{"H", "N"}}
		for i, x := range v {
			rows = append(rows, []any{x, i + 1})
		}
		return rows
	}
	plain := gridRows(nil, list("b", "a", "c")...)
	with := func(r ...any) string { return gridRows(nil, append(list("b", "a", "c"), nil, r)...) }
	for what, c := range map[string]struct {
		rows, rest string
		change     func(*Sort)
		why        string
	}{
		"fine":                 {plain, "", nil, ""},
		"accents that decide":  {gridRows(nil, list("č", "d", "a")...), "", nil, "programs disagree"},
		"accents that do not":  {gridRows(nil, list("Čáp", "Bílý", "Adam")...), "", func(q *Sort) { q.Row2 = 3 }, ""},
		"ch":                   {gridRows(nil, list("chata", "hora", "cukr")...), "", nil, "programs disagree"},
		"case":                 {gridRows(nil, list("b", "B", "a")...), "", nil, ""},
		"a hyphen":             {gridRows(nil, list("a-c", "ab", "b")...), "", nil, "programs disagree"},
		"numbers as text":      {gridRows(nil, list("10", "9", "1")...), "", nil, "as text"},
		"numbers and texts":    {gridRows(nil, list(10, "b", "a")...), "", nil, "mixes numbers"},
		"true":                 {gridRows(nil, list(true, "b", "a")...), "", nil, "TRUE, FALSE"},
		"a total":              {with(nil, Formula("SUM(B2:B4)")), "", nil, ""},
		"a total of some":      {with(nil, Formula("SUM(B2:B3)")), "", nil, "reads the range"},
		"one of its cells":     {with(nil, Formula("B3*2")), "", nil, "reads the range"},
		"a whole column":       {with(nil, nil, nil, Formula("SUM(B:B)")), "", nil, ""},
		"a found address":      {with(nil, nil, nil, Formula("OFFSET(D1,1,1)")), "", nil, "finds its cells by itself"},
		"a row above":          {gridRows(nil, []any{"H", "N"}, []any{"b", 1}, []any{"a", Formula("B2+1")}, []any{"c", 1}), "", nil, "reads other rows"},
		"a cell that slips":    {gridRows(nil, []any{"H", "N"}, []any{"b", 1}, []any{"a", Formula("A3*F3")}, []any{"c", 1}), "", nil, "would not move with it"},
		"its place":            {gridRows(nil, []any{"H", "N"}, []any{"b", 1}, []any{"a", Formula("ROW()-1")}, []any{"c", 1}), "", nil, "depends on the place"},
		"its column":           {gridRows(nil, []any{"H", "N"}, []any{"b", 1}, []any{"a", Formula("COLUMN()")}, []any{"c", 1}), "", nil, "depends on the place"},
		"its cell":             {gridRows(nil, []any{"H", "N"}, []any{"b", 1}, []any{"a", Formula("CELL(\"row\")")}, []any{"c", 1}), "", nil, "finds its cells by itself"},
		"half a list":          {plain, "", func(q *Sort) { q.Col2 = 1 }, "right beside the range"},
		"a heading as a row":   {plain, "", func(q *Sort) { q.Header = false }, "looks like a heading"},
		"a row as a heading":   {gridRows(nil, []any{4, 1}, []any{3, 2}, []any{1, 3}, []any{2, 4}), "", nil, "does not look like a heading"},
		"merged":               {plain, `<mergeCells count="1"><mergeCell ref="A2:A3"/></mergeCells>`, nil, "merged area"},
		"hidden":               {strings.Replace(plain, `<row r="3">`, `<row r="3" hidden="1">`, 1), "", nil, "is hidden"},
		"a tall row":           {strings.Replace(plain, `<row r="3">`, `<row r="3" ht="40" customHeight="1">`, 1), "", nil, "a height"},
		"a validation of some": {plain, `<dataValidations count="1"><dataValidation type="whole" sqref="B2:B3"><formula1>1</formula1></dataValidation></dataValidations>`, nil, "data validation"},
		"a validation of all":  {plain, `<dataValidations count="1"><dataValidation type="whole" sqref="B2:B9"><formula1>1</formula1></dataValidation></dataValidations>`, nil, ""},
		"a rule of other rows": {plain, `<dataValidations count="1"><dataValidation type="custom" sqref="B2:B9"><formula1>B2&gt;B1</formula1></dataValidation></dataValidations>`, nil, "data validation"},
		"a rule of its row":    {plain, `<dataValidations count="1"><dataValidation type="custom" sqref="B2:B9"><formula1>LEN($A2)&gt;0</formula1></dataValidation></dataValidations>`, nil, ""},
	} {
		o, err := Read(t.Context(), gridBook(t, c.rows, c.rest))
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		q := Sort{Area: Area{1, 1, 2, 4}, Header: true, Keys: []SortKey{{Col: 1}}}
		if c.change != nil {
			c.change(&q)
		}
		err = o.Sheets[0].Sortable(q)
		if c.why == "" && err != nil || c.why != "" && (err == nil || !strings.Contains(err.Error(), c.why)) {
			t.Errorf("%s: %v, want %q", what, err, c.why)
		}
	}
	// A name without $ before its row counts from the cell that uses it.
	for text, why := range map[string]string{
		`Sheet1!$F$9`: "", `Sheet1!$F$9:$G$12`: "", `Sheet1!F$9`: "", `Sheet1!$F:$G`: "",
		`Sheet1!$F9`: `the name "Rate"`, `Sheet1!F9`: `the name "Rate"`, `Sheet1!$F$9:$G12`: `the name "Rate"`, `Sheet1!9:9`: `the name "Rate"`, `ROW()*2`: `the name "Rate"`,
		`Sheet1!$A$3`: "reads the range",
	} {
		o, err := Read(t.Context(), gridBook(t, plain, "", wb, `</sheets>`, `</sheets><definedNames><definedName name="Rate">`+text+`</definedName></definedNames>`))
		if err != nil {
			t.Fatal(err)
		}
		err = o.Sheets[0].Sortable(Sort{Area: Area{1, 1, 2, 4}, Header: true, Keys: []SortKey{{Col: 1}}})
		if why == "" && err != nil || why != "" && (err == nil || !strings.Contains(err.Error(), why)) {
			t.Errorf("a name for %s: %v, want %q", text, err, why)
		}
	}
}

func TestAnyOrder(t *testing.T) {
	b := &book{names: []definedName{{name: "Rate", text: "S!$F$1"}, {name: "List", text: "S!$F$1:$F$9"}, {name: "Řada", text: "S!$F$1:$F$9"}, {name: "Sazba_č", text: "Číselník!$A$1"}}}
	s := &sheet{name: "S"}
	a := Area{1, 2, 3, 9}
	for text, yes := range map[string]bool{
		"SUM(B2:B9)": true, "SUM(B1:B9)": true, "SUM(S!B:B)*Rate": true, "ROUND(SUM(B2:B9)/COUNT(B2:B9),2)": true, `COUNTIF(B2:B9,">0")`: true,
		`SUMIF(A2:A9,"x (y)",C2:C9)`: true, "SUMPRODUCT(B2:B9,C2:C9)": true, "SUMPRODUCT((A2:A9=1)*C2:C9)": true, "INDEX(A2:A9,MATCH(MAX(C2:C9),C2:C9,0))": true,
		`VLOOKUP("a",A2:C9,3,FALSE)`: true, "_xlfn.XLOOKUP(E1,A2:A9,B2:B9)": true, `IF(SUM(B2:B9)>1,"a","b")`: true, "SUM(B2:B9)+E1": true, "RANK(E1,B2:B9)": true,
		"SUM(B2:B9)*Sazba_č": true, "SUM(B2:B9)+Číselník!A1": true, "SUM(B2:B9)+Řada": false, "SUM(B2:B9)+E1#": false, "SUM(B2:B9)-1.5%": true,
		"SUM(B2:B8)": false, "SUM(B3:B9)": false, "B2": false, "SUM(B2,B3)": false, "SUM(B2:B9)/B2": false, "INDEX(A2:A9,3)": false, "INDEX(A2:A9,E1)": false,
		`VLOOKUP("a",A2:C9,3)`: false, `VLOOKUP("a",A2:C9,3,TRUE)`: false, "MATCH(1,B2:B9)": false, "MATCH(1,B2:B9,1)": false, "XLOOKUP(E1,A2:A9,B2:B9,0,-1)": false,
		`SUMIF(A2:A9,"x",C3:C10)`: false, `SUMIF(A2:A9,"x",E2:E9)`: false, `SUMIF(A2:A9,"x",Other!C2:C9)`: false, "SUMPRODUCT(B2:B9,List)": false, "SUM(B2:B9*T[n])": false, "SUM(B2:B9*{1;2})": false,
		`TEXTJOIN(",",TRUE,A2:A9)`: false, "B2:B9": false, "ROUND(B2:B9,0)": false, "SUM(E1)+B2:B9": false, "LOOKUP(2,B2:B9)": false, "NEW(B2:B9)": false, "SUM(OFFSET(B2:B9,1,0))": false, "SUM(B2:C5,B6:C9)": false,
	} {
		if err := b.anyOrderOf(text, "S", s, a); (err == nil) != yes {
			t.Errorf("%s: %v", text, err)
		}
	}
}

// The sheet a formula names may be called with any letters.
func TestAnyOrderSheetNames(t *testing.T) {
	for name, quoted := range map[string]string{"Rozpočet": "Rozpočet", "Řád 1": "'Řád 1'", "Žlutý.list": "Žlutý.list"} {
		text := strings.ReplaceAll("INDEX(X!A2:A9,MATCH(MAX(X!C2:C9),X!C2:C9,0))", "X", quoted)
		text = strings.ReplaceAll(strings.ReplaceAll(text, "INDE"+quoted, "INDEX"), "MA"+quoted, "MAX")
		if err := (&book{}).anyOrderOf(text, "Souhrn", &sheet{name: name}, Area{1, 2, 3, 9}); err != nil {
			t.Errorf("%s: %v", text, err)
		}
	}
}
