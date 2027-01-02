package cadcraft

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// drawTool is the host's own write on top of the engine's drawing commands
// (policy: host): several objects, each on its layer, in one run and one
// version. The commands draw on the current layer alone, one object a call.
const drawTool = "draw_objects"

// drawn are the commands an object of drawTool can name.
var drawn = []string{"line", "pline", "circle", "arc", "text", "mtext", "dimlinear", "dimaligned", "insert"}

// savedAs is the type of entity, in DXF, that each command saves.
var savedAs = map[string]string{
	"line": "LINE", "pline": "LWPOLYLINE", "circle": "CIRCLE", "arc": "ARC", "text": "TEXT", "mtext": "MTEXT",
	"dimlinear": "DIMENSION", "dimaligned": "DIMENSION", "insert": "INSERT",
}

const maxDrawn = 200

// lineSegments is how many entities a line object becomes: one for each pair
// of points that differ, and one more back to the first when it is closed. It
// is 0 when the points can't be read.
func lineSegments(o map[string]any) int {
	list, _ := o["points"].([]any)
	var pts [][2]float64
	same := func(a, b [2]float64) bool { return math.Hypot(a[0]-b[0], a[1]-b[1]) <= 1e-12 } // the engine's tolerance
	for _, v := range list {
		xy, _ := v.([]any)
		if len(xy) < 2 {
			return 0
		}
		x, okX := xy[0].(float64)
		y, okY := xy[1].(float64)
		if !okX || !okY {
			return 0
		}
		if p := [2]float64{x, y}; len(pts) == 0 || !same(pts[len(pts)-1], p) {
			pts = append(pts, p)
		}
	}
	n := len(pts) - 1
	if o["closed"] == true && len(pts) > 2 && !same(pts[0], pts[len(pts)-1]) {
		n++
	}
	return max(n, 0)
}

type drawCall struct {
	Layers []struct {
		Name     string `json:"name"`
		Color    any    `json:"color,omitempty"`
		Linetype string `json:"linetype,omitempty"`
	} `json:"layers"`
	Objects []map[string]any `json:"objects"`
}

// drawDescription lists the parameters of each command in the engine's words.
func drawDescription(list []engineCommand) string {
	var b strings.Builder
	b.WriteString(strings.TrimSuffix(guide[drawTool], "."))
	b.WriteString(parametersLabel)
	b.WriteString(`{layers?: [{name, color?, linetype?}] (new ones only), objects: [{draw: `)
	b.WriteString(strings.Join(drawn, "|"))
	b.WriteString(`, layer?: name (default: the current layer; a name the drawing does not have is added), and the parameters of what is drawn}] (1 to 200, drawn in order)}.`)
	for _, id := range drawn {
		for _, c := range list {
			if c.ID == id {
				b.WriteString(" " + id + ": " + c.Params + ".")
			}
		}
	}
	return b.String()
}

func parseDraw(raw json.RawMessage) (drawCall, error) {
	var p drawCall
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		return p, craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"hint": "send objects, a list, and layers when new layers need a colour or linetype"})
	}
	if len(p.Objects) == 0 || len(p.Objects) > maxDrawn || len(p.Layers) > maxDrawn {
		return p, craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"param": "objects", "hint": fmt.Sprintf("1 to %d objects in one call", maxDrawn)})
	}
	return p, nil
}

func layerKey(name string) string { return "LAYER/" + strings.ToUpper(strings.TrimSpace(name)) }

// currentLayer is the layer new objects go on.
func (d *drawing) currentLayer() string {
	if name := strings.TrimSpace(d.HeaderValues["$CLAYER"]); name != "" {
		return name
	}
	return "0"
}

// drawSteps are the engine commands of a drawTool call on base: the new
// layers, then each object with its layer made current, and at the end the
// layer that was current before.
func drawSteps(raw json.RawMessage, base []byte) ([]string, error) {
	p, err := parseDraw(raw)
	if err != nil {
		return nil, err
	}
	d, err := parseDXF(base)
	if err != nil {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	var steps []string
	add := func(command string, params any) {
		b, _ := json.Marshal(params)
		steps = append(steps, "--cmd", command+" "+string(b))
	}
	have := map[string]bool{}
	for name := range d.Names {
		have[name] = true
	}
	for i, l := range p.Layers {
		if strings.TrimSpace(l.Name) == "" || have[layerKey(l.Name)] {
			return nil, craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"param": fmt.Sprintf("layers[%d]", i), "hint": "layers is for new layers with a name of their own; change one that is there with layer.set"})
		}
		have[layerKey(l.Name)] = true
		add("layer.new", l)
	}
	before := d.currentLayer()
	current := before
	for i, o := range p.Objects {
		at := fmt.Sprintf("objects[%d]", i)
		refuse := func(hint string) error {
			return craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"param": at, "hint": hint})
		}
		command, _ := o["draw"].(string)
		if !slices.Contains(drawn, command) {
			return nil, refuse("draw is one of " + strings.Join(drawn, ", "))
		}
		if command == "line" && lineSegments(o) == 0 {
			return nil, refuse("line needs points, a list of [x, y] numbers with at least 2 different ones")
		}
		layer := before
		if v, ok := o["layer"]; ok {
			if layer, ok = v.(string); !ok || strings.TrimSpace(layer) == "" {
				return nil, refuse("layer is the name of a layer")
			}
		}
		params := map[string]any{}
		for k, v := range o {
			if k != "draw" && k != "layer" {
				params[k] = v
			}
		}
		b, err := json.Marshal(params)
		if err != nil {
			return nil, refuse("the parameters are not valid")
		}
		if b, err = checkParams(command, b); err == nil {
			err = checkKnown(command, b)
		}
		if err != nil {
			if detail, ok := craftagent.AsRefusal(err).Detail.(map[string]string); ok {
				return nil, refuse(command + ", " + detail["param"] + ": " + detail["hint"])
			}
			return nil, err
		}
		if name, _ := params["name"].(string); command == "insert" && (strings.HasPrefix(name, "*") || params["explode"] == true) {
			return nil, refuse("insert draws a block in one piece here; use the insert tool to explode it")
		}
		if !have[layerKey(layer)] && layerKey(layer) != layerKey("0") {
			have[layerKey(layer)] = true
			add("layer.new", map[string]any{"name": layer})
		}
		if layerKey(layer) != layerKey(current) {
			add("layer.current", map[string]any{"name": layer})
			current = layer
		}
		steps = append(steps, "--cmd", command+" "+string(b))
	}
	if layerKey(current) != layerKey(before) {
		add("layer.current", map[string]any{"name": before})
	}
	return steps, nil
}

// drawLosses is the further rule of drawTool: the new entities are those of the
// objects asked for, each of its type and on its layer and as many as it
// makes, and the layer that was current still is.
func drawLosses(raw json.RawMessage, a, b *drawing) []string {
	p, err := parseDraw(raw)
	if err != nil {
		return []string{"the call can't be read"}
	}
	type kind struct{ entity, layer string }
	count := map[kind][2]int{} // asked for, drawn
	for _, o := range p.Objects {
		layer, ok := o["layer"].(string)
		if !ok {
			layer = a.currentLayer()
		}
		command, _ := o["draw"].(string)
		n := 1
		if command == "line" {
			n = lineSegments(o)
		}
		k := kind{savedAs[command], layerKey(layer)}
		c := count[k]
		count[k] = [2]int{c[0] + n, c[1]}
	}
	for _, h := range entityDiff(a, b).Added {
		e := b.Entities[h]
		k := kind{e.Type, layerKey("0")}
		for _, g := range e.Groups {
			if g.Code == 8 {
				k.layer = layerKey(g.Value)
				break
			}
		}
		if e.Block != "" {
			k.layer += " in block " + e.Block // not in the drawing itself
		}
		c := count[k]
		count[k] = [2]int{c[0], c[1] + 1}
	}
	var lost []string
	for k, c := range count {
		if c[0] != c[1] {
			lost = append(lost, fmt.Sprintf("new %s on layer %s: %d, asked for %d", k.entity, strings.TrimPrefix(k.layer, "LAYER/"), c[1], c[0]))
		}
	}
	if layerKey(a.currentLayer()) != layerKey(b.currentLayer()) {
		lost = append(lost, "the current layer changed")
	}
	return lost
}
