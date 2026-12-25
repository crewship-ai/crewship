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
	// Broken: it gives an error now and did not before, or nothing at all, or it
	// is no formula and holds something else.
	Broken bool
	// Placed: the formula works with places or empty cells on purpose, as ROW
	// does, or names a cell that does. Its result may follow the lines.
	Placed bool
}

func (d Drifted) String() string { return fmt.Sprintf("%s from %s to %s", d.At, d.Was, d.Now) }

// timed are functions that give another result on every calculation, placed
// those that tell of places.
var (
	timed  = []string{"NOW", "TODAY", "RAND", "RANDBETWEEN", "RANDARRAY"}
	placed = []string{"ROW", "ROWS", "COLUMN", "COLUMNS", "CELL", "ADDRESS", "COUNTBLANK"}
)

func depending(ctx context.Context, file []byte, names []string) (func(sheet, ref string) bool, error) {
	return sheetresults.Depending(ctx, file, func(name string) bool {
		return slices.Contains(names, strings.TrimPrefix(strings.ToUpper(name), "_XLFN."))
	})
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
			to, stays := r, true
			for _, m := range moved[s.name] {
				if to, stays = m.Lines.ref(to); !stays {
					break
				}
			}
			if stays {
				if err := each(s, r, to, s.cells[r]); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Drift compares the results of two workbooks, both calculated by the same
// engine: before, and after nothing but lines came and went. An error or a
// missing result that was not there is Broken whatever the formula. Any other
// result must be the same to the last digit, unless the formula is shown to
// depend on the time or a random number; unchecked counts those. What can't be
// shown is compared like the rest.
func Drift(ctx context.Context, before, after []byte, moved map[string][]Moved) (all []Drifted, unchecked int, err error) {
	a, err := readBook(ctx, before)
	if err != nil {
		return nil, 0, err
	}
	b, err := readBook(ctx, after)
	if err != nil {
		return nil, 0, err
	}
	ofTime, err := depending(ctx, before, timed)
	if err != nil {
		return nil, 0, err
	}
	ofPlace, err := depending(ctx, before, placed)
	if err != nil {
		return nil, 0, err
	}
	now := map[string]*sheet{}
	for _, s := range b.sheets {
		now[s.name] = s
	}
	err = a.survivors(moved, func(s *sheet, was, to ref, x *cell) error {
		if now[s.name] == nil {
			return fmt.Errorf("sheet %q is gone", s.name)
		}
		y, at := now[s.name].cells[to], was.String()
		d := Drifted{At: Place{s.name, to.col, to.row}, Was: x.result(), Now: y.result()}
		time := ofTime(s.name, at)
		if x.formula != nil && time {
			unchecked++
		}
		switch {
		case sameResult(x, y):
			return nil
		case y.kind() == "e" || y.kind() == "", x.formula == nil && !s.arrayPart(was):
			d.Broken = true
		case ofPlace(s.name, at):
			d.Placed = true
		case time:
			return nil
		}
		all = append(all, d)
		return nil
	})
	return all, unchecked, err
}

// arrayPart: the cell shows a part of an array formula's result.
func (s *sheet) arrayPart(r ref) bool {
	return slices.ContainsFunc(s.groups, func(g group) bool { return g.area.holds(r) })
}

// Results lists the formulas that were there before and give another result in
// the workbook after, whatever the reason: before is the workbook as it was,
// calculated by the engine, after the one saved. names are the names sheets have
// now, by the one they had; a sheet it does not have is gone. Left out are
// formulas shown to depend on the time or a random number, and cells skip names.
func Results(ctx context.Context, before, after []byte, moved map[string][]Moved, names map[string]string, skip func(Place) bool) ([]Drifted, error) {
	a, err := readBook(ctx, before)
	if err != nil {
		return nil, err
	}
	b, err := readBook(ctx, after)
	if err != nil {
		return nil, err
	}
	ofTime, err := depending(ctx, before, timed)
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
		if x.formula == nil || !stays || ofTime(s.name, was.String()) {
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
		if d := (Drifted{At: at, Was: x.shown(), Now: y.shown()}); d.Was != d.Now {
			all = append(all, d)
		}
		return nil
	})
	return all, err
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
