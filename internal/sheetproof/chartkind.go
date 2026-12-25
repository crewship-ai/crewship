package sheetproof

import (
	"fmt"
	"slices"
	"strings"
	"sync"
)

// chartKind is what a chart of one type has that another type has not, as the
// Sheet engine writes a new one. A chart that has anything else there would
// lose it with its type, so its type stays.
type chartKind struct {
	own    string // of the plot
	series string // of each series
	places string // of the axis of labels and the axis of values, "" for none
}

var chartKinds = map[string]chartKind{
	"column":   {"barDir=col grouping=clustered varyColors=0 gapWidth=150", "invertIfNegative=0", "b l"},
	"bar":      {"barDir=bar grouping=clustered varyColors=0 gapWidth=150", "invertIfNegative=0", "l b"},
	"line":     {"grouping=standard varyColors=0 marker=1", "marker(symbol=none) smooth=0", "b l"},
	"area":     {"grouping=standard varyColors=0", "", "b l"},
	"pie":      {"varyColors=1 firstSliceAng=0", "", ""},
	"doughnut": {"varyColors=1 firstSliceAng=0 holeSize=75", "", ""},
}

// round: the chart shows one series, each point in a colour of its own.
func round(kind string) bool { return chartKinds[kind].places == "" }

// plotted is the part of a chart its type decides.
type plotted struct {
	kind         string
	own          []string
	labels       []*node // the data labels of the whole plot
	series, axes []*node
	ids          []string // the axes the plot names
}

// brief writes a setting: name=value, or its name and what is in it.
func brief(n *node) string {
	out := n.name
	if n.space != nsChart || n.text != "" {
		out = "?" + out
	}
	for _, a := range n.attrs {
		if a.space != "" || a.name != "val" {
			out += "?" + a.name
		}
		out += "=" + a.value
	}
	if len(n.kids) == 0 {
		return out
	}
	var in []string
	for _, k := range n.kids {
		in = append(in, brief(k))
	}
	return out + "(" + strings.Join(in, " ") + ")"
}

// plotOf takes a chart apart: what every type has, and what its type decides.
func plotOf(doc *node) (*node, *plotted) {
	frame, out, found := *doc, &plotted{}, 0
	frame.kids = nil
	for _, k := range doc.kids {
		if k.space != nsChart || k.name != "chart" {
			frame.kids = append(frame.kids, k)
			continue
		}
		chart := *k
		chart.kids = nil
		for _, x := range k.kids {
			if x.space == nsChart && x.name == "plotArea" {
				area := *x
				area.kids = nil
				for _, p := range x.kids {
					switch {
					case p.space == nsChart && strings.HasSuffix(p.name, "Chart"):
						found++
						out.read(p)
					case p.space == nsChart && strings.HasSuffix(p.name, "Ax"):
						out.axes = append(out.axes, p)
					default:
						area.kids = append(area.kids, p)
					}
				}
				x = &area
			}
			chart.kids = append(chart.kids, x)
		}
		frame.kids = append(frame.kids, &chart)
	}
	if found != 1 {
		out.kind = ""
	}
	return &frame, out
}

func (p *plotted) read(plot *node) {
	direction := ""
	for _, k := range plot.kids {
		switch {
		case k.space == nsChart && k.name == "ser":
			p.series = append(p.series, k)
		case k.space == nsChart && k.name == "dLbls":
			p.labels = append(p.labels, k)
		case k.space == nsChart && k.name == "axId":
			p.ids = append(p.ids, k.get("val"))
		default:
			if k.space == nsChart && k.name == "barDir" {
				direction = k.get("val")
			}
			p.own = append(p.own, brief(k))
		}
	}
	if len(plot.attrs) > 0 {
		return
	}
	for kind, is := range plots {
		if is == [2]string{plot.name, direction} {
			p.kind = kind
		}
	}
}

// usualAxes are the axes the engine gives a chart that had none.
var usualAxes = sync.OnceValue(func() []*node {
	axis := func(name, id, other, lines, more string) string {
		return `<` + name + `><axId val="` + id + `"/><scaling><orientation val="minMax"/></scaling><delete val="0"/><axPos val=""/>` + lines +
			`<numFmt formatCode="" sourceLinked="1"/><majorTickMark val="out"/><minorTickMark val="none"/><tickLblPos val="nextTo"/><crossAx val="` + other + `"/><crosses val="autoZero"/>` + more + `</` + name + `>`
	}
	doc, err := parseXML([]byte(`<plotArea xmlns="` + nsChart + `">` +
		axis("catAx", "1", "2", "", `<auto val="1"/><lblAlgn val="ctr"/><lblOffset val="100"/><noMultiLvlLbl val="0"/>`) +
		axis("valAx", "2", "1", `<majorGridlines/>`, `<crossBetween val="between"/>`) + `</plotArea>`))
	if err != nil {
		panic(err)
	}
	return doc.kids
})

// unplaced is an axis without the side it stands on, which it returns. A
// number format that follows the cells is the cells', whatever it says.
func unplaced(n *node) (*node, string) {
	copied, side := *n, ""
	copied.kids = nil
	for _, k := range n.kids {
		if k.space == nsChart && k.name == "axPos" {
			side = k.get("val")
			k = &node{space: nsChart, name: "axPos"}
		}
		if k.space == nsChart && k.name == "numFmt" && k.get("sourceLinked") == "1" {
			k = &node{space: nsChart, name: "numFmt"}
		}
		copied.kids = append(copied.kids, k)
	}
	return &copied, side
}

// sameAxes compares axes but for their sides, which must be those of the types.
func sameAxes(x []*node, kindX string, y []*node, kindY string) bool {
	if len(x) != 2 || len(y) != 2 {
		return false
	}
	var from, to []string
	for i := range x {
		a, side := unplaced(x[i])
		b, other := unplaced(y[i])
		from, to = append(from, side), append(to, other)
		s, err1 := plain(a)
		t, err2 := plain(b)
		if err1 != nil || err2 != nil || s != t {
			return false
		}
	}
	return (kindX == "" || strings.Join(from, " ") == chartKinds[kindX].places) && strings.Join(to, " ") == chartKinds[kindY].places
}

// typed takes a series apart: what every type has, the look of its shapes, and
// the settings of its type.
func typed(ser *node) (common, look *node, own []string) {
	copied := *ser
	copied.kids = nil
	for _, k := range ser.kids {
		switch {
		case k.space == nsChart && slices.Contains([]string{"idx", "order", "tx", "cat", "val"}, k.name):
			copied.kids = append(copied.kids, k)
		case k.space == nsChart && k.name == "spPr" && look == nil:
			look = k
		default:
			own = append(own, brief(k))
		}
	}
	return &copied, look, own
}

// colour is the one colour a series has, where its look is nothing else: a
// line has it in its line, the other types in what they fill.
func colour(look *node, line bool) (string, bool) {
	if look == nil {
		return "", true
	}
	if line {
		if len(look.attrs) > 0 || len(look.kids) != 1 || look.kids[0].space != nsDrawing || look.kids[0].name != "ln" {
			return "", false
		}
		look = look.kids[0]
		// The width and the ends a line gets when nobody chose any.
		usual, bare := map[string]string{"w": "28575", "cap": "rnd"}, &node{kids: look.kids}
		for _, a := range look.attrs {
			if a.space != "" || usual[a.name] != a.value {
				return "", false
			}
		}
		if n := len(bare.kids); n == 2 && brief(bare.kids[1]) == "?round" && bare.kids[1].space == nsDrawing {
			bare.kids = bare.kids[:1]
		}
		look = bare
	}
	if len(look.attrs) > 0 || len(look.kids) != 1 || look.kids[0].space != nsDrawing || look.kids[0].name != "solidFill" {
		return "", false
	}
	s, err := plain(look.kids[0])
	return s, err == nil
}

// Why a chart keeps its type. Another request avoids each of these.
const (
	keepsType = "the type of an existing chart can't be changed "
	addNew    = "; delete it and add a new chart"
)

// fixedKind says why a chart can't become one of another type, or "".
func fixedKind(doc *node, to string) string {
	_, p := plotOf(doc)
	if p.kind == "" {
		return keepsType + "when it is a combined chart or of a type that is not made here" + addNew
	}
	if _, ok := chartKinds[to]; !ok {
		return keepsType + "to this one"
	}
	if n := len(p.series); n != 1 && (round(p.kind) || round(to)) {
		return keepsType + fmt.Sprintf("between %s and %s when it shows %d series, because a pie or doughnut shows one; first give it one column of values in data, in a call of its own", p.kind, to, n)
	}
	loses := func(what string) string { return keepsType + "here, because it would lose " + what + addNew }
	usual := chartKinds[p.kind]
	for _, x := range p.own {
		if !slices.Contains(strings.Fields(usual.own), x) {
			name, _, _ := strings.Cut(x, "=")
			return loses("a setting of its own (" + name + ")")
		}
	}
	for _, s := range p.series {
		_, look, own := typed(s)
		for _, x := range own {
			if !slices.Contains(strings.Fields(usual.series), x) {
				return loses(ownParts(s, &node{}) + " of a series")
			}
		}
		if look == nil {
			continue
		}
		if round(p.kind) != round(to) {
			return loses("the colour of its series")
		}
		if (p.kind == "line") != (to == "line") {
			if _, ok := colour(look, p.kind == "line"); !ok {
				return loses("the look of its series")
			}
		}
	}
	switch {
	case round(p.kind):
		if len(p.axes) > 0 {
			return loses("its axes")
		}
	case round(to):
		if !usualNow(p.axes, p.kind) {
			return loses("what its axes have of their own, such as a title")
		}
	case !sameAxes(p.axes, p.kind, p.axes, p.kind):
		return loses("its axes, which are not the usual two")
	}
	return ""
}

// usualNow: the axes are those of a new chart of this type. One that was a pie
// before gets them without the lines across.
func usualNow(axes []*node, kind string) bool {
	if len(axes) != 2 {
		return false
	}
	usual := usualAxes()
	bare := *usual[1]
	bare.kids = slices.DeleteFunc(slices.Clone(bare.kids), func(k *node) bool { return k.name == "majorGridlines" })
	return sameAxes(usual, "", axes, kind) || sameAxes([]*node{usual[0], &bare}, "", axes, kind)
}

// otherKind: the chart is the one it was, drawn as another type. Its title and
// the cells it shows change only when that is asked for too.
func (c *comparer) otherKind(x, z *part, want Chart) string {
	if why := fixedKind(x.doc, want.Type); why != "" {
		return why
	}
	old, now := x.doc, z.doc
	if want.Title != nil {
		if why := titled(old, now, *want.Title); why != "" {
			return why
		}
		old, now = withoutTitle(old), withoutTitle(now)
	}
	if why := c.sameLeftovers(x, z); why != "" {
		return why
	}
	frame, p := plotOf(old)
	framed, q := plotOf(now)
	if why := c.sameNode(x, frame, z, framed); why != "" {
		return "more than its type changed: " + why
	}
	kind := chartKinds[want.Type]
	if q.kind != want.Type || strings.Join(q.own, " ") != kind.own {
		return "it is not of the type asked for"
	}
	if len(p.labels) != len(q.labels) {
		return "its data labels differ"
	}
	for i := range p.labels {
		if c.sameNode(x, p.labels[i], z, q.labels[i]) != "" {
			return "its data labels differ"
		}
	}
	var ids []string
	for _, a := range q.axes {
		for _, k := range a.kids {
			if k.space == nsChart && k.name == "axId" {
				ids = append(ids, k.get("val"))
			}
		}
	}
	switch {
	case !slices.Equal(ids, q.ids):
		return "its axes are not the ones it names"
	case round(want.Type):
		if len(q.axes) > 0 {
			return "it has axes"
		}
	case round(p.kind):
		if !usualNow(q.axes, want.Type) {
			return "its axes are not the usual ones"
		}
	case !sameAxes(p.axes, p.kind, q.axes, want.Type):
		return "its axes differ"
	}
	if len(q.series) == 0 || want.DataSheet == "" && len(q.series) != len(p.series) {
		return "it shows other series"
	}
	if round(want.Type) && len(q.series) != 1 {
		return drawsText + "values as several series, of which a pie or doughnut shows one; give one column of values"
	}
	for i, s := range q.series {
		first := p.series[min(i, len(p.series)-1)]
		was, look, _ := typed(first)
		is, looks, own := typed(s)
		if strings.Join(own, " ") != kind.series {
			return "a series is not drawn as the type asked for"
		}
		if want.DataSheet != "" {
			there := i < len(p.series)
			was, is = bareSeries(was, there), bareSeries(is, there)
		}
		if why := c.sameNode(x, was, z, is); why != "" {
			return "a series differs: " + why
		}
		if (p.kind == "line") != (want.Type == "line") {
			a, _ := colour(look, p.kind == "line")
			if b, ok := colour(looks, want.Type == "line"); !ok || a != b {
				return "the colour of a series differs"
			}
			continue
		}
		if (look == nil) != (looks == nil) || look != nil && c.sameNode(x, look, z, looks) != "" {
			return "the look of a series differs"
		}
	}
	if want.DataSheet != "" {
		return c.showsData(z, want)
	}
	return ""
}

// ChartType is the type of the i-th object of the sheet, and why it can't be
// changed to another one, or "".
func (s SheetOutline) ChartType(i int, to string) (kind, why string) {
	if s.sheet != nil {
		if p, list, bad := s.book.drawing(s.sheet); bad == "" && i >= 0 && i < len(list) {
			if chart := s.book.chartOf(p, list[i]); chart != nil {
				_, plot := plotOf(chart.doc)
				return plot.kind, fixedKind(chart.doc, to)
			}
		}
	}
	return "", keepsType + "when it can't be read" + addNew
}
