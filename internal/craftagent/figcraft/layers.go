package figcraft

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// mainComponentKey is the agent's explicit "change the main component and so
// every instance" (Crewship's own key, taken out before the engine runs).
const mainComponentKey = "mainComponent"

// Bounds of the engine reads behind the guard and the find annotation: past
// them the answer is unknown and a write is refused.
const (
	maxMains     = 200
	maxInstances = 500
	maxFindIDs   = 10000
	maxAnnotated = 25
)

// relations is what the engine itself says about the document's components:
// each main component with instances (component.list), its layers
// (node.find root), and each instance (node.find type instance per page,
// node.get mainComponent) with its layers. Nothing is read from the file here.
type relations struct {
	mains     map[int64]*mainInfo
	instances map[int64]*instanceInfo
	inMain    map[int64]int64 // layer → main component it is in (or is)
	inInst    map[int64]int64 // layer → instance it is in (or is)
	hits      map[int64]hit
}

type mainInfo struct {
	ID        int64
	Name      string
	Instances []int64
}

type instanceInfo struct {
	ID   int64  `json:"id"`
	Name string `json:"name,omitempty"`
	main int64
}

type hit struct {
	ID   int64  `json:"id"`
	Name string `json:"name,omitempty"`
	Type string `json:"type,omitempty"`
	Text string `json:"characters,omitempty"`
}

type foundIDs struct {
	IDs   []int64 `json:"ids"`
	Total int     `json:"total"`
}

const unknownMessage = "Crewship could not check whether this belongs to a main component, whose change would reach every instance. Nothing was changed."

// unknown is the fail-closed refusal: the engine's answer does not say
// whether a write would change a main component.
func unknown(format string, args ...any) error {
	// The parameters may be right, so the agent is not asked to correct them.
	r := craftagent.Refuse(craftagent.ReasonEngine, map[string]string{"error": "could not tell from the engine whether this changes a main component (" + fmt.Sprintf(format, args...) + "); nothing was changed"})
	r.Message = unknownMessage
	r.Hint = "Tell the person what you wanted to change. Do not set mainComponent to get past this check; it is only for a change of every instance the person asked for."
	return r
}

// relationsOf asks the engine (three runs on doc's bytes) about the main
// components with instances and their instances; with withInstanceLayers the
// layers inside each instance too, and the name, type and text of hits.
func (a *Adapter) relationsOf(ctx context.Context, doc craftagent.Document, raw []byte, withInstanceLayers bool, hits []int64) (*relations, error) {
	r := &relations{mains: map[int64]*mainInfo{}, instances: map[int64]*instanceInfo{}, inMain: map[int64]int64{}, inInst: map[int64]int64{}, hits: map[int64]hit{}}
	first, err := a.script(ctx, doc, raw, []step{{Command: "page.list", Params: json.RawMessage(`{}`)}, {Command: "component.list", Params: json.RawMessage(`{}`)}}, false)
	if err != nil {
		return nil, err
	}
	var pages []struct {
		ID int64 `json:"id"`
	}
	var comps []struct {
		ID        int64  `json:"id"`
		Name      string `json:"name"`
		Instances int    `json:"instances"`
		Library   any    `json:"library"`
	}
	if json.Unmarshal(first[1].Result, &pages) != nil || json.Unmarshal(first[2].Result, &comps) != nil {
		return nil, unknown("page.list or component.list answered in an unknown shape")
	}
	var steps []step
	var order []int64 // main ids, in step order after the pages
	for _, p := range pages {
		steps = append(steps, step{Command: "node.find", Params: mustParams(map[string]any{"root": p.ID, "type": "instance", "limit": maxFindIDs})})
	}
	for _, c := range comps {
		if c.Library != nil || c.Instances == 0 {
			continue // a library's component is not in this file; one without instances changes nothing else
		}
		if len(order) == maxMains {
			return nil, unknown("more than %d main components with instances", maxMains)
		}
		r.mains[c.ID] = &mainInfo{ID: c.ID, Name: c.Name}
		order = append(order, c.ID)
		steps = append(steps, step{Command: "node.find", Params: mustParams(map[string]any{"root": c.ID, "limit": maxFindIDs})})
	}
	if len(order) == 0 && !withInstanceLayers && len(hits) == 0 {
		return r, nil
	}
	second, err := a.script(ctx, doc, raw, steps, false)
	if err != nil {
		return nil, err
	}
	var instIDs []int64
	for i := range pages {
		f, err := found(second[1+i])
		if err != nil {
			return nil, err
		}
		instIDs = append(instIDs, f...)
	}
	for i, m := range order {
		f, err := found(second[1+len(pages)+i])
		if err != nil {
			return nil, err
		}
		r.inMain[m] = m
		for _, id := range f {
			if _, nested := r.inMain[id]; !nested || id == m {
				r.inMain[id] = m
			}
		}
	}
	if len(instIDs) > maxInstances {
		return nil, unknown("more than %d instances", maxInstances)
	}
	steps = steps[:0]
	for _, id := range instIDs {
		steps = append(steps, step{Command: "node.get", Params: mustParams(map[string]any{"id": id, "fields": []string{"id", "name", "mainComponent"}})})
		if withInstanceLayers {
			steps = append(steps, step{Command: "node.find", Params: mustParams(map[string]any{"root": id, "limit": maxFindIDs})})
		}
	}
	for _, id := range hits {
		steps = append(steps, step{Command: "node.get", Params: mustParams(map[string]any{"id": id, "fields": []string{"id", "name", "type", "characters"}})})
	}
	if len(steps) == 0 {
		return r, nil
	}
	third, err := a.script(ctx, doc, raw, steps, false)
	if err != nil {
		return nil, err
	}
	n := 1
	for _, id := range instIDs {
		var g struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
			Main *int64 `json:"mainComponent"`
		}
		if json.Unmarshal(third[n].Result, &g) != nil || g.ID != id {
			return nil, unknown("node.get of instance %d", id)
		}
		n++
		inst := &instanceInfo{ID: id, Name: g.Name}
		if g.Main != nil {
			inst.main = *g.Main
			if m := r.mains[*g.Main]; m != nil {
				m.Instances = append(m.Instances, id)
			}
		}
		r.instances[id] = inst
		if withInstanceLayers {
			f, err := found(third[n])
			if err != nil {
				return nil, err
			}
			n++
			for _, l := range append(f, id) {
				if _, nested := r.inInst[l]; !nested || l == id {
					r.inInst[l] = id
				}
			}
		}
	}
	for _, id := range hits {
		var h hit
		if json.Unmarshal(third[n].Result, &h) != nil {
			return nil, unknown("node.get of layer %d", id)
		}
		h.Text = clip(h.Text, 200)
		r.hits[id] = h
		n++
	}
	return r, nil
}

func found(l line) ([]int64, error) {
	var f foundIDs
	if json.Unmarshal(l.Result, &f) != nil || f.Total != len(f.IDs) {
		return nil, unknown("node.find returned %d of %d layers", len(f.IDs), f.Total)
	}
	return f.IDs, nil
}

func mustParams(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// guardMain refuses a write that would change a main component that has
// instances (the component itself or a layer inside it), unless the agent
// said so (mainComponent: true): "the button" on the canvas is an instance,
// and changing its main component changes every instance of it. It fails
// closed: a target it cannot read, or an engine answer it cannot use, is a
// refusal.
func (a *Adapter) guardMain(ctx context.Context, doc craftagent.Document, tool string, raw json.RawMessage, base []byte) error {
	var p map[string]any
	if err := json.Unmarshal(raw, &p); err != nil {
		return invalid("params must be a JSON object")
	}
	if all, _ := p[mainComponentKey].(bool); all {
		return nil
	}
	targets, err := writeTargets(tool, p)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		return nil
	}
	r, err := a.relationsOf(ctx, doc, base, false, nil)
	if err != nil {
		rf := craftagent.AsRefusal(err)
		if rf.Message == unknownMessage || rf.Reason == craftagent.ReasonBusy || rf.Reason == craftagent.ReasonTooLarge {
			return rf
		}
		return unknown("the engine did not answer")
	}
	for _, t := range targets {
		mid, ok := r.inMain[t]
		if !ok {
			continue
		}
		m := r.mains[mid]
		var list []*instanceInfo
		for _, id := range m.Instances {
			if len(list) == 20 {
				break
			}
			list = append(list, r.instances[id])
		}
		what := fmt.Sprintf("layer %d is inside", t)
		if t == m.ID {
			what = fmt.Sprintf("layer %d is", t)
		}
		return craftagent.Refuse(craftagent.ReasonInvalid, map[string]any{
			"error": fmt.Sprintf("%s the main component %q (id %d), used by %d instances: changing it changes every instance. "+
				"To change one button, change that instance instead: its id with node.set (fill, stroke, size), its text layer with text.set (node.find by text: the hit in_instance), or its text property with instance.setProperties. "+
				"Only when the person asks to change all of them, repeat the call with \"mainComponent\": true.", what, m.Name, m.ID, len(m.Instances)),
			"main_component": m.ID,
			"instances":      list,
		})
	}
	return nil
}

// targetKeys are the params that name an existing layer a write changes or
// adds into.
var targetKeys = []string{"id", "ids", "parent", "layer"}

// writeTargets are the existing layers a write changes or adds into, for
// every write tool and each step of a batch; ids may be numbers or numeric
// strings (the engine takes both). A $ref to a layer the batch creates is
// new, not a target. Anything else in a target key is refused.
func writeTargets(tool string, p map[string]any) ([]int64, error) {
	if tool == "command.batch" {
		var out []int64
		steps, _ := p["commands"].([]any)
		for i, s := range steps {
			m, _ := s.(map[string]any)
			cmd, _ := m["command"].(string)
			params, _ := m["params"].(map[string]any)
			t, err := writeTargets(cmd, params)
			if err != nil {
				return nil, invalid("step %d: %v", i, craftagent.AsRefusal(err).Detail)
			}
			out = append(out, t...)
		}
		return out, nil
	}
	var out []int64
	for _, k := range targetKeys {
		v, ok := p[k]
		if !ok || v == nil {
			continue
		}
		vals := []any{v}
		if list, isList := v.([]any); isList {
			vals = list
		}
		for _, x := range vals {
			id, isRef, ok := layerID(x)
			if !ok {
				return nil, invalid("%s: `%s` must be layer ids (numbers from node.find)", tool, k)
			}
			if !isRef {
				out = append(out, id)
			}
		}
	}
	return out, nil
}

// layerID reads a layer id: a whole number, a numeric string, or a batch
// $ref (isRef).
func layerID(v any) (id int64, isRef, ok bool) {
	switch t := v.(type) {
	case float64:
		if t != float64(int64(t)) || t < 0 {
			return 0, false, false
		}
		return int64(t), false, true
	case json.Number:
		n, err := t.Int64()
		return n, false, err == nil && n >= 0
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		return n, false, err == nil && n >= 0
	case map[string]any:
		_, ref := t["$ref"]
		return 0, true, ref && len(t) == 1
	}
	return 0, false, false
}

// withoutMainKey is raw without mainComponent, for the engine.
func withoutMainKey(raw json.RawMessage) json.RawMessage {
	var p map[string]json.RawMessage
	if json.Unmarshal(raw, &p) != nil {
		return raw
	}
	if _, ok := p[mainComponentKey]; !ok {
		return raw
	}
	delete(p, mainComponentKey)
	b, err := json.Marshal(p)
	if err != nil {
		return raw
	}
	return b
}

// annotateFind adds, to node.find's {ids, total}, what the engine says about
// each found layer (layers: name, type, text, the instance or main component
// it belongs to), so "the button Odeslat" is found in one call. Without an
// answer the result stays as the engine gave it.
func (a *Adapter) annotateFind(ctx context.Context, doc craftagent.Document, result json.RawMessage, current []byte) json.RawMessage {
	var res map[string]json.RawMessage
	if json.Unmarshal(result, &res) != nil {
		return result
	}
	var ids []int64
	if json.Unmarshal(res["ids"], &ids) != nil || len(ids) == 0 {
		return result
	}
	if len(ids) > maxAnnotated {
		ids = ids[:maxAnnotated]
	}
	r, err := a.relationsOf(ctx, doc, current, true, ids)
	if err != nil {
		return result
	}
	type ref struct {
		ID        int64  `json:"id"`
		Name      string `json:"name,omitempty"`
		Instances int    `json:"instances,omitempty"`
	}
	type layer struct {
		hit
		Instance *ref `json:"in_instance,omitempty"`
		Main     *ref `json:"in_main_component,omitempty"`
	}
	out := make([]layer, 0, len(ids))
	for _, id := range ids {
		l := layer{hit: r.hits[id]}
		if in, ok := r.inInst[id]; ok {
			l.Instance = &ref{ID: in, Name: r.instances[in].Name}
		} else if m, ok := r.inMain[id]; ok {
			l.Main = &ref{ID: m, Name: r.mains[m].Name, Instances: len(r.mains[m].Instances)}
		}
		out = append(out, l)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return result
	}
	res["layers"] = b
	res["note"] = json.RawMessage(`"A button on the canvas is usually an instance (in_instance): change that instance or its layers; a layer in_main_component changes every instance."`)
	if b, err = json.Marshal(res); err != nil {
		return result
	}
	return b
}
