package sheetproof

import (
	"fmt"
	"slices"
	"strconv"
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
		"as it is saved":    {column("a", "b", Formula("_xlfn.AGGREGATE(9,5,B2:B3)")), "", pick("a"), "counts only rows that show"},
		"another prefix":    {column("a", "b", Formula("_xlfn._xlws.AGGREGATE(9,5,B2:B3)")), "", pick("a"), "counts only rows that show"},
		"its own prefix":    {column("a", "b", Formula("1+_xlws.AGGREGATE(9,5,B2:B3)")), "", pick("a"), "counts only rows that show"},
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
	// A count of what shows may sit in a name that formulas use.
	o, err := Read(t.Context(), gridBook(t, column("a", "b", Formula("IF(Shown=2,1,2)")), "", wb, `</sheets>`, `</sheets><definedNames><definedName name="Shown">SUBTOTAL(103,Sheet1!$A$2:$A$3)</definedName></definedNames>`))
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Sheets[0].Filterable(pick("a"), nil, nil, false); err == nil || !strings.Contains(err.Error(), `the name "Shown" counts only rows that show`) {
		t.Errorf("a name: %v", err)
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

// After a sort only a total over all of its rows may round differently. Everything
// else is held to the last digit, however large the numbers are.
func TestSortDrift(t *testing.T) {
	sorts := map[string]Sort{"S1": {Area: Area{1, 1, 2, 3}, Keys: []SortKey{{Col: 1}}}}
	// refused: such a formula stands in the way of any sort.
	const refused = "refused"
	for _, c := range []struct{ formula, was, now, wrong, total string }{
		{"SUM(S1!A1:A3)", "0.6", "0.6000000000000001", "", "0.6000000000000001"},
		{"SUM(S1!A:A)", "0.6", "0.6000000000000001", "", "0.6000000000000001"},
		{"SUMIF(S1!A1:A3,\">0\")", "0.6", "0.6000000000000001", "", "0.6000000000000001"},
		{"AVERAGE(S1!A1:A3)", "0.2", "0.20000000000000004", "", "0.20000000000000004"},
		{"SUM(S1!A1:A3)", "0.6", "0.600000000000001", "0.6 to 0.600000000000001", ""},
		{"SUM(S1!A1:A3)", "0.6", "0.61", "0.6 to 0.61", ""},
		{"SUM(S1!A1:A2)", "0.6", "0.6000000000000001", refused, ""},
		{"SUM(S1!A1:A3)*1", "0.6", "0.6000000000000001", "0.6 to 0.6000000000000001", ""},
		{"SUMIF(S1!A2:A4,\">0\",S1!A1:A3)", "0.6", "0.6000000000000001", refused, ""},
		{"SUMIF(S1!A1:A3,S1!A1)", "0.6", "0.6000000000000001", refused, ""},
		{"VLOOKUP(1,S1!A1:B3,1,FALSE)", "0.6", "0.6000000000000001", "0.6 to 0.6000000000000001", ""},
		{"VLOOKUP(1,S1!A1:B3,1,FALSE)", "1000000000000", "1000000000001", "1000000000000 to 1000000000001", ""},
	} {
		before := resultsBook(t, "", []string{"A1 0.1", "A2 0.2", "A3 0.3", "B1 1", "B2 2", "B3 3"}, []string{"C1 =" + c.formula + " " + c.was})
		after := resultsBook(t, "", []string{"A1 0.1", "A2 0.2", "A3 0.3", "B1 1", "B2 2", "B3 3"}, []string{"C1 =" + c.formula + " " + c.now})
		wrong, totals, err := SortDrift(t.Context(), before, after, sorts)
		said, total := "", ""
		for _, d := range wrong {
			said += d.Was + " to " + d.Now
		}
		for _, r := range totals {
			total += strconv.FormatFloat(r.Now, 'g', -1, 64)
		}
		if c.wrong == refused {
			if err == nil {
				t.Errorf("%s was not refused", c.formula)
			}
			continue
		}
		if err != nil || said != c.wrong || total != c.total {
			t.Errorf("%s from %s to %s: wrong %q, total %q, %v", c.formula, c.was, c.now, said, total, err)
		}
	}
	// Amounts so large that a hundredth is within what rounding could do.
	for _, now := range []string{"600000000000000.12", "600000000000000.01"} {
		before := resultsBook(t, "", []string{"A1 100000000000000", "A2 200000000000000", "A3 300000000000000"}, []string{"C1 =SUM(S1!A1:A3) 600000000000000"})
		after := resultsBook(t, "", []string{"A1 100000000000000", "A2 200000000000000", "A3 300000000000000"}, []string{"C1 =SUM(S1!A1:A3) " + now})
		if wrong, totals, err := SortDrift(t.Context(), before, after, sorts); err != nil || len(totals) != 0 || len(wrong) != 1 && now != "600000000000000.01" {
			t.Errorf("%s: %v %v %v", now, wrong, totals, err)
		}
	}
}

// What reads a rounded total may differ by a share of its own size, not by a
// thousandth of whatever it is.
func TestSlightIsAShareOfTheResult(t *testing.T) {
	sorts := map[string]Sort{"S1": {Area: Area{1, 1, 1, 2}, Keys: []SortKey{{Col: 1}}}}
	for _, c := range []struct {
		was, now string
		slight   bool
	}{
		{"0.0005", "0.0005000000000000001", true}, {"0.0005", "0.0006", false}, {"0.0005", "0.00050001", false}, {"0", "0.0000000000000002", false},
		{"41610.3", "41610.30000000001", true}, {"41610.3", "41610.31", false}, {"1000000000000", "1000000000000.0001", true}, {"1000000000000", "1000000000000.01", false}, {"1000000000000", "1000000000001", false},
	} {
		before := resultsBook(t, "", []string{"A1 1", "A2 2"}, []string{"C1 =D1*2 " + c.was})
		after := resultsBook(t, "", []string{"A1 1", "A2 2"}, []string{"C1 =D1*2 " + c.now})
		wrong, _, err := SortDrift(t.Context(), before, after, sorts)
		if err != nil || len(wrong) != 1 || wrong[0].Slight() != c.slight {
			t.Errorf("%s to %s: %v %v, want slight %t", c.was, c.now, wrong, err, c.slight)
		}
	}
	// A total of small numbers has a small bound too.
	before := resultsBook(t, "", []string{"A1 0.0002", "A2 0.0003"}, []string{"C1 =SUM(S1!A1:A2) 0.0005"})
	after := resultsBook(t, "", []string{"A1 0.0002", "A2 0.0003"}, []string{"C1 =SUM(S1!A1:A2) 0.000500000001"})
	if wrong, totals, err := SortDrift(t.Context(), before, after, sorts); err != nil || len(wrong) != 1 || len(totals) != 0 {
		t.Errorf("a small total: %v %v %v", wrong, totals, err)
	}
}

func TestSortLanguage(t *testing.T) {
	names := []any{"Chalín", "Čelka", "Ivín", "Culka", "Hájek", "Hajek", nil, "čELKA", "Řínek", "Ruda"}
	for _, tc := range []struct {
		lang string
		desc bool
		want []int
	}{
		{"cs", false, []int{4, 2, 8, 6, 5, 1, 3, 10, 9, 7}},
		{"cs", true, []int{9, 10, 3, 1, 5, 6, 2, 8, 4, 7}},
		{"en", false, []int{2, 8, 1, 4, 6, 5, 3, 9, 10, 7}},
		{"sk", false, []int{4, 2, 8, 6, 5, 1, 3, 10, 9, 7}},
	} {
		rows := [][]any{{"Name", "Number", "Double"}}
		after := [][]any{rows[0]}
		for i, name := range names {
			rows = append(rows, []any{name, i + 1, Formula(fmt.Sprintf("B%d*2", i+2))})
			n := tc.want[i]
			after = append(after, []any{names[n-1], n, Formula(fmt.Sprintf("B%d*2", i+2))})
		}
		base := gridBook(t, gridRows(nil, rows...), "")
		q := Sort{Area: Area{1, 1, 3, len(rows)}, Header: true, Language: tc.lang, Keys: []SortKey{{Col: 1, Desc: tc.desc}}}
		change := onSheet(Sheet{Sort: &q})
		if err := Compare(t.Context(), base, gridBook(t, gridRows(nil, after...), ""), change); err != nil {
			t.Errorf("%s desc=%t: %v", tc.lang, tc.desc, err)
		}
		after[1][1] = 999
		if Compare(t.Context(), base, gridBook(t, gridRows(nil, after...), ""), change) == nil {
			t.Fatal("accepted detached data")
		}
		after[1][1] = tc.want[0]
		after[1][2] = Formula("B4*2")
		if Compare(t.Context(), base, gridBook(t, gridRows(nil, after...), ""), change) == nil {
			t.Fatal("accepted detached formula")
		}
	}
}

func TestSortLanguageKeys(t *testing.T) {
	base := gridBook(t, gridRows(nil, []any{"Name", "Count"}, []any{"Čima", 2}, []any{"čima", 10}, []any{"Culka", 4}, []any{"Čima", nil}, []any{nil, 11}), "")
	book, err := Read(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	q := Sort{Area: Area{1, 1, 2, 6}, Header: true, Language: "cs", Keys: []SortKey{{Col: 1}, {Col: 2, Desc: true}}}
	got, err := book.Sheets[0].SortOrder(q)
	if err != nil || !slices.Equal(got, []int{4, 3, 2, 5, 6}) {
		t.Fatalf("order %v: %v", got, err)
	}
	q.Language = ""
	if err := book.Sheets[0].Sortable(q); err == nil || !strings.Contains(err.Error(), "sort.language") || !strings.Contains(err.Error(), "ask the person") {
		t.Fatalf("missing language advice: %v", err)
	}
}

func TestSortLanguageKeepsRichText(t *testing.T) {
	rows := func(first, second string) []byte {
		data := gridRows(nil, []any{"Name"}, []any{first}, []any{second})
		return gridBook(t, strings.Replace(data, "<t>Čelka</t>", "<r><rPr><b/></rPr><t>Č</t></r><r><t>elka</t></r>", 1), "")
	}
	q := Sort{Area: Area{1, 1, 1, 3}, Header: true, Language: "cs", Keys: []SortKey{{Col: 1}}}
	change := onSheet(Sheet{Sort: &q})
	before := rows("Čelka", "Culka")
	if err := Compare(t.Context(), before, rows("Culka", "Čelka"), change); err != nil {
		t.Fatal(err)
	}
	lost := gridBook(t, gridRows(nil, []any{"Name"}, []any{"Culka"}, []any{"Čelka"}), "")
	if Compare(t.Context(), before, lost, change) == nil {
		t.Fatal("accepted loss of rich text")
	}
}

// Codes of one length come in the same order as numbers and as texts, so they can
// be sorted by; codes of several lengths can't, nor can codes beside a number.
func TestSortByCodes(t *testing.T) {
	for what, c := range map[string]struct {
		codes []any
		order []int
		why   string
	}{
		"of one length":   {[]any{"0310", "0021", "0104"}, []int{3, 4, 2}, ""},
		"with a blank":    {[]any{nil, "0021", "0007"}, []int{4, 3, 2}, ""},
		"of two lengths":  {[]any{"310", "0021", "0104"}, nil, "sort by another column"},
		"beside a number": {[]any{310, "0021", "0104"}, nil, "as text"},
		"with a letter":   {[]any{"0310", "0021", "010A"}, nil, "as text"},
	} {
		rows := [][]any{{"Code", "Sum"}}
		for i, v := range c.codes {
			rows = append(rows, []any{v, i})
		}
		o, err := Read(t.Context(), gridBook(t, gridRows(nil, rows...), ""))
		if err != nil {
			t.Fatal(err)
		}
		order, err := o.Sheets[0].SortOrder(Sort{Area: Area{1, 1, 2, 4}, Header: true, Keys: []SortKey{{Col: 1}}})
		if c.why == "" && (err != nil || !slices.Equal(order, c.order)) || c.why != "" && (err == nil || !strings.Contains(err.Error(), c.why)) {
			t.Errorf("%s: %v %v", what, order, err)
		}
	}
}

// What Excel writes into every file about the file itself stops no sort. The same
// places with anything else in them still do.
func TestSortBesideWhatDescribesTheFile(t *testing.T) {
	const x15 = `xmlns:x15="http://schemas.microsoft.com/office/spreadsheetml/2010/11/main"`
	note := func(inside string) []string {
		return []string{wb, `</workbook>`, `<extLst><ext uri="{140A7094-0E35-4892-8432-C4D2E57EDEB5}" ` + x15 + `>` + inside + `</ext></extLst></workbook>`}
	}
	// The sheet has a rule only a part read in full shows, and is named as a part
	// that describes the file as well.
	rule := []string{s1, `</sheetData>`, `</sheetData><conditionalFormatting sqref="C2:C5"><cfRule type="expression" priority="1"><formula>1</formula><extLst/></cfRule></conditionalFormatting>`}
	leads := func(from, to string) []string {
		return []string{from, `</Relationships>`, `<Relationship Id="rId8" Type="` + ro + `customXml" Target="` + to + `"/></Relationships>`}
	}
	item := append(leads("_rels/.rels", "customXml/item1.xml"), "customXml/item1.xml", "", `<data/>`)
	for what, c := range map[string]struct {
		does []string
		why  string
	}{
		"a rule":                      {rule, "newer feature"},
		"a rule, named twice":         {slices.Concat(rule, leads(wr, "worksheets/sheet1.xml")), "newer feature"},
		"a rule, named by the file":   {slices.Concat(rule, leads("_rels/.rels", "xl/worksheets/sheet1.xml")), "newer feature"},
		"a rule, named by a property": {slices.Concat(rule, item, []string{"customXml/_rels/item1.xml.rels", "", relsXML("rId1|customXmlProps|../xl/worksheets/sheet1.xml")}), "newer feature"},
		"a property of a property": {slices.Concat(item, []string{"customXml/_rels/item1.xml.rels", "", relsXML("rId1|customXmlProps|itemProps1.xml"),
			"customXml/itemProps1.xml", "", `<data><extLst/></data>`}), ""},
		"features":         {note(`<x15:workbookPr chartTrackingRefBase="1"/>`), ""},
		"something else":   {note(`<x15:timelineCacheRefs/>`), "newer feature"},
		"a protected list": {[]string{wb, `<sheets>`, `<workbookProtection lockStructure="1"/><sheets>`}, ""},
		"properties":       {[]string{"docProps/app.xml", "", `<Properties><TitlesOfParts>Sheet1!A2</TitlesOfParts></Properties>`, "_rels/.rels", `</Relationships>`, `<Relationship Id="rId8" Type="` + ro + `extended-properties" Target="docProps/app.xml"/></Relationships>`}, ""},
	} {
		o, err := Read(t.Context(), gridBook(t, gridRows(nil, cityRows...), "", c.does...))
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		err = o.Sheets[0].Sortable(Sort{Area: Area{1, 1, 3, 5}, Header: true, Keys: []SortKey{{Col: 3}}})
		if c.why == "" && err != nil || c.why != "" && (err == nil || !strings.Contains(err.Error(), c.why)) {
			t.Errorf("%s: %v, want %q", what, err, c.why)
		}
	}
}
