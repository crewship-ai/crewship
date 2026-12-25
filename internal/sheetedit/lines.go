package sheetedit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// linesEntry is one run of rows or columns to put in or to take away. Its
// numbers are those the sheet has before the request.
type linesEntry struct {
	param string
	sheetproof.Lines
}

// maxLines bounds the runs of one sheet's entry.
const maxLines = 20

// lines reads the four fields of a sheet's entry and puts them in the order the
// engine takes them: rows before columns, from the end to the start, so that no
// run moves one still to come.
func (p *parser) lines(at string, in rawSheet) ([]linesEntry, error) {
	var out []linesEntry
	for _, f := range []struct {
		name    string
		columns bool
		list    []json.RawMessage
	}{{"insert_rows", false, in.InsertRows}, {"insert_columns", true, in.InsertColumns}} {
		for i, raw := range f.list {
			x := linesEntry{param: fmt.Sprintf("%s.%s[%d]", at, f.name, i)}
			var one struct {
				Before any  `json:"before"`
				Count  *int `json:"count"`
			}
			if err := strict(x.param, raw, &one); err != nil {
				return nil, err
			}
			before, ok := run(fmt.Sprint(one.Before), f.columns)
			if !ok || before.Count != 1 {
				return nil, problem(x.param+".before", "say what they go in before: a row such as 5, or a column such as C")
			}
			x.Lines = before
			if one.Count != nil {
				x.Count = *one.Count
			}
			if most := mostLines(f.columns); x.Count < 1 || x.Count > most {
				return nil, problem(x.param+".count", "1 to %d can be put in at once", most)
			}
			out = append(out, x)
		}
	}
	for _, f := range []struct {
		name    string
		columns bool
		list    []any
	}{{"delete_rows", false, in.DeleteRows}, {"delete_columns", true, in.DeleteColumns}} {
		for i, v := range f.list {
			x := linesEntry{param: fmt.Sprintf("%s.%s[%d]", at, f.name, i)}
			var ok bool
			if x.Lines, ok = run(fmt.Sprint(v), f.columns); !ok {
				return nil, problem(x.param, "rows are written 5 or 5:7, columns C or C:E")
			}
			if most := mostLines(f.columns); x.Count > most {
				return nil, problem(x.param, "at most %d can be deleted at once", most)
			}
			x.Delete = true
			out = append(out, x)
		}
	}
	if len(out) > maxLines {
		return nil, problem(at, "one sheet takes at most %d runs of rows and columns to put in or delete", maxLines)
	}
	slices.SortStableFunc(out, func(a, b linesEntry) int {
		switch {
		case a.Columns != b.Columns:
			if a.Columns {
				return 1
			}
			return -1
		case a.At != b.At:
			return b.At - a.At
		case a.Delete != b.Delete:
			if a.Delete {
				return -1
			}
			return 1
		}
		return 0
	})
	for i, a := range out {
		for _, b := range out[i+1:] { // b begins at or before a
			if a.Columns != b.Columns {
				continue
			}
			switch {
			case a.Delete && b.Delete && b.At+b.Count > a.At:
				return nil, problem(a.param, "%s are named in %s too", a.Lines, b.param)
			case !a.Delete && !b.Delete && a.At == b.At:
				return nil, problem(a.param, "%s puts something in at the same place; give one count", b.param)
			case !a.Delete && b.Delete && b.At < a.At && b.At+b.Count > a.At:
				return nil, problem(a.param, "this place is deleted by %s", b.param)
			}
		}
	}
	return out, nil
}

func mostLines(columns bool) int {
	if columns {
		return maxCols
	}
	return maxRows
}

// run reads 5, 5:7, C or C:E.
func run(s string, columns bool) (sheetproof.Lines, bool) {
	from, to, two := strings.Cut(strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(s), "$", "")), ":")
	if !two {
		to = from
	}
	number := func(s string) int {
		if columns {
			s += "1"
		} else {
			s = "A" + s
		}
		a, ok := sheetproof.ParseArea(s)
		if !ok || strings.Contains(s, ":") {
			return 0
		}
		if columns {
			return a.Col1
		}
		return a.Row1
	}
	a, b := number(from), number(to)
	return sheetproof.Lines{Columns: columns, At: a, Count: b - a + 1}, a > 0 && b >= a
}

// shifted reads the workbook as it is once its rows and columns came and went.
// The rest of the request is about that workbook.
func (r Request) shifted(ctx context.Context, base []byte) (sheetproof.Outline, map[string][]sheetproof.Moved, error) {
	book, err := sheetproof.Read(ctx, base)
	if err != nil {
		return book, nil, err
	}
	lines, entries := map[string][]sheetproof.Lines{}, map[string]sheetEntry{}
	for _, e := range r.sheets {
		if len(e.lines) == 0 {
			continue
		}
		i := slices.IndexFunc(book.Sheets, func(s sheetproof.SheetOutline) bool { return strings.EqualFold(s.Name, e.from) })
		if i < 0 || entries[book.Sheets[i].Name].param != "" {
			return book, nil, nil // Plan says what is wrong
		}
		s := book.Sheets[i]
		if s.Locks.On {
			return book, nil, locked(e.lines[0].param, "sheet %q is protected, so rows and columns can't be put in or deleted", s.Name)
		}
		if s.Hidden && (e.hidden == nil || *e.hidden) {
			return book, nil, problem(e.lines[0].param, "its sheet is hidden; show it first with hidden false")
		}
		entries[s.Name] = e
		for _, l := range e.lines {
			lines[s.Name] = append(lines[s.Name], l.Lines)
		}
	}
	if len(lines) == 0 {
		return book, nil, nil
	}
	book, moved, err := sheetproof.Shift(ctx, base, lines)
	var wrong *sheetproof.LinesError
	if errors.As(err, &wrong) {
		return book, nil, problem(entries[wrong.Sheet].lines[wrong.Index].param, "%s", wrong.Why)
	}
	return book, moved, err
}

// placeOf is where the lines m puts in stand once all of the request's did.
func placeOf(m sheetproof.Moved, all []sheetproof.Moved) sheetproof.Lines {
	out := m.Lines
	for _, x := range all {
		if x.Columns != m.Columns || x.At >= m.At {
			continue
		}
		if x.Delete {
			out.At -= x.Count
		} else {
			out.At += x.Count
		}
	}
	return out
}

// note is something lines did to a formula, a chart or a name.
type note struct {
	about int
	sheetproof.Spot
	lines sheetproof.Lines // where they are in the end
	on    *target
}

const (
	extended = iota // it takes the lines in
	leftOut         // it does not
	check           // it may mean other cells
)

// say tells of the notes by the names and places there are in the end. What the
// same request deletes or writes again is not said, except that a formula or a
// chart written again can still leave the lines out.
func (p *planner) say() {
	written := map[sheetproof.Place]any{}
	for _, s := range p.Change.Sheets {
		for _, c := range s.Cells {
			written[sheetproof.Place{Sheet: s.Name, Col: c.Col, Row: c.Row}] = c.Value
		}
	}
	var renamed []string
	for _, t := range p.kept {
		if t.before != "" && t.name() != t.before {
			renamed = append(renamed, "sheet "+strconv.Quote(t.before), "sheet "+strconv.Quote(t.name()))
		}
	}
	names := strings.NewReplacer(renamed...)
	for _, n := range p.notes {
		s := n.Spot
		if s == (sheetproof.Spot{}) {
			continue // deleted
		}
		again, reads := false, false // written again, and then with the lines
		if s.Sheet != "" {
			i := slices.IndexFunc(p.all, func(t *target) bool { return t.before == s.Sheet })
			if i < 0 || p.all[i].entry != nil && p.all[i].entry.deleted {
				continue
			}
			from := p.all[i]
			if s.Object > 0 {
				c, on := p.chart(s.Sheet, s.Object-1)
				if c == nil {
					continue
				}
				title := from.outline.Objects[s.Object-1].Title
				if c.Title != nil {
					title = *c.Title
				}
				s.What = "chart " + strconv.Quote(title) + " on sheet " + strconv.Quote(on.name())
				if again = c.DataSheet != ""; again {
					a, z := c.Data.Row1, c.Data.Row2
					if n.lines.Columns {
						a, z = c.Data.Col1, c.Data.Col2
					}
					reads = strings.EqualFold(c.DataSheet, n.on.name()) && a < n.lines.At+n.lines.Count && z >= n.lines.At
				}
			} else if s.Sheet = from.name(); s.Area.Row1 == s.Area.Row2 && s.Area.Col1 == s.Area.Col2 {
				var v any
				if v, again = written[sheetproof.Place{Sheet: s.Sheet, Col: s.Area.Col1, Row: s.Area.Row1}]; again {
					f, formula := v.(sheetproof.Formula)
					yes, sure := sheetproof.Reads(string(f), s.Sheet, n.on.name(), n.lines)
					reads = !formula || yes || !sure
				}
			}
		}
		if again && (n.about != leftOut || reads) {
			continue
		}
		if s.Object == 0 {
			s.What = names.Replace(s.What)
		}
		text := s.String()
		if s.Object > 0 {
			text = s.What
		}
		switch n.about {
		case extended:
			p.Extended = append(p.Extended, text)
		case leftOut:
			p.Short = append(p.Short, fmt.Sprintf("%s does not include the new %s of sheet %s", text, n.lines, strconv.Quote(n.on.name())))
		case check:
			p.Check = append(p.Check, text)
		}
	}
}

// chart finds a chart by where it was, and the sheet it is on afterwards.
func (p *planner) chart(sheet string, index int) (*sheetproof.Chart, *target) {
	for _, t := range p.kept {
		for i := range t.objects {
			if t.objects[i].Sheet == sheet && t.objects[i].Index == index {
				return &t.objects[i], t
			}
		}
	}
	return nil, nil
}

// lines puts rows and columns in and takes them away.
func (p *planner) lines(t *target, moved []sheetproof.Moved) error {
	if len(t.entry.lines) == 0 {
		return nil
	}
	if len(moved) != len(t.entry.lines) {
		return errors.New("sheetedit: rows and columns were not worked out")
	}
	name := t.before
	sheet := strconv.Quote(name)
	for i, m := range moved {
		param := t.entry.lines[i].param
		// The engine does this on the active sheet only.
		p.do(param, "sheet.activate", map[string]any{"sheet": name})
		l := m.Lines
		if m.Last > 0 {
			l.At = m.Last
		}
		id, key := "home.insertRows", "rows"
		if l.Columns {
			id, key = "home.insertColumns", "cols"
		}
		if l.Delete {
			id = strings.Replace(id, "insert", "delete", 1)
		}
		p.do(param, id, map[string]any{key: l.Range()})
		if l.Delete {
			p.Deleted = append(p.Deleted, m.Gone+" of sheet "+sheet)
		} else if m.Last == 0 {
			p.Inserted = append(p.Inserted, fmt.Sprintf("%d before what was %s of sheet %s", l.Count, sheetproof.Lines{Columns: l.Columns, At: l.At, Count: 1}, sheet))
		} else {
			p.Inserted = append(p.Inserted, fmt.Sprintf("%d between the list and its total, which was row %d of sheet %s", l.Count, m.At, sheet))
			p.lastItem(param, name, m)
		}
		if m.Titles != nil {
			p.do(param, "pageLayout.pageSetup", map[string]any{"sheet": name, "titleRows": m.Titles[0], "titleCols": m.Titles[1]})
		}
		for sheet, cells := range sorted(m.Written) {
			for _, c := range cells {
				v := c.Value
				if f, ok := v.(sheetproof.Formula); ok {
					v = "=" + string(f)
				}
				at := sheetproof.Area{Col1: c.Col, Row1: c.Row, Col2: c.Col, Row2: c.Row}
				p.do(param, "range.setValues", map[string]any{"range": sheetproof.Quoted(sheet, at.String()), "parse": false, "values": [][]any{{v}}})
			}
		}
		at := placeOf(m, moved)
		for _, s := range m.Extended {
			p.notes = append(p.notes, note{extended, s, at, t})
		}
		for _, s := range m.Short {
			p.notes = append(p.notes, note{leftOut, s, at, t})
		}
		for _, s := range m.Check {
			p.notes = append(p.notes, note{check, s, at, t})
		}
		t.changes.Lines = append(t.changes.Lines, m.Lines)
	}
	p.Moved = true
	return nil
}

// lastItem: the engine makes a range longer only when rows go in inside it. So
// they went in before the last item, which is put back above them here, and
// every one of the rows looks like it.
func (p *planner) lastItem(param, name string, m sheetproof.Moved) {
	was := m.Cells
	was.Row1, was.Row2 = m.Last+m.Count, m.Last+m.Count
	if m.Height > 0 {
		p.do(param, "home.rowHeight", map[string]any{"sheet": name, "rows": sheetproof.Lines{At: m.Last, Count: m.Count}.Range(), "points": m.Height})
	}
	to := m.Cells
	to.Row2 = m.Last + m.Count - 1
	p.do(param, "selection.set", map[string]any{"range": was.String()})
	p.do(param, "edit.formatPainter", map[string]any{})
	p.do(param, "edit.formatPainter", map[string]any{"apply": to.String()})
	empty := make([]any, was.Col2-was.Col1+1)
	p.do(param, "range.setValues", map[string]any{"range": sheetproof.Quoted(name, was.String()), "parse": false, "values": [][]any{empty}})
}

// sorted goes through a map in the order of its keys.
func sorted[V any](m map[string]V) func(func(string, V) bool) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return func(yield func(string, V) bool) {
		for _, k := range keys {
			if !yield(k, m[k]) {
				return
			}
		}
	}
}
