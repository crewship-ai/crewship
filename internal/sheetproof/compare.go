package sheetproof

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// Difference is one thing that is not the same, in words for a person.
type Difference struct {
	Where string `json:"where"`
	What  string `json:"what"`
	// Ref is the Ref of what was asked for, when asking for it in another way
	// helps. Nothing is lost then: the request does not give what it looks like.
	Ref string `json:"-"`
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
	a, b     *book
	change   Change
	renamed  map[string]string // lower-case sheet name before → after; "" when deleted
	moved    bool              // the list of sheets changed
	shuffled bool              // a sheet was renamed, moved, deleted or put between others
	// reached says whether a formula's result can follow from the change.
	reached func(sheet, ref string) bool
	results bool // some result is not the one the file held
	out     Differences
	spill   *Difference // a new formula that the engine keeps as one that can spill
	ctx     context.Context
	stopped error // why it could not be finished
	steps   int
	points  int
	open    map[[2]*part]bool
	same    map[[2]*part]string
}

// moves says whether the list of sheets changes, by their names before.
func (c Change) moves(a *book) bool {
	if c.Sheets == nil {
		return false
	}
	if len(c.Sheets) != len(a.sheets) {
		return true
	}
	for i, s := range c.Sheets {
		if s.From != a.sheets[i].name {
			return true
		}
	}
	return false
}

// Compare returns nil when candidate is base with change and nothing else, and
// Differences (or why the files can't be compared) otherwise.
func Compare(ctx context.Context, base, candidate []byte, change Change) error {
	if err := change.bounded(); err != nil {
		return fmt.Errorf("the change: %w", err)
	}
	a, err := readBook(ctx, base)
	if err != nil {
		return fmt.Errorf("before: %w", err)
	}
	lines := map[string][]Lines{}
	for _, s := range change.Sheets {
		if s.From != "" && len(s.Lines) > 0 {
			lines[s.From] = s.Lines
		}
	}
	if len(lines) > 0 {
		if _, err := a.shift(ctx, lines); err != nil {
			return fmt.Errorf("the change: %w", err)
		}
	}
	files, err := open(ctx, candidate)
	if err != nil {
		return fmt.Errorf("after: %w", err)
	}
	if a.bare() {
		if err := files.dropUsual(a.pkg, change.moves(a)); err != nil {
			return Differences{{Where: "workbook", What: err.Error()}}
		}
	}
	b, err := bookOf(files)
	if err != nil {
		return fmt.Errorf("after: %w", err)
	}
	c := &comparer{ctx: ctx, a: a, b: b, change: change, renamed: map[string]string{}, open: map[[2]*part]bool{}, same: map[[2]*part]string{}}
	err = c.run(candidate)
	if c.spill != nil && errors.As(err, new(Differences)) {
		return Differences{*c.spill} // the rest comes with it, and another formula avoids it
	}
	return err
}

func (c *comparer) add(where, what string) {
	if len(c.out) < maxDifferences {
		c.out = append(c.out, Difference{Where: where, What: what})
	}
}

// ask is add for what another request can avoid.
func (c *comparer) ask(ref, where, what string) {
	if len(c.out) < maxDifferences {
		c.out = append(c.out, Difference{where, what, ref})
	}
}

func (c *comparer) run(candidate []byte) (err error) {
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
	c.shuffled = len(sheets) < len(c.a.sheets)
	for i, s := range sheets {
		if s.From != "" {
			if before[s.From] == nil || c.renamed[strings.ToLower(s.From)] != "" {
				return errors.New("change: no such sheet")
			}
			c.renamed[strings.ToLower(s.From)] = strings.ToLower(s.Name)
		}
		c.moved = c.moved || c.a.sheets[i].name != s.From
		if i < len(c.a.sheets) {
			c.shuffled = c.shuffled || c.a.sheets[i].name != s.From || s.Name != s.From
		} else {
			c.shuffled = c.shuffled || s.From != ""
		}
	}
	if c.shuffled {
		for _, b := range []*book{c.a, c.b} {
			if why := b.unplain(); why != "" {
				c.add("workbook", "its sheets can't be renamed, moved or deleted safely, it has "+why)
				return c.out
			}
		}
		for _, s := range c.a.sheets {
			if _, _, tables, _ := c.a.guarded(s); tables && c.renamed[strings.ToLower(s.name)] == "" {
				c.add("sheet "+strconv.Quote(s.name), "a sheet with a table can't be deleted safely")
				return c.out
			}
		}
	}
	if len(sheets) != len(c.b.sheets) {
		c.add("workbook", "the number of sheets differs")
		return c.out
	}
	if c.change.Sheets != nil {
		var changed []sheetresults.Cell
		for _, s := range sheets {
			for _, w := range s.Cells {
				changed = append(changed, sheetresults.Cell{Sheet: s.Name, Column: w.Col, Row: w.Row})
			}
			if old := before[s.From]; old != nil {
				for r := range old.moved {
					changed = append(changed, sheetresults.Cell{Sheet: s.Name, Column: r.col, Row: r.row})
				}
			}
		}
		if c.reached, err = sheetresults.Reached(c.ctx, candidate, changed); err != nil {
			return fmt.Errorf("after: %w", err)
		}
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
		if c.change.Sheets != nil && old.id != "" && old.id != now.id {
			c.add("sheet "+strconv.Quote(s.Name), "it is another sheet of that name")
		}
		c.order("sheet "+strconv.Quote(s.Name), old.part, now.part)
		c.sheet(old, now, s)
	}
	c.order("workbook", c.a.main, c.b.main)
	c.order("styles", c.a.styles, c.b.styles)
	c.workbook()
	c.styles()
	c.packages()
	if on := c.b.main.doc.child("calcPr"); c.results && (on == nil || on.get("fullCalcOnLoad") != "1") {
		c.add("workbook", "it has new results and does not ask to have them calculated again")
	}
	if c.stopped != nil {
		return c.stopped
	}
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
			case k.is("calcPr") && n == y && x.child("calcPr").get("fullCalcOnLoad") == "":
				copied := *k
				copied.attrs = nil
				for _, a := range k.attrs {
					if a.space != "" || a.name != "fullCalcOnLoad" || a.value != "1" {
						copied.attrs = append(copied.attrs, a)
					}
				}
				if len(copied.attrs) == 0 && x.child("calcPr") == nil {
					continue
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
	want, got = c.printNames(want, got)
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
			if k.is("dxfs") && c.asksRules() {
				continue // ruleStyles compares them
			}
			out = append(out, k)
		}
		return out
	}
	c.ruleStyles()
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
		case x.space == nsMain && x.name == "hyperlink" && a.name == "location" && c.shuffled:
			if !c.sameLocation(a.value, b.value) {
				return "a link inside the workbook leads elsewhere"
			}
		case x.space == nsMain && x.name == "cfvo" && a.name == "val" && c.shuffled:
			// Also when it is as before: INDIRECT("Data!B3") names a sheet in a text.
			if !c.sameFormula(a.value, b.value) {
				return "the limit of a colour scale, data bar or icon set names a sheet that changed"
			}
		case a.value == b.value:
			if c.shuffled && c.stale(b.value) {
				return x.name + " " + a.name + " names a sheet that changed"
			}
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
		if k := x.kids[i]; k.space == nsChart && (k.name == "numCache" || k.name == "strCache" || k.name == "multiLvlStrCache") && c.change.Sheets != nil {
			a, err1 := plain(k)
			b, err2 := plain(y.kids[i])
			if err1 != nil || err2 != nil || (a != b || !c.sameSource(x, y)) && c.sameCache(y) != "" {
				return "the points of a chart differ"
			}
			continue
		}
		if why := c.sameNode(px, x.kids[i], py, y.kids[i]); why != "" {
			return why
		}
	}
	return ""
}

// blind are functions whose result depends on a sheet's name, number or
// neighbours without a reference that says so.
var blind = map[string]bool{"INDIRECT": true, "HYPERLINK": true, "SHEET": true, "SHEETS": true, "CELL": true, "INFO": true, "FORMULATEXT": true}

// beforeBracket are the blanks a program may leave between a function and its (.
var beforeBracket = regexp.MustCompile(`[\s\x{a0}]+\(`)

// stale: an attribute names a sheet as it was called before, as the cell a
// shape shows does.
func (c *comparer) stale(value string) bool {
	if !strings.Contains(value, "!") {
		return false
	}
	found := false
	_, _ = sheetRefs(value, func(s string) string {
		now, known := c.renamed[strings.ToLower(s)]
		found = found || known && now != strings.ToLower(s)
		return s
	})
	return found
}

// sameFormula: y is x with the sheets' new names, and means the same cells.
func (c *comparer) sameFormula(x, y string) bool {
	if !c.shuffled {
		return x == y
	}
	for _, name := range sheetresults.Calls(beforeBracket.ReplaceAllString(x, "(")) {
		if blind[strings.TrimPrefix(strings.ToUpper(name), "_XLFN.")] {
			return false
		}
	}
	lost := false
	var before []string
	mapped, ok := sheetRefs(x, func(s string) string {
		s = strings.ToLower(s)
		before = append(before, s)
		now, known := c.renamed[s]
		if !known {
			return s
		}
		lost = lost || now == ""
		return now
	})
	if !ok || lost {
		return false
	}
	var after []string
	now, ok := sheetRefs(y, func(s string) string {
		s = strings.ToLower(s)
		after = append(after, s)
		return s
	})
	if !ok || mapped != now {
		return false
	}
	// Jan:Mar!A1 reads every sheet between the two, whichever they are.
	if !strings.Contains(mapped, "'!:'") {
		return true
	}
	return c.sameRuns(before, after)
}

// sameRuns: between any two sheets a formula names lie the same sheets as
// before. It asks this of every pair, also of those that are no range.
func (c *comparer) sameRuns(before, after []string) bool {
	place := func(list []*sheet, name string) int {
		for i, s := range list {
			if strings.EqualFold(s.name, name) {
				return i
			}
		}
		return -1
	}
	for i := 1; i < len(before); i++ {
		a, b := place(c.a.sheets, before[i-1]), place(c.a.sheets, before[i])
		p, q := place(c.b.sheets, after[i-1]), place(c.b.sheets, after[i])
		if a < 0 || b < 0 || p < 0 || q < 0 {
			return false
		}
		was, is := map[string]bool{}, map[string]bool{}
		for _, s := range c.a.sheets[min(a, b) : max(a, b)+1] {
			was[c.renamed[strings.ToLower(s.name)]] = true
		}
		for _, s := range c.b.sheets[min(p, q) : max(p, q)+1] {
			is[strings.ToLower(s.name)] = true
		}
		if len(was) != len(is) {
			return false
		}
		for name := range was {
			if !is[name] {
				return false
			}
		}
	}
	return true
}

// sameLocation compares where a link inside the workbook leads.
func (c *comparer) sameLocation(x, y string) bool {
	split := func(s string) (string, string) {
		s = strings.TrimPrefix(s, "#")
		i := strings.LastIndexByte(s, '!')
		if i < 0 {
			return "", s
		}
		name := s[:i]
		if len(name) > 1 && name[0] == '\'' && name[len(name)-1] == '\'' {
			name = strings.ReplaceAll(name[1:len(name)-1], "''", "'")
		}
		return strings.ToLower(name), s[i+1:]
	}
	a, b := split(x)
	p, q := split(y)
	if a != "" {
		if a = c.renamed[a]; a == "" {
			return false
		}
	}
	return a == p && b == q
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
