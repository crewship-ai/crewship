package sheetresults

import (
	"context"
	"encoding/xml"
	"io"
	"strconv"
	"strings"
)

// An engine that does not know a function can still answer: IFERROR(MYUDF(A1),0)
// is 0, and so is a SUM over it. Such an answer looks like any other, so which
// formulas it may be true for is worked out from the formulas themselves.

const (
	maxColumn = 1 << 14
	maxRow    = 1 << 20
	// A reference to more cells than this is looked up as an area.
	smallReference = 16
	// The most cells one array formula may fill, and the most comparisons made,
	// before every formula of the workbook counts as not calculated.
	maxArrayCells  = 1 << 16
	maxComparisons = 500_000_000
)

type cellKey struct{ sheet, column, row int }

type sheetArea struct {
	sheet int
	area
}

type formulaNode struct {
	sheet, column, row int
	result             area // the cells it fills
	text               string
	// The formula is a copy of one this many columns and rows away.
	right, down int
	// opaque: its text says nothing about what it reads, as in a data table.
	opaque bool
}

// Uncalculated finds the formulas whose calculated result cannot be trusted and
// returns a test for a cell. A formula is one of them when computed rejects its
// text (without "="; namesComputed says that every defined name passes too),
// when without reports that the engine has no result for it, or when it reads
// the cell of another one, over any number of steps. Where a formula does not
// say which cells it reads, it counts as reading one of them.
func Uncalculated(ctx context.Context, file []byte, computed func(formula string, namesComputed bool) bool, without func(sheet, ref string) bool) (func(sheet, ref string) bool, error) {
	return reached(ctx, file, computed, without, nil)
}

// Cell is one cell of a workbook, 1-based.
type Cell struct {
	Sheet       string
	Column, Row int
}

// Reached finds the formulas whose result can differ after the cells changed:
// those that read one of them over any number of steps, and those that give
// another result on every calculation. A formula that does not say which cells
// it reads counts as reading one of them.
func Reached(ctx context.Context, file []byte, changed []Cell) (func(sheet, ref string) bool, error) {
	steady := func(formula string, _ bool) bool {
		for _, name := range Calls(formula) {
			switch strings.TrimPrefix(strings.ToUpper(name), "_XLFN.") {
			case "NOW", "TODAY", "RAND", "RANDBETWEEN", "RANDARRAY":
				return false
			}
		}
		return true
	}
	return reached(ctx, file, steady, func(string, string) bool { return false }, changed)
}

func reached(ctx context.Context, file []byte, computed func(formula string, namesComputed bool) bool, without func(sheet, ref string) bool, changed []Cell) (func(sheet, ref string) bool, error) {
	book, err := openBook(file)
	if err != nil {
		return nil, err
	}
	namesComputed := true
	for _, name := range book.names {
		namesComputed = namesComputed && computed(name.text, true)
	}
	var nodes []formulaNode
	var pending []cellKey
	sheets := make(map[string]int, len(book.sheets))
	found := map[cellKey]bool{}
	everything := false
	add := func(sheet int, a area) {
		if (a.right-a.left+1)*(a.bottom-a.top+1) > maxArrayCells {
			everything = true
			return
		}
		for row := a.top; row <= a.bottom; row++ {
			for column := a.left; column <= a.right; column++ {
				if key := (cellKey{sheet, column, row}); !found[key] {
					found[key] = true
					pending = append(pending, key)
				}
			}
		}
	}
	for i, sheet := range book.sheets {
		sheets[strings.ToLower(sheet.name)] = i
		shared := map[string]formulaNode{}
		err := walk(sheet.part, io.Discard, func(ref string, c cellXML) (Value, bool) {
			column, row, _ := position(ref)
			if without(sheet.name, ref) {
				add(i, area{column, row, column, row})
			}
			if !c.formula {
				return Value{}, false // a part of an array result
			}
			n := formulaNode{sheet: i, column: column, row: row, result: area{column, row, column, row}, text: c.text}
			switch kind := attribute(c.formulaTag, "t"); kind {
			case "", "normal":
			case "array":
				if a, ok := parseArea(c.array); ok {
					n.result = a
				}
			case "shared":
				group := attribute(c.formulaTag, "si")
				if n.text != "" {
					if _, known := shared[group]; !known || attribute(c.formulaTag, "ref") != "" {
						shared[group] = n
					}
				} else if first, ok := shared[group]; ok {
					n.text, n.right, n.down = first.text, column-first.column, row-first.row
				} else {
					add(i, n.result) // a copy of nothing
				}
			default:
				n.opaque = true
			}
			n.opaque = n.opaque || n.text == ""
			nodes = append(nodes, n)
			if !n.opaque && !computed(n.text, namesComputed) {
				add(i, n.result)
			}
			return Value{}, false
		}, nil)
		if err != nil {
			return nil, err
		}
	}
	for _, c := range changed {
		if i, known := sheets[strings.ToLower(c.Sheet)]; known {
			add(i, area{c.Column, c.Row, c.Column, c.Row})
		}
	}
	all := func(string, string) bool { return true }
	if everything {
		return all, nil
	}
	if len(pending) == 0 {
		return func(string, string) bool { return false }, nil
	}

	names := make(map[string]string, len(book.names))
	for _, name := range book.names {
		key := strings.ToLower(name.name)
		if _, twice := names[key]; twice {
			name.text = "" // one per sheet: which one is meant is not worked out
		}
		names[key] = name.text
	}
	cells := map[cellKey][]int{} // who reads a cell
	areas := map[sheetArea][]int{}
	for i, n := range nodes {
		r := references{sheets: sheets, names: names, sheet: n.sheet, right: n.right, down: n.down}
		if n.opaque || !r.read(n.text, 0) {
			add(n.sheet, n.result)
			continue
		}
		r.resize()
		for _, a := range r.areas {
			if (a.right-a.left+1)*(a.bottom-a.top+1) > smallReference {
				areas[a] = append(areas[a], i)
				continue
			}
			for row := a.top; row <= a.bottom; row++ {
				for column := a.left; column <= a.right; column++ {
					key := cellKey{a.sheet, column, row}
					cells[key] = append(cells[key], i)
				}
			}
		}
	}
	type reader struct {
		area  area
		nodes []int
	}
	wide := make([][]reader, len(book.sheets))
	for a, list := range areas {
		wide[a.sheet] = append(wide[a.sheet], reader{a.area, list})
	}
	compared := 0
	for len(pending) > 0 && !everything {
		key := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		for _, i := range cells[key] {
			add(nodes[i].sheet, nodes[i].result)
		}
		delete(cells, key)
		list := wide[key.sheet]
		if compared += len(list); compared > maxComparisons {
			everything = true
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		left := list[:0]
		for _, r := range list {
			if key.column < r.area.left || key.column > r.area.right || key.row < r.area.top || key.row > r.area.bottom {
				left = append(left, r)
				continue
			}
			for _, i := range r.nodes {
				add(nodes[i].sheet, nodes[i].result)
			}
		}
		wide[key.sheet] = left
	}
	if everything {
		return all, nil
	}
	return func(sheet, ref string) bool {
		i, known := sheets[strings.ToLower(sheet)]
		column, row, ok := position(ref)
		return !known || !ok || found[cellKey{i, column, row}]
	}, nil
}

// references collects the cells a formula names.
type references struct {
	sheets map[string]int
	names  map[string]string
	sheet  int
	// right and down move relative references, for a copy of a shared formula.
	right, down int
	areas       []sheetArea
	// resized: SUMIF and AVERAGEIF read as many cells of their last argument as
	// the first one has.
	resized bool
	// exact leaves out nothing that is unsure: a name of one sheet asked for from
	// another, the cells two ranges share.
	exact bool
	// columns are where the columns of tables are, by "table[column]" in lower case.
	// nil: a formula that names one is not followed.
	columns map[string]sheetArea
	// whole takes an area only where every cell of it is read for certain: inside a
	// function that reads all it is given, and with no other function in the
	// formula. inside is that for a name, from the formula that uses it.
	whole, inside bool
	// called are the functions called, in names too.
	called []string
}

// maxNameDepth is how many defined names may lead to each other.
const maxNameDepth = 8

// read adds what text reads. It reports false when that cannot be told: a
// function that makes a reference (INDIRECT, OFFSET, A1:INDEX(…)), a table, a
// range over several sheets, another workbook, an unknown name, or anything
// this reader does not recognize. depth is 0 for a formula, more for a name.
func (r *references) read(text string, depth int) bool {
	if text == "" || depth > maxNameDepth {
		return false
	}
	at, qualified := r.sheet, false
	after := false // a reference, and nothing but blanks since
	open, called := []bool{r.inside}, false
	for i := 0; i < len(text); {
		c := text[i]
		if r.exact && strings.IndexByte(" \t\r\n", c) < 0 {
			if after && (wordByte(c) || c == '\'' || c == '(') {
				return false
			}
			after = false
		}
		switch {
		case c == '"' || c == '\'':
			literal, rest, ok := quoted(text[i:])
			if !ok {
				return false
			}
			i = len(text) - len(rest)
			if c == '"' {
				continue
			}
			if !strings.HasPrefix(rest, "!") || qualified {
				return false
			}
			if at, qualified = r.sheets[strings.ToLower(literal)]; !qualified {
				return false
			}
			i++
			continue
		case c == '#': // an error, or all cells of the array before it
			for i++; i < len(text) && (wordByte(text[i]) || text[i] == '/' || text[i] == '!'); i++ {
			}
		case wordByte(c):
			word := nextWord(text[i:])
			i += len(word)
			next := byte(0)
			if i < len(text) {
				next = text[i]
			}
			if next == '!' {
				if qualified {
					return false
				}
				if at, qualified = r.sheets[strings.ToLower(word)]; !qualified {
					return false
				}
				i++
				continue
			}
			if column, _, closed := strings.Cut(text[i:], "]"); next == '[' && closed && !qualified {
				if a, known := r.columns[strings.ToLower(word+column+"]")]; known {
					if r.whole && !open[len(open)-1] {
						return false
					}
					r.areas, after = append(r.areas, a), true
					i += len(column) + 1
					continue
				}
			}
			last := word
			if next == ':' {
				last = nextWord(text[i+1:])
				i += 1 + len(last)
				if last == "" || i < len(text) && (text[i] == '!' || text[i] == '(' || text[i] == '[') {
					return false
				}
			} else if !qualified && r.harmless(word, next) {
				if r.whole && next == '(' {
					name := strings.TrimPrefix(strings.ToUpper(word), "_XLFN.")
					if !readsAll[name] && !readsEach[name] {
						return false
					}
					called = readsAll[name]
				}
				continue
			}
			if next == '(' || next == '[' {
				return false
			}
			a, fixed, ok := r.area(word, last, next == ':')
			if r.whole && !open[len(open)-1] && ok && a != (area{a.left, a.top, a.left, a.top}) {
				return false
			}
			if r.whole && !ok {
				defer func(was bool) { r.inside = was }(r.inside)
				r.inside = open[len(open)-1]
			}
			switch {
			case ok && (depth == 0 || fixed && qualified):
				r.areas, after = append(r.areas, sheetArea{at, a}), true
			case r.exact && qualified:
				return false
			case ok || next == ':' || !r.read(r.names[strings.ToLower(word)], depth+1):
				return false
			}
		case strings.IndexByte(" \t\r\n+-*/^&=<>(),;{}%@", c) >= 0:
			if qualified {
				return false
			}
			if c == '(' {
				open, called = append(open, called || open[len(open)-1]), false
			} else if c == ')' {
				if open = open[:len(open)-1]; len(open) == 0 {
					return false
				}
			}
			i++
			continue
		default:
			return false
		}
		at, qualified = r.sheet, false
	}
	return !qualified
}

// harmless reports a word that reads no cell itself: a function whose
// arguments say what it reads, a number, TRUE, or the parameter of a LET.
func (r *references) harmless(word string, next byte) bool {
	upper := strings.ToUpper(word)
	passed := strings.HasPrefix(upper, "_XLETA.") // a function given as a value
	if next == '(' || passed {
		r.called = append(r.called, strings.TrimPrefix(upper, "_XLETA."))
		switch strings.TrimPrefix(strings.TrimPrefix(upper, "_XLETA."), "_XLFN.") {
		case "INDIRECT", "OFFSET":
			return false
		case "SUMIF", "AVERAGEIF":
			r.resized = true
		}
		return true
	}
	if next == '[' {
		return false
	}
	return upper == "TRUE" || upper == "FALSE" || strings.HasPrefix(upper, "_XLPM.") ||
		word[0] >= '0' && word[0] <= '9' && strings.Trim(upper, "0123456789.E") == ""
}

// area is the range from one address to another: cells, whole columns or whole
// rows. fixed reports that it does not depend on where the formula is.
func (r *references) area(from, to string, two bool) (a area, fixed, ok bool) {
	c1, r1, f1, ok1 := r.address(from)
	c2, r2, f2, ok2 := r.address(to)
	if !ok1 || !ok2 || (c1 == 0) != (c2 == 0) || (r1 == 0) != (r2 == 0) || !two && (c1 == 0 || r1 == 0) {
		return area{}, false, false
	}
	a = area{min(c1, c2), min(r1, r2), max(c1, c2), max(r1, r2)}
	if c1 == 0 {
		a.left, a.right = 1, maxColumn
	}
	if r1 == 0 {
		a.top, a.bottom = 1, maxRow
	}
	return a, f1 && f2, true
}

// address reads $B$2, a column B or a row 2; what it does not name is 0.
func (r *references) address(word string) (column, row int, fixed, ok bool) {
	fixed = true
	rest := strings.TrimPrefix(word, "$")
	dollar := len(rest) != len(word)
	letters := 0
	for ; letters < len(rest) && letters < 4 && (rest[letters]|0x20) >= 'a' && (rest[letters]|0x20) <= 'z'; letters++ {
		column = column*26 + int(rest[letters]&^0x20-'A') + 1
	}
	if letters > 0 {
		if !dollar {
			column, fixed = column+r.right, false
		}
		if column < 1 || column > maxColumn {
			return 0, 0, false, false
		}
		if letters == len(rest) {
			return column, 0, fixed, true
		}
		rest = rest[letters:]
		digits := strings.TrimPrefix(rest, "$")
		dollar, rest = len(digits) != len(rest), digits
	}
	if rest == "" || strings.Trim(rest, "0123456789") != "" {
		return 0, 0, false, false
	}
	row, err := strconv.Atoi(rest)
	if !dollar {
		row, fixed = row+r.down, false
	}
	return column, row, fixed, err == nil && row > 0 && row <= maxRow
}

// resize makes every area as large as the largest one when a function reads
// past the range it was given.
func (r *references) resize() {
	if !r.resized {
		return
	}
	width, height := 0, 0
	for _, a := range r.areas {
		width, height = max(width, a.right-a.left), max(height, a.bottom-a.top)
	}
	for i := range r.areas {
		a := &r.areas[i]
		a.right, a.bottom = min(maxColumn, a.left+width), min(maxRow, a.top+height)
	}
}

func wordByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c >= 0x80 || strings.IndexByte(`_\.$?`, c) >= 0
}

func nextWord(text string) string {
	i := 0
	for i < len(text) && wordByte(text[i]) {
		i++
	}
	return text[:i]
}

// quoted reads a text or a quoted sheet name; a doubled quote stands for one.
func quoted(text string) (literal, rest string, ok bool) {
	mark := text[:1]
	var out strings.Builder
	for text = text[1:]; ; text = text[1:] {
		part, after, found := strings.Cut(text, mark)
		if !found {
			return "", "", false
		}
		out.WriteString(part)
		if !strings.HasPrefix(after, mark) {
			return out.String(), after, true
		}
		out.WriteString(mark)
		text = after
	}
}

// definedName is a name; sheet is the place of the one sheet it belongs to, ""
// for a name of the workbook.
type definedName struct{ name, text, sheet string }

func readName(d *xml.Decoder, start xml.StartElement) (definedName, error) {
	out := definedName{name: attribute(start, "name"), sheet: attribute(start, "localSheetId")}
	if d.DecodeElement(&out.text, &start) != nil {
		return out, ErrUnreadable
	}
	out.text = strings.TrimPrefix(strings.TrimSpace(out.text), "=")
	return out, nil
}
