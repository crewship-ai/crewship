package sheetproof

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

// Filter is the filter of a sheet after the change, in place of the one it had.
type Filter struct {
	// Off: the sheet has none.
	Off bool
	// Area is the filtered list, its first row the headings.
	Area
	// Show are the columns that pick rows; the others show all.
	Show []Shown
	// Ref is the caller's name for it, see Difference.Ref.
	Ref string
}

// Shown picks the rows whose cell in the column holds one of the values: a
// string or a whole float64. Blanks picks empty cells too.
type Shown struct {
	Col    int
	Values []any
	Blanks bool
}

// Sort puts the rows of an area into the order of its keys, the first key
// first. Rows with equal keys keep their order; empty cells come last.
type Sort struct {
	Area
	Header   bool   // the first row stays where it is
	Language string // empty requires agreement across programs
	Keys     []SortKey
	Ref      string
}

// SortKey is one column to sort by.
type SortKey struct {
	Col  int
	Desc bool
}

// rows are the ones that change places, or that a filter can hide.
func (s Sort) rows() Area {
	a := s.Area
	if s.Header {
		a.Row1++
	}
	return a
}

// arranged makes x what it is after the sort and the filter asked for, so that
// everything is compared with that. False: it said why there is no such thing.
func (c *comparer) arranged(where string, x, y *sheet, want Sheet) bool {
	if want.Sort != nil {
		if !want.Sort.valid() || !c.spend(want.Sort.size()) {
			c.add(where, "no such cells to sort")
			return false
		}
		if !c.onlyArranges() {
			c.ask(want.Sort.Ref, where, errSortAlone.Error())
			return false
		}
		order, err := c.a.sorted(x, *want.Sort)
		if err == nil {
			err = c.a.reorder(x, *want.Sort, order)
		}
		if err == nil && !sameOrder(x, y, *want.Sort) {
			err = errors.New("the engine puts these rows into another order than the one worked out here, so nothing is certain about it")
		}
		if err != nil {
			c.ask(want.Sort.Ref, where, err.Error())
			return false
		}
	}
	if want.Filter != nil {
		if err := c.filtered(x, y, want); err != nil {
			c.ask(want.Filter.Ref, where, err.Error())
			return false
		}
	}
	return true
}

var errSortAlone = errors.New("sorting moves cells, so nothing but filters can change in the same call; sort in a call of its own")

// onlyArranges: the change sorts and filters, and does nothing else.
func (c *comparer) onlyArranges() bool {
	if len(c.change.Sheets) != len(c.a.sheets) {
		return false
	}
	for i, s := range c.change.Sheets {
		if s.From != c.a.sheets[i].name || s.Name != s.From || s.Hidden != nil || s.Freeze != nil || s.TabColor != nil || s.Print != nil || s.ChangesCharts ||
			len(s.Rules)+len(s.Validations)+len(s.Lines)+len(s.Cells)+len(s.Likes)+len(s.Formats)+len(s.Widths)+len(s.Merge)+len(s.Unmerge) > 0 {
			return false
		}
	}
	return true
}

func sameOrder(x, y *sheet, s Sort) bool {
	a := s.rows()
	for _, k := range s.Keys {
		for row := a.Row1; row <= a.Row2; row++ {
			old, now := x.cells[ref{k.Col, row}], y.cells[ref{k.Col, row}]
			if old == nil {
				old = &cell{}
			}
			if now == nil {
				now = &cell{}
			}
			if old.value != now.value {
				return false
			}
		}
	}
	return true
}

// sorted works out which row goes where: order[i] is the row that comes to the
// i-th place. It refuses a sort that would change what anything else means.
func (b *book) sorted(s *sheet, q Sort) ([]int, error) {
	a := q.rows()
	if a.Row2 <= a.Row1 {
		return nil, errors.New("at least two rows below the heading are needed to sort")
	}
	if len(q.Keys) == 0 {
		return nil, errors.New("say which column to sort by")
	}
	used := map[int]bool{}
	for _, k := range q.Keys {
		if k.Col < a.Col1 || k.Col > a.Col2 || used[k.Col] {
			return nil, fmt.Errorf("column %s is named twice or is not in %s", ColumnName(k.Col), q.Area)
		}
		used[k.Col] = true
	}
	if err := b.sortable(s, a); err != nil {
		return nil, err
	}
	if err := s.wholeList(q, a); err != nil {
		return nil, err
	}
	return s.order(q, a)
}

// wholeList refuses a range that would tear a list apart, and a heading taken
// for a row.
func (s *sheet) wholeList(q Sort, a Area) error {
	filled := func(col, row int) bool {
		c := s.cells[ref{col, row}]
		return c != nil && (c.value != "" || c.formula != nil)
	}
	for _, col := range []int{a.Col1 - 1, a.Col2 + 1} {
		for row := a.Row1; row <= a.Row2; row++ {
			if filled(col, row) {
				return fmt.Errorf("%s stands right beside the range and would stay where it is; sort the whole list, with every column", ref{col, row})
			}
		}
	}
	first := q.Row1
	text := func(col, row int) bool {
		c := s.cells[ref{col, row}]
		return c != nil && c.value != "" && !strings.HasPrefix(c.value, "n:")
	}
	if !q.Header {
		// A name over numbers is a heading.
		for col := q.Col1; col <= q.Col2; col++ {
			numbers, texts := false, false
			for row := first + 1; row <= q.Row2; row++ {
				texts = texts || text(col, row)
				numbers = numbers || filled(col, row) && !text(col, row)
			}
			if text(col, first) && numbers && !texts {
				return fmt.Errorf("%s holds a text over numbers, so row %d looks like a heading; give header true, or leave that row out", ref{col, first}, first)
			}
		}
		return nil
	}
	for col := q.Col1; col <= q.Col2; col++ {
		if text(col, first) {
			return nil // years may be headings beside it
		}
	}
	return fmt.Errorf("row %d holds no text, so it does not look like a heading; give header false if it is a row like the others", first)
}

var (
	readsAround = regexp.MustCompile(`(?i)(^|[^A-Z0-9_.])(OFFSET|CELL|INDIRECT|FORMULATEXT)\s*\(`)
	readsPlace  = regexp.MustCompile(`(?i)(^|[^A-Z0-9_.])(ROWS?|COLUMNS?)\s*\(`)
)

// sortable refuses what a sort of these rows would leave behind or change.
func (b *book) sortable(s *sheet, a Area) error {
	plain := b.withoutAside()
	if why := plain.unplain(); why != "" {
		if name := oddNames[why]; name != "" {
			why = name
		}
		return errors.New("this workbook holds " + why + ", so its rows can't be sorted safely")
	}
	if err := plain.known(); err != nil {
		return err
	}
	for _, n := range s.rest["mergeCells"] {
		for _, k := range n.kids {
			if m, ok := ParseArea(k.get("ref")); !ok || m.meets(a) {
				return fmt.Errorf("%s is a merged area in the range; split it first", k.get("ref"))
			}
		}
	}
	if _, whole, _, ok := b.guarded(s); !ok || slices.ContainsFunc(whole, a.meets) {
		return errors.New("the range belongs to a table, which can't be sorted here")
	}
	for _, r := range s.part.rels {
		if strings.TrimPrefix(r.kind, relDoc) != "comments" {
			continue
		}
		for _, k := range b.parts[r.target].doc.child("commentList").list() {
			if at, ok := parseRef(k.get("ref")); !ok || a.holds(at) {
				return fmt.Errorf("%s has a note, which would stay where it is", k.get("ref"))
			}
		}
	}
	for _, x := range b.sheets {
		for _, n := range x.rest["hyperlinks"] {
			for _, k := range n.kids {
				if at, ok := ParseArea(k.get("ref")); x == s && (!ok || at.meets(a)) {
					return fmt.Errorf("%s has a link, which would stay where it is", k.get("ref"))
				}
				into := false
				if to := strings.TrimPrefix(k.get("location"), "#"); to != "" {
					_, err := eachRef(to, x.name, func(sheet string, y *span) error {
						into = into || strings.EqualFold(sheet, s.name) && y.tidy().meets(a)
						return nil
					})
					if err != nil || into {
						return fmt.Errorf("the link in %s leads to %s, where another row would be", Quoted(x.name, k.get("ref")), to)
					}
				}
			}
		}
	}
	height := func(r int) (string, bool) {
		x := s.rows[r]
		if x == nil {
			return "", true
		}
		return x.height, !x.styled && !strings.Contains(x.attrs, "outlineLevel") && !strings.Contains(x.attrs, "collapsed")
	}
	same, _ := height(a.Row1)
	for r := a.Row1; r <= a.Row2; r++ {
		if s.hides(false, r) {
			return fmt.Errorf("row %d is hidden, by a filter or by hand; show it first, or rows would be mixed up", r)
		}
		if h, plain := height(r); !plain || h != same {
			return fmt.Errorf("row %d has a height, a format or a group of its own, which would stay where it is", r)
		}
	}
	for col := a.Col1; col <= a.Col2; col++ {
		if s.hides(true, col) {
			return fmt.Errorf("column %s is hidden; show it first", ColumnName(col))
		}
	}
	_, objects, why := b.drawing(s)
	if why != "" {
		return errors.New(why)
	}
	for _, o := range objects {
		if at, ok := covers(o); !ok || at.meets(a) {
			return errors.New("a chart or picture lies over the range and would stay where it is; move it first")
		}
	}
	return b.readers(s, a)
}

// covers is the area a drawing object lies over, as far as it says.
func covers(o *node) (Area, bool) {
	var out Area
	for _, k := range o.kids {
		if k.space != nsDraw || k.name != "from" && k.name != "to" {
			continue
		}
		at := ref{}
		for _, f := range k.kids {
			n, err := strconv.Atoi(f.text)
			switch {
			case err != nil || n < 0:
				return out, false
			case f.name == "col":
				at.col = n + 1
			case f.name == "row":
				at.row = n + 1
			}
		}
		if at.col == 0 || at.row == 0 {
			return out, false
		}
		if k.name == "from" {
			out = Area{at.col, at.row, max(out.Col2, at.col), max(out.Row2, at.row)}
		} else {
			out.Col2, out.Row2 = at.col, at.row
		}
	}
	return out, out.valid()
}

// tidy is the area of a reference, also of one written backwards.
func (s span) tidy() Area {
	return Area{min(s.Col1, s.Col2), min(s.Row1, s.Row2), max(s.Col1, s.Col2), max(s.Row1, s.Row2)}
}

// readers refuses whatever reads the rows from elsewhere and could depend on their
// order, and formulas in them that read anything but their own row.
func (b *book) readers(s *sheet, a Area) error {
	// reads: the text names cells of the range. loose: it names a row that
	// would move with the formula.
	reads := func(text, own string) (hit, loose bool, err error) {
		_, err = eachRef(text, own, func(sheet string, x *span) error {
			hit = hit || strings.EqualFold(sheet, s.name) && x.tidy().meets(a)
			loose = loose || !x.cols && !(x.fixed[1] && (x.fixed[3] || !x.two))
			return nil
		})
		return hit, loose, err
	}
	for _, x := range b.sheets {
		for _, g := range x.groups {
			if g.cells != nil || x == s && g.area.meets(a) {
				return errors.New("this workbook holds a formula shared by several cells, so its rows can't be sorted safely")
			}
		}
		refs := make([]ref, 0, len(x.cells))
		for r, c := range x.cells {
			if c.formula != nil {
				refs = append(refs, r)
			}
		}
		slices.SortFunc(refs, func(p, q ref) int { return cmp.Or(p.row-q.row, p.col-q.col) })
		for _, r := range refs {
			text, at := x.cells[r].formula.text, Quoted(x.name, r.String())
			if readsAround.MatchString(text) {
				return fmt.Errorf("the formula in %s finds its cells by itself (=%s), so it can't be told whether it reads the range", at, text)
			}
			if x == s && a.holds(r) {
				if readsPlace.MatchString(text) {
					return fmt.Errorf("the formula in %s depends on the place it stands in (=%s)", at, text)
				}
				if _, err := ownRow(text, s, a, r, 0); err != nil {
					return fmt.Errorf("the formula in %s %w (=%s)", at, err, text)
				}
				continue
			}
			hit, _, err := reads(text, x.name)
			if err == nil && hit {
				err = b.anyOrderOf(text, x.name, s, a)
			}
			if err != nil {
				return fmt.Errorf("the formula in %s reads the range (=%s), so sorting could change what it means; a total, a count or an exact lookup over all of its rows would not stand in the way", at, text)
			}
		}
		if err := b.rules(s, x, a, reads); err != nil {
			return err
		}
		p, objects, why := b.drawing(x)
		if why != "" {
			return errors.New(why)
		}
		for _, o := range objects {
			chart := b.chartOf(p, o)
			if chart == nil {
				continue
			}
			var list []*node
			chart.doc.find(nsChart, "f", &list)
			shows := false
			for _, f := range list {
				hit, _, err := reads(f.text, "")
				if err != nil {
					return fmt.Errorf("a chart on sheet %s can't be read", strconv.Quote(x.name))
				}
				shows = shows || hit
			}
			if shows {
				if err := anyOrderChart(list, s, a); err != nil {
					return fmt.Errorf("a chart on sheet %s %w", strconv.Quote(x.name), err)
				}
			}
		}
	}
	for _, d := range b.names {
		if name := strings.ToLower(d.name); name == "_xlnm.print_area" || name == "_xlnm.print_titles" || name == "_xlnm._filterdatabase" {
			continue
		}
		hit, loose, err := reads(d.text, "")
		if err != nil || hit {
			return fmt.Errorf("the name %s reads the range, or can't be read", strconv.Quote(d.name))
		}
		// Such a name reads another cell from another row, and names use names,
		// so it doesn't matter which sheet it is about or who uses it.
		if builtIn := strings.HasPrefix(strings.ToLower(d.name), "_xlnm."); !builtIn && (loose || readsAround.MatchString(d.text) || readsPlace.MatchString(d.text)) {
			return fmt.Errorf("the name %s (=%s) depends on the row it is used in, so formulas could read other cells after sorting; write its rows with $", strconv.Quote(d.name), d.text)
		}
	}
	return nil
}

// rules refuses conditional formats and validations that belong to some of the
// rows only, or that read other rows.
func (b *book) rules(s, x *sheet, a Area, reads func(string, string) (bool, bool, error)) error {
	names := map[string]string{"conditionalFormatting": "conditional format", "dataValidations": "data validation"}
	for _, name := range []string{"conditionalFormatting", "dataValidations"} {
		for _, n := range x.rest[name] {
			owners := []*node{n}
			if name == "dataValidations" {
				owners = n.kids
			}
			for _, k := range owners {
				bad := fmt.Errorf("the %s of %s belongs to some of the rows, or reads others, and would stay where it is", names[name], Quoted(x.name, k.get("sqref")))
				meets, first := false, 0
				for _, part := range strings.Fields(k.get("sqref")) {
					at, ok := ParseArea(part)
					if !ok {
						return bad
					}
					if first == 0 || at.Row1 < first {
						first = at.Row1
					}
					if x == s && at.meets(a) {
						if meets = true; at.Row1 > a.Row1 || at.Row2 < a.Row2 {
							return bad
						}
					}
				}
				var list []*node
				for _, f := range []string{"formula", "formula1", "formula2"} {
					k.find(nsMain, f, &list)
				}
				check := func(f *node) error {
					if readsAround.MatchString(f.text) || meets && readsPlace.MatchString(f.text) {
						return bad
					}
					if !meets {
						if hit, _, err := reads(f.text, x.name); err != nil || hit {
							return bad
						}
						return nil
					}
					// Written for the first row it applies to, it reads that row.
					_, err := eachRef(f.text, x.name, func(sheet string, y *span) error {
						own := strings.EqualFold(sheet, s.name)
						fixed := y.cols || y.fixed[1] && (y.fixed[3] || !y.two)
						if own && !y.cols && !y.fixed[1] && y.Row1 == first && y.Row2 == first && (!y.two || !y.fixed[3]) && y.tidy().Col1 >= a.Col1 && y.tidy().Col2 <= a.Col2 {
							return nil
						}
						if !fixed || own && y.tidy().meets(a) {
							return bad
						}
						return nil
					})
					if err != nil {
						return bad
					}
					return nil
				}
				for _, f := range list {
					if err := check(f); err != nil {
						return err
					}
				}
				if err := b.thresholds(k, check); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// ownRow is a formula of the range by rows further down. It may read its own
// row of the range, and cells outside whose row is fixed.
func ownRow(formula string, s *sheet, a Area, at ref, by int) (string, error) {
	return eachRef(formula, s.name, func(sheet string, x *span) error {
		own := strings.EqualFold(sheet, s.name)
		fixed := x.cols || x.fixed[1] && (x.fixed[3] || !x.two)
		switch {
		case own && !x.cols && !x.rows && !x.fixed[1] && !x.fixed[3] && x.Row1 == at.row && x.Row2 == at.row && x.tidy().Col1 >= a.Col1 && x.tidy().Col2 <= a.Col2:
			x.Row1 += by
			x.Row2 += by
			return nil
		case own && x.tidy().meets(a):
			return errors.New("reads other rows of the range")
		case !fixed:
			return errors.New("reads cells outside the range that would not move with it; write their row with $")
		}
		return nil
	})
}

// reorder moves the cells, each with its format, and their formulas with them.
func (b *book) reorder(s *sheet, q Sort, order []int) error {
	a := q.rows()
	now := map[ref]*cell{}
	for i, from := range order {
		to := a.Row1 + i
		for col := a.Col1; col <= a.Col2; col++ {
			c := s.cells[ref{col, from}]
			if c == nil {
				continue
			}
			if c.formula != nil {
				text, err := ownRow(c.formula.text, s, a, ref{col, from}, to-from)
				if err != nil {
					return err
				}
				f, copied := *c.formula, *c
				f.text, copied.formula = text, &f
				c = &copied
			}
			now[ref{col, to}] = c
		}
	}
	for row := a.Row1; row <= a.Row2; row++ {
		for col := a.Col1; col <= a.Col2; col++ {
			delete(s.cells, ref{col, row})
		}
	}
	for r, c := range now {
		s.cells[r] = c
	}
	return nil
}

// sortValue is what a cell sorts by.
type sortValue struct {
	blank, number bool
	n             float64
	text          string
}

func (c *cell) sortValue(localized, codes bool) (sortValue, error) {
	switch {
	case c == nil || c.value == "" && c.formula == nil:
		return sortValue{blank: true}, nil
	case strings.HasPrefix(c.value, "n:"):
		n, ok := c.number()
		if !ok || math.IsNaN(n) || math.IsInf(n, 0) {
			return sortValue{}, errors.New("holds a number that can't be read")
		}
		return sortValue{number: true, n: n}, nil
	case strings.HasPrefix(c.value, "b:") || strings.HasPrefix(c.value, "e:"):
		return sortValue{}, errors.New("holds TRUE, FALSE or an error, which programs sort differently")
	}
	t := c.shows()
	if codes {
		return sortValue{text: t}, nil
	}
	switch _, err := strconv.ParseFloat(strings.NewReplacer(" ", "", ",", ".").Replace(t), 64); {
	case err == nil:
		return sortValue{}, fmt.Errorf("holds the number %s as text, and programs disagree where it goes; if it is an amount, write it as a number first, and if it is a code, sort by another column", strconv.Quote(t))
	case t == "" || strings.TrimSpace(t) != t || strings.ContainsFunc(t, unicode.IsControl):
		return sortValue{}, errors.New("holds an empty text, or one that begins or ends with a blank or has several lines")
	}
	for _, r := range strings.ToLower(t) {
		if _, known := baseLetter[r]; r > unicode.MaxASCII && !known {
			if unicode.IsLetter(r) || unicode.IsMark(r) {
				if localized {
					continue
				}
				return sortValue{}, errors.New("needs sort.language to place this letter. Use the language of the data (cs, sk or en) or ask the person")
			}
			return sortValue{}, fmt.Errorf("holds %s, a sign whose place in the alphabet is not certain", strconv.QuoteRune(r))
		}
	}
	return sortValue{text: t}, nil
}

// codes: every text of the column is one of digits, all of one length, such as
// 0071 and 0210. Read as numbers or as texts, they come in the same order.
func (s *sheet) codes(col int, a Area) bool {
	length := 0
	for row := a.Row1; row <= a.Row2; row++ {
		c := s.cells[ref{col, row}]
		if c == nil || c.value == "" && c.formula == nil {
			continue
		}
		t := c.shows()
		if c.formula != nil || strings.HasPrefix(c.value, "n:") || strings.HasPrefix(c.value, "b:") || strings.HasPrefix(c.value, "e:") ||
			t == "" || length > 0 && len(t) != length || strings.Trim(t, "0123456789") != "" {
			return false
		}
		length = len(t)
	}
	return length > 0
}

// With no explicit language require agreement across all text orders.
// A collator and its key buffer belong to a single sort, never shared.
func (s *sheet) order(q Sort, a Area) ([]int, error) {
	keys := make([][]sortValue, a.Row2-a.Row1+1)
	for _, k := range q.Keys {
		numbers, texts, codes := "", "", s.codes(k.Col, a)
		for i := range keys {
			r := ref{k.Col, a.Row1 + i}
			if c := s.cells[r]; q.Language != "" && c != nil && c.formula != nil {
				return nil, fmt.Errorf("%s holds a formula whose result can change. Choose a column with fixed values for a language sort", r)
			}
			v, err := s.cells[r].sortValue(q.Language != "", codes)
			if err != nil {
				return nil, fmt.Errorf("%s %w", r, err)
			}
			if v.number {
				numbers = r.String()
			} else if !v.blank {
				texts = r.String()
			}
			keys[i] = append(keys[i], v)
		}
		if numbers != "" && texts != "" {
			return nil, fmt.Errorf("column %s mixes numbers (%s) and texts (%s), which programs sort differently", ColumnName(k.Col), numbers, texts)
		}
	}
	orders := textOrders
	if q.Language != "" {
		tag, ok := map[string]language.Tag{"cs": language.Czech, "sk": language.Slovak, "en": language.English}[q.Language]
		if !ok {
			return nil, errors.New("sort.language must be cs, sk or en")
		}
		c := collate.New(tag, collate.IgnoreCase)
		var buf collate.Buffer
		orders = []func(string) string{func(s string) string {
			buf.Reset()
			return string(c.KeyFromString(&buf, s))
		}}
	}
	var out []int
	for _, by := range orders {
		words := make([][]string, len(keys))
		for i, line := range keys {
			for _, v := range line {
				words[i] = append(words[i], by(v.text))
			}
		}
		order := make([]int, len(keys))
		for i := range order {
			order[i] = i
		}
		slices.SortStableFunc(order, func(i, j int) int {
			for n, k := range q.Keys {
				v, w := keys[i][n], keys[j][n]
				if v.blank || w.blank {
					if v.blank != w.blank {
						if v.blank {
							return 1
						}
						return -1
					}
					continue
				}
				d := cmp.Compare(v.n, w.n)
				if !v.number {
					d = strings.Compare(words[i][n], words[j][n])
				}
				if k.Desc {
					d = -d
				}
				if d != 0 {
					return d
				}
			}
			return 0
		})
		if out == nil {
			out = order
			continue
		}
		for i := range order {
			if order[i] == out[i] {
				continue
			}
			for n := range q.Keys {
				if v, w := keys[order[i]][n].text, keys[out[i]][n].text; v != w {
					return nil, fmt.Errorf("programs disagree which comes first, %s or %s: set sort.language to the language of the data (cs, sk or en). If unsure, ask the person instead of guessing", strconv.Quote(v), strconv.Quote(w))
				}
			}
			return nil, errors.New("programs disagree about the order of these texts. Set sort.language to the language of the data (cs, sk or en) or ask the person")
		}
	}
	for i := range out {
		out[i] += a.Row1
	}
	return out, nil
}

// textOrders turn a text into one whose bytes sort as a program sorts it, upper
// and lower case alike: by the numbers of its letters, the same without hyphens
// and apostrophes, as a Czech dictionary, and as an English one.
var textOrders = []func(string) string{
	strings.ToLower,
	func(s string) string { return strings.NewReplacer("-", "", "'", "").Replace(strings.ToLower(s)) },
	func(s string) string { return dictionary(s, true) },
	func(s string) string { return dictionary(s, false) },
}

// signs in the order dictionaries give them, before digits and letters.
const signs = " _-,;:!?.'\"()[]{}@*/\\&#%`^+<=>|~$"

// accented letters by the letter they belong to.
const accented = "aáàâäãåąă cčćç dďđ eéěèêëęė gğ iíìîïı lĺľł nňńñ oóòôöőõø rřŕ sšśşș tťţț uúůùûüűū yýÿ zžźż"

var baseLetter = func() map[rune]rune {
	out := map[rune]rune{}
	for _, group := range strings.Fields(accented) {
		first, _ := utf8.DecodeRuneInString(group)
		for _, r := range group {
			out[r] = first
		}
	}
	return out
}()

// dictionary: first the letters alone decide, then their accents. In Czech č,
// ř, š and ž are letters of their own, and so is ch.
func dictionary(s string, czech bool) string {
	var first, second strings.Builder
	runes := []rune(strings.ToLower(s))
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if at := strings.IndexRune(signs, r); at >= 0 {
			first.WriteByte(byte(1 + at))
			continue
		}
		if czech && r == 'c' && i+1 < len(runes) && runes[i+1] == 'h' {
			first.WriteString("h\xff")
			second.WriteString("ch")
			i++
			continue
		}
		base, known := baseLetter[r]
		if !known {
			base = r
		}
		first.WriteRune(base)
		if czech && strings.ContainsRune("čřšž", r) {
			first.WriteByte(0xfe)
		}
		second.WriteRune(r)
	}
	return first.String() + "\x00" + second.String()
}

// filtered makes the filter of x the one asked for. The rows it hides are
// worked out here, from the cells.
func (c *comparer) filtered(x, y *sheet, want Sheet) error {
	f := *want.Filter
	if !f.Off && (!f.valid() || !c.spend(f.size())) {
		return errors.New("no such cells to filter")
	}
	busy := false
	for _, s := range c.change.Sheets {
		busy = busy || len(s.Cells)+len(s.Lines) > 0
	}
	hidden, err := c.a.hidden(x, f, want.Cells, want.Formats, busy)
	if err != nil {
		return err
	}
	old, picked, _ := x.filter()
	var kept []definedName
	for i, b := range []*book{c.a, c.b} {
		kept = nil
		own := x.name
		if i == 1 {
			own = y.name
		}
		for _, d := range b.names {
			if !strings.EqualFold(d.name, "_xlnm._FilterDatabase") || !strings.EqualFold(d.sheet, own) {
				kept = append(kept, d)
				continue
			}
			if i == 0 {
				continue
			}
			// A program that wrote none finds the filter by its element.
			on, at, ok := readArea(d.text)
			if f.Off || !ok || !strings.EqualFold(on, y.name) || at != f.Area || strings.Count(d.text, "$") < 4 || d.attrs != ` :hidden="1"` {
				return errors.New("the hidden name of the filter does not name its cells")
			}
		}
		b.names = kept
	}
	now := y.rest["autoFilter"]
	if f.Off {
		delete(x.rest, "autoFilter")
	} else {
		if len(now) != 1 || !f.is(now[0]) {
			return errors.New("the filter in the file is not the one asked for")
		}
		x.rest["autoFilter"] = now
	}
	rows := f.settles(old, picked)
	if !c.spend(len(rows)) {
		return nil
	}
	const mark = ` :hidden="1"`
	for r := range rows {
		was, is := x.rows[r], y.rows[r]
		if was == nil {
			was = &row{format: c.a.xfs[0]}
		}
		attrs := ""
		if is != nil {
			attrs = is.attrs
		}
		if strings.Contains(attrs, mark) != hidden[r] {
			if hidden[r] {
				return fmt.Errorf("row %d shows, though the filter should hide it", r)
			}
			return fmt.Errorf("row %d is hidden, though the filter should show it", r)
		}
		if strings.Replace(was.attrs, mark, "", 1) == strings.Replace(attrs, mark, "", 1) {
			copied := *was
			copied.attrs = attrs
			x.rows[r] = &copied
		}
	}
	return nil
}

// settles are the rows the filter hides or shows, when the sheet had one over old
// that picked rows or not.
func (f Filter) settles(old Area, picked bool) map[int]bool {
	rows := map[int]bool{}
	for i, a := range []Area{old, f.Area} {
		if i == 0 && !picked || i == 1 && len(f.Show) == 0 {
			continue // its rows stay as they are
		}
		for r := a.Row1; r <= a.Row2; r++ {
			rows[r] = true
		}
	}
	return rows
}

// filter is the sheet's filter now, and whether it picks rows.
func (s *sheet) filter() (a Area, picks, had bool) {
	for _, n := range s.rest["autoFilter"] {
		a, _ = ParseArea(n.get("ref"))
		return a, len(n.kids) > 0, true
	}
	return Area{}, false, false
}

// is: the element is this filter and says nothing else.
func (f Filter) is(n *node) bool {
	if attrsWithout(n) != ` :ref="`+f.Area.String()+`"` || n.text != "" || len(n.kids) != len(f.Show) {
		return false
	}
	for _, k := range n.kids {
		i := slices.IndexFunc(f.Show, func(s Shown) bool { return k.get("colId") == strconv.Itoa(s.Col-f.Col1) })
		if i < 0 || !k.is("filterColumn") || len(k.attrs) != 1 || len(k.kids) != 1 || !k.kids[0].is("filters") {
			return false
		}
		list, show := k.kids[0], f.Show[i]
		if blank := attrsWithout(list); show.Blanks && blank != ` :blank="1"` || !show.Blanks && blank != "" {
			return false
		}
		left := map[string]bool{}
		for _, v := range show.Values {
			left[token(v)] = true
		}
		for _, v := range list.kids {
			if !v.is("filter") || len(v.attrs) != 1 || len(v.kids) > 0 || !left[v.get("val")] {
				return false
			}
			delete(left, v.get("val"))
		}
		if len(left) > 0 {
			return false
		}
	}
	return true
}

// token is a value as a filter names it.
func token(v any) string {
	if n, ok := v.(float64); ok {
		return strconv.FormatFloat(n, 'f', -1, 64)
	}
	s, _ := v.(string)
	return s
}

// FilterValue is a value of Shown as the engine takes it.
func FilterValue(v any) string { return token(v) }

// A workbook may name them with a prefix, as canonical text drops it.
var countsShown = regexp.MustCompile(`(?i)(^|[^A-Z0-9_.])(_xlfn\.)?(_xlws\.)?(SUBTOTAL|AGGREGATE)\s*\(`)

// hidden are the rows the filter hides. cells and formats are written into the
// sheet by the same change; busy: it writes or moves cells somewhere.
func (b *book) hidden(s *sheet, f Filter, cells []Cell, formats []Format, busy bool) (map[int]bool, error) {
	old, picked, had := s.filter()
	if had && old == (Area{}) {
		return nil, errors.New("the sheet has a filter that can't be read")
	}
	if f.Off && !had {
		return nil, errors.New("this sheet has no filter")
	}
	out := map[int]bool{}
	if !f.Off {
		if f.Row2 <= f.Row1 {
			return nil, errors.New("a filter needs a row of headings and at least one row below it")
		}
		if _, whole, _, ok := b.guarded(s); !ok || slices.ContainsFunc(whole, f.meets) {
			return nil, errors.New("the range belongs to a table, which has a filter of its own")
		}
		for r := f.Row1; r <= f.Row2; r++ {
			if s.hides(false, r) && !(picked && r > old.Row1 && r <= old.Row2) {
				return nil, fmt.Errorf("row %d is hidden by hand; show it first, or the filter would show it", r)
			}
			if x := s.rows[r]; x != nil && len(f.Show) > 0 && (strings.Contains(x.attrs, "outlineLevel") || strings.Contains(x.attrs, "collapsed")) {
				return nil, fmt.Errorf("row %d belongs to a group of rows, which a filter would break", r)
			}
		}
	}
	if !picked && len(f.Show) == 0 {
		return out, nil
	}
	for _, x := range b.sheets {
		for r, c := range x.cells {
			if c.formula != nil && countsShown.MatchString(c.formula.text) {
				return nil, fmt.Errorf("the formula in %s counts only rows that show, so its result would change with the filter", Quoted(x.name, r.String()))
			}
		}
	}
	for _, d := range b.names {
		if countsShown.MatchString(d.text) {
			return nil, fmt.Errorf("the name %q counts only rows that show, so results that use it would change with the filter", d.name)
		}
	}
	written := map[ref]any{}
	for _, w := range cells {
		if t, ok := w.Value.(Formula); ok && countsShown.MatchString(string(t)) {
			return nil, errors.New("a formula written here counts only rows that show; filter in a call of its own")
		}
		written[ref{w.Col, w.Row}] = w.Value
	}
	if len(f.Show) > 0 {
		for _, n := range s.rest["mergeCells"] {
			for _, k := range n.kids {
				if m, ok := ParseArea(k.get("ref")); !ok || m.meets(f.Area) && m.Row2 > m.Row1 {
					return nil, fmt.Errorf("%s is a merged area over several rows of the range; split it first", k.get("ref"))
				}
			}
		}
	}
	columns := map[int]bool{}
	for _, show := range f.Show {
		if show.Col < f.Col1 || show.Col > f.Col2 || columns[show.Col] || len(show.Values) == 0 && !show.Blanks {
			return nil, fmt.Errorf("column %s is named twice, is not in %s or shows nothing", ColumnName(show.Col), f.Area)
		}
		columns[show.Col] = true
		if err := b.pick(s, f, show, written, formats, busy, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// pick hides the rows one column does not show. A value has to be told from
// every other one in the column by any program, or it is refused.
func (b *book) pick(s *sheet, f Filter, show Shown, written map[ref]any, formats []Format, busy bool, out map[int]bool) error {
	name := ColumnName(show.Col)
	found := map[string]bool{}
	for _, v := range show.Values {
		t := token(v)
		if n, ok := v.(float64); ok && (n != math.Trunc(n) || math.Abs(n) >= 1e11) {
			return fmt.Errorf("only texts and whole numbers can be picked, not %s", t)
		}
		if t == "" || strings.TrimSpace(t) != t || strings.ContainsAny(t, "*?~") || strings.ContainsFunc(t, unicode.IsControl) {
			return fmt.Errorf("the value %s can't be picked: it is empty, begins or ends with a blank, or holds one of *?~; null picks empty cells", strconv.Quote(t))
		}
		if _, twice := found[t]; twice {
			return fmt.Errorf("the value %s is given twice", strconv.Quote(t))
		}
		found[t] = false
	}
	var holds []string
	for r := f.Row1 + 1; r <= f.Row2; r++ {
		at := ref{show.Col, r}
		x, format := s.cells[at], b.place(s, at)
		if x != nil {
			format = x.format
		}
		if w, ok := written[at]; ok {
			switch v := w.(type) {
			case Formula:
				return fmt.Errorf("%s gets a formula in this call, so its value is not known yet; filter in a call of its own", at)
			case float64:
				x = &cell{value: "n:" + strconv.FormatFloat(v, 'g', -1, 64)}
			case bool:
				if x = (&cell{value: "b:0"}); v {
					x.value = "b:1"
				}
			case string:
				if x = nil; v != "" {
					x = &cell{value: "text", text: v}
				}
			default:
				x = nil
			}
		} else if x != nil && x.formula != nil && busy {
			return fmt.Errorf("%s holds a formula, and other cells change in this call; filter in a call of its own", at)
		}
		if x == nil || x.value == "" && x.formula == nil {
			out[r] = out[r] || !show.Blanks
			continue
		}
		shown, text := x.shows(), true
		n, number := x.number()
		if number {
			text, shown = false, strconv.FormatFloat(n, 'f', -1, 64)
			code := b.looks[format].code()
			for _, g := range formats {
				if g.Number != nil && g.holds(at) {
					code = *g.Number
				}
			}
			if code != "General" && code != "0" || n != math.Trunc(n) || math.Abs(n) >= 1e11 {
				for v := range found {
					if strings.ContainsAny(v, "0123456789") {
						return fmt.Errorf("%s holds a number shown in a format of its own, so programs disagree whether it is %s; pick rows by another column", at, strconv.Quote(v))
					}
				}
				out[r] = true
				continue
			}
		}
		if strings.TrimSpace(shown) == "" && show.Blanks {
			return fmt.Errorf("%s only looks empty, so programs disagree whether it is; empty it first", at)
		}
		match := false
		for v := range found {
			if !strings.EqualFold(strings.TrimSpace(shown), v) {
				continue
			}
			_, wantsNumber := asNumber(show.Values, v)
			plain := number || strings.HasPrefix(x.value, "text") || strings.HasPrefix(x.value, "str:")
			if shown != v || !plain || wantsNumber == text {
				return fmt.Errorf("%s holds %s, which some programs take for %s and some do not; write it the same way first", at, strconv.Quote(shown), strconv.Quote(v))
			}
			match, found[v] = true, true
		}
		if !match {
			out[r] = true
			if len(holds) < 10 && !slices.Contains(holds, shown) {
				holds = append(holds, shown)
			}
		}
	}
	for _, v := range show.Values {
		if t := token(v); !found[t] {
			for i := range holds {
				holds[i] = strconv.Quote(holds[i])
			}
			others := ""
			if len(holds) > 0 {
				others = "; others there are " + strings.Join(holds, ", ")
			}
			return fmt.Errorf("no cell of column %s holds %s%s", name, strconv.Quote(t), others)
		}
	}
	return nil
}

// asNumber finds a value by its token, and whether it was given as a number.
func asNumber(values []any, t string) (any, bool) {
	for _, v := range values {
		if token(v) == t {
			_, number := v.(float64)
			return v, number
		}
	}
	return nil, false
}

// source is what an outline was read from; that of a new sheet is empty.
func (s SheetOutline) source() (*book, *sheet) {
	if s.sheet != nil {
		return s.book, s.sheet
	}
	return &book{pkg: &pkg{}, xfs: []int{0}, looks: []look{{number: "General"}}}, &sheet{name: s.Name, cells: s.cells, rows: map[int]*row{}, rest: map[string][]*node{}}
}

// Sortable says why the sort can't be done, or nil.
func (s SheetOutline) Sortable(q Sort) error {
	_, err := s.SortOrder(q)
	return err
}

// SortOrder gives the original row numbers, in destination order, excluding the heading.
func (s SheetOutline) SortOrder(q Sort) ([]int, error) {
	b, x := s.source()
	if x.part == nil {
		return nil, errors.New("there is nothing to sort")
	}
	return b.sorted(x, q)
}

// SortHelper finds a plain, unused strip for row ranks in the engine's
// private working copy. A blank cell can still carry a style, note or link.
func (s SheetOutline) SortHelper(q Sort) (Area, error) {
	b, x := s.source()
	for _, col := range []int{q.Col2 + 1, q.Col1 - 1} {
		if col < 1 || col > 16384 {
			continue
		}
		a := q.rows()
		a.Col1, a.Col2 = col, col
		plain := true
		for row := a.Row1; row <= a.Row2; row++ {
			if !s.Plain(col, row) {
				plain = false
				break
			}
		}
		if plain && b.sortable(x, a) == nil {
			return a, nil
		}
	}
	return Area{}, errors.New("a language sort needs a plain empty column beside the list for temporary row numbers")
}

// Filterable says why the filter can't be set, or nil. cells, formats and busy
// are what else the change does, as in the comparison.
func (s SheetOutline) Filterable(f Filter, cells []Cell, formats []Format, busy bool) error {
	b, x := s.source()
	_, err := b.hidden(x, f, cells, formats, busy)
	return err
}

// FilterRows are the rows the filter settles, true for each it hides. formats are
// written by the same change.
func (s SheetOutline) FilterRows(f Filter, formats []Format) (map[int]bool, error) {
	b, x := s.source()
	hidden, err := b.hidden(x, f, nil, formats, false)
	if err != nil {
		return nil, err
	}
	old, picked, _ := x.filter()
	rows := f.settles(old, picked)
	for r := range rows {
		rows[r] = hidden[r]
	}
	return rows, nil
}

// FormulaIn is the first cell of the area that holds a formula, "" for none.
func (s SheetOutline) FormulaIn(a Area) string {
	_, x := s.source()
	first := ref{}
	for r, c := range x.cells {
		if c.formula != nil && a.holds(r) && (first == ref{} || r.row < first.row || r.row == first.row && r.col < first.col) {
			first = r
		}
	}
	if first == (ref{}) {
		return ""
	}
	return first.String()
}

// SortTouches says what else in the workbook shows or reads the rows of the sort,
// which SortOrder found to mean the same afterwards: a chart keeps a copy of
// them, and the result of a formula may round differently.
func (s SheetOutline) SortTouches(q Sort) (chart, formula bool) {
	b, x := s.source()
	reads := func(text, own string) (hit bool) {
		_, err := eachRef(text, own, func(sheet string, y *span) error {
			hit = hit || strings.EqualFold(sheet, x.name) && y.tidy().meets(q.rows())
			return nil
		})
		return hit || err != nil
	}
	for _, y := range b.sheets {
		for _, c := range y.cells {
			formula = formula || c.formula != nil && reads(c.formula.text, y.name)
		}
		p, objects, _ := b.drawing(y)
		for _, o := range objects {
			var list []*node
			if one := b.chartOf(p, o); one != nil {
				one.doc.find(nsChart, "f", &list)
			}
			for _, f := range list {
				chart = chart || reads(f.text, "")
			}
		}
	}
	return chart, formula
}

// Filter is the area the sheet's filter has now, and whether it hides rows by
// what they hold; ok is false when there is none.
func (s SheetOutline) Filter() (a Area, picks, ok bool) {
	_, x := s.source()
	return x.filter()
}
