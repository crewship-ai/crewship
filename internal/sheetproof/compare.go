package sheetproof

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Change is what a save was asked to change. The zero Change is none.
type Change struct {
	// Sheets are the workbook's sheets after the change, in order. Nil: the same
	// sheets, unchanged.
	Sheets []Sheet
	// Calculated says whether the result of an unchanged formula may be another
	// one than the file held. Nil: results stay.
	Calculated func(formula string) bool
}

// Sheet is one sheet after the change.
type Sheet struct {
	Name string
	// From is the sheet's name before, "" for a new sheet.
	From string
	// Hidden is set when the change hides or shows the sheet.
	Hidden *bool
	// Cells hold whatever the change writes there.
	Cells []Area
	// Formats are areas whose format changes, only as named.
	Formats []Format
	// Widths and Heights are columns and rows whose size changes (1-based).
	Widths, Heights []Span
	// Merge and Unmerge are merged areas added and removed.
	Merge, Unmerge []Area
	// Freeze are the rows and columns to keep in view.
	Freeze *Freeze
	// TabColor is set when the tab's colour changes.
	TabColor bool
	// Charts are the sheet's charts after the change, when it changes them.
	Charts []Chart
	// ChangesCharts says Charts is meant.
	ChangesCharts bool
}

// Format is an area and the parts of its format that change.
type Format struct {
	Area
	Number, Font, Fill, Border, Align bool
}

// Span is a run of columns or rows.
type Span struct{ First, Last int }

// Freeze is a frozen pane; zero is none.
type Freeze struct{ Rows, Cols int }

// Chart is one drawing object of a sheet after the change: one the sheet had
// before, or a new chart.
type Chart struct {
	// Sheet and Index name the object before the change (0-based, in the sheet's
	// order). A new chart has Sheet "".
	Sheet string
	Index int
	// Moved: its place may differ. Edited: its look may, never its data.
	Moved, Edited bool
}

// Difference is one thing that is not the same, in words for a person.
type Difference struct {
	Where string `json:"where"`
	What  string `json:"what"`
}

// Differences is the error of workbooks that differ beyond the change.
type Differences []Difference

func (d Differences) Error() string {
	if len(d) == 0 {
		return "no difference"
	}
	return fmt.Sprintf("%s: %s (%d in all)", d[0].Where, d[0].What, len(d))
}

const maxDifferences = 20

type comparer struct {
	a, b    *book
	change  Change
	renamed map[string]string // lower-case sheet name before → after; "" when deleted
	moved   bool              // the list of sheets changed
	out     Differences
	open    map[[2]*part]bool
	same    map[[2]*part]string
}

// Compare returns nil when candidate is base with change and nothing else, and
// Differences (or why a file can't be compared) otherwise.
func Compare(base, candidate []byte, change Change) error {
	a, err := readBook(base)
	if err != nil {
		return fmt.Errorf("before: %w", err)
	}
	b, err := readBook(candidate)
	if err != nil {
		return fmt.Errorf("after: %w", err)
	}
	c := &comparer{a: a, b: b, change: change, renamed: map[string]string{}, open: map[[2]*part]bool{}, same: map[[2]*part]string{}}
	return c.run()
}

func (c *comparer) add(where, what string) {
	if len(c.out) < maxDifferences {
		c.out = append(c.out, Difference{where, what})
	}
}

func (c *comparer) run() error {
	sheets := c.change.Sheets
	if sheets == nil {
		for _, s := range c.a.sheets {
			sheets = append(sheets, Sheet{Name: s.name, From: s.name})
		}
	}
	before := map[string]*sheet{}
	for _, s := range c.a.sheets {
		before[s.name] = s
		c.renamed[strings.ToLower(s.name)] = ""
	}
	c.moved = len(sheets) != len(c.a.sheets)
	for i, s := range sheets {
		if s.From != "" {
			if before[s.From] == nil || c.renamed[strings.ToLower(s.From)] != "" {
				return errors.New("change: no such sheet")
			}
			c.renamed[strings.ToLower(s.From)] = strings.ToLower(s.Name)
		}
		c.moved = c.moved || c.a.sheets[i].name != s.From
	}
	if len(sheets) != len(c.b.sheets) {
		c.add("workbook", "the number of sheets differs")
		return c.out
	}
	for i, s := range sheets {
		now := c.b.sheets[i]
		if now.name != s.Name {
			c.add("workbook", "the sheets or their order differ")
			return c.out
		}
		hidden := s.Hidden != nil && *s.Hidden
		old := before[s.From]
		switch {
		case s.Hidden != nil && hidden != (now.state == "hidden") || s.Hidden != nil && !hidden && now.state != "",
			s.Hidden == nil && old != nil && old.state != now.state,
			s.Hidden == nil && old == nil && now.state != "":
			c.add("workbook", "sheet "+strconv.Quote(s.Name)+" is hidden or shown")
		}
		if old == nil {
			old = &sheet{name: s.Name, attrs: now.attrs, cells: map[ref]*cell{}, rows: map[int]*row{}, rest: map[string][]*node{}}
			if err := c.newSheet(now); err != "" {
				c.add("sheet "+strconv.Quote(s.Name), err)
			}
		}
		c.sheet(old, now, s)
	}
	c.workbook()
	c.styles()
	c.packages()
	if len(c.out) > 0 {
		return c.out
	}
	return nil
}

func (c *comparer) workbook() {
	x, y := c.a.main.doc, c.b.main.doc
	if attrsWithout(x) != attrsWithout(y) {
		c.add("workbook", "its attributes differ")
	}
	pick := func(n *node) []*node {
		var out []*node
		for _, k := range n.kids {
			switch {
			case k.is("sheets") || k.is("definedNames"):
				continue
			case k.is("bookViews"):
				copied := *k
				copied.kids = nil
				for _, v := range k.kids {
					view := *v
					view.attrs = nil
					for _, a := range v.attrs {
						if a.space == "" && a.name == "activeTab" && (a.value == "0" || c.moved) || a.space == "" && a.name == "firstSheet" && c.moved {
							continue
						}
						view.attrs = append(view.attrs, a)
					}
					copied.kids = append(copied.kids, &view)
				}
				k = &copied
			}
			out = append(out, k)
		}
		return out
	}
	c.nodes("workbook", c.a.main, pick(x), c.b.main, pick(y))

	var want []definedName
	for _, d := range c.a.names {
		if d.sheet != "" {
			if d.sheet = c.renamed[strings.ToLower(d.sheet)]; d.sheet == "" {
				continue // it belonged to a deleted sheet
			}
		}
		want = append(want, d)
	}
	got := append([]definedName(nil), c.b.names...)
	for i := range got {
		got[i].sheet = strings.ToLower(got[i].sheet)
	}
	key := func(d definedName) string { return strings.ToLower(d.name) + "\x00" + d.sheet }
	sort.SliceStable(want, func(i, j int) bool { return key(want[i]) < key(want[j]) })
	sort.SliceStable(got, func(i, j int) bool { return key(got[i]) < key(got[j]) })
	if len(want) != len(got) {
		c.add("workbook", "the number of defined names differs")
		return
	}
	for i := range want {
		if key(want[i]) != key(got[i]) || want[i].attrs != got[i].attrs || !c.sameFormula(want[i].text, got[i].text) {
			c.add("workbook", "the defined name "+strconv.Quote(want[i].name)+" differs")
		}
	}
}

func (c *comparer) styles() {
	pick := func(n *node) []*node {
		var out []*node
		for _, k := range n.kids {
			switch k.name {
			case "numFmts", "fonts", "fills", "borders", "cellStyleXfs", "cellXfs", "cellStyles":
				if k.space == nsMain {
					continue
				}
			}
			out = append(out, k)
		}
		return out
	}
	if attrsWithout(c.a.styles.doc) != attrsWithout(c.b.styles.doc) {
		c.add("styles", "its attributes differ")
	}
	c.nodes("styles", c.a.styles, pick(c.a.styles.doc), c.b.styles, pick(c.b.styles.doc))
	if strings.Join(c.a.named, "\n") != strings.Join(c.b.named, "\n") {
		c.add("styles", "the named cell styles differ")
	}
}

// packages compares what no element points to: the relationships an element
// does not name, and the parts nothing leads to.
func (c *comparer) packages() {
	c.leftovers("file", &part{rels: c.a.root}, &part{rels: c.b.root})
	c.leftovers("workbook", c.a.main, c.b.main)
	x, y := c.a.orphans(), c.b.orphans()
	for name, p := range x {
		if q := y[name]; q == nil || q.kind != p.kind || !bytes.Equal(p.raw, q.raw) {
			c.add("file", "the part "+name+" differs or is missing")
		}
	}
	for name := range y {
		if x[name] == nil {
			c.add("file", "a new part "+name)
		}
	}
}

func (p *pkg) orphans() map[string]*part {
	reached := map[string]bool{}
	var walk func([]relationship)
	walk = func(rels []relationship) {
		for _, r := range rels {
			if !r.external && !reached[r.target] {
				reached[r.target] = true
				walk(p.parts[r.target].rels)
			}
		}
	}
	walk(p.root)
	out := map[string]*part{}
	for name, x := range p.parts {
		if !reached[name] {
			out[name] = x
		}
	}
	return out
}

// unnamed are kinds of relationship a part has without an element naming it;
// for them the id says nothing. Any other unnamed relationship keeps its id.
var unnamed = map[string]bool{"styles": true, "theme": true, "sharedStrings": true, "calcChain": true, "sheetMetadata": true,
	"comments": true, "pivotTable": true, "pivotCacheDefinition": true, "officeDocument": true, "extended-properties": true, "custom-properties": true}

func namedIDs(n *node, out map[string]bool) {
	if n == nil {
		return
	}
	for _, a := range n.attrs {
		if a.space == nsRel {
			out[a.value] = true
		}
	}
	for _, k := range n.kids {
		namedIDs(k, out)
	}
}

func (c *comparer) leftovers(where string, x, y *part) {
	if why := c.sameLeftovers(x, y); why != "" {
		c.add(where, why)
	}
}

func (c *comparer) sameLeftovers(x, y *part) string {
	pick := func(b *book, p *part) []relationship {
		ids := map[string]bool{}
		namedIDs(p.doc, ids)
		var out []relationship
		for _, r := range p.rels {
			if ids[r.id] || !r.external && b.reserved[b.parts[r.target]] || !r.external && b.parts[r.target] == b.main {
				continue
			}
			short := strings.TrimPrefix(r.kind, relDoc)
			if p.name == "" || unnamed[short] {
				r.id = ""
			}
			out = append(out, r)
		}
		return out
	}
	left := pick(c.b, y)
next:
	for _, r := range pick(c.a, x) {
		why := "missing"
		for i, q := range left {
			if q.id != r.id || q.kind != r.kind {
				continue
			}
			if why = c.sameTarget(r, q); why == "" {
				left = append(left[:i:i], left[i+1:]...)
				continue next
			}
		}
		if r.kind == relDoc+"calcChain" && why == "missing" {
			continue
		}
		return r.kind[strings.LastIndexByte(r.kind, '/')+1:] + ": " + why
	}
	for _, q := range left {
		return "a new " + q.kind[strings.LastIndexByte(q.kind, '/')+1:]
	}
	return ""
}

func (c *comparer) sameTarget(r, q relationship) string {
	if r.kind != q.kind || r.external != q.external {
		return "it points elsewhere"
	}
	if r.external {
		if r.target != q.target {
			return "an outside address differs"
		}
		return ""
	}
	return c.sameParts(c.a.parts[r.target], c.b.parts[q.target])
}

func (c *comparer) sameParts(x, y *part) string {
	key := [2]*part{x, y}
	if why, ok := c.same[key]; ok {
		return why
	}
	if c.open[key] || c.a.reserved[x] || c.b.reserved[y] {
		return "parts that lead back to each other"
	}
	c.open[key] = true
	defer delete(c.open, key)
	why := ""
	switch {
	case x.kind != y.kind:
		why = "its type differs"
	case x.doc == nil:
		if !bytes.Equal(x.raw, y.raw) {
			why = "its content differs"
		}
	default:
		why = c.sameNode(x, x.doc, y, y.doc)
	}
	if why == "" {
		why = c.sameLeftovers(x, y)
	}
	c.same[key] = why
	return why
}

const nsChart = "http://schemas.openxmlformats.org/drawingml/2006/chart"

// formulas are the elements whose text is a formula that can name a sheet.
var formulas = map[string]bool{
	nsMain + " f": true, nsMain + " formula": true, nsMain + " formula1": true, nsMain + " formula2": true,
	nsMain + " calculatedColumnFormula": true, nsMain + " totalsRowFormula": true, nsChart + " f": true,
	"http://schemas.microsoft.com/office/excel/2006/main f": true,
}

func (c *comparer) sameNode(px *part, x *node, py *part, y *node) string {
	if x.space != y.space || x.name != y.name {
		return "it has " + y.name + " in place of " + x.name
	}
	if x.space == nsChart && (x.name == "numCache" || x.name == "strCache") && c.change.Calculated != nil {
		return "" // the points of a chart follow its cells
	}
	if len(x.attrs) != len(y.attrs) {
		return x.name + " has other attributes"
	}
	for i, a := range x.attrs {
		b := y.attrs[i]
		if a.space != b.space || a.name != b.name {
			return x.name + " has other attributes"
		}
		switch {
		case a.space == nsRel:
			r, ok1 := px.relOf[a.value]
			q, ok2 := py.relOf[b.value]
			if !ok1 || !ok2 {
				return x.name + " points nowhere"
			}
			if why := c.sameTarget(r, q); why != "" {
				return x.name + ": " + why
			}
		case a.value == b.value:
		case x.space == nsMain && x.name == "hyperlink" && a.name == "location" && c.sameFormula(a.value, b.value):
		default:
			return x.name + " " + a.name + " differs"
		}
	}
	if x.text != y.text && !(formulas[x.space+" "+x.name] && c.sameFormula(x.text, y.text)) {
		return x.name + " differs"
	}
	if formulas[x.space+" "+x.name] && !c.sameFormula(x.text, y.text) {
		return x.name + " names a sheet that changed"
	}
	if len(x.kids) != len(y.kids) {
		return x.name + " has other content"
	}
	for i := range x.kids {
		if why := c.sameNode(px, x.kids[i], py, y.kids[i]); why != "" {
			return why
		}
	}
	return ""
}

// sameFormula: y is x with the sheets' new names.
func (c *comparer) sameFormula(x, y string) bool {
	if c.change.Sheets == nil {
		return x == y
	}
	lost := false
	renaming := false
	mapped, ok := sheetRefs(x, func(s string) string {
		s = strings.ToLower(s)
		now, known := c.renamed[s]
		if !known {
			return s
		}
		lost = lost || now == ""
		return now
	})
	for old, now := range c.renamed {
		renaming = renaming || old != now
	}
	// INDIRECT finds a sheet by a text nobody rewrites.
	if !ok || lost || renaming && strings.Contains(strings.ToUpper(x), "INDIRECT(") {
		return false
	}
	now, ok := sheetRefs(y, strings.ToLower)
	return ok && mapped == now
}

func (c *comparer) nodes(where string, px *part, x []*node, py *part, y []*node) {
	i, j := 0, 0
	for i < len(x) || j < len(y) {
		switch {
		case i == len(x):
			c.add(where, "a new "+y[j].name)
			j++
		case j == len(y) || x[i].name != y[j].name && len(x)-i > len(y)-j:
			c.add(where, x[i].name+" is missing")
			i++
		case x[i].name != y[j].name && len(x)-i < len(y)-j:
			c.add(where, "a new "+y[j].name)
			j++
		default:
			if why := c.sameNode(px, x[i], py, y[j]); why != "" {
				c.add(where, x[i].name+": "+why)
			}
			i++
			j++
		}
	}
}
