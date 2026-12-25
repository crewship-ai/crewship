package sheetproof

import (
	"context"
	"fmt"

	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// before is where a cell of the sheet was, false when it came with a new line.
func before(r ref, list []Moved) (ref, bool) {
	for i := len(list) - 1; i >= 0; i-- {
		back := list[i].Lines
		back.Delete = !back.Delete
		var was bool
		if r, was = back.ref(r); !was {
			return ref{}, false
		}
	}
	return r, true
}

// Renewed are the cells that change writes with another result than was has in
// the same place, and the formulas of was that it writes again, by the sheets and the places of was and as plain values: what
// a formula gives in final stands for it. Both workbooks are calculated. Cells of
// new sheets and new lines have no place in was and are left out. It is nil when
// no other formula of was can tell the difference. why says, for a person, that
// a result can't stand in for its formula.
func Renewed(ctx context.Context, was, final []byte, moved map[string][]Moved, change Change) (cells map[string][]Cell, why string, err error) {
	a, err := readBook(ctx, was)
	if err != nil {
		return nil, "", err
	}
	b, err := readBook(ctx, final)
	if err != nil {
		return nil, "", err
	}
	old, now := map[string]*sheet{}, map[string]*sheet{}
	for _, s := range a.sheets {
		old[s.name] = s
	}
	for _, s := range b.sheets {
		now[s.name] = s
	}
	cells = map[string][]Cell{}
	written, changed := map[Place]bool{}, []sheetresults.Cell{}
	for _, s := range change.Sheets {
		if s.From == "" || old[s.From] == nil || now[s.Name] == nil {
			continue
		}
		for _, c := range s.Cells {
			to := ref{c.Col, c.Row}
			at, was := before(to, moved[s.From])
			if !was {
				continue
			}
			written[Place{s.From, at.col, at.row}] = true
			x, y := old[s.From].cells[at], now[s.Name].cells[to]
			same := sameResult(x, y)
			if same && (x == nil || x.formula == nil) {
				continue
			}
			// A formula written again is held even with the result it had: beside the
			// other new values the old one could give another.
			value, ok := y.plainResult()
			if !ok && why == "" {
				why = fmt.Sprintf("%s gives %s", Place{s.Name, to.col, to.row}, y.result())
			}
			cells[s.From] = append(cells[s.From], Cell{Col: at.col, Row: at.row, Value: value})
			if !same {
				changed = append(changed, sheetresults.Cell{Sheet: s.From, Column: at.col, Row: at.row})
			}
		}
	}
	if len(changed) == 0 {
		return nil, "", nil
	}
	reached, err := sheetresults.Reached(ctx, was, changed)
	if err != nil {
		return nil, "", err
	}
	for _, s := range a.sheets {
		for r, c := range s.cells {
			if c.formula != nil && !written[Place{s.name, r.col, r.row}] && reached(s.name, r.String()) {
				return cells, why, nil
			}
		}
	}
	return nil, "", nil
}

// plainResult is the result as a value to write, nil for none; ok is false for
// one that would not be the same once written: an error or a text like a formula.
func (c *cell) plainResult() (value any, ok bool) {
	switch c.kind() {
	case "":
		return nil, true
	case "n":
		n, ok := c.number()
		return n, ok
	case "b":
		return c.shows() == "TRUE", true
	case "text":
		text := c.shows()
		return text, text != "" && text[0] != '=' && text[0] != '\''
	}
	return nil, false
}
