package sheetproof

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// placeWords are the functions that tell of places in a way Places can work out.
var placeWords = []string{"ROW", "ROWS", "COLUMN", "COLUMNS", "COUNTBLANK"}

// Expected is what to write into the workbook before lines so that it gives, when
// calculated, what every formula that stays must give after them.
type Expected struct {
	// Empty are the areas that go and hold something, by sheet: a formula must
	// give what it gives without them.
	Empty map[string][]Area
	// Cells are the formulas that call ROW, ROWS, COLUMN, COLUMNS or COUNTBLANK. The
	// call gives way to the number it has after the lines. So does a COUNTIF of one
	// range that loses cells: emptied ones may still count.
	Cells map[string][]Cell
	// Unsure are the formulas, by their place after the lines, that tell of places in
	// a way that can't be worked out. Neither a new result nor the old one is known
	// to be right there.
	Unsure []Place
}

// Places works out what the results before must become when lines only move cells
// and take some away. Nothing else changes a result: an emptied cell and one that is
// gone are the same to a formula. One that counts empty cells some other way gives
// more here than after the lines, and is found to differ.
func Places(ctx context.Context, before []byte, moved map[string][]Moved) (Expected, error) {
	b, err := readBook(ctx, before)
	if err != nil {
		return Expected{}, err
	}
	out := Expected{Empty: b.goneAreas(moved), Cells: map[string][]Cell{}}
	names := b.placeNames()
	err = b.survivors(moved, func(s *sheet, was, to ref, c *cell) error {
		if c.formula == nil {
			return nil
		}
		plain := c.formula.get("t") == "" || c.formula.get("t") == "normal"
		text, tells, ok := placedFormula(c.formula.text, s.name, to, moved, names, plain)
		switch {
		case !tells:
		case !ok || !plain:
			out.Unsure = append(out.Unsure, Place{s.name, to.col, to.row})
		default:
			out.Cells[s.name] = append(out.Cells[s.name], Cell{Col: was.col, Row: was.row, Value: Formula(text)})
		}
		return nil
	})
	return out, err
}

// placeNames are the defined names, in upper case, that tell of places: one that
// calls such a function or uses another one of them, and one called like it.
func (b *book) placeNames() map[string]bool {
	out := map[string]bool{}
	for more := true; more; {
		more = false
		for _, d := range b.names {
			name := strings.ToUpper(d.name)
			if out[name] {
				continue
			}
			if _, tells, _ := placedFormula(d.text, "", ref{}, nil, out, false); tells || slices.Contains(placeWords, name) {
				out[name], more = true, true
			}
		}
	}
	return out
}

// A call of CELL tells of a place when it asks for one, or does not say in plain
// text what it asks for.
var cellTells = regexp.MustCompile(`(?i)^\(\s*"(?:col|row|address)"`)
var cellAsks = regexp.MustCompile(`^\(\s*"[^"]*"\s*[,)]`)

// placedFormula is the formula with its calls of placeWords replaced. tells is
// false when nothing in it tells of a place. ok is false when something does that
// can't be worked out: a call that is not plain, one beside LET or LAMBDA, where a
// word may be a name of its own, or one of these names. counts also takes the cells that
// go out of a COUNTIF, where that can be done; elsewhere the call stays as it is.
func placedFormula(formula, own string, at ref, moved map[string][]Moved, names map[string]bool, counts bool) (text string, tells, ok bool) {
	var b strings.Builder
	ok = true
	binds, counted := false, false
	for i := 0; i < len(formula); {
		rest := formula[i:]
		n := 0
		switch rest[0] {
		case '"', '\'':
			n = quotedLen(rest)
		case '[':
			n = bracketLen(rest)
		default:
			n = wordLen(rest)
			word := strings.ToUpper(rest[:n])
			if n == 0 {
				n = 1
				break
			}
			if names[word] {
				tells, ok = true, false
			}
			after := strings.TrimLeft(rest[n:], blanks)
			if !strings.HasPrefix(after, "(") {
				break
			}
			switch strings.TrimPrefix(word, "_XLFN.") {
			case "LET", "LAMBDA":
				binds = true
			case "CELL":
				if cellTells.MatchString(after) || !cellAsks.MatchString(after) {
					tells, ok = true, false
				}
			}
			if counts && (word == "COUNTIF" || word == "COUNTIFS") {
				if text, size := countedCall(word, after, own, moved, names); size > 0 && (i == 0 || formula[i-1] != '!') {
					counted = true
					b.WriteString(text)
					i += n + len(rest[n:]) - len(after) + size
					continue
				}
			}
			if !slices.Contains(placeWords, word) {
				break
			}
			tells = true
			end := strings.IndexByte(after, ')')
			if end < 0 || i > 0 && formula[i-1] == '!' {
				return "", true, false
			}
			number, plain := placedCall(word, strings.Trim(after[1:end], blanks), own, at, moved)
			if !plain {
				return "", true, false
			}
			b.WriteString(number)
			i += n + len(rest[n:]) - len(after) + end + 1
			continue
		}
		if n == 0 {
			return "", tells, false // it can't be read to its end
		}
		b.WriteString(rest[:n])
		i += n
	}
	if !tells && binds {
		return "", false, ok
	}
	return b.String(), tells || counted, ok && !(tells && binds)
}

// countedCall is a COUNTIF of one range and one condition without the cells that
// go: what the emptied ones add is taken off, whatever the condition is. rest
// starts with its bracket, size is how much of rest the call takes, 0 when it is
// not such a call, loses nothing, or can't be read.
func countedCall(word, rest, own string, moved map[string][]Moved, names map[string]bool) (text string, size int) {
	depth, comma, end := 0, 0, 0
	for i := 0; i < len(rest) && end == 0; {
		n := 1
		switch rest[i] {
		case '"', '\'':
			n = quotedLen(rest[i:])
		case '[':
			n = bracketLen(rest[i:])
		case '{', '}':
			return "", 0
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				end = i
			}
		case ',':
			if depth == 1 {
				if comma > 0 {
					return "", 0
				}
				comma = i
			}
		}
		if n == 0 {
			return "", 0
		}
		i += n
	}
	if comma == 0 || end == 0 {
		return "", 0
	}
	address, condition := strings.Trim(rest[1:comma], blanks), rest[comma+1:end]
	// A condition that is worked out may tell of a place or count itself.
	if strings.Contains(inQuotes.ReplaceAllString(condition, ""), "(") {
		return "", 0
	}
	for rest := inQuotes.ReplaceAllString(condition, " "); rest != ""; {
		n := max(wordLen(rest), 1)
		if names[strings.ToUpper(rest[:n])] {
			return "", 0
		}
		rest = rest[n:]
	}
	on, y, ok := plainSpan(address, own)
	if !ok || y.rows || y.cols {
		return "", 0 // a whole row or column is as long as before
	}
	prefix := address[:strings.LastIndexByte(address, '!')+1]
	gone := goneParts(y.Area, movedOn(moved, on))
	if len(gone) == 0 {
		return "", 0
	}
	text = "(" + word + rest[:end+1]
	for _, a := range gone {
		text += "-" + word + "(" + prefix + a.String() + "," + condition + ")"
	}
	return text + ")", end + 1
}

// goneParts are the parts of an area that lines take away; none when rows and
// columns both do, or there are too many.
func goneParts(a Area, list []Moved) []Area {
	var out []Area
	for _, columns := range []bool{false, true} {
		before := len(out)
		for _, r := range goneRuns(list, columns) {
			part := a
			if columns {
				part.Col1, part.Col2 = max(a.Col1, r[0]), min(a.Col2, r[1])
			} else {
				part.Row1, part.Row2 = max(a.Row1, r[0]), min(a.Row2, r[1])
			}
			if part.Col1 <= part.Col2 && part.Row1 <= part.Row2 {
				out = append(out, part)
			}
		}
		if columns && before > 0 && len(out) > before || len(out) > maxCountedParts {
			return nil
		}
	}
	return out
}

const maxCountedParts = 20 // calls more in one formula

// goneRuns are the rows or columns that a list of lines takes away, first and
// last, by the numbers they had before all of them. Each deletion is followed
// back through the lines before it, so the length of the sheet does not matter.
func goneRuns(list []Moved, columns bool) [][2]int {
	var out [][2]int
	for i, m := range list {
		if m.Columns != columns || !m.Delete {
			continue
		}
		runs := [][2]int{{m.At, m.At + m.Count - 1}}
		for k := i - 1; k >= 0; k-- {
			l := list[k]
			if l.Columns != columns {
				continue
			}
			var was [][2]int
			for _, r := range runs {
				if r[0] < l.At {
					was = append(was, [2]int{r[0], min(r[1], l.At-1)})
				}
				from, by := l.At, l.Count
				if !l.Delete { // the lines put in there were not there before
					from, by = l.At+l.Count, -l.Count
				}
				if r[1] >= from {
					was = append(was, [2]int{max(r[0], from) + by, r[1] + by})
				}
			}
			runs = was
		}
		out = append(out, runs...)
	}
	slices.SortFunc(out, func(x, y [2]int) int { return x[0] - y[0] })
	var joined [][2]int
	for _, r := range out {
		if n := len(joined); n > 0 && r[0] <= joined[n-1][1]+1 {
			joined[n-1][1] = max(joined[n-1][1], r[1])
			continue
		}
		joined = append(joined, r)
	}
	return joined
}

func movedOn(moved map[string][]Moved, sheet string) []Moved {
	for name, list := range moved {
		if strings.EqualFold(name, sheet) {
			return list
		}
	}
	return nil
}

// plainSpan reads one reference and the sheet it is on.
func plainSpan(text, own string) (string, span, bool) {
	on, address := own, text
	if text == "" {
		return "", span{}, false
	}
	if text[0] == '\'' {
		n := quotedLen(text)
		if n < 3 || n >= len(text) || text[n] != '!' {
			return "", span{}, false
		}
		on, address = strings.ReplaceAll(text[1:n-1], "''", "'"), text[n+1:]
	} else if n := wordLen(text); n > 0 && n < len(text) && text[n] == '!' {
		on, address = text[:n], text[n+1:]
	}
	y, n := readSpan(address)
	return on, y, n > 0 && n == len(address) && y.Row1 <= y.Row2 && y.Col1 <= y.Col2
}

// placedCall is what one call gives after the lines.
func placedCall(word, argument, own string, at ref, moved map[string][]Moved) (string, bool) {
	if argument == "" {
		switch word {
		case "ROW":
			return strconv.Itoa(at.row), true
		case "COLUMN":
			return strconv.Itoa(at.col), true
		}
		return "", false
	}
	on, y, ok := plainSpan(argument, own)
	if !ok {
		return "", false
	}
	size := func() (rows, columns int) { return y.Row2 - y.Row1 + 1, y.Col2 - y.Col1 + 1 }
	rows, columns := size()
	before := rows * columns
	for name, list := range moved {
		if !strings.EqualFold(name, on) {
			continue
		}
		for _, m := range list {
			if m.Lines.span(&y) != nil {
				return "", false
			}
		}
	}
	rows, columns = size()
	switch word {
	case "ROWS":
		return strconv.Itoa(rows), true
	case "COLUMNS":
		return strconv.Itoa(columns), true
	case "COUNTBLANK": // lines that come are empty, and so are the ones that go
		return fmt.Sprintf("(COUNTBLANK(%s)+(%d))", argument, rows*columns-before), true
	case "ROW":
		if y.two { // as many numbers, from another row on
			return fmt.Sprintf("ROW(A%d:A%d)", y.Row1, y.Row2), rows*columns == before
		}
		return strconv.Itoa(y.Row1), true
	default:
		if y.two {
			return fmt.Sprintf("COLUMN(%s1:%s1)", ColumnName(y.Col1), ColumnName(y.Col2)), rows*columns == before
		}
		return strconv.Itoa(y.Col1), true
	}
}
