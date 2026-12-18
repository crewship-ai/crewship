package cadcrafttest

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/cadcraft"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// DoorEvidence is what SelectedDoorRight records for QA: the scenario
// "Posuň vybrané dveře o 20 cm doprava." on the handover sample apartment.dxf.
type DoorEvidence struct {
	Prompt string `json:"prompt"`
	// How the door is described to the agent: Crewship does not pass the
	// person's selection in the CAD editor to the agent.
	Description string          `json:"description"`
	Units       json.RawMessage `json:"units"`
	Distance    string          `json:"distance"`
	Variants    []DoorVariant   `json:"variants"`
}

// DoorVariant is one way of moving the door, run on version 1.
type DoorVariant struct {
	Name   string            `json:"name"`
	Tool   string            `json:"tool"`
	Params json.RawMessage   `json:"params"`
	Status craftagent.Status `json:"status"`
	// Refusal: a stretch on an engine without the hatch fix saves nothing.
	Refusal  *craftagent.Refusal `json:"refusal,omitempty"`
	Version  int64               `json:"version"`
	Changes  []craftagent.Change `json:"changes"`
	Warnings []string            `json:"warnings,omitempty"`
	Before   json.RawMessage     `json:"before"`
	After    json.RawMessage     `json:"after"`
	// Independent of the engine: entities that differ between version 1 and
	// the saved version (host DXF reading, by handle).
	Changed []string `json:"changed_entities"`
	Added   []string `json:"added_entities"`
	Removed []string `json:"removed_entities"`
	// Saved is version 2 as stored.
	Saved []byte `json:"-"`
}

// The bathroom door of apartment.dxf: leaf line 117 and swing arc 118 on layer
// A-DOOR, hinge at (9000, 5000), in the 800 mm opening of the bathroom wall
// (x 9000–9800, wall y 5000–5100) below the label BATH (12F at 8500, 6400).
var doorHandles = []string{"117", "118"}

// SelectedDoorRight runs the scenario through the Service on engine e, once
// as MOVE of the door's two entities and once as STRETCH of the door with its
// wall opening (refused on an engine that leaves the wall hatches behind),
// each on version 1 of its own document, and checks the result:
// 200 drawing units (INSUNITS 4 = millimetres, so 20 cm) to the right (+x),
// nothing else changed except what the variant moves.
func SelectedDoorRight(t *testing.T, e craftengine.Engine, apartment []byte) DoorEvidence {
	t.Helper()
	ev := DoorEvidence{
		Prompt:      "Posuň vybrané dveře o 20 cm doprava.",
		Description: "dveře koupelny: vrstva A-DOOR, křídlo = úsečka 117, oblouk otevírání = 118, závěs v bodě (9000, 5000), otvor ve stěně koupelny x 9000–9800 pod popiskem BATH",
		Distance:    "20 cm = 200 jednotek výkresu ($INSUNITS 4 = mm), doprava = +x",
	}
	variants := []struct {
		name, tool, params string
		want               []string
	}{
		{"move: jen dveře (křídlo a oblouk)", "move", `{"handles":["117","118"],"delta":[200,0]}`, []string{"117", "118"}},
		{"stretch: dveře i s otvorem ve stěně", "stretch", `{"window":[[8950,4100],[9850,5150]],"delta":[200,0]}`, []string{"104", "105", "117", "118"}},
	}
	for _, v := range variants {
		h := newHarness(e, apartment)
		if ev.Units == nil {
			u := h.call(false, "units", `{}`, 0, "")
			if !strings.Contains(string(u.Result), `"insunits":4`) {
				t.Fatalf("units: %s", u.Result)
			}
			ev.Units = u.Result
		}
		before := h.call(false, "properties", `{"handles":["117","118"]}`, 0, "")
		out := h.call(true, v.tool, v.params, 1, "door-right")
		if v.tool == "stretch" && out.Refusal != nil && out.Refusal.Reason == craftagent.ReasonLostFidelity {
			// The engine leaves the wall hatches: refused, version 1 stays the only one.
			parts, _ := out.Refusal.Detail.(map[string]any)["parts"].([]string)
			if len(parts) != 1 || parts[0] != "hatch not moved: 113, 114" || len(h.store.Versions) != 1 {
				t.Fatalf("%s: %+v", v.name, out.Refusal.Detail)
			}
			ev.Variants = append(ev.Variants, DoorVariant{Name: v.name, Tool: v.tool, Params: json.RawMessage(v.params), Status: out.Status, Refusal: out.Refusal, Before: before.Result, After: h.call(false, "properties", `{"handles":["117","118"]}`, 0, "").Result})
			continue
		}
		if out.Status != craftagent.StatusSaved || out.Version != 2 {
			t.Fatalf("%s: %+v", v.name, out.Refusal)
		}
		after := h.call(false, "properties", `{"handles":["117","118"]}`, 0, "")
		changed, added, removed, err := cadcraft.DiffEntities(apartment, h.store.Versions[1])
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, c := range changed {
			got[c] = true
		}
		hatches := got["113"] && got["114"]
		for _, w := range v.want {
			if !got[w] {
				t.Fatalf("%s: %s not changed (%v)", v.name, w, changed)
			}
		}
		// The first CADCraft save of a file from another program writes some entities in its own form
		// (Changes lists only what the command did, against a save of the unchanged drawing).
		var named []string
		for _, c := range out.Changes {
			named = append(named, c.Target)
		}
		want := append([]string(nil), v.want...)
		if v.tool == "stretch" && hatches {
			want = append(want, "113", "114")
		}
		if strings.Join(sorted(named), ",") != strings.Join(sorted(want), ",") || len(added) != 0 || len(removed) != 0 {
			t.Fatalf("%s: changes %v, added %v, removed %v", v.name, named, added, removed)
		}
		for _, p := range [][2]string{{`"a":{"x":9200.0,"y":5000.0`, "leaf start"}, {`"b":{"x":9200.0,"y":4200.0`, "leaf end"}, {`"center":{"x":9200.0,"y":5000.0`, "arc centre"}} {
			if !strings.Contains(string(after.Result), p[0]) {
				t.Fatalf("%s: %s not at x=9200: %s", v.name, p[1], after.Result)
			}
		}
		ev.Variants = append(ev.Variants, DoorVariant{Name: v.name, Tool: v.tool, Params: json.RawMessage(v.params), Status: out.Status, Version: out.Version,
			Changes: out.Changes, Warnings: out.Warnings, Before: before.Result, After: after.Result, Changed: changed, Added: added, Removed: removed, Saved: h.store.Versions[1]})
	}
	return ev
}

func sorted(s []string) []string {
	out := append([]string(nil), s...)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
