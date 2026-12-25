package sheetproof

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// placeWords are the functions that tell of places in a way Places can work out.
var placeWords = []string{"ROW", "ROWS", "COLUMN", "COLUMNS", "COUNTBLANK"}

// Places gives formulas that tell what the results before must become when lines
// only move cells: in each formula that stays and calls ROW, ROWS, COLUMN, COLUMNS
// or COUNTBLANK, the call gives way to the number it has after the lines. Written
// into the workbook before and calculated, they and all that reads them give what
// is right after the lines, and nothing else differs. A formula where a call can't be worked out is left out,
// so its result has to stay as it was, and so is one that may read a deleted cell.
func Places(ctx context.Context, before []byte, moved map[string][]Moved) (map[string][]Cell, error) {
	b, err := readBook(ctx, before)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(b.names, func(d definedName) bool { return slices.Contains(placeWords, strings.ToUpper(d.name)) }) {
		return nil, nil
	}
	freed, err := b.freed(ctx, before, moved)
	if err != nil {
		return nil, err
	}
	out := map[string][]Cell{}
	err = b.survivors(moved, func(s *sheet, was, to ref, c *cell) error {
		if c.formula == nil || c.formula.get("t") != "" || freed(s.name, was.String()) {
			return nil
		}
		if text, ok := placedFormula(c.formula.text, s.name, to, moved); ok {
			out[s.name] = append(out[s.name], Cell{Col: was.col, Row: was.row, Value: Formula(text)})
		}
		return nil
	})
	return out, err
}

// placedFormula is the formula with its calls of placeWords replaced. ok is false
// when it has none, or one that can't be worked out.
func placedFormula(formula, own string, at ref, moved map[string][]Moved) (string, bool) {
	var b strings.Builder
	found := false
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
			after := strings.TrimLeft(rest[n:], blanks)
			if n == 0 || !strings.HasPrefix(after, "(") {
				n = max(n, 1)
				break
			}
			switch strings.TrimPrefix(word, "_XLFN.") {
			case "LET", "LAMBDA":
				return "", false // a word may be a name of its own
			}
			if !slices.Contains(placeWords, word) {
				break
			}
			end := strings.IndexByte(after, ')')
			if end < 0 || i > 0 && formula[i-1] == '!' {
				return "", false
			}
			number, ok := placedCall(word, strings.Trim(after[1:end], blanks), own, at, moved)
			if !ok {
				return "", false
			}
			found = true
			b.WriteString(number)
			i += n + len(rest[n:]) - len(after) + end + 1
			continue
		}
		if n == 0 {
			return "", false
		}
		b.WriteString(rest[:n])
		i += n
	}
	return b.String(), found
}

// placedCall is what one call gives after the lines.
func placedCall(word, argument, own string, at ref, moved map[string][]Moved) (string, bool) {
	if argument == "" {
		switch word {
		case "ROW":
			return fmt.Sprintf("(%d)", at.row), true
		case "COLUMN":
			return fmt.Sprintf("(%d)", at.col), true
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
			if m.Last > 0 && y.ending(m.Last) || m.Lines.span(&y) != nil {
				return "", false
			}
		}
	}
	rows, columns = size()
	switch word {
	case "ROWS":
		return fmt.Sprintf("(%d)", rows), true
	case "COLUMNS":
		return fmt.Sprintf("(%d)", columns), true
	case "COUNTBLANK": // lines that come are empty, and so are the ones that go
		return fmt.Sprintf("(COUNTBLANK(%s)+(%d))", argument, rows*columns-before), true
	case "ROW":
		return fmt.Sprintf("(%d)", y.Row1), !y.two
	default:
		return fmt.Sprintf("(%d)", y.Col1), !y.two
	}
}
