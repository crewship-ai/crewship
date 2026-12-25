package sheetproof

import (
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

func inAreas(areas []Area, r ref) bool {
	for _, a := range areas {
		if a.holds(r) {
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

func (c *comparer) sameFormat(x, y int) string { return c.wrongFormat(x, y, ref{}, nil, false, "") }

func (c *comparer) sheet(x, y *sheet, want Sheet) {
	where := "sheet " + strconv.Quote(y.name)
	if (want.Sort != nil || want.Filter != nil) && !c.arranged(where, x, y, want) {
		return
	}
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
	c.merges(where, x, x.rest["mergeCells"], y, y.rest["mergeCells"], want)
	c.rules(where, x, y, want)
	if want.TabColor != nil {
		got := ""
		for _, n := range y.rest["sheetPr"] {
			got += attrsOf(n.child("tabColor"))
		}
		if got != ` :rgb="FF`+*want.TabColor+`"` {
			c.add(where, "its tab does not have the colour asked for")
		}
	}
	if want.Print != nil {
		c.prints(where, y, want.Print)
	}
	for _, k := range order {
		old, now := x.rest[k], y.rest[k]
		if want.Print != nil && (k == "pageSetup" || k == "sheetPr") {
			old, now = printRest(old, want.Print), printRest(now, want.Print)
		}
		switch k {
		case "mergeCells":
			continue
		case "conditionalFormatting":
			if c.asksRules() {
				continue
			}
		case "dataValidations":
			if len(want.Validations) > 0 {
				continue
			}
		case "sheetViews":
			c.views(where, x, old, y, now, want)
			continue
		case "sheetPr":
			if want.TabColor != nil {
				old, now = withoutChild(old, "tabColor"), withoutChild(now, "tabColor")
			}
		case "drawing":
			if want.ChangesCharts {
				continue
			}
			// Rows that grew move the end of what lies over them.
			if len(old) == 1 && len(now) == 1 && c.resizes(want) && c.sameNode(x.part, old[0], y.part, now[0]) != "" {
				if _, objects, why := c.a.drawing(x); why == "" {
					same := want
					same.Charts = nil
					for i := range objects {
						same.Charts = append(same.Charts, Chart{Sheet: want.From, Index: i})
					}
					c.charts(where, y, same)
					continue
				}
			}
		}
		c.nodes(where, x.part, old, y.part, now)
	}
	if want.Freeze != nil && x.rest["sheetViews"] == nil && y.rest["sheetViews"] == nil {
		c.views(where, x, nil, y, nil, want)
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
	written := make(map[ref]any, len(want.Cells))
	seen := make(map[ref]bool, len(x.cells)+len(y.cells)+len(want.Cells))
	refs := make([]ref, 0, len(x.cells)+len(y.cells)+len(want.Cells))
	visit := func(r ref) {
		if !seen[r] {
			seen[r] = true
			refs = append(refs, r)
		}
	}
	for r := range x.cells {
		visit(r)
	}
	for r := range y.cells {
		visit(r)
	}
	for _, w := range want.Cells {
		written[ref{w.Col, w.Row}] = w.Value
		visit(ref{w.Col, w.Row})
	}
	likes := make(map[ref]Like, len(want.Likes))
	for _, l := range want.Likes {
		likes[ref{l.Col, l.Row}] = l
		visit(ref{l.Col, l.Row})
	}
	for _, f := range want.Formats {
		for row := f.Row1; row <= f.Row2; row++ {
			for col := f.Col1; col <= f.Col2; col++ {
				visit(ref{col, row})
			}
		}
	}
	if !c.spend(len(refs) * (1 + len(want.Formats))) {
		return
	}
	c.guards(where, x, written)
	sort.Slice(refs, func(i, j int) bool {
		return refs[i].row < refs[j].row || refs[i].row == refs[j].row && refs[i].col < refs[j].col
	})
	for _, r := range refs {
		if len(c.out) >= maxDifferences || !c.spend(1) {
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
		value, writes := written[r]
		text, _ := value.(string)
		f, formula := value.(Formula)
		look, number := old.format, old.format
		if l, ok := likes[r]; ok {
			from := ref{l.FromCol, l.FromRow}
			if look = c.a.place(x, from); x.cells[from] != nil {
				look = x.cells[from].format
			}
			if l.Number {
				number = look
			}
		}
		if why := c.wrongLook(look, number, now.format, r, want.Formats, strings.Contains(text, "\n"), string(f)); why == wrongBrought && want.Ref != "" {
			c.ask(want.Ref, at, why)
		} else if why != "" {
			c.add(at, why)
		}
		if writes {
			if now.other != "" {
				c.add(at, "it has attributes nobody asked for")
				if formula && c.spill == nil && want.Ref != "" && now.formula != nil && now.formula.get("t") == "array" {
					c.spill = &Difference{at, "this formula could spill over several cells, which is not supported; name single cells instead of areas, give INDEX a number or MATCH alone as its place, or put SUM( ) around it when the result is a number", strings.TrimSuffix(want.Ref, ".formats") + ".cells"}
				}
			}
			if why := wrongValue(value, now); why != "" {
				c.add(at, why)
			}
			c.results = c.results || formula
			continue
		}
		if old.other != now.other {
			c.add(at, "its attributes differ")
		}
		switch {
		case (old.formula == nil) != (now.formula == nil), old.first != now.first:
			c.add(at, "the formula differs")
		case shared(old.formula) && !shared(now.formula):
			c.add(at, "it shares one formula with other cells, and saving would write it out for each cell")
		case old.formula != nil && c.sameNode(x.part, old.formula, y.part, now.formula) != "":
			c.add(at, "the formula differs")
		case old.value != now.value && old.formula == nil && old.text != "" && old.text == now.text:
			c.add(at, "a part of its text has a format of its own, and saving would change that")
		case old.value != now.value:
			if old.formula != nil && c.change.Rounded[Place{y.name, r.col, r.row}] {
				c.results = true
				break
			}
			if old.formula == nil || c.reached == nil || !c.reached(y.name, r.String()) || c.a.readsOutside(old.formula.text) {
				c.add(at, "the value or its formatting differs")
			}
			c.results = true
		}
	}
}

// shared: other cells take this formula from the same place in the file.
func shared(formula *node) bool {
	return formula != nil && slices.ContainsFunc(formula.attrs, func(a attr) bool { return a.space == "" && a.name == "t" && a.value == "shared" })
}

var otherWorkbook = regexp.MustCompile(`\[[0-9]+\]`)

// readsOutside: the formula reads another workbook, itself or by a name. Its
// stored result is all there is of it.
func (b *book) readsOutside(formula string) bool {
	if otherWorkbook.MatchString(formula) {
		return true
	}
	formula = strings.ToLower(formula)
	for _, d := range b.names {
		if otherWorkbook.MatchString(d.text) && strings.Contains(formula, strings.ToLower(d.name)) {
			return true
		}
	}
	return false
}

// guards refuses a write that would leave a second copy of the cell behind, or
// take away the formula other cells share.
func (c *comparer) guards(where string, x *sheet, written map[ref]any) {
	if len(written) == 0 {
		return
	}
	areas, _, _, ok := c.a.guarded(x)
	if !ok {
		c.add(where, "its tables can't be read")
		return
	}
	if !c.spend(len(written) * len(areas)) {
		return
	}
	for r := range written {
		if inAreas(areas, r) {
			c.add(where+", cell "+r.String(), "it belongs to a table's heading, its total row or a pivot table")
			return
		}
	}
	for _, g := range x.groups {
		cells, hit, all := g.cells, false, true
		if cells != nil {
			_, hit = written[g.first]
		} else {
			if !c.spend(len(written)) {
				return
			}
			for r := range written {
				hit = hit || g.area.holds(r)
			}
			if size := (g.area.Col2 - g.area.Col1 + 1) * (g.area.Row2 - g.area.Row1 + 1); hit && size > len(written) {
				all = false
			} else if hit {
				for row := g.area.Row1; row <= g.area.Row2; row++ {
					for col := g.area.Col1; col <= g.area.Col2; col++ {
						cells = append(cells, ref{col, row})
					}
				}
			}
		}
		for _, r := range cells {
			_, w := written[r]
			all = all && w
		}
		if hit && !all {
			c.add(where+", cell "+g.first.String(), "its formula also belongs to cells that are not written")
			return
		}
	}
}

func (c *comparer) lines(where string, x, y *sheet, want Sheet) {
	rows, touchedRows := map[int]bool{}, map[int]bool{}
	edges, touchedCols := map[int]bool{}, map[int]bool{}
	for r := range x.rows {
		rows[r] = true
	}
	for r := range y.rows {
		rows[r] = true
	}
	for _, w := range want.Cells {
		touchedRows[w.Row], touchedCols[w.Col] = true, true
	}
	for _, l := range want.Likes {
		touchedRows[l.Row], touchedCols[l.Col] = true, true
	}
	for _, f := range want.Formats {
		for r := f.Row1; r <= f.Row2; r++ {
			touchedRows[r] = true
		}
		for n := f.Col1; n <= f.Col2; n++ {
			touchedCols[n] = true
		}
	}
	needs := c.b.needs(y, touchedRows, touchedCols)
	for r := range rows {
		old, now := x.rows[r], y.rows[r]
		if old == nil {
			old = &row{format: c.a.xfs[0]}
		}
		if now == nil {
			now = &row{format: c.b.xfs[0]}
		}
		// A row nobody sized takes the height its text needs.
		grown := old.height == "" && !strings.Contains(now.height, "customHeight") && touchedRows[r] && needs.height(r, now.height)
		if old.attrs != now.attrs || old.styled != now.styled || old.height != now.height && !grown || c.sameFormat(old.format, now.format) != "" {
			c.add(where, "row "+strconv.Itoa(r)+" differs")
		}
	}
	for _, s := range [][]column{x.cols, y.cols} {
		for _, col := range s {
			edges[col.min], edges[col.max+1] = true, true
		}
	}
	for _, w := range want.Widths {
		edges[w.First], edges[w.Last+1] = true, true
	}
	for n := range touchedCols {
		edges[n], edges[n+1] = true, true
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
		asked := -1.0
		for _, w := range want.Widths {
			if n >= w.First && n <= w.Last {
				asked = w.Chars
			}
		}
		// A column nobody sized is widened to show what is written in it.
		same := old.width == now.width || old.width == "" && touchedCols[n] && now.chars > 8 && now.chars <= needs.width[n]
		if asked >= 0 {
			// The file adds five pixels of padding to the width a person sets,
			// seven pixels to a character, and keeps whole pixels.
			same = math.Abs(now.chars*7-(asked*7+5)) <= 1 && strings.Contains(now.width, `customWidth="1"`)
		}
		if old.attrs != now.attrs || !same || c.sameFormat(f, g) != "" {
			c.add(where, "column "+ColumnName(n)+" differs")
		}
	}
}

// needs is how much room the cells of the touched rows and columns can take.
type needs struct {
	size  map[int]float64 // the largest font of a row, in points
	lines map[int]int     // the most lines a cell of a row says it has
	wraps map[int]bool    // a cell of the row breaks its text by its width
	width map[int]float64 // the widest a column may grow
}

func (b *book) needs(s *sheet, rows, cols map[int]bool) needs {
	out := needs{map[int]float64{}, map[int]int{}, map[int]bool{}, map[int]float64{}}
	for r, x := range s.cells {
		if !rows[r.row] && !cols[r.col] {
			continue
		}
		look := b.looks[x.format]
		size, err := strconv.ParseFloat(look.font.child("sz").get("val"), 64)
		if err != nil || !(size >= 1 && size <= 409) {
			size = 11
		}
		shown := x.shows()
		if n, ok := strings.CutPrefix(shown, "n:"); ok {
			shown = n
		}
		out.size[r.row] = max(out.size[r.row], size)
		out.lines[r.row] = max(out.lines[r.row], 1+strings.Count(shown, "\n"))
		if look.align.get("wrapText") == "1" {
			out.wraps[r.row] = true
		}
		// A number format adds signs and words of its own.
		room := float64(2*utf8.RuneCountInString(shown)+max(16, len(look.code()))) + 6
		out.width[r.col] = max(out.width[r.col], min(255, room*max(1, size/11)))
	}
	return out
}

// height: a row nobody sized is as tall as its largest font needs, not taller
// than its lines take.
func (n needs) height(r int, height string) bool {
	_, rest, ok := strings.Cut(height, ` ht="`)
	if !ok {
		return height == ""
	}
	v, _, _ := strings.Cut(rest, `"`)
	h, err := strconv.ParseFloat(v, 64)
	size := max(11, n.size[r])
	most := 2*size*float64(max(1, n.lines[r])) + 5
	if n.wraps[r] {
		most = 409.5
	}
	return err == nil && h >= size && h <= min(most, 409.5)
}

func (c *comparer) merges(where string, xs *sheet, x []*node, ys *sheet, y []*node, want Sheet) {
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
		if !old[a] {
			c.add(where, "there is no merged area to split")
		}
		delete(old, a)
	}
	_, tables, _, ok := c.a.guarded(xs)
	if !ok {
		c.add(where, "its tables can't be read")
	}
	if !c.spend((len(want.Merge)+len(want.Cells))*(len(old)+len(want.Merge)) + len(want.Merge)*(len(ys.cells)+len(tables))) {
		return
	}
	for _, a := range want.Merge {
		for b := range old {
			if a.meets(b) {
				c.add(where, "merged areas overlap")
			}
		}
		for _, b := range tables {
			if a.meets(b) {
				c.add(where, "cells of a table are merged")
			}
		}
		old[a] = true
		// Only the first cell of a merged area shows; nothing may hide behind it.
		for r, cell := range ys.cells {
			if a.holds(r) && (r.col != a.Col1 || r.row != a.Row1) && (cell.value != "" || cell.formula != nil) {
				c.add(where+", cell "+r.String(), "it is hidden in a merged area")
				return
			}
		}
	}
	for _, w := range want.Cells {
		for a := range old {
			if a.holds(ref{w.Col, w.Row}) && (w.Col != a.Col1 || w.Row != a.Row1) && w.Value != nil && w.Value != "" {
				c.add(where+", cell "+ref{w.Col, w.Row}.String(), "it is hidden in a merged area")
				return
			}
		}
	}
	same := len(old) == len(now)
	for a := range old {
		same = same && now[a]
	}
	if !same {
		c.add(where, "its merged cells differ")
	}
}

// opened is the sheet the workbook opens on.
func (b *book) opened() *sheet {
	at := 0
	if b.main != nil {
		at, _ = strconv.Atoi(b.main.doc.child("bookViews").child("workbookView").get("activeTab"))
	}
	if at < 0 || at >= len(b.sheets) {
		return nil
	}
	return b.sheets[at]
}

func (c *comparer) views(where string, xs *sheet, x []*node, ys *sheet, y []*node, want Sheet) {
	scrolled := "-"
	if want.Freeze != nil && *want.Freeze == (Freeze{}) {
		for _, n := range x {
			for _, v := range n.kids {
				if at := v.child("pane").get("topLeftCell"); at != "" && v.get("topLeftCell") == "" {
					scrolled = at
				}
			}
		}
	}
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
					if c.moved && a.space == "" && a.name == "tabSelected" {
						continue
					}
					// A sheet without a view of its own that is the open one says so.
					if len(x) == 0 && a.space == "" && a.name == "tabSelected" && a.value == "1" && c.b.opened() == ys {
						continue
					}
					// A scrolled sheet has to begin at its first row to keep that in view.
					if want.Freeze != nil && *want.Freeze != (Freeze{}) && a.space == "" && a.name == "topLeftCell" {
						continue
					}
					// Released rows leave the sheet scrolled to where they ended.
					if a.space == "" && a.name == "topLeftCell" && a.value == scrolled {
						continue
					}
					view.attrs = append(view.attrs, a)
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
				// Which part is active, and where the last one begins, may be left out.
				begins := ref{got.Cols + 1, got.Rows + 1}.String()
				needs, known := map[string]Freeze{"topLeft": {}, "bottomLeft": {Rows: 1}, "topRight": {Cols: 1}, "bottomRight": {1, 1}}[p.get("activePane")]
				if _, ok := p.attr("activePane"); ok && (!known || got.Rows < needs.Rows || got.Cols < needs.Cols) {
					got = Freeze{-1, -1}
				}
				if at, ok := p.attr("topLeftCell"); p.get("state") != "frozen" || ok && at != begins {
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
		case "sheetViews", "sheetPr", "mergeCells", "drawing", "autoFilter", "conditionalFormatting", "dataValidations", "pageSetup":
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
