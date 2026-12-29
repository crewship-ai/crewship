package cadcrafttest

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// VerifyBeforeMove is QA D13 on apartment.dxf: an agent that searches the
// catalog in its own words (craft_tools) finds the reads that check a door
// before it moves it, and those reads name door 117/118 by handle, layer,
// type and by the room label next to it.
func VerifyBeforeMove(t *testing.T, e craftengine.Engine, apartment []byte) {
	t.Helper()
	h := newHarness(e, apartment)
	cat, err := h.svc.Catalog(context.Background(), h.ad, h.binding(true))
	if err != nil {
		t.Fatal(err)
	}
	// What an agent asked to move a door types into craft_tools.
	// The search the agent sees is Service.Tools (craft_tools) on the bound
	// write context: move must be offered there, not only in the catalog.
	if _, ok := cat.Find("move"); !ok {
		t.Fatalf("move not offered: %+v", cat.Withheld)
	}
	for q, want := range map[string][]string{
		"move door":      {"move", "properties", "stretch"},
		"door":           {"entities", "objects_near_text", "move", "stretch"},
		"find door":      {"entities", "objects_near_text"},
		"entity":         {"entities"},
		"handle":         {"properties", "entities"},
		"near text":      {"objects_near_text"},
		"room":           {"objects_near_text", "texts"},
		"verify handle":  {"properties"},
		"units":          {"units"},
		"stretch door":   {"stretch"},
		"draw room":      {"draw_objects"},
		"dimension":      {"dimlinear", "dimaligned"},
		"layer":          {"entities", "layer"},
		"query entities": {"entities"},
		// D15: an agent asked to move a door must find move, in English,
		// in Czech and with the distance in the query.
		"dveře":             {"move"},
		"posuň dveře":       {"move", "stretch"},
		"posunout dveře":    {"move"},
		"shift door 200 mm": {"move", "stretch"},
		"move door 20 cm":   {"move"},
		"door move 20 cm":   {"move"},
		"door layer":        {"move", "entities"},
		"objects layer":     {"move", "entities"},
	} {
		res, err := h.svc.Tools(context.Background(), h.ad, h.binding(true), craftagent.Query{Text: q})
		if err != nil {
			t.Fatal(err)
		}
		if res.Note == craftagent.NoHitsNote {
			t.Errorf("craft_tools %q: no hit, fell back to the full list", q)
		}
		hits := res.Tools
		got := map[string]bool{}
		for _, x := range hits {
			got[x.Name] = true
		}
		for _, w := range want {
			if !got[w] {
				t.Errorf("craft_tools %q: %s missing from %v", q, w, hits)
			}
		}
	}
	if t.Failed() {
		return
	}

	read := func(tool, params string) string {
		t.Helper()
		out := h.call(false, tool, params, 0, "")
		if out.Status != craftagent.StatusRead || !json.Valid(out.Result) {
			t.Fatalf("%s %s: %+v %s", tool, params, out.Refusal, out.Result)
		}
		return string(out.Result)
	}
	// By handle: both door entities, their layer and type.
	if r := read("properties", `{"handles":["117","118"]}`); !strings.Contains(r, "A-DOOR") || !strings.Contains(r, "117") || !strings.Contains(r, "118") {
		t.Fatalf("properties by handle: %.600s", r)
	}
	// By layer and type: the door arcs are the swings.
	var arcs struct {
		Entities []struct {
			Handle, Layer, Type string
		} `json:"entities"`
	}
	if json.Unmarshal([]byte(read("entities", `{"layer":"A-DOOR","type":"ARC"}`)), &arcs) != nil {
		t.Fatal("entities answer")
	}
	handles := []string{}
	for _, a := range arcs.Entities {
		if a.Layer != "A-DOOR" || !strings.EqualFold(a.Type, "arc") {
			t.Fatalf("entities layer/type filter: %+v", a)
		}
		handles = append(handles, a.Handle)
	}
	if !strings.Contains(strings.Join(handles, ","), "118") {
		t.Fatalf("door arcs %v miss 118", handles)
	}
	// Near the bathroom label: the bathroom door, nothing far away.
	var near struct {
		Texts []struct {
			Handle  string `json:"handle"`
			Objects struct {
				Entities []struct {
					Handle string `json:"handle"`
				} `json:"entities"`
			} `json:"objects"`
		} `json:"texts"`
	}
	r := read("objects_near_text", `{"contains":"bath","radius":2500,"layer":"A-DOOR"}`)
	if json.Unmarshal([]byte(r), &near) != nil || len(near.Texts) != 1 || near.Texts[0].Handle != "12F" {
		t.Fatalf("objects_near_text: %.600s", r)
	}
	got := []string{}
	for _, x := range near.Texts[0].Objects.Entities {
		got = append(got, x.Handle)
	}
	if strings.Join(sorted(got), ",") != "117,118" {
		t.Fatalf("doors near BATH: %v", got)
	}
	// A read never asks for a file or a script.
	// A bad call names the parameter (D17).
	for params, param := range map[string]string{`{"radius":100}`: "contains", `{"contains":"bath","radius":1e9}`: "radius", `{"contains":"bath","limit":0}`: "limit"} {
		out := h.call(false, "objects_near_text", params, 0, "")
		if out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonInvalid {
			t.Fatalf("near text %s: %+v", params, out)
		}
		d, _ := json.Marshal(out.Refusal)
		if !strings.Contains(string(d), `"param":"`+param+`"`) || !strings.Contains(string(d), `"error":"`) {
			t.Fatalf("near text %s: refusal %s does not name %s", params, d, param)
		}
	}
	if r := read("objects_near_text", `{"contains":"no such room"}`); !strings.Contains(r, `"texts":[]`) {
		t.Fatalf("no text: %s", r)
	}
}
