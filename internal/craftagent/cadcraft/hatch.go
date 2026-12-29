package cadcraft

import (
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// stretchedHatchesLeft names the hatches a STRETCH should have reshaped and
// did not. CADCraft 0.21.0 (8c0f7658, the engine packages ship) moves only
// the vertices of lines, polylines, arcs, splines, solids and dimensions
// inside the stretch area; a hatch whose boundary has vertices there is
// counted as stretched and stays as it was, so a wall or floor hatch no
// longer meets the lines that moved. Such a save is refused (Write): the
// drawing would be wrong, and the person did not ask for that. The patch
// carries the fix (cadcraft-wasi.patch, "stretch hatch boundaries"); an
// engine built with it changes the hatches and nothing is refused. The
// check observes the saved drawing, so it does not depend on which engine
// claims to have the fix.
func stretchedHatchesLeft(tool string, params json.RawMessage, after *drawing, changed []string) []string {
	if tool != "stretch" {
		return nil
	}
	inside := stretchArea(params)
	if inside == nil {
		return nil
	}
	moved := map[string]bool{}
	for _, h := range changed {
		moved[h] = true
	}
	var left []string
	for h, e := range after.Entities {
		if e.Type != "HATCH" || e.Block != "" || moved[h] {
			continue
		}
		for _, p := range hatchVertices(e) {
			if inside(p[0], p[1]) {
				left = append(left, h)
				break
			}
		}
	}
	sort.Strings(left)
	return left
}

// hatchRefusal is the refusal of a stretch that would leave hatches behind.
func hatchRefusal(left []string) error {
	return craftagent.Refuse(craftagent.ReasonLostFidelity, map[string]any{
		"parts":   []string{"hatch not moved: " + strings.Join(left, ", ")},
		"message": "This CADCraft version does not stretch hatch boundaries: hatches " + strings.Join(left, ", ") + " would stay where they are while the lines around them move, so nothing was saved. Tell the person. If they want only the door (or other objects) moved, move moves just the entities it names and leaves the wall opening as it is.",
	})
}

// stretchCall is the area of a stretch as the engine reads it: a fence before
// a polygon before a window.
type stretchCall struct {
	Fence   []callPoint `json:"fence"`
	Polygon []callPoint `json:"polygon"`
	Window  []callPoint `json:"window"`
}

// callPoint is a point of a call: [x, y], {"x", "y"} or "x,y" (cmd.rs,
// point_value).
type callPoint [2]float64

func (p *callPoint) UnmarshalJSON(raw []byte) error {
	var list []float64
	var named struct{ X, Y *float64 }
	var text string
	switch {
	case json.Unmarshal(raw, &list) == nil && len(list) >= 2:
		*p = callPoint{list[0], list[1]}
		return nil
	case json.Unmarshal(raw, &named) == nil && named.X != nil && named.Y != nil:
		*p = callPoint{*named.X, *named.Y}
		return nil
	case json.Unmarshal(raw, &text) == nil:
		if x, y, ok := strings.Cut(text, ","); ok {
			a, errA := strconv.ParseFloat(strings.TrimSpace(x), 64)
			b, errB := strconv.ParseFloat(strings.TrimSpace(y), 64)
			if errA == nil && errB == nil {
				*p = callPoint{a, b}
				return nil
			}
		}
	}
	return errors.New("not a point")
}

// stretchPoints are the points that bound the area of a stretch call.
func stretchPoints(params json.RawMessage) [][2]float64 {
	var p stretchCall
	if json.Unmarshal(params, &p) != nil {
		return nil
	}
	points := p.Fence
	if len(points) == 0 {
		points = p.Polygon
	}
	if len(points) == 0 && len(p.Window) >= 2 {
		points = p.Window[:2]
	}
	out := make([][2]float64, 0, len(points))
	for _, q := range points {
		out = append(out, q)
	}
	return out
}

// stretchArea is the window or polygon of a stretch call. A fence has no
// inside: what it crosses moves whole.
func stretchArea(params json.RawMessage) func(x, y float64) bool {
	var p stretchCall
	if json.Unmarshal(params, &p) != nil || len(p.Fence) > 0 {
		return nil
	}
	if poly := p.Polygon; len(poly) >= 3 {
		return func(x, y float64) bool {
			in := false
			for i, j := 0, len(poly)-1; i < len(poly); j, i = i, i+1 {
				xi, yi, xj, yj := poly[i][0], poly[i][1], poly[j][0], poly[j][1]
				if (yi > y) != (yj > y) && x < (xj-xi)*(y-yi)/(yj-yi)+xi {
					in = !in
				}
			}
			return in
		}
	}
	if len(p.Window) >= 2 {
		in := emptyBox()
		in.add(p.Window[0][0], p.Window[0][1])
		in.add(p.Window[1][0], p.Window[1][1])
		return func(x, y float64) bool { return x >= in.x0 && x <= in.x1 && y >= in.y0 && y <= in.y1 }
	}
	return nil
}

// hatchVertices are the points of a hatch's polyline boundary loops (the
// 10/20 pairs between a loop's vertex count, 93, and its source count, 97).
func hatchVertices(e *entity) [][2]float64 {
	var out [][2]float64
	in := false
	var x float64
	for _, g := range e.Groups {
		switch {
		case g.Code == 93:
			in = true
		case g.Code == 97:
			in = false
		case in && g.Code == 10:
			x, _ = strconv.ParseFloat(g.Value, 64)
		case in && g.Code == 20:
			y, _ := strconv.ParseFloat(g.Value, 64)
			out = append(out, [2]float64{x, y})
		}
	}
	return out
}
