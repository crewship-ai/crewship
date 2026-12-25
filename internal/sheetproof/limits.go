package sheetproof

import "context"

// The unpacked size of a file and the length of a request say little about the
// work they ask for, so what is built from them is counted before it is built.
const (
	// maxNodes bounds the elements of one workbook and half its attributes,
	// together. An ordinary cell takes three or four.
	maxNodes = 300_000
	// maxPrefixes bounds the namespaces one element can name.
	maxPrefixes = 64
	// maxPieces bounds the pieces one element's text comes in.
	maxPieces = 64
	// maxCopied bounds the text of formats and fonts, written out for each cell
	// format that uses them.
	maxCopied = 32 << 20
	// maxTouched bounds the cells one change writes and formats, all sheets
	// together, and the points of its charts.
	maxTouched = 200_000
	// maxAsked bounds the formats, merged areas, widths and charts of a change.
	maxAsked = 1_000
	// maxLines bounds the runs of rows and columns that come and go on a sheet;
	// each reads every formula of the workbook.
	maxLines = 20
	// maxSteps bounds work that grows with one thing times another.
	maxSteps = 50_000_000
)

func (a Area) valid() bool {
	return a.Col1 >= 1 && a.Row1 >= 1 && a.Col2 >= a.Col1 && a.Row2 >= a.Row1 && a.Col2 <= 16384 && a.Row2 <= 1048576
}

func (a Area) size() int { return (a.Col2 - a.Col1 + 1) * (a.Row2 - a.Row1 + 1) }

// bounded refuses a change that is too large before any of its areas is opened.
func (c Change) bounded() error {
	cells, asked, points := 0, len(c.Sheets), 0
	for _, s := range c.Sheets {
		cells += len(s.Cells) + len(s.Likes)
		asked += len(s.Formats) + len(s.Widths) + len(s.Merge) + len(s.Unmerge) + len(s.Charts) + len(s.Rules) + len(s.Validations)
		if len(s.Lines) > maxLines {
			return ErrTooLarge
		}
		if cells > maxTouched || asked > maxAsked {
			return ErrTooLarge
		}
		for _, w := range s.Cells {
			if !(Area{w.Col, w.Row, w.Col, w.Row}).valid() {
				return ErrTooLarge
			}
		}
		for _, l := range s.Likes {
			if !(Area{l.Col, l.Row, l.Col, l.Row}).valid() || !(Area{l.FromCol, l.FromRow, l.FromCol, l.FromRow}).valid() {
				return ErrTooLarge
			}
		}
		for _, f := range s.Formats {
			if !f.valid() || f.size() > maxTouched {
				return ErrTooLarge
			}
			if cells += f.size(); cells > maxTouched {
				return ErrTooLarge
			}
		}
		for _, list := range [][]Area{s.Merge, s.Unmerge} {
			for _, a := range list {
				if !a.valid() {
					return ErrTooLarge
				}
			}
		}
		for _, x := range s.Charts {
			if x.Sheet != "" {
				continue
			}
			if !x.Data.valid() || x.Data.size() > maxTouched {
				return ErrTooLarge
			}
			if points += x.Data.size(); points > maxTouched {
				return ErrTooLarge
			}
		}
	}
	return nil
}

// spend counts n more steps and stops the comparison when there are too many,
// or when its time is over.
func (c *comparer) spend(n int) bool {
	if c.stopped != nil {
		return false
	}
	if c.steps += n; n < 0 || c.steps > maxSteps {
		c.stopped = ErrTooLarge
		return false
	}
	if c.ctx != nil && c.ctx.Err() != nil {
		c.stopped = context.Cause(c.ctx)
	}
	return c.stopped == nil
}

// plot counts the points of charts, however many series show the same cells.
func (c *comparer) plot(a Area) bool {
	if c.points += a.size(); c.points > maxTouched && c.stopped == nil {
		c.stopped = ErrTooLarge
	}
	return c.stopped == nil
}
