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
	// call gives way to the number it has after the lines.
	Cells map[string][]Cell
	// Unsure are the formulas, by their place after the lines, that tell of places in
	// a way that can't be worked out. Neither a new result nor the old one is known
	// to be right there.
	Unsure []Place
}

// Places works out what the results before must become when lines only move cells
// and take some away. Nothing else changes a result: an emptied cell and one that is
// gone are the same to a formula, but for the few of countsEmpty.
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
		text, tells, ok := placedFormula(c.formula.text, s.name, to, moved, names)
		switch {
		case !tells:
		case !ok || c.formula.get("t") != "" && c.formula.get("t") != "normal":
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
			if _, tells, _ := placedFormula(d.text, "", ref{}, nil, out); tells || slices.Contains(placeWords, name) {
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
// word may be a name of its own, or one of these names.
func placedFormula(formula, own string, at ref, moved map[string][]Moved, names map[string]bool) (text string, tells, ok bool) {
	var b strings.Builder
	ok = true
	binds := false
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
	return b.String(), tells, ok && !(tells && binds)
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
	on, address := own, argument
	if argument[0] == '\'' {
		n := quotedLen(argument)
		if n < 3 || n >= len(argument) || argument[n] != '!' {
			return "", false
		}
		on, address = strings.ReplaceAll(argument[1:n-1], "''", "'"), argument[n+1:]
	} else if n := wordLen(argument); n > 0 && n < len(argument) && argument[n] == '!' {
		on, address = argument[:n], argument[n+1:]
	}
	y, n := readSpan(address)
	if n == 0 || n != len(address) || y.Row1 > y.Row2 || y.Col1 > y.Col2 {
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
