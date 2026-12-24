package sheetedit

import (
	"fmt"
	"slices"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// source is the cell a written cell takes its format from.
type source struct {
	col, row int
	above    bool
}

// neighbours gives a row written right under a table, and a column written
// right beside one, the format of the cells next to it, as a spreadsheet
// program does while a person types. Only a cell nobody formatted takes one:
//   - from above when the two cells above hold values and have one format, so
//     neither a heading nor a total row is taken for the table's body;
//   - from the left when the two cells there hold values. The number format
//     stays out then: a price beside a date is not a date.
//
// It comes before the values, so a date formula still brings its own format,
// and before the formats asked for, which win.
func (p *planner) neighbours(t *target, merged []sheetproof.Area) {
	if t.before == "" || t.hidden || t.outline.Locks.Formats {
		return
	}
	o := t.outline
	inMerged := func(col, row int) bool {
		for _, lists := range [][]sheetproof.Area{merged, o.Merged} {
			if slices.ContainsFunc(lists, func(a sheetproof.Area) bool {
				return col >= a.Col1 && col <= a.Col2 && row >= a.Row1 && row <= a.Row2
			}) {
				return true
			}
		}
		return false
	}
	writes := map[[2]int]bool{}
	for _, b := range t.entry.cells {
		for i, line := range b.values {
			for j, v := range line {
				writes[[2]int{b.col + j, b.row + i}] = v != nil
			}
		}
	}
	var cells [][2]int
	for at, value := range writes {
		if value && o.Plain(at[0], at[1]) && !inMerged(at[0], at[1]) {
			cells = append(cells, at)
		}
	}
	slices.SortFunc(cells, func(a, b [2]int) int {
		if a[1] != b[1] {
			return a[1] - b[1]
		}
		return a[0] - b[0]
	})
	old := func(col, row int) bool { return col > 0 && row > 0 && o.Holds(col, row) && !inMerged(col, row) }
	found := map[[2]int]source{}
	for _, at := range cells {
		col, row := at[0], at[1]
		left, beside := found[[2]int{col - 1, row}]
		up, under := found[[2]int{col, row - 1}]
		switch {
		case old(col-1, row) && old(col-2, row):
			found[at] = source{col - 1, row, false}
		case beside && !left.above:
			found[at] = left
		case old(col, row-1) && old(col, row-2) && o.Format(col, row-1) == o.Format(col, row-2):
			found[at] = source{col, row - 1, true}
		case under:
			found[at] = up
		}
	}
	// Cells side by side whose sources are side by side too, or one source for
	// several cells below or beside each other, are one step.
	type run struct {
		to, from sheetproof.Area
		above    bool
	}
	var runs []run
	for _, at := range cells {
		s, ok := found[at]
		if !ok || o.Bare(s.col, s.row) {
			continue
		}
		t.changes.Likes = append(t.changes.Likes, sheetproof.Like{Col: at[0], Row: at[1], FromCol: s.col, FromRow: s.row, Number: s.above})
		if n := len(runs) - 1; n >= 0 && s.above && runs[n].above {
			r := &runs[n]
			if r.to.Row1 == at[1] && r.to.Col2 == at[0]-1 && r.from.Row1 == s.row && r.from.Col2 == s.col-1 {
				r.to.Col2, r.from.Col2 = at[0], s.col
				continue
			}
		}
		cell := func(col, row int) sheetproof.Area {
			return sheetproof.Area{Col1: col, Row1: row, Col2: col, Row2: row}
		}
		runs = append(runs, run{cell(at[0], at[1]), cell(s.col, s.row), s.above})
	}
	// A new column takes its cells from one column: one step for all rows of it.
	var joined []run
	for _, r := range runs {
		i := slices.IndexFunc(joined, func(j run) bool {
			return !r.above && !j.above && j.to.Col1 == r.to.Col1 && j.from.Col1 == r.from.Col1 && j.to.Row2 == r.to.Row1-1 && j.from.Row2 == r.from.Row1-1
		})
		if i >= 0 {
			joined[i].to.Row2, joined[i].from.Row2 = r.to.Row2, r.from.Row2
			continue
		}
		joined = append(joined, r)
	}
	if len(joined) == 0 {
		return
	}
	const param = ".cells"
	p.do(t.entry.param+param, "sheet.activate", map[string]any{"sheet": t.name()})
	for _, r := range joined {
		p.do(t.entry.param+param, "selection.set", map[string]any{"range": r.from.String()})
		p.do(t.entry.param+param, "edit.formatPainter", map[string]any{})
		p.do(t.entry.param+param, "edit.formatPainter", map[string]any{"apply": r.to.String()})
		if r.above {
			p.Taken = append(p.Taken, fmt.Sprintf("%s looks like %s, number format too", sheetproof.Quoted(t.name(), r.to.String()), r.from))
			continue
		}
		p.do(t.entry.param+param, "home.numberFormat", map[string]any{"range": sheetproof.Quoted(t.name(), r.to.String()), "code": "General"})
		p.Taken = append(p.Taken, fmt.Sprintf("%s looks like %s, without its number format", sheetproof.Quoted(t.name(), r.to.String()), r.from))
	}
}
