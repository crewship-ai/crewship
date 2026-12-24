package sheetproof

import (
	"strconv"
	"strings"
)

const (
	relChartStyle = "http://schemas.microsoft.com/office/2011/relationships/chartStyle"
	relChartColor = "http://schemas.microsoft.com/office/2011/relationships/chartColorStyle"
)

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
	if !c.spend(len(want.Charts) * (1 + len(c.a.sheets))) {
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
				if r.external || r.kind != relChartStyle && r.kind != relChartColor {
					c.add(at, "a new chart that points elsewhere")
				}
			}
			if why := c.newChart(p, w); why != "" {
				c.add(at, why)
			}
			if why := placedAt(objects[i], w.At); why != "" {
				c.add(at, why)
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
		if w.At == nil && w.Title == nil {
			if why := c.sameNode(p, numbered(old), part, numbered(now)); why != "" && !(c.resizes(want) && c.sameObject(p, old, part, now) && keepsSize(y, old, now)) {
				c.add(at, why)
			}
			if w.Sheet != want.From {
				c.add(at, "it came from another sheet")
			}
			continue
		}
		x, z := c.a.chartOf(p, old), c.b.chartOf(part, now)
		if x == nil || z == nil {
			c.add(at, "it is not a chart")
			continue
		}
		if w.At == nil {
			if why := c.samePlace(old, now, "from", "to", "ext", "pos"); why != "" && !(c.resizes(want) && c.samePlace(old, now, "from", "ext", "pos") == "" && keepsSize(y, old, now)) {
				c.add(at, why)
			}
		} else {
			why := placedAt(now, w.At)
			if why == "" {
				why = c.samePlace(old, now, "ext")
			}
			if why == "" && extent(old) != extent(now) {
				why = "its size differs"
			}
			if why != "" {
				c.add(at, why)
			}
		}
		if w.Title == nil {
			why = c.sameParts(x, z)
		} else if why = c.sameNode(x, withoutTitle(x.doc), z, withoutTitle(z.doc)); why == "" {
			if why = c.sameLeftovers(x, z); why == "" {
				why = titled(x.doc, z.doc, *w.Title)
			}
		}
		if why != "" {
			c.add(at, why)
		}
	}
	// A drawing holds nothing beside the objects compared here.
	if part != nil {
		if attrsWithout(part.doc) != "" {
			c.add(where, "its drawing has attributes")
		}
		var names []*node
		part.doc.find(nsDraw, "cNvPr", &names)
		numbers := map[string]bool{}
		for _, n := range names {
			numbers[n.get("id")] = true
		}
		if len(numbers) != len(names) {
			c.add(where, "two objects of its drawing have one number")
		}
		ids := map[string]bool{}
		namedIDs(part.doc, ids)
		if len(ids) != len(part.rels) {
			c.add(where, "its drawing leads to something no object shows")
		}
	}
}

// numbered is an object without the number and the name "Chart 2" the engine
// gives each chart anew by its order in the drawing.
func numbered(n *node) *node {
	copied := *n
	copied.kids = make([]*node, len(n.kids))
	for i, k := range n.kids {
		copied.kids[i] = numbered(k)
	}
	if n.space == nsDraw && n.name == "cNvPr" {
		copied.attrs = nil
		for _, a := range n.attrs {
			if a.space == "" && a.name == "id" {
				continue
			}
			if a.space == "" && a.name == "name" {
				if rest, ok := strings.CutPrefix(a.value, "Chart "); ok && rest != "" && strings.Trim(rest, "0123456789") == "" {
					a.value = "Chart"
				}
			}
			copied.attrs = append(copied.attrs, a)
		}
	}
	return &copied
}

// resizes: rows and columns of this sheet may get another size, so an object
// over them ends in another cell.
func (c *comparer) resizes(want Sheet) bool {
	return len(want.Cells)+len(want.Formats)+len(want.Widths) > 0
}

// sameObject compares two objects but for the cell they end in.
func (c *comparer) sameObject(px *part, x *node, py *part, y *node) bool {
	without := func(n *node) *node {
		n = numbered(n)
		var kids []*node
		for _, k := range n.kids {
			if k.space != nsDraw || k.name != "to" {
				kids = append(kids, k)
			}
		}
		n.kids = kids
		return n
	}
	return c.sameNode(px, without(x), py, without(y)) == ""
}

// EMU, the unit of drawings: for a pixel and for a point.
const (
	emuPixel = 9525
	emuPoint = 12700
)

// keepsSize: the object states the size it had, and in this sheet's rows and
// columns it takes that size, to a pixel.
func keepsSize(s *sheet, old, now *node) bool {
	stated := func(n *node) (int, int) {
		var list []*node
		n.find(nsDrawing, "ext", &list)
		if len(list) != 1 {
			return 0, 0
		}
		cx, _ := strconv.Atoi(list[0].get("cx"))
		cy, _ := strconv.Atoi(list[0].get("cy"))
		return cx, cy
	}
	cx, cy := stated(now)
	if ox, oy := stated(old); cx <= 0 || cy <= 0 || ox != cx || oy != cy {
		return false
	}
	corner := func(name string) (at [4]int, ok bool) {
		for _, k := range now.kids {
			if k.space != nsDraw || k.name != name {
				continue
			}
			if ok || len(k.kids) != 4 {
				return at, false
			}
			for i, field := range []string{"col", "colOff", "row", "rowOff"} {
				v, err := strconv.Atoi(k.kids[i].text)
				if err != nil || k.kids[i].name != field || v < 0 {
					return at, false
				}
				at[i] = v
			}
			ok = true
		}
		return at, ok
	}
	from, ok1 := corner("from")
	to, ok2 := corner("to")
	if !ok1 || !ok2 || to[0]-from[0] > 1000 || to[2]-from[2] > 5000 {
		return false
	}
	width, height := to[1]-from[1], to[3]-from[3]
	for col := from[0] + 1; col <= to[0]; col++ {
		w, ok := s.columnEMU(col)
		if !ok {
			return false
		}
		width += w
	}
	for r := from[2] + 1; r <= to[2]; r++ {
		h, ok := s.rowEMU(r)
		if !ok {
			return false
		}
		height += h
	}
	near := func(a, b int) bool { return a-b <= emuPixel && b-a <= emuPixel }
	return near(width, cx) && near(height, cy)
}

// columnEMU and rowEMU are the size of one column and one row. ok is false for
// a sheet with defaults of its own and for a hidden one.
func (s *sheet) columnEMU(col int) (int, bool) {
	for _, n := range s.rest["sheetFormatPr"] {
		if n.get("defaultColWidth") != "" || n.get("baseColWidth") != "" {
			return 0, false
		}
	}
	for _, c := range s.cols {
		if col >= c.min && col <= c.max && c.width != "" {
			return int((256*c.chars+18)/256*7) * emuPixel, !strings.Contains(c.attrs, "hidden")
		}
	}
	return 64 * emuPixel, true
}

func (s *sheet) rowEMU(r int) (int, bool) {
	points := 15.0
	for _, n := range s.rest["sheetFormatPr"] {
		if v := n.get("defaultRowHeight"); v != "" && v != "15" {
			return 0, false
		}
	}
	if x := s.rows[r]; x != nil {
		if strings.Contains(x.attrs, "hidden") {
			return 0, false
		}
		if _, rest, ok := strings.Cut(x.height, ` ht="`); ok {
			v, _, _ := strings.Cut(rest, `"`)
			var err error
			if points, err = strconv.ParseFloat(v, 64); err != nil || !(points >= 0 && points <= 409.5) {
				return 0, false
			}
		}
	}
	return int(points * emuPoint), true
}

func (c *comparer) samePlace(x, y *node, names ...string) string {
	if x.name != y.name || attrsWithout(x) != attrsWithout(y) {
		return "its place differs"
	}
	for _, name := range names {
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

// placedAt: the object's upper left corner is the corner of the cell.
func placedAt(n *node, at *Area) string {
	const wrong = "it is not at the cell asked for"
	if at == nil || n.name != "twoCellAnchor" && n.name != "oneCellAnchor" {
		return wrong
	}
	for _, k := range n.kids {
		if k.space == nsDraw && k.name == "from" {
			got := map[string]string{}
			for _, v := range k.kids {
				got[v.name] = v.text
			}
			if got["col"] == strconv.Itoa(at.Col1-1) && got["row"] == strconv.Itoa(at.Row1-1) && (got["colOff"] == "" || got["colOff"] == "0") && (got["rowOff"] == "" || got["rowOff"] == "0") {
				return ""
			}
		}
	}
	return wrong
}

// extent is the size a drawing object states itself.
func extent(n *node) string {
	var list []*node
	n.find(nsDrawing, "ext", &list)
	out := ""
	for _, x := range list {
		out += attrsOf(x)
	}
	return out
}

const nsDrawing = "http://schemas.openxmlformats.org/drawingml/2006/main"

func withoutTitle(doc *node) *node {
	top := *doc
	top.kids = nil
	for _, k := range doc.kids {
		if k.space == nsChart && k.name == "chart" {
			chart := *k
			chart.kids = nil
			for _, x := range k.kids {
				if x.space != nsChart || x.name != "title" && x.name != "autoTitleDeleted" {
					chart.kids = append(chart.kids, x)
				}
			}
			k = &chart
		}
		top.kids = append(top.kids, k)
	}
	return &top
}

func chartChild(doc *node, name string) *node {
	for _, k := range doc.kids {
		if k.space == nsChart && k.name == "chart" {
			for _, x := range k.kids {
				if x.space == nsChart && x.name == name {
					return x
				}
			}
		}
	}
	return nil
}

// titled: the chart shows the title, and one it had keeps its look.
func titled(old, now *node, want string) string {
	const wrong = "its title is not the one asked for"
	title := chartChild(now, "title")
	if want == "" {
		if title != nil {
			return wrong
		}
		return ""
	}
	if title == nil || chartChild(now, "autoTitleDeleted").on() {
		return wrong
	}
	blank := func(n *node) (string, string) {
		var runs, refs []*node
		n.find(nsDrawing, "t", &runs)
		n.find(nsChart, "f", &refs)
		if len(runs) != 1 || len(refs) > 0 {
			return "", ""
		}
		text := runs[0].text
		runs[0].text = ""
		s, err := plain(n)
		runs[0].text = text
		if err != nil {
			return "", ""
		}
		return text, s
	}
	text, look := blank(title)
	if text != want {
		return wrong
	}
	if old != nil {
		if before := chartChild(old, "title"); before != nil {
			if _, was := blank(before); was == "" || was != look {
				return "its title looks different"
			}
		}
	}
	return ""
}

func (n *node) on() bool {
	if n == nil {
		return false
	}
	v, ok := n.attr("val")
	return !ok || v == "1" || v == "true"
}

var plots = map[string][2]string{
	"column": {"barChart", "col"}, "bar": {"barChart", "bar"}, "line": {"lineChart", ""}, "area": {"areaChart", ""}, "pie": {"pieChart", ""}, "doughnut": {"doughnutChart", ""},
}

// newChart: it has the type and title asked for and shows all of its cells,
// with their values, and nothing else.
func (c *comparer) newChart(p *part, want Chart) string {
	if want.Title == nil {
		return "a new chart without a title asked for"
	}
	if why := titled(nil, p.doc, *want.Title); why != "" {
		return why
	}
	plot, area := plots[want.Type], chartChild(p.doc, "plotArea")
	found := 0
	if area != nil {
		for _, k := range area.kids {
			if k.space != nsChart || !strings.HasSuffix(k.name, "Chart") {
				continue
			}
			found++
			direction := ""
			for _, x := range k.kids {
				if x.name == "barDir" {
					direction = x.get("val")
				}
			}
			if k.name != plot[0] || direction != plot[1] {
				return "it is not of the type asked for"
			}
		}
	}
	if found != 1 {
		return "it is not of the type asked for"
	}
	if why := oddElement(p.doc); why != "" {
		return "it holds more than a chart: " + why
	}
	var series, all []*node
	p.doc.find(nsChart, "ser", &series)
	p.doc.find(nsChart, "f", &all)
	shown := map[ref]bool{}
	refs := 0
	for _, s := range series {
		for _, k := range s.kids {
			var list, literal []*node
			k.find(nsChart, "f", &list)
			k.find(nsChart, "numLit", &literal)
			k.find(nsChart, "strLit", &literal)
			if len(literal) > 0 || len(list) > 1 || len(list) == 0 && (k.name == "val" || k.name == "cat" || k.name == "tx") {
				return "it shows values of its own"
			}
			if len(list) == 0 {
				continue
			}
			refs++
			sheet, a, ok := readArea(list[0].text)
			if !ok || !strings.EqualFold(sheet, want.DataSheet) || !want.Data.covers(a) {
				return "it shows other cells"
			}
			if !c.plot(a) {
				return "it has too many points"
			}
			for row := a.Row1; row <= a.Row2; row++ {
				for col := a.Col1; col <= a.Col2; col++ {
					shown[ref{col, row}] = true
				}
			}
			for _, holder := range k.kids {
				if why := c.sameCache(holder); why != "" {
					return why
				}
			}
		}
	}
	if len(series) == 0 || refs != len(all) {
		return "it shows other cells"
	}
	for row := want.Data.Row1; row <= want.Data.Row2; row++ {
		for col := want.Data.Col1; col <= want.Data.Col2; col++ {
			// The cell over the labels and beside the headings names nothing.
			if !shown[ref{col, row}] && (col != want.Data.Col1 || row != want.Data.Row1) {
				return "it leaves out " + ref{col, row}.String()
			}
		}
	}
	return ""
}

func (a Area) covers(b Area) bool {
	return b.Col1 >= a.Col1 && b.Col2 <= a.Col2 && b.Row1 >= a.Row1 && b.Row2 <= a.Row2
}

// readArea reads a formula that is one area of one sheet, 'Sheet 1'!$A$1:$B$2.
func readArea(formula string) (string, Area, bool) {
	i := strings.LastIndexByte(formula, '!')
	if i < 1 {
		return "", Area{}, false
	}
	sheet, address := formula[:i], strings.ReplaceAll(formula[i+1:], "$", "")
	if strings.HasPrefix(sheet, "'") {
		if len(sheet) < 3 || !strings.HasSuffix(sheet, "'") {
			return "", Area{}, false
		}
		sheet = strings.ReplaceAll(sheet[1:len(sheet)-1], "''", "'")
	}
	a, ok := ParseArea(address)
	return sheet, a, ok && !strings.ContainsAny(sheet, "[]:")
}

// sameCache: the points a chart keeps are what its cells hold now.
func (c *comparer) sameCache(holder *node) string {
	const wrong = "its points are not what its cells hold"
	var formula, cache *node
	for _, k := range holder.kids {
		switch {
		case k.space != nsChart || len(k.attrs) > 0:
			return wrong
		case k.name == "f":
			formula = k
		case cache == nil && (k.name == "numCache" || k.name == "strCache"):
			cache = k
		default:
			return wrong
		}
	}
	if formula == nil {
		return wrong
	}
	if cache == nil {
		return ""
	}
	name, a, ok := readArea(formula.text)
	if !ok || a.Col1 != a.Col2 && a.Row1 != a.Row2 {
		return wrong
	}
	var sheet *sheet
	for _, s := range c.b.sheets {
		if strings.EqualFold(s.name, name) {
			sheet = s
		}
	}
	size := a.size()
	if sheet == nil || !c.plot(a) {
		return wrong
	}
	points, count := map[int]string{}, ""
	for _, k := range cache.kids {
		switch k.name {
		case "formatCode":
		case "ptCount":
			count = k.get("val")
		case "pt":
			i, err := strconv.Atoi(k.get("idx"))
			_, twice := points[i]
			if err != nil || twice || len(k.kids) != 1 || k.kids[0].name != "v" {
				return wrong
			}
			points[i] = k.kids[0].text
		default:
			return wrong
		}
	}
	if count != strconv.Itoa(size) {
		return wrong
	}
	for i := 0; i < size; i++ {
		r := ref{a.Col1, a.Row1 + i}
		if a.Row1 == a.Row2 {
			r = ref{a.Col1 + i, a.Row1}
		}
		x := sheet.cells[r]
		if x == nil {
			x = &cell{}
		}
		point, has := points[i]
		delete(points, i)
		n, number := x.number()
		shown, err := strconv.ParseFloat(point, 64)
		switch {
		case has && number && err == nil && shown == n:
		case has && number && cache.name == "strCache" && point != "" && c.b.looks[x.format].code() != "General":
			// A label shows the number the way its cell does.
		case has && !number && cache.name == "strCache" && point == x.shows():
		case has && !number && cache.name == "numCache" && err == nil && shown == 0:
		case !has && !number && (cache.name == "numCache" || x.shows() == ""):
		default:
			return wrong
		}
	}
	if len(points) > 0 {
		return wrong
	}
	return ""
}

// shows is the text of a cell that holds no number.
func (c *cell) shows() string {
	if c.text != "" {
		return unescapeText(c.text)
	}
	switch kind, value, _ := strings.Cut(c.value, ":"); {
	case strings.HasPrefix(c.value, "text"):
		return ""
	case kind == "b" && value == "1":
		return "TRUE"
	case kind == "b":
		return "FALSE"
	default:
		return value
	}
}

func unescapeText(s string) string { return strings.ReplaceAll(s, "_x005F_", "_") }
