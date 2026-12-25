package sheetproof

import (
	"context"
	"strings"
)

// Reader is a formula and the cell it stands in.
type Reader struct {
	At      Place
	Formula string
}

// Readers finds for each of the cells a formula that reads it, itself or by a
// name, and that wanted accepts. A cell that no such formula reads is left out.
func Readers(ctx context.Context, file []byte, cells []Place, wanted func(cell Place, formula string) bool) (map[Place]Reader, error) {
	b, err := readBook(ctx, file)
	if err != nil {
		return nil, err
	}
	type spot struct {
		sheet string
		area  Area
	}
	reads := func(formula, own string) []spot {
		var out []spot
		_, _ = eachRef(formula, own, func(sheet string, s *span) error { // what can't be read is told elsewhere
			a := s.Area
			out = append(out, spot{sheet, Area{min(a.Col1, a.Col2), min(a.Row1, a.Row2), max(a.Col1, a.Col2), max(a.Row1, a.Row2)}})
			return nil
		})
		return out
	}
	named := map[string][]spot{}
	for _, d := range b.names {
		if !strings.HasPrefix(strings.ToLower(d.name), "_xlnm.") {
			named[strings.ToLower(d.name)] = append(named[strings.ToLower(d.name)], reads(d.text, d.sheet)...)
		}
	}
	out := map[Place]Reader{}
	for _, s := range b.sheets {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		for at, c := range s.cells {
			if c.formula == nil || c.formula.text == "" {
				continue
			}
			spots := reads(c.formula.text, s.name)
			if len(named) > 0 {
				for _, word := range words(c.formula.text) {
					spots = append(spots, named[strings.ToLower(word)]...)
				}
			}
			for _, p := range cells {
				for _, x := range spots {
					here := Place{s.name, at.col, at.row}
					if !strings.EqualFold(x.sheet, p.Sheet) || p.Col < x.area.Col1 || p.Col > x.area.Col2 || p.Row < x.area.Row1 || p.Row > x.area.Row2 || !wanted(p, c.formula.text) {
						continue
					}
					// The first in the workbook's order, whatever the order of the map.
					if was, ok := out[p]; !ok || was.At.Sheet == here.Sheet && (here.Row < was.At.Row || here.Row == was.At.Row && here.Col < was.At.Col) {
						out[p] = Reader{here, c.formula.text}
					}
					break
				}
			}
		}
	}
	return out, nil
}

// words are the parts of a formula outside quotes that could be a name.
func words(formula string) []string {
	var out []string
	for i := 0; i < len(formula); {
		if formula[i] == '"' || formula[i] == '\'' {
			i += max(1, quotedLen(formula[i:]))
			continue
		}
		if n := wordLen(formula[i:]); n > 0 {
			out = append(out, formula[i:i+n])
			i += n
			continue
		}
		i++
	}
	return out
}
