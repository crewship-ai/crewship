package cadcraft

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// parametersReadAt is the CADCraft commit the lists in parameters were read
// from. TestParameterListsMatchThePinnedEngine fails when the pin moves on:
// read the commands' run functions again, then change it.
const parametersReadAt = "298515c692d8e90ad93683275c3fbb76b3a4a687"

// targeted are the two ways to name objects (cmd.rs, targets).
var targeted = []string{"handles", "handle"}

// parameters are what each write command reads, from its source and not its
// description, which leaves out what the engine also takes: handle for
// handles, points for vertices, from and to for delta.
var parameters = map[string][]string{
	"move":       append([]string{"delta", "from", "to"}, targeted...),
	"copy":       append([]string{"delta", "from", "to", "count"}, targeted...),
	"rotate":     append([]string{"base", "angle", "copy"}, targeted...),
	"scale":      append([]string{"base", "factor", "copy"}, targeted...),
	"mirror":     append([]string{"p1", "p2", "erase"}, targeted...),
	"stretch":    {"window", "polygon", "fence", "delta", "from", "to"},
	"offset":     append([]string{"distance", "side", "layer", "erase"}, targeted...),
	"erase":      targeted,
	"line":       {"points", "closed"},
	"circle":     {"center", "radius", "diameter", "p1", "p2", "p3"},
	"arc":        {"p1", "p2", "p3", "center", "radius", "start", "end"},
	"pline":      {"vertices", "points", "closed", "width"},
	"text":       {"at", "text", "height", "justify", "rotation"},
	"mtext":      {"at", "text", "height", "width", "style", "justify", "attach", "rotation", "lineSpacing", "lineSpacingExact", "list", "indent", "firstIndent", "rightIndent", "align", "tabs", "columns"},
	"textedit":   append([]string{"text"}, targeted...),
	"laymch":     append([]string{"layer"}, targeted...),
	"layer.new":  {"name", "current", "on", "frozen", "locked", "plot", "plotStyle", "color", "linetype", "lineweight", "transparency", "newVpFreeze", "description"},
	"layer.set":  {"name", "newName", "on", "frozen", "locked", "plot", "plotStyle", "color", "linetype", "lineweight", "transparency", "newVpFreeze", "description"},
	"rename":     {"table", "from", "to"},
	"dimlinear":  {"object", "p1", "p2", "at", "rotation", "text"},
	"dimaligned": {"p1", "p2", "at", "text"},
	"dimedit":    append([]string{"mode", "angle", "text"}, targeted...),
	"dimtedit":   append([]string{"mode", "at", "angle"}, targeted...),
	"block":      append([]string{"name", "base", "keep", "description", "annotative"}, targeted...),
	"insert":     {"name", "at", "scale", "rotation", "attribs", "basePoint", "explode"},
	drawTool:     {"layers", "objects"}, // the host's own (draw.go)
	"units":      {"lunits", "luprec", "aunits", "auprec", "insunits"},
}

// given are the names of the parameters a call sends a value for.
func given(params json.RawMessage) []string {
	var p map[string]any
	if json.Unmarshal(params, &p) != nil {
		return nil
	}
	maps.DeleteFunc(p, func(_ string, v any) bool { return v == nil })
	return slices.Sorted(maps.Keys(p))
}

// checkKnown refuses a parameter the command does not read. The engine skips
// it without a word: a wall drawn with "layer" ended up on the current layer
// and the agent reported it done. A command without a list refuses nothing;
// notDescribed speaks of it in the result.
func checkKnown(command string, params json.RawMessage) error {
	known, ok := parameters[command]
	if !ok {
		return nil
	}
	for _, key := range given(params) {
		if slices.Contains(known, key) {
			continue
		}
		hint := "this tool does not have the parameter; it has: " + strings.Join(known, ", ")
		if key == "layer" {
			hint = "this tool has no layer: a new object goes on the current layer. Add the layer with layer.new and current true before you draw, or move the object afterwards with laymch"
		}
		return craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"param": trim(key, 80), "hint": hint})
	}
	return nil
}

// notDescribed warns of parameters that the description of a command without
// a list in parameters does not name. properties.set says itself what it
// ignored (notDone).
func (a *Adapter) notDescribed(ctx context.Context, doc craftagent.Document, command string, params json.RawMessage) []string {
	if _, ok := parameters[command]; ok || command == "properties.set" {
		return nil
	}
	tools, err := a.EngineTools(ctx, doc)
	if err != nil {
		return nil // the command itself ran; only the advice is missing
	}
	i := slices.IndexFunc(tools, func(t craftagent.EngineTool) bool { return t.Name == command })
	if i < 0 {
		return nil
	}
	_, described, ok := strings.Cut(tools[i].Description, parametersLabel)
	if !ok {
		return nil
	}
	var unknown []string
	for _, key := range given(params) {
		if !regexp.MustCompile(`\b` + regexp.QuoteMeta(key) + `\b`).MatchString(described) {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	return []string{"the tool's description does not name these parameters, so they may have had no effect; check the result: " + trim(strings.Join(unknown, ", "), 300)}
}

// namedHandles are the objects a call names, as the engine reads them (cmd.rs,
// targets): handles when it is there, else handle, each a hexadecimal string
// or a number; every object once, upper case without leading zeros.
func namedHandles(params json.RawMessage) []string {
	var p struct {
		Handles []any `json:"handles"`
		Handle  any   `json:"handle"`
	}
	d := json.NewDecoder(bytes.NewReader(params))
	d.UseNumber()
	if d.Decode(&p) != nil {
		return nil
	}
	if p.Handles == nil && p.Handle != nil {
		p.Handles = []any{p.Handle}
	}
	var out []string
	for _, v := range p.Handles {
		h := ""
		switch v := v.(type) {
		case string:
			h = normHandle(v)
		case json.Number:
			if n, err := strconv.ParseUint(v.String(), 10, 64); err == nil && n > 0 {
				h = strings.ToUpper(strconv.FormatUint(n, 16))
			}
		}
		if h != "" && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out
}

// onNamed are the tools that change the objects they name themselves.
var onNamed = []string{"move", "rotate", "scale", "erase", "laymch", "properties.set"}

// notDone says what of the call the engine left out: properties no object
// took, and named objects that stayed as they were, which the engine skips
// without a word on a locked layer.
func notDone(tool string, params, answer json.RawMessage, f diff) []string {
	var out []string
	var said struct {
		Ignored []string `json:"ignored"`
	}
	if tool == "properties.set" && json.Unmarshal(answer, &said) == nil && len(said.Ignored) > 0 {
		out = append(out, "no object has these properties, so they were not set: "+trim(strings.Join(said.Ignored, ", "), 300))
	}
	var p struct {
		Copy bool `json:"copy"`
	}
	if !slices.Contains(onNamed, tool) || json.Unmarshal(params, &p) != nil || p.Copy {
		return out
	}
	named := namedHandles(params)
	var left []string
	for _, h := range named {
		if !slices.Contains(f.Changed, h) && !slices.Contains(f.Removed, h) {
			left = append(left, h)
		}
	}
	if len(left) > 0 {
		out = append(out, fmt.Sprintf("%d of %d objects did not change: %s. They are on a locked layer (properties and layer show it) or already were as asked", len(left), len(named), trim(strings.Join(left, ", "), 300)))
	}
	return out
}
