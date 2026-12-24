package sheetproof

import (
	"sort"
	"strconv"
	"strings"
)

func inAreas(areas []Area, r ref) bool {
	for _, a := range areas {
		if a.holds(r) {
			return true
		}
	}
	return false
}

func inSpans(spans []Span, n int) bool {
	for _, s := range spans {
		if n >= s.First && n <= s.Last {
			return true
		}
	}
	return false
}

// place is the format a cell that is not written has.
func (b *book) place(s *sheet, r ref) int {
	if x := s.rows[r.row]; x != nil && x.styled {
		return x.format
	}
	if f := s.col(r.col).format; f >= 0 {
		return f
	}
	return b.xfs[0]
}

func (c *comparer) sameFormat(x, y int, free [facets]bool) string {
	names := [facets]string{"number format", "font", "fill", "border", "alignment", "protection", "cell style"}
	f, g := c.a.formats[x], c.b.formats[y]
	for i := range f {
		if f[i] != g[i] && !free[i] {
			return "the " + names[i] + " differs"
		}
	}
	return ""
}

func (c *comparer) sheet(x, y *sheet, want Sheet) {
	where := "sheet " + strconv.Quote(y.name)
	if x.attrs != y.attrs {
		c.add(where, "its attributes differ")
	}
	c.cells(where, x, y, want)
	c.lines(where, x, y, want)

	keys := map[string]bool{}
	for k := range x.rest {
		keys[k] = true
	}
	for k := range y.rest {
		keys[k] = true
	}
	order := make([]string, 0, len(keys))
	for k := range keys {
		order = append(order, k)
	}
	sort.Strings(order)
	for _, k := range order {
		old, now := x.rest[k], y.rest[k]
		switch k {
		case "mergeCells":
			c.merges(where, old, now, want)
			continue
		case "sheetViews":
			c.views(where, x, old, y, now, want)
			continue
		case "sheetPr":
			if want.TabColor {
				old, now = withoutChild(old, "tabColor"), withoutChild(now, "tabColor")
			}
		case "drawing":
			if want.ChangesCharts {
				continue
			}
		}
		c.nodes(where, x.part, old, y.part, now)
	}
	if want.ChangesCharts {
		c.charts(where, y, want)
	}
	if x.part != nil {
		c.leftovers(where, x.part, y.part)
	}
}

// withoutChild drops one child, and an element that is left with nothing.
func withoutChild(list []*node, name string) []*node {
	var out []*node
	for _, n := range list {
		copied := *n
		copied.kids = nil
		for _, k := range n.kids {
			if !k.is(name) {
				copied.kids = append(copied.kids, k)
			}
		}
		if len(copied.kids) > 0 || len(copied.attrs) > 0 {
			out = append(out, &copied)
		}
	}
	return out
}

func (c *comparer) cells(where string, x, y *sheet, want Sheet) {
	seen := make(map[ref]bool, len(x.cells)+len(y.cells))
	refs := make([]ref, 0, len(x.cells)+len(y.cells))
	for _, m := range []map[ref]*cell{x.cells, y.cells} {
		for r := range m {
			if !seen[r] {
				seen[r] = true
				refs = append(refs, r)
			}
		}
	}
	sort.Slice(refs, func(i, j int) bool {
		return refs[i].row < refs[j].row || refs[i].row == refs[j].row && refs[i].col < refs[j].col
	})
	for _, r := range refs {
		if len(c.out) >= maxDifferences {
			return
		}
		old, now := x.cells[r], y.cells[r]
		if old == nil {
			old = &cell{format: c.a.place(x, r)}
		}
		if now == nil {
			now = &cell{format: c.b.place(y, r)}
		}
		at := where + ", cell " + r.String()
		var free [facets]bool
		for _, f := range want.Formats {
			if f.holds(r) {
				for i, on := range []bool{f.Number, f.Font, f.Fill, f.Border, f.Align} {
					free[i] = free[i] || on
				}
			}
		}
		written := inAreas(want.Cells, r)
		// Writing a date or an amount gives the cell its number format.
		free[facetNumber] = free[facetNumber] || written
		if why := c.sameFormat(old.format, now.format, free); why != "" {
			c.add(at, why)
		}
		if old.other != now.other {
			c.add(at, "its attributes differ")
		}
		if written {
			continue
		}
		switch {
		case (old.formula == nil) != (now.formula == nil):
			c.add(at, "the formula differs")
		case old.formula != nil && c.sameNode(x.part, old.formula, y.part, now.formula) != "":
			c.add(at, "the formula differs")
		case old.value != now.value:
			if old.formula == nil || old.formula.text == "" || c.change.Calculated == nil || !c.change.Calculated(old.formula.text) {
				c.add(at, "the value or its formatting differs")
			}
		}
	}
}

func (c *comparer) lines(where string, x, y *sheet, want Sheet) {
	rows := map[int]bool{}
	for r := range x.rows {
		rows[r] = true
	}
	for r := range y.rows {
		rows[r] = true
	}
	for r := range rows {
		old, now := x.rows[r], y.rows[r]
		if old == nil {
			old = &row{format: c.a.xfs[0]}
		}
		if now == nil {
			now = &row{format: c.b.xfs[0]}
		}
		grown := old.height == "" && !strings.Contains(now.height, "customHeight") && touchesRow(want, r)
		if old.attrs != now.attrs || old.styled != now.styled || old.height != now.height && !grown && !inSpans(want.Heights, r) ||
			c.sameFormat(old.format, now.format, [facets]bool{}) != "" {
			c.add(where, "row "+strconv.Itoa(r)+" differs")
		}
	}
	edges := map[int]bool{}
	for _, s := range [][]column{x.cols, y.cols} {
		for _, col := range s {
			edges[col.min], edges[col.max+1] = true, true
		}
	}
	for _, w := range want.Widths {
		edges[w.First], edges[w.Last+1] = true, true
	}
	for _, list := range [][]Area{want.Cells, formatAreas(want.Formats)} {
		for _, a := range list {
			edges[a.Col1], edges[a.Col2+1] = true, true
		}
	}
	for n := range edges {
		if n < 1 || n > 16384 {
			continue
		}
		old, now := x.col(n), y.col(n)
		f, g := old.format, now.format
		if f < 0 {
			f = c.a.xfs[0]
		}
		if g < 0 {
			g = c.b.xfs[0]
		}
		// A column nobody sized is widened to show what is written in it.
		grown := old.width == "" && touchesCol(want, n)
		if old.attrs != now.attrs || old.width != now.width && !grown && !inSpans(want.Widths, n) || c.sameFormat(f, g, [facets]bool{}) != "" {
			c.add(where, "column "+ColumnName(n)+" differs")
		}
	}
}

func formatAreas(list []Format) []Area {
	var out []Area
	for _, f := range list {
		out = append(out, f.Area)
	}
	return out
}

func touchesRow(want Sheet, n int) bool {
	for _, a := range append(formatAreas(want.Formats), want.Cells...) {
		if n >= a.Row1 && n <= a.Row2 {
			return true
		}
	}
	return false
}

func touchesCol(want Sheet, n int) bool {
	for _, a := range append(formatAreas(want.Formats), want.Cells...) {
		if n >= a.Col1 && n <= a.Col2 {
			return true
		}
	}
	return false
}

func (c *comparer) merges(where string, x, y []*node, want Sheet) {
	read := func(list []*node) (map[Area]bool, bool) {
		out := map[Area]bool{}
		for _, n := range list {
			for _, k := range n.kids {
				a, ok := ParseArea(k.get("ref"))
				if !k.is("mergeCell") || len(k.attrs) != 1 || !ok || out[a] {
					return nil, false
				}
				out[a] = true
			}
		}
		return out, true
	}
	old, ok1 := read(x)
	now, ok2 := read(y)
	if !ok1 || !ok2 {
		c.add(where, "its merged cells can't be read")
		return
	}
	for _, a := range want.Unmerge {
		delete(old, a)
	}
	for _, a := range want.Merge {
		old[a] = true
	}
	same := len(old) == len(now)
	for a := range old {
		same = same && now[a]
	}
	if !same {
		c.add(where, "its merged cells differ")
	}
}

func (c *comparer) views(where string, xs *sheet, x []*node, ys *sheet, y []*node, want Sheet) {
	strip := func(list []*node) []*node {
		if len(list) == 0 {
			list = []*node{{space: nsMain, name: "sheetViews", kids: []*node{{space: nsMain, name: "sheetView", attrs: []attr{{name: "workbookViewId", value: "0"}}}}}}
		}
		var out []*node
		for _, n := range list {
			copied := *n
			copied.kids = nil
			for _, v := range n.kids {
				view := *v
				view.attrs, view.kids = nil, nil
				for _, a := range v.attrs {
					if !(c.moved && a.space == "" && a.name == "tabSelected") {
						view.attrs = append(view.attrs, a)
					}
				}
				for _, k := range v.kids {
					if want.Freeze != nil && (k.is("pane") || k.is("selection")) {
						continue
					}
					view.kids = append(view.kids, k)
				}
				copied.kids = append(copied.kids, &view)
			}
			out = append(out, &copied)
		}
		return out
	}
	c.nodes(where, xs.part, strip(x), ys.part, strip(y))
	if want.Freeze == nil {
		return
	}
	got := Freeze{}
	for _, n := range y {
		for _, v := range n.kids {
			if p := v.child("pane"); p != nil {
				got.Rows, _ = strconv.Atoi(p.get("ySplit"))
				got.Cols, _ = strconv.Atoi(p.get("xSplit"))
				if p.get("state") != "frozen" {
					got = Freeze{-1, -1}
				}
			}
		}
	}
	if got != *want.Freeze {
		c.add(where, "the rows and columns kept in view are not the ones asked for")
	}
}

// newSheet: a new sheet holds only what a new sheet can get.
func (c *comparer) newSheet(s *sheet) string {
	if s.attrs != "" {
		return "a new sheet with attributes"
	}
	for k, list := range s.rest {
		switch k {
		case "sheetViews", "sheetPr", "mergeCells", "drawing":
		default:
			return "a new sheet with " + k
		}
		if k != "drawing" {
			for _, n := range list {
				if _, err := plain(n); err != nil {
					return err.Error()
				}
			}
		}
	}
	return ""
}

const nsDraw = "http://schemas.openxmlformats.org/drawingml/2006/spreadsheetDrawing"

// drawing returns the sheet's drawing part and its objects in order.
func (b *book) drawing(s *sheet) (*part, []*node, string) {
	list := s.rest["drawing"]
	if len(list) == 0 || s.part == nil {
		return nil, nil, ""
	}
	r, ok := s.part.relOf[relID(list[0])]
	if !ok || r.external || r.kind != relDoc+"drawing" {
		return nil, nil, "its drawing can't be read"
	}
	p := b.parts[r.target]
	if p.doc == nil || p.doc.space != nsDraw || p.doc.name != "wsDr" {
		return nil, nil, "its drawing can't be read"
	}
	return p, p.doc.kids, ""
}

func relID(n *node) string {
	for _, a := range n.attrs {
		if a.space == nsRel && a.name == "id" {
			return a.value
		}
	}
	return ""
}

func (n *node) find(space, name string, out *[]*node) {
	if n.space == space && n.name == name {
		*out = append(*out, n)
	}
	for _, k := range n.kids {
		k.find(space, name, out)
	}
}

// chartOf is the chart part of a drawing object that is one chart, or nil.
func (b *book) chartOf(p *part, object *node) *part {
	var charts []*node
	object.find(nsChart, "chart", &charts)
	ids := map[string]bool{}
	namedIDs(object, ids)
	if len(charts) != 1 || len(ids) != 1 {
		return nil
	}
	r, ok := p.relOf[relID(charts[0])]
	if !ok || r.external || r.kind != relDoc+"chart" {
		return nil
	}
	x := b.parts[r.target]
	if x.doc == nil || x.doc.space != nsChart || x.doc.name != "chartSpace" {
		return nil
	}
	return x
}

// charts compares the drawing objects of a sheet whose charts change.
func (c *comparer) charts(where string, y *sheet, want Sheet) {
	part, objects, why := c.b.drawing(y)
	if why != "" {
		c.add(where, why)
		return
	}
	if len(objects) != len(want.Charts) {
		c.add(where, "the number of charts and pictures is not the one asked for")
		return
	}
	used := map[string]bool{}
	for i, w := range want.Charts {
		at := where + ", chart " + strconv.Itoa(i+1)
		if w.Sheet == "" {
			p := c.b.chartOf(part, objects[i])
			if p == nil {
				c.add(at, "it is not a chart")
				continue
			}
			for _, r := range p.rels {
				if r.external || r.kind != "http://schemas.microsoft.com/office/2011/relationships/chartStyle" && r.kind != "http://schemas.microsoft.com/office/2011/relationships/chartColorStyle" {
					c.add(at, "a new chart that points elsewhere")
				}
			}
			continue
		}
		var from *sheet
		for _, s := range c.a.sheets {
			if s.name == w.Sheet {
				from = s
			}
		}
		if from == nil {
			c.add(at, "no such chart")
			continue
		}
		p, list, why := c.a.drawing(from)
		if key := w.Sheet + "\x00" + strconv.Itoa(w.Index); why != "" || w.Index < 0 || w.Index >= len(list) || used[key] {
			c.add(at, "no such chart")
			continue
		} else {
			used[key] = true
		}
		old, now := list[w.Index], objects[i]
		if !w.Moved && !w.Edited {
			if why := c.sameNode(p, old, part, now); why != "" {
				c.add(at, why)
			}
			continue
		}
		x, z := c.a.chartOf(p, old), c.b.chartOf(part, now)
		if x == nil || z == nil {
			c.add(at, "it is not a chart")
			continue
		}
		if !w.Moved {
			if why := c.samePlace(old, now); why != "" {
				c.add(at, why)
			}
		}
		if !w.Edited {
			if why := c.sameParts(x, z); why != "" {
				c.add(at, why)
			}
			continue
		}
		if why := c.sameData(x, z); why != "" {
			c.add(at, why)
		}
	}
	// A drawing holds nothing beside the objects compared here.
	if part != nil {
		if attrsWithout(part.doc) != "" {
			c.add(where, "its drawing has attributes")
		}
		ids := map[string]bool{}
		namedIDs(part.doc, ids)
		if len(ids) != len(part.rels) {
			c.add(where, "its drawing leads to something no object shows")
		}
	}
}

func (c *comparer) samePlace(x, y *node) string {
	if x.name != y.name || attrsWithout(x) != attrsWithout(y) {
		return "its place differs"
	}
	for _, name := range []string{"from", "to", "ext", "pos"} {
		var a, b []*node
		for _, k := range x.kids {
			if k.space == nsDraw && k.name == name {
				a = append(a, k)
			}
		}
		for _, k := range y.kids {
			if k.space == nsDraw && k.name == name {
				b = append(b, k)
			}
		}
		if len(a) != len(b) {
			return "its place differs"
		}
		for i := range a {
			s, err1 := plain(a[i])
			t, err2 := plain(b[i])
			if err1 != nil || err2 != nil || s != t {
				return "its place differs"
			}
		}
	}
	return ""
}

// sameData: a chart whose look changed still reads the same cells, in the same
// order, and leads to nothing new.
func (c *comparer) sameData(x, y *part) string {
	read := func(p *part) []string {
		var list []*node
		p.doc.find(nsChart, "ser", &list)
		var out []string
		for _, s := range list {
			line := ""
			for _, k := range s.kids {
				var refs []*node
				k.find(nsChart, "f", &refs)
				for _, r := range refs {
					line += k.name + "=" + r.text + "\n"
				}
			}
			out = append(out, line)
		}
		return out
	}
	a, b := read(x), read(y)
	if len(a) != len(b) {
		return "it shows other data"
	}
	for i := range a {
		p, q := strings.Split(a[i], "\n"), strings.Split(b[i], "\n")
		if len(p) != len(q) {
			return "it shows other data"
		}
		for j := range p {
			s, f, _ := strings.Cut(p[j], "=")
			t, g, _ := strings.Cut(q[j], "=")
			if s != t || !c.sameFormula(f, g) {
				return "it shows other data"
			}
		}
	}
	return c.sameLeftovers(x, y)
}
