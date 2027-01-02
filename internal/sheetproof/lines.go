package sheetproof

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Rows and columns that come and go move everything behind them. What the file
// must hold then is worked out here from the file before, without the engine:
// the workbook is moved in memory, and the engine's file is compared with that.
// What this package can't move, or the engine doesn't, is refused.

// Lines is one run of whole rows or columns, put in before At or taken away
// from At on.
type Lines struct {
	Columns, Delete bool
	At, Count       int
}

func (l Lines) String() string {
	name := func(n int) string {
		if l.Columns {
			return ColumnName(n)
		}
		return strconv.Itoa(n)
	}
	what := "row"
	if l.Columns {
		what = "column"
	}
	if l.Count == 1 {
		return what + " " + name(l.At)
	}
	return what + "s " + name(l.At) + ":" + name(l.At+l.Count-1)
}

// Range is the lines as the engine takes them: 3:5 or B:C.
func (l Lines) Range() string {
	if l.Columns {
		return ColumnName(l.At) + ":" + ColumnName(l.At+l.Count-1)
	}
	return strconv.Itoa(l.At) + ":" + strconv.Itoa(l.At+l.Count-1)
}

// Moved is what one Lines did to the workbook.
type Moved struct {
	Lines
	// Last: the new rows stand between a list and its total, and every range
	// that ends in this row, the last of the list, takes them in. The engine
	// does so when the rows go in before Last; Last then belongs before them.
	Last int
	// Cells of Last, in its columns. Height is its height in points, 0 for none.
	Cells  Area
	Height float64
	// Titles are the rows and the columns repeated on every printed page, as 1:2
	// and A:A, when these lines move them: the engine leaves them where they are.
	Titles *[2]string
	// Cells to write again after that, by sheet.
	Written map[string][]Cell
	// Extended is what took the new rows in, Short the formulas over a list
	// that the new rows or columns stand at the edge of and that leave them out,
	// a balance that goes on from the row above them too.
	Extended, Short []Spot
	// Check are formulas that keep their cells and may still mean others now,
	// such as a lookup that names a column by its number.
	Check []Spot
	// Gone says what the lines taken away held.
	Gone string
}

// Spot is a place in words, and its cells after all lines came and went.
type Spot struct {
	What, Sheet string
	Area        Area // zero for what has no cells
	// Object is the number of the chart on Sheet, counted from 1 among its charts
	// and pictures; 0 for anything else.
	Object int
}

func (s Spot) String() string {
	if s.Area == (Area{}) {
		return s.What
	}
	return strings.TrimSpace(s.What + " " + Quoted(s.Sheet, s.Area.String()))
}

// LinesError says why lines can't be put in or taken away.
type LinesError struct {
	Sheet string
	Index int // which of the sheet's Lines
	Why   string
}

func (e *LinesError) Error() string { return "sheet " + strconv.Quote(e.Sheet) + ": " + e.Why }

var errGone = errors.New("it would lose the cells it reads")

func (l Lines) end() int { return l.At + l.Count - 1 }

func (l Lines) most() int {
	if l.Columns {
		return lastCol
	}
	return lastRow
}

// run is where the lines from to to are afterwards; ok is false when none is left.
func (l Lines) run(from, to int) (int, int, bool) {
	if !l.Delete {
		if from >= l.At {
			from += l.Count
		}
		if to >= l.At {
			to += l.Count
		}
		return from, to, true
	}
	if from >= l.At && to <= l.end() {
		return 0, 0, false
	}
	if from > l.end() {
		from -= l.Count
	} else if from >= l.At {
		from = l.At
	}
	if to > l.end() {
		to -= l.Count
	} else if to >= l.At {
		to = l.At - 1
	}
	return from, to, true
}

func (l Lines) axis(a Area) (int, int) {
	if l.Columns {
		return a.Col1, a.Col2
	}
	return a.Row1, a.Row2
}

func (l Lines) area(a Area) (Area, bool) {
	from, to := l.axis(a)
	from, to, ok := l.run(from, to)
	if l.Columns {
		a.Col1, a.Col2 = from, to
	} else {
		a.Row1, a.Row2 = from, to
	}
	return a, ok
}

func (l Lines) ref(r ref) (ref, bool) {
	a, ok := l.area(Area{r.col, r.row, r.col, r.row})
	return ref{a.Col1, a.Row1}, ok
}

// span moves one reference of a formula.
func (l Lines) span(s *span) error {
	if l.Columns && s.rows || !l.Columns && s.cols {
		return nil
	}
	from, to := l.axis(s.Area)
	if from > to {
		if from < l.At {
			return nil
		}
		return errors.New("a range written backwards")
	}
	a, ok := l.area(s.Area)
	if !ok {
		return errGone
	}
	if _, to = l.axis(a); to > l.most() {
		return errors.New("a range that reaches the end of the sheet")
	}
	s.Area = a
	return nil
}

// neighbours refuses lines between the first cell of a rule's range and a cell
// that its formula finds from there. The formula is written once for the whole
// range, so moving that one reference would point every cell at another
// neighbour: =B2=B1 would compare each row with the one two rows above.
// own is the sheet of the rule, on the sheet of the lines.
func (l Lines) neighbours(own, on string, rules, f *node, formula, what string) error {
	var at []ref
	var find func(n *node, areas string) bool
	find = func(n *node, areas string) bool {
		if own := n.get("sqref"); own != "" {
			areas = own
		}
		if n == f {
			// Of several areas, programs count from the first or from the
			// corner of all of them: both have to hold.
			list := strings.Fields(areas)
			corner := ref{lastCol, lastRow}
			for _, text := range list {
				if a, ok := ParseArea(text); ok && (len(list) > 1 || a.Col1 != a.Col2 || a.Row1 != a.Row2) {
					at = append(at, ref{a.Col1, a.Row1})
					corner = ref{min(corner.col, a.Col1), min(corner.row, a.Row1)}
				}
			}
			if len(at) > 0 {
				at = []ref{at[0], corner}
			}
			return true
		}
		return slices.ContainsFunc(n.kids, func(k *node) bool { return find(k, areas) })
	}
	find(rules, "")
	moved := func(sheet string, line int, fixed bool) bool {
		if fixed {
			return false
		}
		one := func(line int) Area {
			if l.Columns {
				return Area{line, 1, line, 1}
			}
			return Area{1, line, 1, line}
		}
		by := func(sheet string, line int) (int, bool) {
			if !strings.EqualFold(sheet, on) {
				return 0, true
			}
			after, left := l.area(one(line))
			where, _ := l.axis(after)
			return where - line, left
		}
		return slices.ContainsFunc(at, func(r ref) bool {
			first := r.row
			if l.Columns {
				first = r.col
			}
			a, stays := by(own, first)
			b, left := by(sheet, line)
			return !stays || !left || a != b
		})
	}
	_, err := eachRef(formula, own, func(sheet string, x *span) error {
		if l.Columns && x.rows || !l.Columns && x.cols {
			return nil
		}
		from, end := l.axis(x.Area)
		k := 1
		if l.Columns {
			k = 0
		}
		if moved(sheet, from, x.fixed[k]) || x.two && moved(sheet, end, x.fixed[k+2]) {
			return errors.New("it compares cells that would no longer be the same distance apart; put the lines in or delete them elsewhere, or take the rule off first")
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}

func clipped(s string) string {
	if r := []rune(s); len(r) > 60 {
		return string(r[:60]) + "..."
	}
	return s
}

// counted refuses a name with a reference that has no $ along the lines. Such a
// name reads a cell counted from the one that uses it, on whatever sheet that
// is. Neither moving the reference nor leaving it keeps what the formulas read.
func (l Lines) counted(d definedName) error {
	if strings.HasPrefix(strings.ToLower(d.name), "_xlnm.") {
		return nil // print areas and filters belong to a sheet, not to a cell
	}
	k, lines := 1, "rows"
	if l.Columns {
		k, lines = 0, "columns"
	}
	_, err := eachRef(d.text, d.sheet, func(_ string, x *span) error {
		if l.Columns && x.rows || !l.Columns && x.cols || x.fixed[k] && (!x.two || x.fixed[k+2]) {
			return nil
		}
		return fmt.Errorf("it stands for %s, without a $ that fixes its %s, so every formula with it reads a cell counted from its own place and would read another one; a person can fix it with $ in the workbook's list of names, or write the cells into the formulas instead of the name", clipped(d.text), lines)
	})
	if err != nil {
		return fmt.Errorf("the name %q: %w", d.name, err)
	}
	return nil
}

// edge: a list along the lines ends right before the new ones and stays as it is.
func (m Moved) edge(y span) bool {
	if m.Delete || m.Last > 0 || !y.two || m.At < 2 {
		return false
	}
	if m.Columns {
		return !y.rows && !y.cols && y.Row1 == y.Row2 && y.Col1 < y.Col2 && y.Col2 == m.At-1
	}
	return !y.cols && !y.rows && y.Row1 < y.Row2 && y.Row2 == m.At-1
}

// goesOn: a formula right behind the new lines reads the one before them, as a
// running balance does, or a formula elsewhere reads the last item of a list.
func (b *book) goesOn(s, x *sheet, r ref, l Lines, y span) bool {
	if y.two && (y.Col1 != y.Col2 || y.Row1 != y.Row2) || l.At < 2 {
		return false
	}
	line, own, next, fixed := y.Row1, r.row, ref{y.Col1, l.At}, y.fixed[1]
	if l.Columns {
		line, own, next, fixed = y.Col1, r.col, ref{l.At, y.Row1}, y.fixed[0]
	}
	if fixed || line != l.At-1 {
		return false
	}
	if x == s && own == l.At {
		return true
	}
	if x == s && own < l.At {
		return false
	}
	read, after := s.cells[ref{y.Col1, y.Row1}], s.cells[next]
	return read != nil && read.formula != nil && (after == nil || after.value == "" && after.formula == nil)
}

// tableTotal: a formula right under a table adds up one of its columns, and the
// new rows stand between them, outside the table.
func (b *book) tableTotal(s, x *sheet, r ref, formula string, l Lines) bool {
	if l.Columns || x != s || r.row != l.At || !strings.Contains(formula, "[") {
		return false
	}
	for _, rel := range s.part.rels {
		if strings.TrimPrefix(rel.kind, relDoc) != "table" {
			continue
		}
		doc := b.parts[rel.target].doc
		if a, ok := ParseArea(doc.get("ref")); ok && a.Row2 == l.At-1 && strings.Contains(strings.ToLower(formula), strings.ToLower(doc.get("displayName"))+"[") {
			return true
		}
	}
	return false
}

const unevenRanges = "reads ranges side by side, and only one of them would get longer or shorter with these lines, so it would match the wrong cells; change the lines in both places by hand, or the formula first"

var (
	sideBySide = regexp.MustCompile(`(?i)\b(?:SUMIFS?|COUNTIFS|AVERAGEIFS?|MAXIFS|MINIFS|SUMPRODUCT|SUMX2MY2|SUMX2PY2|SUMXMY2|XLOOKUP|LOOKUP|MATCH|XMATCH|FILTER|SORTBY|CORREL|PEARSON|COVARIANCE\.[PS]|COVAR|SLOPE|INTERCEPT|RSQ|STEYX|FORECAST(?:\.LINEAR)?|TREND|GROWTH|LINEST|LOGEST|XNPV|XIRR|PROB|FREQUENCY|MMULT|CHISQ\.TEST|T\.TEST|F\.TEST)\s*\(`)
	byIndex    = regexp.MustCompile(`(?i)\b(VLOOKUP|HLOOKUP|INDEX|OFFSET|CHOOSECOLS|CHOOSEROWS|TAKE|DROP|ROWS?|COLUMNS?)\s*\(`)
	searched   = regexp.MustCompile(`(?i)\bX?MATCH\s*\(`)
	inQuotes   = regexp.MustCompile(`"(?:[^"]|"")*"|'(?:[^']|'')*'!`)
)

// lengths are how long the ranges of a formula are along the lines, 0 for a
// single cell or whole lines.
func lengths(columns bool, formula string) []int {
	var out []int
	_, _ = eachRef(formula, "", func(_ string, y *span) error {
		n := y.Row2 - y.Row1
		if columns {
			n = y.Col2 - y.Col1
		}
		if !y.two || columns && y.rows || !columns && y.cols {
			n = 0
		}
		out = append(out, n)
		return nil
	})
	return out
}

// uneven: two ranges that a function goes through side by side were as long as
// each other, and are not any more.
func uneven(columns bool, before, after string) bool {
	if before == after || !sideBySide.MatchString(inQuotes.ReplaceAllString(before, "")) {
		return false
	}
	was, now := lengths(columns, before), lengths(columns, after)
	if len(was) != len(now) {
		return true
	}
	for i := range was {
		for j := range i {
			if was[i] == was[j] && was[i] > 0 && now[i] != now[j] {
				return true
			}
		}
	}
	return false
}

// byNumber: a function counts rows or columns inside a range that the lines
// made longer or shorter.
func byNumber(columns bool, before, after string) bool {
	formula := inQuotes.ReplaceAllString(before, "")
	if before == after || searched.MatchString(formula) {
		return false
	}
	resized := !slices.Equal(lengths(columns, before), lengths(columns, after))
	for _, m := range byIndex.FindAllStringSubmatch(formula, -1) {
		switch strings.ToUpper(m[1]) {
		case "OFFSET":
			return true
		case "VLOOKUP", "CHOOSECOLS":
			if columns && resized {
				return true
			}
		case "HLOOKUP", "CHOOSEROWS":
			if !columns && resized {
				return true
			}
		default:
			if resized {
				return true
			}
		}
	}
	return false
}

// ending: the range takes in rows put in below the row last.
func (s span) ending(last int) bool {
	return s.two && !s.cols && s.Row2 == last && (s.Row1 < last || s.Row1 == last && s.Col1 == s.Col2 && !s.rows)
}

// grow moves a reference of a cell's formula when n rows go in below last and
// the ranges that end there take them in. running: the formula stands in last
// itself, so a range that ends in its own row stays with it.
func (s *span) grow(last, n int, running bool) error {
	switch {
	case s.cols:
		return nil
	case s.Row1 > s.Row2:
		if s.Row1 < last {
			return nil
		}
		return errors.New("a range written backwards")
	case s.ending(last) && (!running || s.fixed[3]):
		s.Row2 += n
	case s.Row2 > last:
		s.Row2 += n
		if s.Row1 > last {
			s.Row1 += n
		}
	}
	if s.Row2 > lastRow {
		return errors.New("a range that reaches the end of the sheet")
	}
	return nil
}

// Shift reads the outline a workbook has once lines came and went, by the names
// its sheets have now, and what each of them did.
func Shift(ctx context.Context, file []byte, lines map[string][]Lines) (Outline, map[string][]Moved, error) {
	b, err := readBook(ctx, file)
	if err != nil {
		return Outline{}, nil, err
	}
	moved, err := b.shift(ctx, lines)
	if err != nil {
		return Outline{}, nil, err
	}
	return b.outline(), moved, nil
}

// engine is the lines as the engine puts them in, see Moved.Last.
func (m Moved) engine() Lines {
	l := m.Lines
	if m.Last > 0 {
		l.At = m.Last
	}
	return l
}

func (b *book) shift(ctx context.Context, lines map[string][]Lines) (map[string][]Moved, error) {
	out := map[string][]Moved{}
	for _, s := range b.sheets {
		for i, l := range lines[s.name] {
			if err := context.Cause(ctx); err != nil {
				return nil, err
			}
			m, err := b.move(s, l)
			if err != nil {
				return nil, &LinesError{s.name, i, err.Error()}
			}
			for _, list := range out {
				for _, was := range list {
					for _, spots := range [][]Spot{was.Extended, was.Short, was.Check} {
						for k := range spots {
							if spots[k].Sheet == s.name && spots[k].Area != (Area{}) {
								to, stays := m.engine().area(spots[k].Area)
								if spots[k].Area = to; !stays {
									spots[k] = Spot{} // deleted by lines after it
								}
							}
						}
					}
				}
			}
			out[s.name] = append(out[s.name], m)
		}
	}
	return out, nil
}

// oddNames are what unplain finds, in words for a person.
var oddNames = map[string]string{
	"pivotTable": "a pivot table", "pivotCaches": "a pivot table", "pivotCacheDefinition": "a pivot table",
	"sheetMetadata": "a formula that spills over several cells", "extLst": "sparklines, a conditional format or validation that reads another sheet, or another newer feature of Excel",
}

// spills names the first cells whose formula can give several results.
func (b *book) spills() string {
	var all []string
	for _, s := range b.sheets {
		var cells []ref
		for r, c := range s.cells {
			if c.formula != nil && c.formula.get("t") == "array" {
				cells = append(cells, r)
			}
		}
		slices.SortFunc(cells, func(x, y ref) int { return cmp.Or(x.row-y.row, x.col-y.col) })
		for _, r := range cells {
			all = append(all, "'"+strings.ReplaceAll(s.name, "'", "''")+"'!"+r.String())
		}
	}
	if len(all) > 5 {
		all = append(all[:5], fmt.Sprintf("%d more", len(all)-5))
	}
	return strings.Join(all, ", ")
}

func (b *book) move(s *sheet, l Lines) (Moved, error) {
	m := Moved{Lines: l, Written: map[string][]Cell{}}
	if l.At < 1 || l.Count < 1 || l.end() > l.most() {
		return m, errors.New("no such lines")
	}
	if why := b.unplain(); why != "" {
		if at := b.spills(); why == "sheetMetadata" && at != "" {
			return m, errors.New("the workbook keeps the formula in " + at + " as one that can spill over several cells, which can't be moved safely; write into empty rows or columns instead, or ask the person to replace that formula in the sheet")
		}
		if name := oddNames[why]; name != "" {
			why = name
		}
		return m, errors.New("this workbook holds " + why + ", which can't be moved safely")
	}
	if err := b.known(); err != nil {
		return m, err
	}
	b.dropOrder()
	for _, x := range b.sheets {
		for _, g := range x.groups {
			if g.cells != nil {
				return m, errors.New("this workbook holds formulas shared by several cells, which can't be moved safely")
			}
		}
	}
	if !l.Delete && !l.Columns {
		b.above = s.lastFilled(l.At)
		last, err := b.listEnd(s, l.At)
		if err != nil {
			return m, err
		}
		m.Last = last
	}
	n := m.engine()
	if m.Last > 0 {
		if err := b.lastItem(s, &m); err != nil {
			return m, fmt.Errorf("the new rows stand between the list and its total, and the total can't take them in here, because row %d %w; put them in before row %d instead and write its cells and the new ones", m.Last, err, m.Last)
		}
	}
	if l.Delete {
		m.Gone = s.held(l)
	}
	if err := b.fixed(s, n); err != nil {
		return m, err
	}
	s.touch(n, m.Last)
	if err := b.formulas(s, n, &m); err != nil {
		return m, err
	}
	if err := b.places(s, n, &m); err != nil {
		return m, err
	}
	if err := b.objects(s, n); err != nil {
		return m, err
	}
	b.grid(s, n, &m)
	b.dropBlank(s)
	for _, list := range m.Written {
		if len(list) > maxWritten {
			return m, errors.New("too many formulas read the last row of the list, so the total can't take the new rows in")
		}
	}
	return m, nil
}

// maxWritten bounds the formulas written again so that a total takes new rows in.
const maxWritten = 500

// touch marks the cells beside the lines: whatever reads over them can give
// another result, also by a name, a table or a whole column.
func (s *sheet) touch(l Lines, last int) {
	moved := map[ref]bool{}
	for r := range s.moved {
		if to, stays := l.ref(r); r.row == last {
			moved[r] = true
		} else if stays {
			moved[to] = true
		}
	}
	end := 0
	for r := range s.cells {
		if l.Columns {
			end = max(end, r.row)
		} else {
			end = max(end, r.col)
		}
	}
	for n := 1; n <= end; n++ {
		for _, at := range []int{l.At - 1, l.At} {
			r := ref{n, at}
			if l.Columns {
				r = ref{at, n}
			}
			if at > 0 {
				moved[r] = true
			}
		}
	}
	s.moved = moved
}

// listEnd: rows put in at row at stand right under a list and above its total:
// a formula in row at reads a range that ends in the row before, which holds
// data there. It is that row, 0 for any other place.
func (b *book) listEnd(s *sheet, at int) (int, error) {
	var filled []int
	for col, row := range b.above {
		if row == at-1 {
			filled = append(filled, col)
		}
	}
	slices.Sort(filled)
	found := 0
	for r, c := range s.cells {
		if r.row != at || c.formula == nil {
			continue
		}
		_, err := eachRef(c.formula.text, s.name, func(sheet string, x *span) error {
			if found != 0 || !strings.EqualFold(sheet, s.name) || !x.ending(at-1) {
				return nil
			}
			if i, _ := slices.BinarySearch(filled, x.Col1); i < len(filled) && filled[i] <= x.Col2 {
				found = at - 1
			}
			return nil
		})
		if err != nil {
			return 0, fmt.Errorf("cell %s holds %w", r, err)
		}
	}
	return found, nil
}

// lastFilled is the last row above at that holds something, by column.
func (s *sheet) lastFilled(at int) map[int]int {
	out := map[int]int{}
	for r, c := range s.cells {
		if r.row < at && (c.value != "" || c.formula != nil) {
			out[r.col] = max(out[r.col], r.row)
		}
	}
	return out
}

// leftOut: y reads a list that the new lines stand at the edge of, and does
// not take them in, as in Excel. A person may well expect that it does. here:
// the formula stands in r on the same sheet.
func (b *book) leftOut(l Lines, here bool, r ref, y *span) bool {
	if l.Columns {
		if !y.two || y.rows || y.Row1 != y.Row2 || y.Col1 == y.Col2 {
			return false
		}
		return here && y.Col2 == l.At-1 && r.col == l.At || y.Col1 == l.At && l.At > 1
	}
	if !y.two || y.cols || y.Col1 != y.Col2 || y.Row1 == y.Row2 {
		return false
	}
	// A total under an empty row reads up to the last item above that.
	return y.Row1 == l.At && l.At > 1 || here && r.row == l.At && y.Row2 < l.At-1 && b.above[y.Col1] == y.Row2
}

// lastItem reads the last row of a list, which is written again above the new
// rows, and says what in it can't be.
func (b *book) lastItem(s *sheet, m *Moved) error {
	last := m.Last
	for r, c := range s.cells {
		if r.row != last {
			continue
		}
		if c.value != "" && c.formula == nil {
			v, ok := c.plainValue()
			if !ok {
				return errors.New("holds text with formats of its own or an error in " + r.String())
			}
			m.Written[s.name] = append(m.Written[s.name], Cell{Col: r.col, Row: r.row, Value: v})
		}
		if m.Cells == (Area{}) {
			m.Cells = Area{r.col, last, r.col, last}
		}
		m.Cells.Col1, m.Cells.Col2 = min(m.Cells.Col1, r.col), max(m.Cells.Col2, r.col)
	}
	if x := s.rows[last]; x != nil {
		if x.attrs != "" || x.styled {
			return errors.New("is hidden, grouped or formatted as a whole")
		}
		if x.height != "" {
			if !strings.Contains(x.height, `customHeight="1"`) {
				return errors.New("is as tall as its text needs")
			}
			_, rest, _ := strings.Cut(x.height, ` ht="`)
			v, _, _ := strings.Cut(rest, `"`)
			var err error
			if m.Height, err = strconv.ParseFloat(v, 64); err != nil || m.Height <= 0 {
				return errors.New("has a height that can't be read")
			}
		}
	}
	for _, g := range s.groups {
		if g.area.Row1 <= last && g.area.Row2 >= last {
			return errors.New("holds an array formula")
		}
	}
	for _, x := range []struct{ list, item, attr, why string }{
		{"mergeCells", "mergeCell", "ref", "holds merged cells"}, {"hyperlinks", "hyperlink", "ref", "holds a link"},
	} {
		for _, n := range s.rest[x.list] {
			for _, k := range n.kids {
				if a, ok := ParseArea(k.get(x.attr)); !ok || a.Row1 <= last && a.Row2 >= last {
					return errors.New(x.why)
				}
			}
		}
	}
	_, tables, _, ok := b.guarded(s)
	for _, a := range tables {
		if a.Row1 <= last && a.Row2 >= last {
			return errors.New("belongs to a table")
		}
	}
	if !ok {
		return errors.New("may belong to a table that can't be read")
	}
	return nil
}

// plainValue is what a cell holds, when writing it again gives the same cell.
func (c *cell) plainValue() (any, bool) {
	kind, rest, _ := strings.Cut(c.value, ":")
	switch {
	case c.other != "":
	case kind == "n":
		v, err := strconv.ParseFloat(rest, 64)
		return v, err == nil
	case kind == "b":
		return rest == "1", rest == "0" || rest == "1"
	case (strings.HasPrefix(c.value, "text<"+nsMain+" t ") || strings.HasPrefix(c.value, "text<"+nsMain+" t>")) && strings.Count(c.value, "</>") == 1:
		return c.text, c.text != "" && c.text[0] != '='
	}
	return nil, false
}

// held is what lines taken away hold, for the person who loses it.
func (s *sheet) held(l Lines) string {
	shown := map[int]ref{}
	count := 0
	for r, c := range s.cells {
		if _, stays := l.ref(r); stays || c.value == "" && c.formula == nil {
			continue
		}
		count++
		line, across := r.row, r.col
		if l.Columns {
			line, across = r.col, r.row
		}
		if first, ok := shown[line]; !ok || l.Columns && across < first.row || !l.Columns && across < first.col {
			shown[line] = r
		}
	}
	out := l.String()
	if count == 0 {
		return out + " (empty)"
	}
	var lines []int
	for n := range shown {
		lines = append(lines, n)
	}
	slices.Sort(lines)
	var words []string
	for _, n := range lines {
		if len(words) == 10 {
			words = append(words, "…")
			break
		}
		text := strings.TrimPrefix(s.cells[shown[n]].shows(), "n:")
		if r := []rune(text); len(r) > 40 {
			text = string(r[:40]) + "…"
		}
		words = append(words, strconv.Quote(text))
	}
	return fmt.Sprintf("%s (%d cells with content: %s)", out, count, strings.Join(words, ", "))
}

// fixed refuses what the engine leaves where it is, and tables and filters that
// would lose their heading or get columns nobody named.
func (b *book) fixed(s *sheet, l Lines) error {
	breaks, split := "rowBreaks", "ySplit"
	if l.Columns {
		breaks, split = "colBreaks", "xSplit"
	}
	if !l.Columns && s.hidesRest() {
		return errors.New("this sheet hides every row it does not list, so rows could show or vanish; show its rows first")
	}
	for _, n := range s.rest[breaks] {
		for _, k := range n.kids {
			if id, err := strconv.Atoi(k.get("id")); err != nil || id >= l.At-1 {
				return errors.New("this sheet has a page break set by hand behind these lines, which would stay where it is; take it out first")
			}
		}
	}
	for _, n := range s.rest["sheetViews"] {
		for _, v := range n.kids {
			if at, _ := strconv.ParseFloat(v.child("pane").get(split), 64); at > 0 && (v.child("pane").get("state") != "frozen" || float64(l.At) <= at) {
				return errors.New("these lines are kept in view, and the frozen part would not move with them")
			}
		}
	}
	for _, r := range s.part.rels {
		switch strings.TrimPrefix(r.kind, relDoc) {
		case "comments":
			for _, c := range b.parts[r.target].doc.child("commentList").list() {
				at, ok := parseRef(c.get("ref"))
				if to, stays := l.ref(at); !ok || !stays || to != at {
					return errors.New("cell " + c.get("ref") + " has a note, which can't be moved safely yet")
				}
			}
		case "table":
			doc := b.parts[r.target].doc
			a, ok := ParseArea(doc.get("ref"))
			if !ok {
				return errors.New("a table that can't be read")
			}
			if err := l.heading(doc, a, "the table "+strconv.Quote(doc.get("displayName"))); err != nil {
				return err
			}
		}
	}
	for _, n := range s.rest["autoFilter"] {
		a, ok := ParseArea(n.get("ref"))
		if !ok || n.child("sortState") != nil {
			return errors.New("a filter that can't be read")
		}
		if to, stays := l.area(a); !stays || l.Delete && !l.Columns && l.At <= a.Row1 && l.end() >= a.Row1 ||
			l.Columns && len(n.kids) > 0 && to.Col2-to.Col1 != a.Col2-a.Col1 {
			return errors.New("these lines belong to a filter that would lose its heading or its columns; take the filter out first")
		}
	}
	for _, x := range b.sheets {
		for _, n := range x.rest["hyperlinks"] {
			for _, k := range n.kids {
				to := strings.TrimPrefix(k.get("location"), "#")
				now, err := eachRef(to, x.name, func(sheet string, y *span) error {
					if !strings.EqualFold(sheet, s.name) {
						return nil
					}
					return l.span(y)
				})
				if err != nil || now != to {
					return fmt.Errorf("the link in %s leads to %s, which would move away from it", Quoted(x.name, k.get("ref")), to)
				}
			}
		}
	}
	return nil
}

func (l Lines) heading(doc *node, a Area, what string) error {
	now, stays := l.area(a)
	switch {
	case !stays:
		return errors.New(what + " would be gone; it can't be deleted here")
	case l.Columns && now.Col2-now.Col1 != a.Col2-a.Col1:
		return errors.New(what + " would get or lose a column, which isn't possible here")
	case l.Columns || !l.Delete:
		return nil
	}
	in := func(row int) bool { return row >= l.At && row <= l.end() }
	body := now.Row2 - now.Row1 + 1
	if doc.get("headerRowCount") != "0" {
		if body--; in(a.Row1) {
			return errors.New(what + " would lose its heading")
		}
	}
	if v := doc.get("totalsRowCount"); v != "" && v != "0" {
		if body--; in(a.Row2) {
			return errors.New(what + " would lose its total row")
		}
	}
	if body < 1 {
		return errors.New(what + " needs at least one row")
	}
	return nil
}

// formulas moves every reference to the sheet, wherever a formula holds it.
func (b *book) formulas(s *sheet, l Lines, m *Moved) error {
	object := Spot{} // the chart whose formulas are moved
	// text moves the formula of anything but a cell.
	text := func(n *node, own, what string) error {
		if movesAddresses(n.text) {
			return errors.New(what + " builds an address from text, which would not move")
		}
		extended, short := false, false
		out, err := eachRef(n.text, own, func(sheet string, x *span) error {
			if sheet == "" {
				return errors.New("a reference that does not say on which sheet it is")
			}
			if !strings.EqualFold(sheet, s.name) {
				return nil
			}
			if m.edge(*x) {
				short = true
			}
			if m.Last > 0 && !x.cols && x.Row1 == m.Last {
				return fmt.Errorf("it reads row %d, the last of the list, by itself", m.Last)
			}
			extended = extended || m.Last > 0 && x.ending(m.Last)
			return l.span(x)
		})
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		if extended {
			if spot := (Spot{What: what, Sheet: object.Sheet, Object: object.Object}); !slices.Contains(m.Extended, spot) {
				m.Extended = append(m.Extended, spot)
			}
		} else if short {
			if spot := (Spot{What: what, Sheet: object.Sheet, Object: object.Object}); !slices.Contains(m.Short, spot) {
				m.Short = append(m.Short, spot)
			}
		}
		if uneven(l.Columns, n.text, out) {
			return errors.New(what + " " + unevenRanges)
		}
		n.text = out
		return nil
	}
	for _, x := range b.sheets {
		refs := make([]ref, 0, len(x.cells))
		for r, c := range x.cells {
			if c.formula != nil {
				refs = append(refs, r)
			}
		}
		slices.SortFunc(refs, func(a, b ref) int {
			if a.row != b.row {
				return a.row - b.row
			}
			return a.col - b.col
		})
		if x.moved == nil {
			x.moved = map[ref]bool{}
		}
		for _, r := range refs {
			at := r
			if x == s {
				to, stays := l.ref(r)
				if !stays {
					continue
				}
				if at = to; r.row == m.Last {
					at = r
				}
			}
			if err := b.cellFormula(s, x, r, at, l, m); err != nil {
				return err
			}
		}
		for _, name := range []string{"conditionalFormatting", "dataValidations"} {
			for _, n := range x.rest[name] {
				var list []*node
				for _, f := range []string{"formula", "formula1", "formula2"} {
					n.find(nsMain, f, &list)
				}
				what := map[string]string{"conditionalFormatting": "a conditional format", "dataValidations": "a data validation"}[name] + " on sheet " + strconv.Quote(x.name)
				for _, f := range list {
					was := *f
					if err := text(f, x.name, what); err != nil {
						return err
					}
					if err := l.neighbours(x.name, s.name, n, f, was.text, what); err != nil {
						return err
					}
				}
				if err := b.thresholds(n, func(f *node) error { return text(f, x.name, what) }); err != nil {
					return err
				}
			}
		}
		if x.part == nil {
			continue
		}
		for _, r := range x.part.rels {
			if strings.TrimPrefix(r.kind, relDoc) != "table" {
				continue
			}
			var list []*node
			b.parts[r.target].doc.find(nsMain, "calculatedColumnFormula", &list)
			b.parts[r.target].doc.find(nsMain, "totalsRowFormula", &list)
			for _, f := range list {
				if err := text(f, x.name, "a table on sheet "+strconv.Quote(x.name)); err != nil {
					return err
				}
			}
		}
		p, objects, why := b.drawing(x)
		if why != "" {
			return errors.New(why)
		}
		for i, o := range objects {
			chart := b.chartOf(p, o)
			if chart == nil {
				continue
			}
			object = Spot{Sheet: x.name, Object: i + 1}
			var list, runs []*node
			title := ""
			if n := chartChild(chart.doc, "title"); n != nil {
				n.find(nsDrawing, "t", &runs)
			}
			for _, t := range runs {
				title += t.text
			}
			chart.doc.find(nsChart, "f", &list)
			for _, f := range list {
				if err := text(f, "", "chart "+strconv.Quote(title)+" on sheet "+strconv.Quote(x.name)); err != nil {
					return err
				}
			}
		}
	}
	object = Spot{}
	for i, d := range b.names {
		if err := l.counted(d); err != nil {
			return err
		}
		n := &node{text: d.text}
		what := "the name " + strconv.Quote(d.name)
		switch strings.ToLower(d.name) {
		case "_xlnm.print_area":
			what = "the print area of sheet " + strconv.Quote(d.sheet)
		case "_xlnm.print_titles":
			what = "the rows and columns printed on every page"
		}
		titles := strings.EqualFold(d.name, printTitles)
		if err := text(n, "", what); err != nil {
			if titles && errors.Is(err, errGone) {
				return errors.New(what + " would be gone; set print.repeat_rows to other rows or none first, in a call of its own")
			}
			return err
		}
		if titles && n.text != d.text {
			spans, err := printSpans(n.text, s.name)
			if err != nil || !strings.EqualFold(d.sheet, s.name) || m.Titles != nil {
				return errors.New(what + " can't be moved with these lines")
			}
			m.Titles = &[2]string{}
			for _, x := range spans {
				x.fixed = [4]bool{}
				i := 0
				if x.cols {
					i = 1
				}
				if m.Titles[i] != "" || !x.rows && !x.cols {
					return errors.New(what + " can't be moved with these lines")
				}
				m.Titles[i] = x.String()
			}
		}
		b.names[i].text = n.text
	}
	return nil
}

// cellFormula moves the formula of the cell r of sheet x, which is at after.
func (b *book) cellFormula(s, x *sheet, r, at ref, l Lines, m *Moved) error {
	c := x.cells[r]
	where := "cell " + Quoted(x.name, r.String())
	if movesAddresses(c.formula.text) {
		return errors.New(where + " builds an address from text, which would not move")
	}
	extended := false
	engine, err := eachRef(c.formula.text, x.name, func(sheet string, x *span) error {
		if !strings.EqualFold(sheet, s.name) {
			return nil
		}
		return l.span(x)
	})
	out := engine
	last := x == s && r.row == m.Last
	if err == nil && m.Last > 0 {
		out, err = eachRef(c.formula.text, x.name, func(sheet string, y *span) error {
			if !strings.EqualFold(sheet, s.name) {
				return nil
			}
			extended = extended || y.ending(m.Last) && (!last || y.fixed[3])
			return y.grow(m.Last, l.Count, last)
		})
	}
	if errors.Is(err, errGone) {
		return fmt.Errorf("%s reads cells that would be gone (=%s); change or empty it first", where, c.formula.text)
	}
	if err != nil {
		return fmt.Errorf("%s holds %w", where, err)
	}
	if m.Last > 0 && (out != engine || last) {
		if c.formula.get("t") != "" {
			return errors.New(where + " holds an array formula that reads the last row of the list")
		}
		m.Written[x.name] = append(m.Written[x.name], Cell{Col: at.col, Row: at.row, Value: Formula(out)})
	}
	if uneven(l.Columns, c.formula.text, out) {
		return fmt.Errorf("%s (=%s) %s", where, clipped(c.formula.text), unevenRanges)
	}
	if extended {
		m.Extended = append(m.Extended, Spot{What: "the formula in", Sheet: x.name, Area: Area{at.col, at.row, at.col, at.row}})
	}
	here := Area{at.col, at.row, at.col, at.row}
	if !l.Delete {
		// on: a running balance, or the last item read elsewhere.
		short, on := !extended && b.tableTotal(s, x, r, c.formula.text, m.Lines), false
		_, _ = eachRef(c.formula.text, x.name, func(sheet string, y *span) error {
			if strings.EqualFold(sheet, s.name) {
				short = short || b.leftOut(l, x == s, r, y) || !extended && m.edge(*y)
				on = on || b.goesOn(s, x, r, m.Lines, *y)
			}
			return nil
		})
		if short || on {
			m.Short = append(m.Short, Spot{Sheet: x.name, Area: here})
		}
	}
	if byNumber(l.Columns, c.formula.text, out) {
		m.Check = append(m.Check, Spot{What: "finds a row or column by its number, which did not change with the range:", Sheet: x.name, Area: here})
	}
	if out != c.formula.text || at != r {
		x.moved[at] = true
	}
	c.formula.text = out
	return nil
}

// places moves the areas that elements of the sheet name.
func (b *book) places(s *sheet, l Lines, m *Moved) error {
	// cut: the first of its lines goes and others stay.
	cut := func(a Area) bool {
		from, to := l.axis(a)
		return l.Delete && from >= l.At && from <= l.end() && to > l.end()
	}
	for _, n := range s.rest["mergeCells"] {
		for _, k := range n.kids {
			if a, ok := ParseArea(k.get("ref")); ok && cut(a) {
				if c := s.cells[ref{a.Col1, a.Row1}]; c != nil && (c.value != "" || c.formula != nil) {
					return fmt.Errorf("the merged area %s would lose what it shows, which stands in its first cell, and keep the rest of its cells; write it again after deleting all of the area, or take the merge off first", a)
				}
			}
		}
	}
	for _, g := range s.groups {
		if from, to := l.axis(g.area); from != to && (l.Delete && l.At <= to && l.end() >= from && (l.At > from || l.end() < to) || !l.Delete && l.At > from && l.At <= to) {
			return fmt.Errorf("the array formula in %s stands in cells that these lines would cut", g.area)
		}
	}
	move := func(n *node, name, what string) (bool, error) {
		var out []string
		for _, text := range strings.Fields(n.get(name)) {
			a, ok := ParseArea(text)
			if !ok {
				return false, errors.New(what + " that can't be read")
			}
			if m.Last > 0 && a.Row1 == m.Last {
				return false, fmt.Errorf("%s begins in row %d, the last of the list; put the new rows in before it instead", what, m.Last)
			}
			now, stays := l.area(a)
			if !stays {
				continue
			}
			if _, to := l.axis(now); to > l.most() {
				return false, errors.New(what + " reaches the end of the sheet")
			}
			if m.Last > 0 && a.Row2 == m.Last {
				m.Extended = append(m.Extended, Spot{What: what + " of", Sheet: s.name, Area: now})
			}
			out = append(out, now.String())
		}
		for i := range n.attrs {
			if n.attrs[i].space == "" && n.attrs[i].name == name {
				n.attrs[i].value = strings.Join(out, " ")
			}
		}
		return len(out) > 0, nil
	}
	for _, x := range []struct{ list, attr, what string }{
		{"mergeCells", "ref", "a merged area"}, {"hyperlinks", "ref", "a link"}, {"dataValidations", "sqref", "the data validation"},
	} {
		var lists []*node
		for _, n := range s.rest[x.list] {
			var kids []*node
			for _, k := range n.kids {
				stays, err := move(k, x.attr, x.what)
				if err != nil {
					return err
				}
				if a, ok := ParseArea(k.get("ref")); stays && x.list == "mergeCells" && ok && a.size() == 1 {
					stays = false
				}
				if stays {
					kids = append(kids, k)
				} else if id := relID(k); id != "" {
					s.part.rels = slices.DeleteFunc(s.part.rels, func(r relationship) bool { return r.id == id })
				}
			}
			n.kids = kids
			for i := range n.attrs {
				if n.attrs[i].space == "" && n.attrs[i].name == "count" {
					n.attrs[i].value = strconv.Itoa(len(kids))
				}
			}
			if len(kids) > 0 {
				lists = append(lists, n)
			}
		}
		b.replace(s, x.list, lists)
	}
	var formats []*node
	for _, n := range s.rest["conditionalFormatting"] {
		stays, err := move(n, "sqref", "the conditional format")
		if err != nil {
			return err
		}
		if stays {
			formats = append(formats, n)
		}
	}
	b.replace(s, "conditionalFormatting", formats)
	filters := s.rest["autoFilter"]
	for _, r := range s.part.rels {
		if strings.TrimPrefix(r.kind, relDoc) == "table" {
			doc := b.parts[r.target].doc
			if doc.child("sortState") != nil || doc.child("autoFilter").child("sortState") != nil {
				return errors.New("a sorted table, which can't be moved safely")
			}
			filters = append(slices.Clone(filters), doc)
			if f := doc.child("autoFilter"); f != nil {
				filters = append(filters, f)
			}
		}
	}
	for _, n := range filters {
		if _, err := move(n, "ref", "the filter or table"); err != nil {
			return err
		}
	}
	return nil
}

func (b *book) replace(s *sheet, name string, list []*node) {
	if len(list) == 0 {
		delete(s.rest, name)
	} else {
		s.rest[name] = list
	}
	s.part.doc.kids = slices.DeleteFunc(slices.Clone(s.part.doc.kids), func(n *node) bool { return n.is(name) && !slices.Contains(list, n) })
}

// objects moves charts and pictures. One that lies over the lines grows or
// shrinks with them, unless it says it keeps its size or its place.
func (b *book) objects(s *sheet, l Lines) error {
	_, objects, why := b.drawing(s)
	if why != "" {
		return errors.New(why)
	}
	line, off, side := "row", "rowOff", "cy"
	size := s.rowEMU
	if l.Columns {
		line, off, side, size = "col", "colOff", "cx", s.columnEMU
	}
	for _, o := range objects {
		if o.name == "absoluteAnchor" || attrsWithout(o) == ` :editAs="absolute"` {
			continue
		}
		field := func(corner, name string) *node {
			for _, k := range o.kids {
				if k.space == nsDraw && k.name == corner {
					for _, f := range k.kids {
						if f.name == name {
							return f
						}
					}
				}
			}
			return nil
		}
		from, to := field("from", line), field("to", line)
		if from == nil || o.name == "twoCellAnchor" && to == nil {
			return errors.New("a picture or chart whose place can't be read")
		}
		// at moves one corner and says by how much the object lost there.
		at := func(corner string, n *node) error {
			was, err := strconv.Atoi(n.text)
			if err != nil || was < 0 {
				return errors.New("a picture or chart whose place can't be read")
			}
			now, _, stays := l.run(was+1, was+1)
			if !stays {
				now = l.At
				if o := field(corner, off); o != nil {
					o.text = "0"
				}
			}
			n.text = strconv.Itoa(now - 1)
			return nil
		}
		if o.get("editAs") == "oneCell" || to == nil {
			was := atoi(from.text)
			if err := at("from", from); err != nil {
				return err
			}
			if to != nil {
				to.text = strconv.Itoa(atoi(to.text) + atoi(from.text) - was)
			}
			continue
		}
		// The engine presses an object flat when the line it ends in goes.
		if last := atoi(to.text) + 1; l.Delete && last >= l.At && last <= l.end() {
			return errors.New("a chart or picture ends there and would lose its size; move it first, in a call of its own")
		}
		// The size it states follows from the lines that came or went under it.
		change := 0
		first, last := atoi(from.text)+1, atoi(to.text)+1
		inFirst := 0
		if f := field("from", off); f != nil {
			inFirst = atoi(f.text)
		}
		for n := l.At; n <= l.end(); n++ {
			if l.Delete && (n < first || n > last) || !l.Delete && (first >= l.At || last < l.At) {
				continue
			}
			line := n
			if !l.Delete {
				line = l.most() // a new line has the usual size
			}
			emu, ok := size(line)
			if s.hides(l.Columns, line) {
				emu, ok = 0, true
			}
			if !ok {
				return errors.New("a picture or chart lies over lines whose size can't be read")
			}
			if l.Delete {
				if n == first {
					emu -= inFirst
				}
				emu = -emu
			}
			change += emu
		}
		if err := errors.Join(at("from", from), at("to", to)); err != nil {
			return err
		}
		var list []*node
		o.find(nsDrawing, "ext", &list)
		if len(list) != 1 || change == 0 {
			continue
		}
		for i := range list[0].attrs {
			if a := &list[0].attrs[i]; a.name == side {
				a.value = strconv.Itoa(max(0, atoi(a.value)+change))
			}
		}
	}
	return nil
}

func (s *sheet) hides(columns bool, n int) bool {
	if columns {
		return strings.Contains(s.col(n).attrs, `hidden="1"`)
	}
	x := s.rows[n]
	return x != nil && strings.Contains(x.attrs, `hidden="1"`)
}

// grid moves the cells, the rows and the columns themselves.
func (b *book) grid(s *sheet, l Lines, m *Moved) {
	cells := make(map[ref]*cell, len(s.cells))
	for r, c := range s.cells {
		to, stays := l.ref(r)
		if !stays {
			continue
		}
		if r.row == m.Last && m.Last > 0 {
			// The last item stays, and the new rows look like it.
			cells[r] = c
			for n := 1; n <= l.Count; n++ {
				cells[ref{r.col, r.row + n}] = &cell{format: c.format}
			}
			continue
		}
		cells[to] = c
	}
	s.cells = cells
	for i := range s.groups {
		g := &s.groups[i]
		if a, ok := l.area(g.area); ok {
			g.area = a
			g.first, _ = l.ref(g.first)
			if c := s.cells[g.first]; c != nil && c.formula != nil {
				for j := range c.formula.attrs {
					if c.formula.attrs[j].name == "ref" {
						c.formula.attrs[j].value = a.String()
					}
				}
			}
		} else {
			g.area = Area{}
		}
	}
	s.groups = slices.DeleteFunc(s.groups, func(g group) bool { return g.area == Area{} })
	if l.Columns {
		var cols []column
		for _, c := range s.cols {
			if !l.Delete && c.min < l.At && c.max >= l.At-1 {
				// New columns are as wide as the one before them, but not hidden.
				left, added, right := c, c, c
				left.max, right.min, right.max = l.At-1, l.At+l.Count, c.max+l.Count
				added.min, added.max, added.attrs = l.At, l.At+l.Count-1, ""
				cols = append(cols, left, added, right)
				continue
			}
			var ok bool
			if c.min, c.max, ok = l.run(c.min, c.max); ok {
				cols = append(cols, c)
			}
		}
		for i := range cols {
			cols[i].max = min(cols[i].max, lastCol)
		}
		s.cols = slices.DeleteFunc(cols, func(c column) bool { return c.min > c.max })
		return
	}
	rows := make(map[int]*row, len(s.rows))
	for n, x := range s.rows {
		if n == m.Last && m.Last > 0 {
			for k := 0; k <= l.Count; k++ {
				rows[n+k] = x
			}
			continue
		}
		if to, _, ok := l.run(n, n); ok {
			rows[to] = x
		}
	}
	if above := s.rows[l.At-1]; above != nil && !l.Delete && m.Last == 0 {
		for n := range l.Count { // like the one above, but not hidden
			rows[l.At+n] = &row{format: above.format, styled: above.styled, height: above.height}
		}
	}
	s.rows = rows
}
