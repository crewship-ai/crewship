package sheetproof

import (
	"context"
	"errors"
	"slices"
)

// Rewritten is a formula cell that one change both keeps and writes again.
type Rewritten struct {
	Was, Now Place
	// Formula is the one before, without "=", and Shown its result.
	Formula, Shown string
	// Value is that result as a value of its kind: a bool, a float64 or a string.
	Value any
}

// ErrNoFormula: a cell written again held no formula before.
var ErrNoFormula = errors.New("a cell without a formula")

// Rewrites finds the cells at, given by where they are after lines came and went,
// in the calculated workbook before. A cell that was no formula is ErrNoFormula.
// why says, for a person, that a result can't stand in for its formula.
func Rewrites(ctx context.Context, before []byte, moved map[string][]Moved, at []Place) (all []Rewritten, why string, err error) {
	b, err := readBook(ctx, before)
	if err != nil {
		return nil, "", err
	}
	time, err := ofTime(ctx, before)
	if err != nil {
		return nil, "", err
	}
	found := map[Place]Rewritten{}
	err = b.survivors(moved, func(s *sheet, was, now ref, c *cell) error {
		p := Place{s.name, now.col, now.row}
		if c.formula == nil || !slices.Contains(at, p) {
			return nil
		}
		x := Rewritten{Was: Place{s.name, was.col, was.row}, Now: p, Formula: c.formula.text, Shown: c.shown()}
		cell := "the formula in " + p.String()
		value, plain := c.resultValue()
		switch {
		case s.arrayPart(was):
			why = cell + " is an array formula"
		case time(s.name, was.String()):
			why = cell + " depends on the time or a random number"
		case c.kind() == "e":
			why = cell + " gives the error " + c.result()
		case !plain:
			why = cell + " gives a result that can't be held while the others are checked"
		}
		x.Value = value
		found[p] = x
		return nil
	})
	if err != nil || why != "" {
		return nil, why, err
	}
	for _, p := range at {
		x, ok := found[p]
		if !ok {
			return nil, "", ErrNoFormula
		}
		all = append(all, x)
	}
	return all, "", nil
}

// resultValue is a formula's result as a value to write; ok is false for one that
// would not be the same once written: nothing, an error, a text like a formula.
func (c *cell) resultValue() (value any, ok bool) {
	switch c.kind() {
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

// Differ finds the cells that give another result in y than in x, two calculated
// workbooks with the same cells, but for those of skip.
func Differ(ctx context.Context, x, y []byte, skip []Place) ([]Drifted, error) {
	all, err := Drift(ctx, x, y, nil, nil)
	return slices.DeleteFunc(all, func(d Drifted) bool { return slices.Contains(skip, d.At) }), err
}
