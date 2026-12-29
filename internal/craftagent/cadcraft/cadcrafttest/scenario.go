// Package cadcrafttest runs the CadCraft agent tools' reference scenarios on
// a real CADCraft engine through the shared craftagent.Service. The
// package's own tests run it on CRAFT_CADCRAFT_ENGINE; the release package
// gate runs it on the engine of the .craftpkg CI builds from this recipe
// (internal/server, -tags craftpackages).
package cadcrafttest

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/cadcraft"
	"github.com/crewship-ai/crewship/internal/craftagent/craftagenttest"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

type harness struct {
	svc   *craftagent.Service
	store *craftagenttest.Store
	lease *craftagenttest.Leases
	note  *craftagenttest.Notifier
	ad    *cadcraft.Adapter
}

func newHarness(e craftengine.Engine, first []byte) *harness {
	svc, st, le, no, _ := craftagenttest.Service(craftapps.CAD, first)
	return &harness{svc: svc, store: st, lease: le, note: no, ad: cadcraft.New(e)}
}

func (h *harness) binding(write bool) craftagent.Binding {
	head, _, _ := h.store.Head(context.Background(), craftagent.Binding{})
	return craftagent.Binding{WorkspaceID: "ws", UserID: "u", AgentID: "a", CrewID: "c", RunID: "r", ChatID: "ch", MessageID: "m",
		Source: craftagent.SourceAttached, Write: write, ConsentVersion: 1,
		Document: craftagent.Document{WorkspaceID: "ws", PageID: "p", App: craftapps.CAD, Format: "dxf", Name: "apartment.dxf", Head: head}}
}

func (h *harness) call(write bool, tool, params string, base int64, id string) craftagent.Outcome {
	return h.svc.Call(context.Background(), h.ad, h.binding(write), craftagent.Call{Tool: tool, Params: json.RawMessage(params), BaseVersion: base, RequestID: id})
}

// ReferenceScenario is the QA reference "Posuň dveře koupelny o 20 cm" on
// apartment (testdata/apartment-foreign.dxf: the handover sample with
// another application's data on door line 117 and an unknown entity 11F1).
// The agent finds the bathroom by its label, the drawing's units, the door
// at the bathroom wall's opening, and stretches the opening and the door
// 200 mm along the wall, all with CADCraft's own commands.
func ReferenceScenario(t *testing.T, e craftengine.Engine, apartment []byte) {
	t.Run("IndividualCommands", func(t *testing.T) { individualCommands(t, e, apartment) })
	t.Helper()
	h := newHarness(e, apartment)
	ctx := context.Background()

	cat, err := h.svc.Catalog(ctx, h.ad, h.binding(true))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"texts", "entities", "units", "loops", "stretch", "move", "textedit"} {
		if _, ok := cat.Find(name); !ok {
			t.Fatalf("%s not offered: withheld %+v", name, cat.Withheld)
		}
	}
	// Every declared command is one the engine lists itself.
	for _, w := range cat.Withheld {
		if w.Withheld == craftagent.WithheldNotInEngine {
			t.Fatalf("policy names %s, which the engine does not list", w.Name)
		}
	}
	if w, ok := cat.FindWithheld("hatchedit"); !ok || w.Withheld != craftagent.WithheldBlocked {
		t.Fatalf("hatchedit: %+v", w)
	}
	if cat.Handoff != craftagent.HandoffLease {
		t.Fatalf("handoff %s", cat.Handoff)
	}

	out := h.call(false, "texts", `{"contains":"bath"}`, 0, "")
	if out.Status != craftagent.StatusRead || !strings.Contains(string(out.Result), `"handle":"12F"`) || !strings.Contains(string(out.Result), `[8500.0,6400.0]`) {
		t.Fatalf("texts: %+v %s", out.Refusal, out.Result)
	}
	if out = h.call(false, "units", `{}`, 0, ""); !strings.Contains(string(out.Result), `"insunits":4`) {
		t.Fatalf("units: %s", out.Result)
	}
	if out = h.call(false, "loops", `{}`, 0, ""); !strings.Contains(string(out.Result), `"members":["117","118"]`) {
		t.Fatalf("loops: %s", out.Result)
	}
	out = h.call(false, "drawing.inspect", `{}`, 0, "")
	if strings.Contains(string(out.Result), "/work") || strings.Contains(string(out.Result), `"entities":[`) {
		t.Fatalf("inspect leaks the working path or lists entities: %.300s", out.Result)
	}

	// The person holds the edit lease: the agent waits for the hand-over.
	h.lease.HumanHolds = true
	stretch := `{"window":[[8950,4100],[9850,5150]],"delta":[200,0]}`
	if out = h.call(true, "stretch", stretch, 1, "door-1"); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonHolderHuman {
		t.Fatalf("want holder_human, got %+v", out)
	}
	h.lease.HumanHolds = false

	// The wall hatches either side of the opening (113, 114) follow with an
	// engine that stretches hatch boundaries (the patch). The 0.21.0 engine
	// the packages ship leaves them: that save is refused, nothing is written,
	// and the agent moves the door's own entities instead.
	replayTool, replayParams, replayID := "stretch", stretch, "door-2"
	out = h.call(true, "stretch", stretch, 1, "door-2")
	got := map[string]bool{}
	for _, c := range out.Changes {
		got[c.Target] = true
	}
	switch {
	case out.Status == craftagent.StatusSaved:
		for _, want := range []string{"104", "105", "113", "114", "117", "118"} {
			if !got[want] {
				t.Fatalf("change list %+v lacks %s", out.Changes, want)
			}
		}
		if len(out.Changes) != 6 {
			t.Fatalf("change list names more than the stretched entities: %+v", out.Changes)
		}
	case out.Refusal != nil && out.Refusal.Reason == craftagent.ReasonLostFidelity:
		parts, _ := out.Refusal.Detail.(map[string]any)["parts"].([]string)
		if len(parts) != 1 || parts[0] != "hatch not moved: 113, 114" || len(h.store.Versions) != 1 {
			t.Fatalf("hatch refusal: %+v, %d versions", out.Refusal.Detail, len(h.store.Versions))
		}
		replayTool, replayParams, replayID = "move", `{"handles":["117","118"],"delta":[200,0]}`, "door-3"
		out = h.call(true, replayTool, replayParams, 1, replayID)
		got = map[string]bool{}
		for _, c := range out.Changes {
			got[c.Target] = true
		}
		if out.Status != craftagent.StatusSaved || len(out.Changes) != 2 || !got["117"] || !got["118"] {
			t.Fatalf("move of the door: %+v %+v", out.Refusal, out.Changes)
		}
	default:
		t.Fatalf("stretch: %+v", out)
	}
	if out.Version != 2 {
		t.Fatalf("version %d", out.Version)
	}
	if out.Editor == nil || out.Editor.Mode != craftagent.HandoffLease || len(h.note.Events) != 1 {
		t.Fatalf("editor hand-off: %+v", out.Editor)
	}

	// The saved version holds the door 200 mm further and everything else.
	saved := h.store.Versions[1]
	door := entityText(saved, "117")
	if !strings.Contains(door, "\n 10\n9200") || !strings.Contains(door, "ACME_FM") || entityText(saved, "11F1") == "" {
		t.Fatalf("saved door line 117: %q", door)
	}

	// A stale base is refused; the same request id is answered from the ledger.
	if out := h.call(true, "move", `{"handles":["12A"],"delta":[-200,0]}`, 1, "m-1"); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonVersionMoved {
		t.Fatalf("want version_moved, got %+v", out)
	}
	if again := h.call(true, replayTool, replayParams, 1, replayID); !again.Replayed || again.Version != 2 {
		t.Fatalf("replay: %+v", again)
	}
	// A command that matches nothing writes no version.
	if out := h.call(true, "move", `{"handles":["FFFFF"],"delta":[1,0]}`, 2, "m-2"); out.Status != craftagent.StatusUnchanged {
		t.Fatalf("want unchanged, got %+v %+v", out.Status, out.Refusal)
	}
	// Scripts, LISP and files are not tools.
	for _, tool := range []string{"script", "lisp", "open", "saveas"} {
		if out := h.call(true, tool, `{}`, 2, "x-"+tool); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonUnknownTool {
			t.Fatalf("%s: %+v", tool, out)
		}
	}
	// A read-only binding is offered no write.
	if out := h.call(false, "move", `{"handles":["12A"],"delta":[1,0]}`, 2, "ro"); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonConsent {
		t.Fatalf("read-only write: %+v", out)
	}
	// Bad parameters come back as the engine's own words.
	if out := h.call(true, "circle", `{"center":[0,0]}`, 2, "c-1"); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonInvalid {
		t.Fatalf("bad circle: %+v", out)
	}
}

// TextAndLayerEdits runs text, layer and dimension edits through the
// pipeline; each saves a version and the host's check keeps the rest.
func TextAndLayerEdits(t *testing.T, e craftengine.Engine, apartment []byte) {
	t.Helper()
	h := newHarness(e, apartment)
	steps := []struct{ tool, params string }{
		{"textedit", `{"handle":"12F","text":"KOUPELNA\\P{\\H0.6x;7.7 m²}"}`},
		{"layer.new", `{"name":"A-DOOR-NEW","color":"red"}`},
		{"laymch", `{"handles":["117","118"],"layer":"A-DOOR-NEW"}`},
		{"dimlinear", `{"p1":[9000,5100],"p2":[9800,5100],"at":[9400,5600]}`},
	}
	for i, s := range steps {
		if out := h.call(true, s.tool, s.params, int64(i+1), s.tool); out.Status != craftagent.StatusSaved {
			t.Fatalf("%s: %+v", s.tool, out.Refusal)
		}
	}
	last := h.store.Versions[len(h.store.Versions)-1]
	if !strings.Contains(entityText(last, "12F"), "KOUPELNA") || !strings.Contains(entityText(last, "117"), "\n  8\nA-DOOR-NEW") {
		t.Fatal("edits missing")
	}
}

// entityText is the entity with handle h as written, from its handle to the
// next record; "" when the file has none.
func entityText(dxf []byte, h string) string {
	text := strings.ReplaceAll(string(dxf), "\r\n", "\n")
	i := strings.Index(text, "\n  5\n"+h+"\n")
	if i < 0 {
		return ""
	}
	rest := text[i+1:]
	if j := strings.Index(rest, "\n  0\n"); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

// DimensionedLine edits a line with a dimension linked to it, and the
// dimension itself: each edit is saved and keeps or erases what it names.
func DimensionedLine(t *testing.T, e craftengine.Engine, blank []byte) {
	h := newHarness(e, blank)
	n := int64(1)
	write := func(tool, params string) string {
		t.Helper()
		out := h.call(true, tool, params, n, fmt.Sprintf("d-%d", n))
		if out.Status != craftagent.StatusSaved {
			t.Fatalf("%s %s: %+v", tool, params, out.Refusal)
		}
		n++
		for _, c := range out.Changes {
			if c.Kind == "entity_added" {
				return c.Target
			}
		}
		return ""
	}
	line := write("line", `{"points":[[0,0],[1000,0]]}`)
	dim := write("dimlinear", `{"object":"`+line+`","at":[500,-300]}`)
	write("move", `{"handles":["`+line+`"],"delta":[50,50]}`)
	write("rotate", `{"handles":["`+line+`"],"base":[0,0],"angle":10}`)
	write("stretch", `{"window":[[900,0],[1200,400]],"delta":[100,0]}`)
	// The engine also reads these, though its descriptions leave them out.
	write("move", `{"handle":"`+line+`","from":[0,0],"to":[10,10]}`)
	number, err := strconv.ParseUint(line, 16, 64)
	if err != nil {
		t.Fatal(err)
	}
	write("move", fmt.Sprintf(`{"handles":[%d],"delta":[-10,-10]}`, number))
	write("pline", `{"points":[[0,2000],[1000,2000]]}`)
	// A dimension linked to nothing follows a stretch through its own points,
	// and one the area only crosses is drawn anew too.
	write("dimaligned", `{"p1":[5000,5000],"p2":[6000,5000],"at":[5500,5300]}`)
	write("stretch", `{"window":[[5900,4900],[6100,5400]],"from":[0,0],"to":[100,0]}`)
	write("line", `{"points":[[5400,5100],[5450,5100]]}`)
	write("stretch", `{"window":[[5430,5050],[5470,5400]],"delta":[10,0]}`)
	// A fence moves what it crosses whole.
	write("stretch", `{"fence":[[5200,5200],[5200,5400]],"delta":[0,10]}`)
	write("textedit", `{"handle":"`+dim+`","text":"about 1 m"}`)
	write("move", `{"handles":["`+dim+`"],"delta":[0,-50]}`)
	write("erase", `{"handles":["`+line+`"]}`)
	write("erase", `{"handles":["`+dim+`"]}`)
}

// RoomInOneCall draws a room of 4 × 3 m with its label and dimensions, each on
// its own layer, in one version; the layer that was current stays current.
func RoomInOneCall(t *testing.T, e craftengine.Engine, blank []byte) {
	h := newHarness(e, blank)
	out := h.call(true, "draw_objects", `{"layers":[{"name":"WALLS","color":1}],"objects":[
		{"draw":"pline","vertices":[[0,0],[4000,0],[4000,3000],[0,3000]],"closed":true,"layer":"WALLS"},
		{"draw":"text","at":[1500,1500],"text":"Kitchen","height":150},
		{"draw":"dimlinear","p1":[0,0],"p2":[4000,0],"at":[2000,-400],"layer":"DIMS"},
		{"draw":"dimlinear","p1":[4000,0],"p2":[4000,3000],"at":[4400,1500],"layer":"DIMS"}]}`, 1, "room")
	if out.Status != craftagent.StatusSaved || out.Version != 2 {
		t.Fatalf("%s %+v", out.Status, out.Refusal)
	}
	for layer, n := range map[string]int{"WALLS": 1, "0": 1, "DIMS": 2} {
		var got struct {
			Count int `json:"count"`
		}
		read := h.call(false, "entities", `{"layer":"`+layer+`"}`, 0, "")
		if json.Unmarshal(read.Result, &got) != nil || got.Count != n {
			t.Errorf("layer %s: %s", layer, read.Result)
		}
	}
	var drawing struct {
		CurrentLayer string `json:"currentLayer"`
	}
	if read := h.call(false, "drawing.inspect", "{}", 0, ""); json.Unmarshal(read.Result, &drawing) != nil || drawing.CurrentLayer != "0" {
		t.Errorf("current layer %q", drawing.CurrentLayer)
	}
	// Every other object, with lines that become several entities.
	out = h.call(true, "draw_objects", `{"objects":[
		{"draw":"line","points":[[0,0],[10,0],[10,0],[10,10]],"closed":true},{"draw":"circle","center":[0,0],"radius":5},
		{"draw":"line","points":[[0,0],[10,0],[0,0]],"closed":true},{"draw":"arc","p1":[0,0],"p2":[5,5],"p3":[10,0]},
		{"draw":"pline","vertices":[{"x":0,"y":0,"bulge":1},[10,0]],"width":2},{"draw":"mtext","at":[0,0],"text":"Two\\nlines","width":100},
		{"draw":"dimaligned","p1":[0,0],"p2":[100,100],"at":[0,50]}]}`, 2, "others")
	if out.Status != craftagent.StatusSaved || out.Version != 3 {
		t.Fatalf("%s %+v", out.Status, out.Refusal)
	}
	out = h.call(true, "draw_objects", `{"objects":[{"draw":"circle","center":[0,0],"radius":5},{"draw":"circle","center":[0,0]}]}`, 3, "bad")
	if out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonInvalid || len(h.store.Versions) != 3 {
		t.Errorf("one object that can't be drawn: %s %+v, %d versions", out.Status, out.Refusal, len(h.store.Versions))
	}
}

// Exercise independent changes on the sample. References use the sample's
// door line 117, label 12F and dimension 132. Only insert, layer.set and
// rename need the result of a previous command.
func individualCommands(t *testing.T, e craftengine.Engine, apartment []byte) {
	cases := map[string]string{
		"drawing.inspect": "{}", "entities": `{"limit":3}`, "texts": "{}", "properties": `{"handles":["117"]}`, "layer": "{}", "units": "{}",
		"dist": `{"p1":[0,0],"p2":[3,4]}`, "area": `{"points":[[0,0],[10,0],[10,10]]}`, "loops": "{}", "shapes": "{}", "objects_near_text": `{"contains":"bath"}`,
		"move": `{"handles":["117"],"delta":[200,0]}`, "copy": `{"handles":["117"],"delta":[200,0]}`,
		"rotate": `{"handles":["117"],"base":[0,0],"angle":90}`, "scale": `{"handles":["117"],"base":[0,0],"factor":2}`,
		"mirror":  `{"handles":["117"],"p1":[0,0],"p2":[0,100]}`,
		"stretch": `{"window":[[8950,4100],[9850,5150]],"delta":[200,0]}`,
		"offset":  `{"handle":"117","distance":25,"side":[0,0]}`, "erase": `{"handles":["117"]}`,
		"line": `{"points":[[0,0],[100,100]]}`, "circle": `{"center":[50,50],"radius":10}`,
		"arc": `{"center":[0,0],"radius":20,"start":5,"end":90}`, "pline": `{"vertices":[[0,0],[200,0],[200,200]]}`,
		"text": `{"at":[0,0],"text":"Note","height":40}`, "mtext": `{"at":[20,0],"text":"Note","height":40}`,
		"textedit": `{"handle":"12F","text":"Bath QA"}`, "properties.set": `{"handles":["117"],"color":3}`,
		"layer.new": `{"name":"QA_LAYER"}`, "layer.set": `{"name":"QA_LAYER","color":5}`,
		"laymch": `{"handles":["117"],"layer":"QA_LAYER"}`, "rename": `{"table":"layer","from":"QA_LAYER","to":"QA_NEW"}`,
		"dimlinear": `{"p1":[0,0],"p2":[200,0],"at":[0,100]}`, "dimaligned": `{"p1":[0,0],"p2":[200,200],"at":[0,100]}`,
		"dimedit": `{"handles":["132"],"mode":"new","text":"Length"}`, "dimtedit": `{"handles":["132"],"at":[300,400]}`,
		"block": `{"handles":["117"],"name":"QA_BLOCK","base":[0,0]}`, "insert": `{"name":"QA_BLOCK","at":[200,200]}`,
		"set_units":    `{"insunits":6}`,
		"draw_objects": `{"objects":[{"draw":"line","points":[[0,0],[100,100]],"layer":"A-WALL"},{"draw":"text","at":[0,0],"text":"Note","height":40}]}`,
	}
	count := 0
	for _, pt := range craftagent.MustPolicy(craftapps.CAD).Tools {
		if pt.Blocked != "" {
			continue
		}
		h := newHarness(e, apartment)
		n := int64(1)
		name := pt.Name
		prep := map[string]string{"insert": "block", "layer.set": "layer.new", "rename": "layer.new", "laymch": "layer.new"}[name]
		if prep != "" {
			out := h.call(true, prep, cases[prep], 1, "prep")
			if out.Status != craftagent.StatusSaved {
				t.Errorf("%s setup %s: %+v", name, prep, out.Refusal)
				continue
			}
			n++
		}
		params, ok := cases[name]
		if !ok {
			t.Errorf("missing scenario for %s", name)
			continue
		}
		if pt.Access == craftagent.AccessWrite {
			out := h.call(true, name, params, n, "write")
			if out.Status != craftagent.StatusSaved || out.Version != n+1 {
				t.Errorf("%s: %s %#v", name, out.Status, out.Refusal)
				continue
			}
			if read := h.call(false, "drawing.inspect", "{}", 0, ""); read.Status != craftagent.StatusRead {
				t.Errorf("reopen after %s: %+v", name, read.Refusal)
				continue
			}
		} else if out := h.call(false, name, params, 0, ""); out.Status != craftagent.StatusRead || len(out.Result) == 0 {
			t.Errorf("%s: %+v", name, out.Refusal)
			continue
		}
		count++
	}
	t.Logf("%d tools succeeded", count)
}
