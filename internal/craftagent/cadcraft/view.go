package cadcraft

import (
	"bytes"
	"math"
	"strconv"
	"strings"
)

// The view an editor opens a drawing at is stored in the file, and a CADCraft
// save keeps the one it read. Nobody looks at the drawing while an agent
// draws, so that view can miss what was drawn: a new drawing would open on an
// empty canvas. fitView moves it then.

const (
	// viewAspect is the width to height a fitted view is made for. The file
	// stores only a height; a chat's side panel is taller than wide.
	viewAspect = 0.75
	viewMargin = 1.1
	// smallestShare of the view a drawing seen whole must fill to be readable.
	smallestShare = 0.1
	// defaultAspect is CADCraft's for a record that names none.
	defaultAspect = 1.6
)

type viewBox struct{ x0, y0, x1, y1 float64 }

func (b viewBox) contains(o viewBox) bool {
	return b.x0 <= o.x0 && b.y0 <= o.y0 && b.x1 >= o.x1 && b.y1 >= o.y1
}

func (b viewBox) meets(o viewBox) bool {
	return b.x0 <= o.x1 && o.x0 <= b.x1 && b.y0 <= o.y1 && o.y0 <= b.y1
}

// savedView is a DXF's model space view and extents, with the indexes of the
// lines that hold the view's numbers.
type savedView struct {
	view, extents viewBox
	drawn         bool // the drawing has extents
	x, y, height  []int
}

// readView reads them; ok is false for a drawing without exactly one plain
// model view (tiled or turned views are someone's own arrangement).
func readView(lines [][]byte) (v savedView, ok bool) {
	var section, record, variable string
	var lo, hi [2]float64
	var haveLo, haveHi bool
	active, here := 0, false
	var x, y, height float64
	aspect := defaultAspect
	number := func(i int) float64 {
		f, err := strconv.ParseFloat(string(bytes.TrimSpace(lines[i])), 64)
		if err != nil {
			return math.NaN()
		}
		return f
	}
scan:
	for i := 0; i+1 < len(lines); i += 2 {
		code, err := strconv.Atoi(string(bytes.TrimSpace(lines[i])))
		if err != nil {
			return v, false
		}
		value := func() string { return string(bytes.TrimSpace(lines[i+1])) }
		switch {
		case code == 0:
			record, here = value(), false
			if section == "TABLES" && record == "ENDSEC" {
				break scan
			}
		case record == "SECTION" && code == 2:
			section = value()
		case section == "HEADER" && code == 9:
			variable = value()
		case section == "HEADER":
			switch {
			case variable == "$EXTMIN" && code == 10:
				lo[0], haveLo = number(i+1), true
			case variable == "$EXTMIN" && code == 20:
				lo[1] = number(i + 1)
			case variable == "$EXTMAX" && code == 10:
				hi[0], haveHi = number(i+1), true
			case variable == "$EXTMAX" && code == 20:
				hi[1] = number(i + 1)
			case variable == "$VIEWCTR" && code == 10:
				v.x = append(v.x, i+1)
			case variable == "$VIEWCTR" && code == 20:
				v.y = append(v.y, i+1)
			case variable == "$VIEWSIZE" && code == 40:
				v.height = append(v.height, i+1)
			}
		case record == "VPORT" && code == 2:
			if here = strings.EqualFold(value(), "*Active"); here {
				active++
			}
		case record == "VPORT" && here:
			switch code {
			case 12:
				x, v.x = number(i+1), append(v.x, i+1)
			case 22:
				y, v.y = number(i+1), append(v.y, i+1)
			case 40:
				height, v.height = number(i+1), append(v.height, i+1)
			case 41:
				if a := number(i + 1); a > 0 && !math.IsInf(a, 0) {
					aspect = a
				}
			case 17, 27, 51:
				if number(i+1) != 0 {
					return v, false
				}
			}
		}
	}
	if active != 1 || !finite(x, y, height) || height <= 0 || len(v.x) == 0 || len(v.x) != len(v.y) || len(v.height) == 0 {
		return v, false
	}
	v.view = viewBox{x - height*aspect/2, y - height/2, x + height*aspect/2, y + height/2}
	v.extents = viewBox{lo[0], lo[1], hi[0], hi[1]}
	v.drawn = haveLo && haveHi && finite(lo[0], lo[1], hi[0], hi[1]) && lo[0] <= hi[0] && lo[1] <= hi[1]
	return v, true
}

func finite(fs ...float64) bool {
	for _, f := range fs {
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return false
		}
	}
	return true
}

// shows reports whether the view someone left still serves the drawing: a
// view of a part of it as long as it shows something, a view of the whole as
// long as it shows the whole at a readable size.
func shows(before, after savedView) bool {
	if !before.drawn {
		return false
	}
	if !before.view.contains(before.extents) {
		return after.view.meets(after.extents)
	}
	share := math.Max((after.extents.x1-after.extents.x0)/(after.view.x1-after.view.x0), (after.extents.y1-after.extents.y0)/(after.view.y1-after.view.y0))
	return after.view.contains(after.extents) && share >= smallestShare
}

// fitView returns saved with its view on the whole drawing when the view it
// has, the one of before (the same drawing before the command), does not show
// it. Only the numbers of the view change.
func fitView(before, saved []byte) []byte {
	lines := bytes.Split(saved, []byte("\n"))
	after, ok := readView(lines)
	if !ok || !after.drawn {
		return saved
	}
	was, ok := readView(bytes.Split(before, []byte("\n")))
	if !ok || shows(was, after) {
		return saved
	}
	e := after.extents
	height := math.Max(e.y1-e.y0, (e.x1-e.x0)/viewAspect) * viewMargin
	if height == 0 {
		height = 1 // a single point
	}
	x, y := e.x0+(e.x1-e.x0)/2, e.y0+(e.y1-e.y0)/2
	if !finite(x, y, height) {
		return saved
	}
	set := func(at []int, f float64) {
		s := strconv.FormatFloat(f, 'f', -1, 64)
		if !strings.Contains(s, ".") {
			s += ".0"
		}
		if bytes.HasSuffix(lines[at[0]], []byte("\r")) {
			s += "\r"
		}
		for _, i := range at {
			lines[i] = []byte(s)
		}
	}
	set(after.x, x)
	set(after.y, y)
	set(after.height, height)
	return bytes.Join(lines, []byte("\n"))
}

// OpensOnDrawing reports whether a DXF has something drawn and whether its
// stored view shows all of it at a readable size. For tests (cadcrafttest).
func OpensOnDrawing(dxf []byte) (drawn, shown bool) {
	v, ok := readView(bytes.Split(dxf, []byte("\n")))
	return ok && v.drawn, ok && v.drawn && v.view.contains(v.extents) && shows(v, v)
}
