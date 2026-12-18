package figcrafttest

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/craftagenttest"
	"github.com/crewship-ai/crewship/internal/craftagent/figcraft"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// Layers of testdata/button-component.figcraft (made with the pinned engine
// from qa-samples/button.figcraft): the Button component (red #E5484D, text
// property Label bound to its text layer, default "Odeslat"), its instances
// "Odeslat objednávku" (Label "Odeslat") and "Zrušit" (Label "Zrušit"), and
// one saved version "Před úpravou agentem".
const (
	buttonMaster = 99
	buttonCTA    = 101
	buttonCancel = 103
	ctaLabel     = 102
)

// ButtonInstance is the QA reference "Změň barvu tlačítka na modrou a uprav
// jeho text." on a button that is an instance of a component. The agent finds
// the button, reads its properties and changes it in one batch: the fill and
// the Label text property of that instance, as overrides. The component and
// the other instance stay as they were, the instance stays bound to its
// component, the layer structure and the version history are kept, and a
// reopened file shows the change.
func ButtonInstance(t *testing.T, engine craftengine.Engine, sample []byte) {
	t.Helper()
	svc, store, _, notifier, _ := craftagenttest.Service(figcraft.App, sample)
	b := binding()
	b.Document.Name = "button-component.figcraft"
	a := craftagent.EngineScoped{Adapter: &figcraft.Adapter{Engine: craftagent.ContextEngine}, Engine: engine}

	out := call(svc, a, b, "node.find", `{"name":"Odeslat","limit":5}`, 0, "")
	if out.Status != craftagent.StatusRead || !strings.Contains(string(out.Result), `"ids":[101]`) {
		t.Fatalf("find %+v %s", out, out.Result)
	}
	out = call(svc, a, b, "component.properties", `{"id":101}`, 0, "")
	if !strings.Contains(string(out.Result), `"component":99`) || !strings.Contains(string(out.Result), `"name":"Label"`) {
		t.Fatalf("properties %s", out.Result)
	}

	edit := `{"label":"Modré tlačítko","commands":[
		{"command":"node.set","params":{"ids":[101],"props":{"fill":"#2563EB"}}},
		{"command":"instance.setProperties","params":{"ids":[101],"properties":{"Label":"Odeslat objednávku"}}}]}`
	out = call(svc, a, b, "command.batch", edit, 1, "r-blue")
	if out.Status != craftagent.StatusSaved || out.Version != 2 {
		t.Fatalf("batch %+v", out)
	}
	if ev := notifier.Events; len(ev) != 1 || ev[0].Mode != craftagent.HandoffLease {
		t.Fatalf("events %+v", ev)
	}

	// Reopened by the engine (the service reads the new head).
	b.Document.Head = 2
	out = call(svc, a, b, "node.get", `{"id":101}`, 0, "")
	if r := string(out.Result); !strings.Contains(r, "#2563EB") || !strings.Contains(r, `"characters":"Odeslat objednávku"`) {
		t.Fatalf("reread instance %s", r)
	}
	out = call(svc, a, b, "component.properties", `{"id":101}`, 0, "")
	if r := string(out.Result); !strings.Contains(r, `"component":99`) || !strings.Contains(r, `"value":"Odeslat objednávku"`) || !strings.Contains(r, `"default":"Odeslat"`) {
		t.Fatalf("reread properties %s", r)
	}
	for id, want := range map[int]string{buttonMaster: "#E5484D", buttonCancel: "#E5484D"} {
		r := string(call(svc, a, b, "node.get", `{"id":`+itoa(int64(id))+`}`, 0, "").Result)
		if !strings.Contains(r, want) || strings.Contains(r, "#2563EB") || strings.Contains(r, "Odeslat objednávku") {
			t.Fatalf("layer %d changed: %s", id, r)
		}
	}

	// The saved file, member by member.
	_, v2, _ := store.Head(context.Background(), b)
	before, after := members(t, sample), members(t, v2)
	for name, raw := range before {
		if name == "document.json" || name == "thumbnail.png" {
			continue
		}
		if !bytes.Equal(after[name], raw) {
			t.Fatalf("member %s changed or lost", name)
		}
	}
	if !hasPrefix(after, "versions/") {
		t.Fatal("version history lost")
	}
	n1, n2 := nodes(t, before["document.json"]), nodes(t, after["document.json"])
	if len(n1) != len(n2) {
		t.Fatalf("layers %d → %d", len(n1), len(n2))
	}
	for id, raw := range n1 {
		if id == "101" || id == "102" {
			continue
		}
		if !bytes.Equal(raw, n2[id]) {
			t.Fatalf("layer %s changed: %s → %s", id, raw, n2[id])
		}
	}
	var cta struct {
		Mirror bool `json:"mirror"`
		Source int  `json:"source"`
		Kind   struct {
			Type      string            `json:"type"`
			Component int               `json:"component"`
			Props     map[string]string `json:"props"`
		} `json:"kind"`
	}
	if err := json.Unmarshal(n2["101"], &cta); err != nil || !cta.Mirror || cta.Source != buttonMaster || cta.Kind.Type != "instance" || cta.Kind.Component != buttonMaster {
		t.Fatalf("instance binding: %s", n2["101"])
	}
	t.Logf("instance after: %s", n2["101"])
	t.Logf("label after: %s", n2["102"])
}

// ButtonInstanceOverride is D16 on dev2: "Změň barvu tlačítka Odeslat na
// modrou a uprav jeho text na Odeslat objednávku." The agent first does what
// it did there (the main component and its text layer): refused, nothing
// saved, the refusal names the instances. node.find by text says which layer
// belongs to which instance; the agent then changes instance 101 and the
// instance's own text layer 102 in one batch (overrides). Afterwards 99,
// 100, 103 and 104 are as they were, 101 is blue, 102 has the new text, and
// a change asked for all buttons (mainComponent: true) still goes to 99.
func ButtonInstanceOverride(t *testing.T, engine craftengine.Engine, sample []byte) {
	t.Helper()
	svc, store, _, _, _ := craftagenttest.Service(figcraft.App, sample)
	b := binding()
	b.Document.Name = "button-component.figcraft"
	a := craftagent.EngineScoped{Adapter: &figcraft.Adapter{Engine: craftagent.ContextEngine}, Engine: engine}

	for i, wrong := range []struct{ tool, params string }{
		{"node.set", `{"ids":[99],"props":{"fill":"#2563EB"}}`},
		{"text.set", `{"id":100,"text":"Odeslat objednávku"}`},
		{"node.set", `{"ids":["99"],"props":{"fill":"#2563EB"}}`},
		{"text.set", `{"id":"100","text":"Odeslat objednávku"}`},
		{"instance.create", `{"component":99,"parent":99}`},
		{"node.create", `{"type":"text","parent":99,"text":"x"}`},
		{"component.addProperty", `{"id":99,"name":"Hint","type":"text","layer":100}`},
		{"component.create", `{"ids":[100]}`},
		{"command.batch", `{"commands":[{"command":"node.set","params":{"ids":[101],"props":{"fill":"#2563EB"}}},{"command":"text.set","params":{"id":"100","text":"y"}}]}`},
	} {
		out := call(svc, a, b, wrong.tool, wrong.params, 1, "r-wrong-"+itoa(int64(i)))
		if d := string(mustJSON(out.Refusal)); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonInvalid || !strings.Contains(d, `"main_component":99`) ||
			!strings.Contains(d, `{"id":101,"name":"Odeslat objednávku"}`) || !strings.Contains(d, `{"id":103,"name":"Zrušit"}`) {
			t.Fatalf("%s %s on the main component: %s", wrong.tool, wrong.params, d)
		}
	}
	if head, _, _ := store.Head(context.Background(), b); head != 1 {
		t.Fatalf("saved %d", head)
	}

	out := call(svc, a, b, "node.find", `{"text":"Odeslat"}`, 0, "")
	var found struct {
		IDs    []int64 `json:"ids"`
		Layers []struct {
			ID         int64  `json:"id"`
			Type       string `json:"type"`
			Characters string `json:"characters"`
			Instance   *struct {
				ID   int64  `json:"id"`
				Name string `json:"name"`
			} `json:"in_instance"`
			Main *struct {
				ID        int64 `json:"id"`
				Instances int   `json:"instances"`
			} `json:"in_main_component"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(out.Result, &found); err != nil || len(found.IDs) != 2 || len(found.Layers) != 2 {
		t.Fatalf("find %s", out.Result)
	}
	if m, in := found.Layers[0], found.Layers[1]; m.ID != 100 || m.Main == nil || m.Main.ID != 99 || m.Main.Instances != 2 || m.Instance != nil ||
		in.ID != 102 || in.Characters != "Odeslat" || in.Instance == nil || in.Instance.ID != 101 || in.Instance.Name != "Odeslat objednávku" || in.Main != nil {
		t.Fatalf("find %s", out.Result)
	}

	edit := `{"label":"Modré tlačítko","commands":[
		{"command":"node.set","params":{"ids":[101],"props":{"fill":"#2563EB"}}},
		{"command":"text.set","params":{"id":102,"text":"Odeslat objednávku"}}]}`
	out = call(svc, a, b, "command.batch", edit, 1, "r-override")
	if out.Status != craftagent.StatusSaved || out.Version != 2 {
		t.Fatalf("batch %+v", out)
	}
	_, v2, _ := store.Head(context.Background(), b)
	n1, n2 := nodes(t, members(t, sample)["document.json"]), nodes(t, members(t, v2)["document.json"])
	for _, id := range []string{"99", "100", "103", "104"} {
		if !bytes.Equal(n1[id], n2[id]) {
			t.Fatalf("layer %s changed: %s → %s", id, n1[id], n2[id])
		}
	}
	b.Document.Head = 2
	if r := string(call(svc, a, b, "node.get", `{"id":101}`, 0, "").Result); !strings.Contains(r, "#2563EB") || !strings.Contains(r, `"characters":"Odeslat objednávku"`) {
		t.Fatalf("instance %s", r)
	}
	if r := string(call(svc, a, b, "node.get", `{"id":103}`, 0, "").Result); !strings.Contains(r, "#E5484D") || !strings.Contains(r, `"characters":"Zrušit"`) {
		t.Fatalf("other instance %s", r)
	}
	var cta struct {
		Kind struct {
			Type      string `json:"type"`
			Component int    `json:"component"`
		} `json:"kind"`
		Overrides []string `json:"overrides"`
	}
	if err := json.Unmarshal(n2["101"], &cta); err != nil || cta.Kind.Type != "instance" || cta.Kind.Component != buttonMaster || !slices.Contains(cta.Overrides, "fills") {
		t.Fatalf("instance binding: %s", n2["101"])
	}
	t.Logf("instance after: %s", n2["101"])
	t.Logf("label after: %s", n2["102"])

	// Asked for all buttons: the main component, and so both instances.
	out = call(svc, a, b, "node.set", `{"ids":[99],"props":{"fill":"#16A34A"},"mainComponent":true}`, 2, "r-all")
	if out.Status != craftagent.StatusSaved || out.Version != 3 {
		t.Fatalf("all %+v", out)
	}
	b.Document.Head = 3
	if r := string(call(svc, a, b, "node.get", `{"id":103}`, 0, "").Result); !strings.Contains(r, "#16A34A") {
		t.Fatalf("instance 103 after the main component %s", r)
	}
	if r := string(call(svc, a, b, "node.get", `{"id":101}`, 0, "").Result); !strings.Contains(r, "#2563EB") {
		t.Fatalf("instance 101 keeps its override %s", r)
	}
}

func members(t *testing.T, raw []byte) map[string][]byte {
	t.Helper()
	z, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, f := range z.File {
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		out[f.Name] = b
	}
	return out
}

func nodes(t *testing.T, doc []byte) map[string]json.RawMessage {
	t.Helper()
	var d struct {
		Nodes map[string]json.RawMessage `json:"nodes"`
	}
	if err := json.Unmarshal(doc, &d); err != nil {
		t.Fatal(err)
	}
	return d.Nodes
}

func hasPrefix(m map[string][]byte, p string) bool {
	for k := range m {
		if strings.HasPrefix(k, p) {
			return true
		}
	}
	return false
}
