package cadcraft

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
)

// The engine draws a polyline sent with "layer" on the current layer and says
// nothing: the call is refused before it runs. What the engine does read is
// never refused, also where its description leaves it out.
func TestAParameterTheToolDoesNotHaveIsRefused(t *testing.T) {
	for _, c := range []struct{ tool, params, param, hint string }{
		{"pline", `{"vertices":[[0,0],[1,0]],"closed":true}`, "", ""},
		{"pline", `{"points":[[0,0],[1,0]],"width":2}`, "", ""},
		{"move", `{"handle":"1A","delta":[1,0]}`, "", ""},
		{"move", `{"handles":["1A"],"from":[0,0],"to":[1,0]}`, "", ""},
		{"copy", `{"handle":"1A","from":[0,0],"to":[1,0],"count":3}`, "", ""},
		{"rotate", `{"handle":"1A","base":[0,0],"angle":90}`, "", ""},
		{"scale", `{"handle":"1A","base":[0,0],"factor":2}`, "", ""},
		{"mirror", `{"handle":"1A","p1":[0,0],"p2":[1,0]}`, "", ""},
		{"erase", `{"handle":"1A"}`, "", ""},
		{"laymch", `{"handle":"1A","layer":"0"}`, "", ""},
		{"offset", `{"handles":["1A"],"distance":5,"side":[0,1],"layer":"current"}`, "", ""},
		{"textedit", `{"handles":["1A"],"text":"x"}`, "", ""},
		{"dimedit", `{"handle":"1A","mode":"new","text":"x"}`, "", ""},
		{"dimtedit", `{"handle":"1A","at":[0,0]}`, "", ""},
		{"block", `{"handle":"1A","name":"B","keep":"retain"}`, "", ""},
		{"stretch", `{"window":[[0,0],[1,1]],"from":[0,0],"to":[1,0]}`, "", ""},
		{"stretch", `{"fence":[[0,0],[1,1]],"delta":[1,0]}`, "", ""},
		{"mtext", `{"at":[0,0],"text":"x","list":"bullet","indent":3}`, "", ""},
		{"layer.new", `{"name":"L","description":"walls"}`, "", ""},
		{"units", `{"insunits":4}`, "", ""},
		{"pline", `{"vertices":[[0,0],[1,0]],"layer":null}`, "", ""},
		{"properties.set", `{"handles":["1A"],"radius":5}`, "", ""},
		{"a new tool", `{"any":1}`, "", ""},
		{"pline", `{"vertices":[[0,0],[1,0]],"layer":"WALLS"}`, "layer", "layer.new"},
		{"pline", `{"vertices":[[0,0],[1,0]],"colour":1}`, "colour", "it has: vertices"},
		{"stretch", `{"handles":["1A"],"delta":[1,0]}`, "handles", "it has: window"},
	} {
		err := checkKnown(c.tool, json.RawMessage(c.params))
		if c.param == "" {
			if err != nil {
				t.Errorf("%s %s: %v", c.tool, c.params, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s %s: accepted", c.tool, c.params)
			continue
		}
		detail, _ := craftagent.AsRefusal(err).Detail.(map[string]string)
		if craftagent.AsRefusal(err).Reason != craftagent.ReasonInvalid || detail["param"] != c.param || !strings.Contains(detail["hint"], c.hint) {
			t.Errorf("%s %s: %v %v", c.tool, c.params, err, detail)
		}
	}
}

// The lists of parameters are read from the engine's source at one commit.
func TestParameterListsMatchThePinnedEngine(t *testing.T) {
	raw, err := os.ReadFile("../../../tools/craft-components/components.json")
	if err != nil {
		t.Fatal(err)
	}
	var pins struct {
		Components []struct{ Application, Commit string }
	}
	if err := json.Unmarshal(raw, &pins); err != nil {
		t.Fatal(err)
	}
	pin := ""
	for _, c := range pins.Components {
		if c.Application == "cadcraft" {
			pin = c.Commit
		}
	}
	if pin != parametersReadAt {
		t.Errorf("CADCraft is pinned at %s, but parameters (params.go) was read at %s: check every command's parameters in the engine's source again, then change parametersReadAt", pin, parametersReadAt)
	}
	for _, tool := range craftagent.MustPolicy(craftapps.CAD).Tools {
		if tool.Access == craftagent.AccessWrite && tool.Blocked == "" && tool.Name != "properties.set" && parameters[tool.EngineName()] == nil {
			t.Errorf("%s has no list of parameters", tool.Name)
		}
	}
}

func TestAToolWithoutAListOnlyWarns(t *testing.T) {
	a := New(registryEngine{commands: []engineCommand{
		{ID: "fillet", Label: "Fillet", Params: "{radius, handles}"},
		{ID: "regen", Label: "Regenerate"},
	}})
	doc := craftagent.Document{App: craftapps.CAD, Format: "dxf"}
	for _, c := range []struct{ tool, params, want string }{
		{"fillet", `{"radius":5,"layer":"A"}`, "layer"},
		{"fillet", `{"radius":5}`, ""},
		{"regen", `{"any":1}`, ""},
		{"gone", `{"any":1}`, ""},
		{"pline", `{"any":1}`, ""},
	} {
		got := a.notDescribed(t.Context(), doc, c.tool, json.RawMessage(c.params))
		if (c.want == "") != (len(got) == 0) || c.want != "" && !strings.HasSuffix(got[0], ": "+c.want) {
			t.Errorf("%s %s: %q", c.tool, c.params, got)
		}
	}
}

func TestObjectsAreNamedAsTheEngineReadsThem(t *testing.T) {
	for params, want := range map[string]string{
		`{"handles":["1a","001A","2B"]}`:   "1A 2B",
		`{"handles":[26,"2B"]}`:            "1A 2B",
		`{"handle":"1a"}`:                  "1A",
		`{"handle":26}`:                    "1A",
		`{"handles":["2B"],"handle":"1A"}`: "2B",
		`{"handles":[],"handle":"1A"}`:     "",
		`{"handles":null,"handle":"1A"}`:   "1A",
		`{"delta":[1,0]}`:                  "",
	} {
		if got := strings.Join(namedHandles(json.RawMessage(params)), " "); got != want {
			t.Errorf("%s: %q", params, got)
		}
	}
}

func TestWhatTheEngineLeftOutIsReported(t *testing.T) {
	changed := diff{Changed: []string{"1A"}}
	for name, c := range map[string]struct {
		tool, params, answer string
		f                    diff
		want                 []string
	}{
		"all moved":        {"move", `{"handles":["1a"]}`, `{"moved":1}`, changed, nil},
		"one stayed":       {"move", `{"handles":["1A","2B"]}`, `{"moved":1}`, changed, []string{"1 of 2 objects did not change: 2B"}},
		"one by number":    {"move", `{"handle":43}`, `{"moved":0}`, changed, []string{"1 of 1 objects did not change: 2B"}},
		"none erased":      {"erase", `{"handles":["2B"]}`, `{"erased":0}`, diff{}, []string{"1 of 1 objects did not change: 2B"}},
		"erased":           {"erase", `{"handles":["2B"]}`, `{"erased":1}`, diff{Removed: []string{"2B"}}, nil},
		"ignored property": {"properties.set", `{"handles":["1A"],"color":1,"radius":3}`, `{"changed":1,"ignored":["radius"]}`, changed, []string{"were not set: radius"}},
		"a rotated copy":   {"rotate", `{"handles":["1A"],"copy":true}`, `{}`, diff{Added: []string{"3C"}}, nil},
		"a copy":           {"copy", `{"handles":["1A"]}`, `{}`, diff{Added: []string{"3C"}}, nil},
	} {
		got := notDone(c.tool, json.RawMessage(c.params), json.RawMessage(c.answer), c.f)
		if len(got) != len(c.want) {
			t.Errorf("%s: %q", name, got)
			continue
		}
		for i := range got {
			if !strings.Contains(got[i], c.want[i]) {
				t.Errorf("%s: %q", name, got)
			}
		}
	}
}

// craft_tools finds a tool by the words of its name and description. The
// engine's own labels are "Linear", "Make..." or "Line".
func TestEveryDrawingToolSaysWhatItIsFor(t *testing.T) {
	for _, tool := range craftagent.MustPolicy(craftapps.CAD).Tools {
		if tool.Blocked == "" && tool.EngineName() == tool.Name && guide[tool.Name] == "" {
			t.Errorf("%s has no description of its own", tool.Name)
		}
	}
	for word, tool := range map[string]string{"dimension": "dimlinear", "kót": "dimlinear", "wall": "pline", "symbol": "insert", "label": "text"} {
		if !strings.Contains(guide[tool], word) {
			t.Errorf("%s does not mention %q", tool, word)
		}
	}
}
