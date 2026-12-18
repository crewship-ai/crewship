package cadcraft

import (
	"encoding/json"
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

// stretchArea is the window or polygon of a stretch call.
func stretchArea(params json.RawMessage) func(x, y float64) bool {
	var p struct {
		Window  [][]float64 `json:"window"`
		Polygon [][]float64 `json:"polygon"`
	}
	if json.Unmarshal(params, &p) != nil {
		return nil
	}
	if len(p.Polygon) >= 3 {
		poly := p.Polygon
		return func(x, y float64) bool {
			in := false
			for i, j := 0, len(poly)-1; i < len(poly); j, i = i, i+1 {
				if len(poly[i]) < 2 || len(poly[j]) < 2 {
					return false
				}
				xi, yi, xj, yj := poly[i][0], poly[i][1], poly[j][0], poly[j][1]
				if (yi > y) != (yj > y) && x < (xj-xi)*(y-yi)/(yj-yi)+xi {
					in = !in
				}
			}
			return in
		}
	}
	if len(p.Window) == 2 && len(p.Window[0]) >= 2 && len(p.Window[1]) >= 2 {
		x0, x1 := min(p.Window[0][0], p.Window[1][0]), max(p.Window[0][0], p.Window[1][0])
		y0, y1 := min(p.Window[0][1], p.Window[1][1]), max(p.Window[0][1], p.Window[1][1])
		return func(x, y float64) bool { return x >= x0 && x <= x1 && y >= y0 && y <= y1 }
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
