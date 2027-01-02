package cadcraft

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// guide is what each tool is for in the words an agent searches with
// (craft_tools ranks by the words of name and description; every query word
// must occur). The engine's own label and parameters follow it.
var guide = map[string]string{
	"drawing.inspect": "Overview of the drawing: layers, blocks, extents, object counts.",
	"entities":        "Find objects (any entity) in the drawing: doors, walls, windows, furniture, lines, arcs, hatches, by layer, type or window (area); returns each object's handle and geometry. Verify what you are about to move, change or erase first.",
	"texts":           "Find texts and labels (room names, notes) and where they are; the position finds the objects near a room or label.",
	"properties":      "Properties, layer, type and bounds of objects (entity) by their handles: verify a door, wall or other object by handle before you move or change it.",
	"layer":           "List the layers (A-DOOR doors, A-WALL walls …) and their states.",
	"units":           "Drawing units ($INSUNITS: 4 = millimetres, 5 = centimetres, 6 = metres): convert a distance such as 20 cm before you move.",
	"dist":            "Measure the distance between two points.",
	"area":            "Measure an area (room, polygon or closed object).",
	"loops":           "Closed loops and open chains, such as rooms and door openings in walls.",
	"shapes":          "Analyse shapes (rectangles, circles …) by layer, type or window.",
	"move":            "Move or shift objects (an entity: a door, window, wall, furniture, text) by their handles a distance in drawing units (mm, cm or m by units): delta [dx, dy], right = +x, up = +y. Moves only the objects named; find and verify them first by layer, type or label (entities, properties, objects_near_text). Posun, posunout, posuň objekt: dveře, okno, zeď, stěna.",
	"stretch":         "Stretch: move or shift a door or window together with its wall opening (an entity is moved by the vertices inside a window) a distance in drawing units (mm, cm or m by units). Refused when hatches would be left behind; move the door by handle instead. Posun, posunout, posuň dveře nebo okno se stěnou (zeď).",
	"copy":            "Copy objects by handle.",
	"rotate":          "Rotate objects by handle around a base point.",
	"scale":           "Scale objects by handle.",
	"mirror":          "Mirror objects by handle.",
	"erase":           "Erase (delete) objects named by handle.",
	"textedit":        "Change the text of a label, room name or dimension text by handle.",
	"properties.set":  "Change properties (layer, colour, linetype) of objects by handle. Objects on a locked layer stay as they are.",
	"laymch":          "Move objects to another layer, also those just drawn. A layer that does not exist is added.",
	"line":            "Draw a line or wall edge through points. It goes on the current layer. Nakresli čáru, stěnu.",
	"circle":          "Draw a circle on the current layer. Nakresli kruh, kružnici.",
	"arc":             "Draw an arc, such as a door swing, on the current layer. Nakresli oblouk.",
	"pline":           "Draw a polyline: a wall, room, rectangle or other outline, on the current layer; closed joins the ends. Nakresli zeď, stěnu, místnost, obdélník.",
	"text":            "Write one line of text, such as a label or room name, on the current layer. Napiš text, popisek.",
	"mtext":           "Write a note of several lines on the current layer. Napiš poznámku.",
	"offset":          "Draw a parallel copy of an object at a distance, such as the other face of a wall.",
	"dimlinear":       "Add a horizontal or vertical dimension: the measured length or width between two points. Kóta, kótu, kótování: přidej.",
	"dimaligned":      "Add a dimension along a slanted line: the measured length between two points. Kóta, kótu, kótování: přidej.",
	"dimedit":         "Change a dimension's text or slant (kóta).",
	"dimtedit":        "Move or turn the text of a dimension (kóta).",
	"block":           "Make a block (a reusable symbol) of objects in the drawing.",
	"insert":          "Insert (place) a block of this drawing, such as a door, window or furniture symbol. Vlož blok.",
	"layer.new":       "Add a new layer. With current true, what you draw next goes on it, in later calls too. Nová vrstva.",
	"rename":          "Rename a layer, block, text style or dimension style. Přejmenuj vrstvu, blok.",
	"layer.set":       "Change a layer: lock or unlock, show or hide, colour, linetype, new name. Vrstva: zamkni, odemkni.",
	drawTool:          "Draw several objects in one call and one version: walls, rooms, doors, labels and dimensions, each on its own layer. Use it to draw a plan or anything of more than one object instead of one call each. Nakresli půdorys, místnost, plán, stěny, kóty.",
	nearTextTool:      "Find the objects near a text or label (a room name such as BATH, a note): the texts that contain the words and, for each, the objects within radius drawing units of it (doors, walls …) with handles and geometry. Use it to find the door of a room before you move it.",
}

// nearTextTool is the host's own read on top of two engine commands, texts
// and entities (policy: host).
const nearTextTool = "objects_near_text"

const nearTextParams = `{contains: text (any case), radius?: drawing units (default 2000, at most 20000), layer?, type?, limit?: objects per text (default 50, at most 200)} → {texts: [{handle, text, at, objects: {count, returned, entities}}]} (at most 5 texts)`

// parametersLabel comes before the engine's own text of a tool's parameters.
const parametersLabel = ". Parameters: "

func describe(id, label, params string) string {
	desc := label
	if params != "" {
		desc += parametersLabel + params
	}
	if g := guide[id]; g != "" {
		desc = g + " " + desc
	}
	return desc
}

// nearText runs texts, then entities in a square of radius around each text.
func (a *Adapter) nearText(ctx context.Context, e craftengine.Engine, current, params []byte) (json.RawMessage, error) {
	var p struct {
		Contains string   `json:"contains"`
		Radius   *float64 `json:"radius"`
		Layer    string   `json:"layer"`
		Type     string   `json:"type"`
		Limit    *int     `json:"limit"`
	}
	if json.Unmarshal(params, &p) != nil {
		return nil, craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"error": "parameters: contains (text), radius, limit (numbers), layer, type (text)"})
	}
	if strings.TrimSpace(p.Contains) == "" {
		return nil, craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"param": "contains", "error": "missing parameter contains: the words of the label to look near, for example {\"contains\":\"bath\"}"})
	}
	radius, limit := 2000.0, 50
	if p.Radius != nil {
		radius = *p.Radius
	}
	if p.Limit != nil {
		limit = *p.Limit
	}
	if radius <= 0 || radius > 20000 || limit < 1 || limit > 200 {
		param := "radius"
		if radius > 0 && radius <= 20000 {
			param = "limit"
		}
		return nil, craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"param": param, "error": "radius must be 0–20000 drawing units and limit 1–200"})
	}
	q, _ := json.Marshal(map[string]any{"contains": p.Contains, "limit": 5})
	stdout, _, err := a.run(ctx, e, current, []string{"run", "{doc}", "--cmd", "texts " + string(q)})
	if err != nil {
		return nil, err
	}
	var texts struct {
		Texts []struct {
			Handle string     `json:"handle"`
			Text   string     `json:"text"`
			Layer  string     `json:"layer"`
			At     [2]float64 `json:"at"`
		} `json:"texts"`
	}
	if json.Unmarshal(result(e, stdout, 0), &texts) != nil {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	type near struct {
		Handle  string          `json:"handle"`
		Text    string          `json:"text"`
		Layer   string          `json:"layer"`
		At      [2]float64      `json:"at"`
		Objects json.RawMessage `json:"objects"`
	}
	out := struct {
		Radius float64 `json:"radius"`
		Texts  []near  `json:"texts"`
	}{Radius: radius, Texts: []near{}}
	if len(texts.Texts) == 0 {
		b, _ := json.Marshal(out)
		return b, nil
	}
	// One engine run answers every text: one entities query per text.
	args := []string{"run", "{doc}"}
	for _, t := range texts.Texts {
		q := map[string]any{"window": [][2]float64{{t.At[0] - radius, t.At[1] - radius}, {t.At[0] + radius, t.At[1] + radius}}, "crossing": true, "limit": limit}
		if p.Layer != "" {
			q["layer"] = p.Layer
		}
		if p.Type != "" {
			q["type"] = p.Type
		}
		b, _ := json.Marshal(q)
		args = append(args, "--cmd", "entities "+string(b))
	}
	stdout, _, err = a.run(ctx, e, current, args)
	if err != nil {
		return nil, err
	}
	for i, t := range texts.Texts {
		line := result(e, stdout, i)
		if !json.Valid(line) {
			return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
		}
		out.Texts = append(out.Texts, near{Handle: t.Handle, Text: t.Text, Layer: t.Layer, At: t.At, Objects: json.RawMessage(line)})
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("near text: %w", err)
	}
	return b, nil
}

func hasAll(list []engineCommand, ids ...string) bool {
	n := 0
	for _, c := range list {
		for _, id := range ids {
			if c.ID == id {
				n++
			}
		}
	}
	return n == len(ids)
}
