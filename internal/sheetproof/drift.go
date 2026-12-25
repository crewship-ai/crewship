package sheetproof

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// Drifted is a formula that gives another result once lines came or went and
// nothing else was written.
type Drifted struct {
	At       Place // after the change
	Was, Now string
	// Broken: it gives an error now and did not before. Placed: it works with
	// places or empty cells on purpose, as ROW does, or reads such a formula.
	Broken, Placed bool
}

func (d Drifted) String() string { return fmt.Sprintf("%s from %s to %s", d.At, d.Was, d.Now) }

// timed are functions that give another result on every calculation, mute the
// ones that don't say which cells they read, placed those that tell of places.
var (
	timed  = []string{"NOW", "TODAY", "RAND", "RANDBETWEEN", "RANDARRAY"}
	mute   = []string{"OFFSET", "INDIRECT"}
	placed = []string{"ROW", "ROWS", "COLUMN", "COLUMNS", "CELL", "ADDRESS", "COUNTBLANK"}
)

func calls(file []byte, names []string) (func(sheet, ref string) bool, error) {
	return sheetresults.Calling(file, func(name string) bool {
		return slices.Contains(names, strings.TrimPrefix(strings.ToUpper(name), "_XLFN."))
	})
}

// Drift compares the results of a workbook before and after lines came and
// went, both calculated by the same engine. unchecked counts the formulas left
// out because they depend on the time or on chance.
func Drift(ctx context.Context, before, after []byte, moved map[string][]Moved) (all []Drifted, unchecked int, err error) {
	a, err := readBook(ctx, before)
	if err != nil {
		return nil, 0, err
	}
	b, err := readBook(ctx, after)
	if err != nil {
		return nil, 0, err
	}
	byTime, err := calls(before, timed)
	if err != nil {
		return nil, 0, err
	}
	byPlace, err := calls(before, placed)
	if err != nil {
		return nil, 0, err
	}
	unsaid, err := calls(before, mute)
	if err != nil {
		return nil, 0, err
	}
	var changing, telling []sheetresults.Cell
	for _, s := range a.sheets {
		for r := range s.cells {
			c := sheetresults.Cell{Sheet: s.name, Column: r.col, Row: r.row}
			if byTime(s.name, r.String()) {
				changing = append(changing, c)
			}
			if byPlace(s.name, r.String()) {
				telling = append(telling, c)
			}
		}
	}
	never := func(string, string) bool { return false }
	depends := func(cells []sheetresults.Cell) (func(sheet, ref string) bool, error) {
		if len(cells) == 0 {
			return never, nil
		}
		return sheetresults.Reached(ctx, before, cells)
	}
	ofTime, err := depends(changing)
	if err != nil {
		return nil, 0, err
	}
	ofPlace, err := depends(telling)
	if err != nil {
		return nil, 0, err
	}
	for _, s := range a.sheets {
		i := slices.IndexFunc(b.sheets, func(x *sheet) bool { return x.name == s.name })
		if i < 0 {
			return nil, 0, fmt.Errorf("sheet %q is gone", s.name)
		}
		var found []Drifted
		for r, c := range s.cells {
			if c.formula == nil {
				continue
			}
			to, stays := r, true
			for _, m := range moved[s.name] {
				if to, stays = m.Lines.ref(to); !stays {
					break
				}
			}
			if !stays {
				continue
			}
			at := r.String()
			if byTime(s.name, at) || ofTime(s.name, at) && !unsaid(s.name, at) {
				unchecked++
				continue
			}
			now := b.sheets[i].cells[to]
			if sameResult(c, now) {
				continue
			}
			found = append(found, Drifted{At: Place{s.name, to.col, to.row}, Was: c.result(), Now: now.result(),
				Broken: now.kind() == "e" && c.kind() != "e", Placed: byPlace(s.name, at) || ofPlace(s.name, at) && !unsaid(s.name, at)})
		}
		slices.SortFunc(found, func(x, y Drifted) int {
			if x.At.Row != y.At.Row {
				return x.At.Row - y.At.Row
			}
			return x.At.Col - y.At.Col
		})
		all = append(all, found...)
	}
	return all, unchecked, nil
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

func sameResult(x, y *cell) bool {
	if x.kind() != y.kind() {
		return false
	}
	if x.kind() != "n" {
		return x == y || x.kind() == "" || x.result() == y.result() && x.text == y.text
	}
	p, errP := strconv.ParseFloat(strings.TrimPrefix(x.value, "n:"), 64)
	q, errQ := strconv.ParseFloat(strings.TrimPrefix(y.value, "n:"), 64)
	if errP != nil || errQ != nil {
		return x.value == y.value
	}
	return math.Abs(p-q) <= max(1e-9*max(math.Abs(p), math.Abs(q)), 1e-12)
}
