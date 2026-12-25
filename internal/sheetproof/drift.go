package sheetproof

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// Drifted is a cell whose result is another one than before.
type Drifted struct {
	At       Place // after the change
	Was, Now string
	// Right is what it must give, when that is known and is not Was.
	Right string
	// Broken: it gives an error now and did not before, or nothing at all, or it
	// is no formula and holds something else.
	Broken bool
	// Timed: its formula names a function that gives another result on every
	// calculation, or a cell that does. That may be the reason, or not.
	Timed bool
}

func (d Drifted) String() string {
	switch {
	case d.Right == "":
		return fmt.Sprintf("%s from %s to %s", d.At, d.Was, d.Now)
	case d.Was == d.Now:
		return fmt.Sprintf("%s stays %s instead of %s", d.At, d.Was, d.Right)
	}
	return fmt.Sprintf("%s from %s to %s instead of %s", d.At, d.Was, d.Now, d.Right)
}

var timed = []string{"NOW", "TODAY", "RAND", "RANDBETWEEN", "RANDARRAY"}

// ofTime finds the cells shown to depend on the time or a random number.
func ofTime(ctx context.Context, file []byte) (func(sheet, ref string) bool, error) {
	return sheetresults.Depending(ctx, file, func(name string) bool {
		return slices.Contains(timed, strings.TrimPrefix(strings.ToUpper(name), "_XLFN."))
	})
}

// after is where a cell of the sheet is now, false when it went with its line.
func after(r ref, list []Moved) (ref, bool) {
	for _, m := range list {
		var stays bool
		if r, stays = m.Lines.ref(r); !stays {
			return ref{}, false
		}
	}
	return r, true
}

// goneAreas are the areas of each sheet that lines take away, as far as the sheet
// is used, where one of them holds something.
func (b *book) goneAreas(moved map[string][]Moved) map[string][]Area {
	out := map[string][]Area{}
	for _, s := range b.sheets {
		end, holds := ref{1, 1}, false
		for r, c := range s.cells {
			end = ref{max(end.col, r.col), max(end.row, r.row)}
			if _, stays := after(r, moved[s.name]); !stays && (c.formula != nil || c.value != "" || s.arrayPart(r)) {
				holds = true
			}
		}
		if !holds {
			continue
		}
		for _, columns := range []bool{false, true} {
			var list []Moved
			for _, m := range moved[s.name] {
				if m.Columns == columns {
					list = append(list, m)
				}
			}
			last := end.row
			if columns {
				last = end.col
			}
			for n := 1; n <= last; n++ {
				from := n
				for n <= last {
					if _, stays := after(ref{n, n}, list); stays {
						break
					}
					n++
				}
				if n == from {
					continue
				}
				a := Area{Col1: 1, Row1: from, Col2: end.col, Row2: n - 1}
				if columns {
					a = Area{Col1: from, Row1: 1, Col2: n - 1, Row2: end.row}
				}
				out[s.name] = append(out[s.name], a)
			}
		}
	}
	return out
}

// countsEmpty are functions that may count a cell that is empty and not one that is
// gone. What the workbook with emptied cells gives is not known to be right there.
var countsEmpty = []string{"COUNTIF", "COUNTIFS", "SUMPRODUCT"}

// counted finds the cells shown to read one the lines take away, that held
// something, and to depend on a function of countsEmpty.
func (b *book) counted(ctx context.Context, file []byte, moved map[string][]Moved) (func(sheet, ref string) bool, error) {
	var gone []sheetresults.Cell
	for _, s := range b.sheets {
		if !slices.ContainsFunc(moved[s.name], func(m Moved) bool { return m.Delete }) {
			continue
		}
		for r, c := range s.cells {
			if _, stays := after(r, moved[s.name]); !stays && (c.formula != nil || c.value != "" || s.arrayPart(r)) {
				gone = append(gone, sheetresults.Cell{Sheet: s.name, Column: r.col, Row: r.row})
			}
		}
	}
	if len(gone) == 0 {
		return func(string, string) bool { return false }, nil
	}
	reads, err := sheetresults.Naming(ctx, file, gone, b.tableColumns())
	if err != nil {
		return nil, err
	}
	counts, err := sheetresults.Depending(ctx, file, func(name string) bool { return slices.Contains(countsEmpty, strings.ToUpper(name)) })
	if err != nil {
		return nil, err
	}
	return func(sheet, ref string) bool { return reads(sheet, ref) && counts(sheet, ref) }, nil
}

// tableColumns are the columns of the tables that a formula can name plainly, as
// in Table1[Price].
func (b *book) tableColumns() []sheetresults.Column {
	var out []sheetresults.Column
	for _, s := range b.sheets {
		if s.part == nil {
			continue
		}
		for _, rel := range s.part.rels {
			if strings.TrimPrefix(rel.kind, relDoc) != "table" || b.parts[rel.target] == nil || b.parts[rel.target].doc == nil {
				continue
			}
			doc := b.parts[rel.target].doc
			a, ok := ParseArea(doc.get("ref"))
			if !ok {
				continue
			}
			if doc.get("headerRowCount") != "0" {
				a.Row1++
			}
			a.Row2 -= atoi(doc.get("totalsRowCount"))
			var list []*node
			doc.find(nsMain, "tableColumn", &list)
			if a.Row1 > a.Row2 || len(list) != a.Col2-a.Col1+1 {
				continue
			}
			for i, c := range list {
				if name := c.get("name"); !strings.ContainsAny(name, "[]#'@,:\n") {
					out = append(out, sheetresults.Column{Table: doc.get("displayName"), Name: name, Sheet: s.name, Left: a.Col1 + i, Right: a.Col1 + i, Top: a.Row1, Bottom: a.Row2})
				}
			}
		}
	}
	return out
}

// survivors gives each cell that lines leave in the workbook, with what it held
// before and where it is now, sheet by sheet and row by row.
func (b *book) survivors(moved map[string][]Moved, each func(s *sheet, was, now ref, c *cell) error) error {
	for _, s := range b.sheets {
		refs := make([]ref, 0, len(s.cells))
		for r := range s.cells {
			refs = append(refs, r)
		}
		slices.SortFunc(refs, func(x, y ref) int {
			if x.row != y.row {
				return x.row - y.row
			}
			return x.col - y.col
		})
		for _, r := range refs {
			if to, stays := after(r, moved[s.name]); stays {
				if err := each(s, r, to, s.cells[r]); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Drift finds the results that lines alone must not have changed. Both workbooks
// are calculated by the same engine: before, and after nothing but lines came and
// went. An error or a missing result that was not there is one whatever the
// formula. Any other result must be, to the last digit, what expected gives in the
// cell: the workbook before with what Places says written into it, calculated, or
// nil for the workbook before itself. So a result that had to change and did not is
// found too, and so is a formula that chooses another cell after a deletion.
//
// Left out are formulas shown to depend on the time or a random number, and those
// shown to count a deleted cell with a function that counts empty ones, too.
// Results tells of all that differ.
func Drift(ctx context.Context, before, after, expected []byte, moved map[string][]Moved) (all []Drifted, err error) {
	a, err := readBook(ctx, before)
	if err != nil {
		return nil, err
	}
	b, err := readBook(ctx, after)
	if err != nil {
		return nil, err
	}
	right := map[string]*sheet{}
	if expected != nil {
		e, err := readBook(ctx, expected)
		if err != nil {
			return nil, err
		}
		for _, s := range e.sheets {
			right[s.name] = s
		}
	}
	time, err := ofTime(ctx, before)
	if err != nil {
		return nil, err
	}
	counted, err := a.counted(ctx, before, moved)
	if err != nil {
		return nil, err
	}
	deletes := len(a.goneAreas(moved)) > 0
	now := map[string]*sheet{}
	for _, s := range b.sheets {
		now[s.name] = s
	}
	err = a.survivors(moved, func(s *sheet, was, to ref, x *cell) error {
		if now[s.name] == nil {
			return fmt.Errorf("sheet %q is gone", s.name)
		}
		y, at := now[s.name].cells[to], was.String()
		want := x
		if right[s.name] != nil {
			want = right[s.name].cells[was]
		}
		stays, fits := sameResult(x, y), sameResult(want, y)
		if stays && fits {
			return nil
		}
		d := Drifted{At: Place{s.name, to.col, to.row}}
		d.Was, d.Now = apart(x, y, (*cell).result)
		switch {
		case !stays && (y.kind() == "e" || y.kind() == "" || x.formula == nil && !s.arrayPart(was)):
			d.Broken = true
		case fits, time(s.name, at), counted(s.name, at):
			return nil
		}
		if !d.Broken && !sameResult(want, x) && (stays || !deletes) {
			_, d.Right = apart(y, want, (*cell).result)
		}
		all = append(all, d)
		return nil
	})
	return all, err
}

// arrayPart: the cell shows a part of an array formula's result.
func (s *sheet) arrayPart(r ref) bool {
	return slices.ContainsFunc(s.groups, func(g group) bool { return g.area.holds(r) })
}

// Results lists the formulas that were there before and give another result in
// the workbook after, whatever the reason: before is the workbook as it was,
// calculated by the engine, after the one saved. names are the names sheets have
// now, by the one they had; a sheet it does not have is gone. Left out are the
// cells skip names.
func Results(ctx context.Context, before, after []byte, moved map[string][]Moved, names map[string]string, skip func(Place) bool) ([]Drifted, error) {
	a, err := readBook(ctx, before)
	if err != nil {
		return nil, err
	}
	b, err := readBook(ctx, after)
	if err != nil {
		return nil, err
	}
	time, err := ofTime(ctx, before)
	if err != nil {
		return nil, err
	}
	now := map[string]*sheet{}
	for _, s := range b.sheets {
		now[s.name] = s
	}
	var all []Drifted
	err = a.survivors(moved, func(s *sheet, was, to ref, x *cell) error {
		name, stays := names[s.name]
		if x.formula == nil || !stays {
			return nil
		}
		at := Place{name, to.col, to.row}
		if now[name] == nil {
			return fmt.Errorf("sheet %q is gone", name)
		}
		y := now[name].cells[to]
		if skip(at) || sameResult(x, y) {
			return nil
		}
		d := Drifted{At: at, Timed: time(s.name, was.String())}
		d.Was, d.Now = apart(x, y, (*cell).shown)
		all = append(all, d)
		return nil
	})
	return all, err
}

// apart shows two results that differ so that it can be seen: where show gives the
// same for both, a number with all its digits and a text from where they part.
func apart(x, y *cell, show func(*cell) string) (string, string) {
	was, now := show(x), show(y)
	if was != now || x.kind() != y.kind() {
		return was, now
	}
	switch x.kind() {
	case "n":
		full := func(c *cell) string {
			n, _ := strconv.ParseFloat(strings.TrimPrefix(c.value, "n:"), 64)
			return strconv.FormatFloat(n, 'g', -1, 64)
		}
		return full(x), full(y)
	case "text":
		p, q := []rune(x.text), []rune(y.text)
		i := 0
		for i < len(p) && i < len(q) && p[i] == q[i] {
			i++
		}
		const around = 20
		part := func(r []rune) string {
			from, to := max(0, i-around), min(len(r), i+around)
			out := string(r[from:to])
			if from > 0 {
				out = "..." + out
			}
			if to < len(r) {
				out += "..."
			}
			return strconv.Quote(out)
		}
		return part(p), part(q)
	}
	return was, now
}

// shown is the result with the digits a workbook shows.
func (c *cell) shown() string {
	if c.kind() == "n" {
		if n, err := strconv.ParseFloat(strings.TrimPrefix(c.value, "n:"), 64); err == nil {
			return strconv.FormatFloat(n, 'g', 15, 64)
		}
	}
	return c.result()
}

// kind is n, b, e or text, or "" for a cell without a value.
func (c *cell) kind() string {
	if c == nil || c.value == "" {
		return ""
	}
	if kind, _, ok := strings.Cut(c.value, ":"); ok && (kind == "n" || kind == "b" || kind == "e") {
		return kind
	}
	return "text"
}

func (c *cell) result() string {
	if c.kind() == "" {
		return "nothing"
	}
	if c.kind() == "text" {
		return strconv.Quote(clipped(c.text))
	}
	return c.shows()
}

// sameResult: the same kind of result and the same value. A number may only be
// written in another way.
func sameResult(x, y *cell) bool {
	if x.kind() != y.kind() {
		return false
	}
	if x.kind() != "n" {
		return x == y || x.kind() == "" || x.value == y.value && x.text == y.text
	}
	p, errP := strconv.ParseFloat(strings.TrimPrefix(x.value, "n:"), 64)
	q, errQ := strconv.ParseFloat(strings.TrimPrefix(y.value, "n:"), 64)
	return x.value == y.value || errP == nil && errQ == nil && p == q
}
