package figcraft

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// sample is the upstream example the Craft samples ship (storytold/figcraft
// 7caa0f2a188a examples/glass-and-vectors.figcraft).
const sample = "../../../public/craft-samples/glass-and-vectors.figcraft"

// The testdata files are the pinned engine's own saves (figcraft 0.20.0,
// engine.wasm of manifest 458033c6…, run in memory as Write runs it):
//   - in-noop: sample opened and saved untouched;
//   - ver / ver-noop: sample with one version in its history, and its untouched save;
//   - unk / unk-noop: ver plus an unknown member x-future/extension.bin, an
//     unknown top-level key x_future_top and an unknown key on layer 10, and
//     its untouched save (which drops all three);
//   - full / full-noop: upstream examples/ridgeline-app.figcraft, written in
//     full (no mirror layers), and its untouched save, which writes its
//     component instances as mirrors holding only their differences;
//   - out: sample after the agent edit script of the capability matrix (text,
//     fill and stroke, move/resize, a new button component with a text
//     property and an instance of it).
func read(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPolicyToolsAreThePinnedEngineCommands(t *testing.T) {
	var cmds []engineCommand
	if err := json.Unmarshal(read(t, "testdata/commands.json"), &cmds); err != nil {
		t.Fatal(err)
	}
	byID := map[string]engineCommand{}
	for _, c := range cmds {
		byID[c.ID] = c
	}
	p := craftagent.MustPolicy(App)
	if p.Handoff != craftagent.HandoffLease {
		t.Fatalf("handoff %s", p.Handoff)
	}
	for _, tool := range p.Tools {
		c, ok := byID[tool.EngineName()]
		if !ok {
			t.Errorf("%s is not a command of the pinned engine", tool.Name)
			continue
		}
		switch {
		case tool.Access == craftagent.AccessRead && c.Undoable:
			t.Errorf("%s is declared read but the engine records it in undo", tool.Name)
		case tool.Access == craftagent.AccessWrite && !c.Undoable && tool.Name != "command.batch":
			t.Errorf("%s is declared write but the engine does not record it in undo", tool.Name)
		case tool.Access == craftagent.AccessWrite && !slices.Equal(tool.Formats, []string{Format}):
			t.Errorf("%s formats %v", tool.Name, tool.Formats)
		case strings.HasPrefix(tool.Name, "file.") || strings.HasPrefix(tool.Name, "library.") || strings.HasPrefix(tool.Name, "plugin.") || strings.HasPrefix(tool.Name, "collab."):
			t.Errorf("%s reaches outside the document", tool.Name)
		}
		if targets[tool.Name] == "" && strings.Contains(c.Params, "ids?") {
			t.Errorf("%s acts on the selection without ids: add it to targets", tool.Name)
		}
	}
}

func TestUntouchedSaveOfTheSampleLosesNothing(t *testing.T) {
	losses, err := Losses(read(t, sample), read(t, "testdata/in-noop.figcraft"))
	if err != nil || len(losses) != 0 {
		t.Fatalf("losses %v err %v", losses, err)
	}
}

func TestUntouchedSaveKeepsVersionHistory(t *testing.T) {
	losses, err := Losses(read(t, "testdata/ver.figcraft"), read(t, "testdata/ver-noop.figcraft"))
	if err != nil || len(losses) != 0 {
		t.Fatalf("losses %v err %v", losses, err)
	}
}

// A file written in full is not losing what the save's mirror layers inherit
// from their sources (an instance's size, fills, layout).
func TestUntouchedSaveOfAFullFileWithMirrorsLosesNothing(t *testing.T) {
	losses, err := Losses(read(t, "testdata/full.figcraft"), read(t, "testdata/full-noop.figcraft"))
	if err != nil || len(losses) != 0 {
		t.Fatalf("losses %v err %v", losses, err)
	}
}

func TestUnknownContentIsALoss(t *testing.T) {
	losses, err := Losses(read(t, "testdata/unk.figcraft"), read(t, "testdata/unk-noop.figcraft"))
	if err != nil {
		t.Fatal(err)
	}
	var parts []string
	for _, l := range losses {
		parts = append(parts, l.Part)
	}
	for _, want := range []string{"x-future/extension.bin", "document.json/x_future_top", "document.json/nodes/10/x_future_prop"} {
		if !slices.Contains(parts, want) {
			t.Errorf("%s not reported in %v", want, parts)
		}
	}
	if len(parts) != 3 {
		t.Errorf("only the three unknown values may be reported: %v", parts)
	}
}

func TestVerifyByClass(t *testing.T) {
	base, out := read(t, sample), read(t, "testdata/out.figcraft")
	structure := craftagent.Tool{Name: "node.create", Class: craftagent.ClassStructure}
	if err := verify(structure, base, out); err != nil {
		t.Fatalf("structure: %v", err)
	}
	if err := verify(craftagent.Tool{Name: "node.set", Class: craftagent.ClassFormat}, base, out); err == nil {
		t.Fatal("a format tool that adds layers passed")
	}
	if err := verify(structure, read(t, "testdata/ver.figcraft"), out); err == nil || !strings.Contains(err.Error(), "versions/") {
		t.Fatalf("a dropped version passed: %v", err)
	}
	if err := verify(structure, out, base); err == nil {
		t.Fatal("removed layers passed for a tool that does not delete")
	}
	if err := verify(craftagent.Tool{Name: "edit.delete", Class: craftagent.ClassStructure}, out, base); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := verify(structure, base, []byte("PK\x03\x04garbage")); err == nil {
		t.Fatal("garbage passed")
	}
}

func TestParamsAreChecked(t *testing.T) {
	ok := map[string]string{
		"node.set":    `{"ids":[10],"props":{"fill":"#FF5500"}}`,
		"text.set":    `{"id":8,"text":"BANFF"}`,
		"node.create": `{"type":"frame","parent":2}`,
		"node.find":   `{"name":"Button","limit":5}`,
		"command.batch": `{"label":"Button","commands":[{"command":"node.create","as":"b","params":{"type":"frame"}},
			{"command":"node.set","params":{"ids":[{"$ref":"b"}],"props":{"fill":"#000"}}}]}`,
	}
	for tool, p := range ok {
		if err := checkParams(tool, json.RawMessage(p), true); err != nil {
			t.Errorf("%s %s: %v", tool, p, err)
		}
	}
	bad := map[string][2]string{
		"no ids":         {"node.set", `{"props":{"fill":"#FF5500"}}`},
		"empty ids":      {"edit.delete", `{"ids":[]}`},
		"no id":          {"text.set", `{"text":"x"}`},
		"not object":     {"node.set", `[1]`},
		"path":           {"node.create", `{"type":"frame","props":{"fills":[{"type":"image","path":"/etc/passwd"}]}}`},
		"url":            {"node.set", `{"ids":[1],"props":{"URL":"http://x"}}`},
		"batch file":     {"command.batch", `{"commands":[{"command":"file.open","params":{}}]}`},
		"batch nested":   {"command.batch", `{"commands":[{"command":"command.batch","params":{"commands":[]}}]}`},
		"batch continue": {"command.batch", `{"onError":"continue","commands":[{"command":"node.create","params":{"type":"frame"}}]}`},
		"batch read":     {"command.batch", `{"commands":[{"command":"node.find","params":{}}]}`},
		"batch no ids":   {"command.batch", `{"commands":[{"command":"node.set","params":{"props":{}}}]}`},
		"batch extra":    {"command.batch", `{"commands":[{"command":"node.create","params":{"type":"frame"},"agent":"x"}]}`},
	}
	for name, c := range bad {
		err := checkParams(c[0], json.RawMessage(c[1]), true)
		if r := craftagent.AsRefusal(err); r == nil || r.Reason != craftagent.ReasonInvalid {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestChangesNameTargetsWithoutContent(t *testing.T) {
	got := changes("node.set", json.RawMessage(`{"ids":[10,11],"props":{"fill":"#FF5500"}}`), nil)
	if len(got) != 1 || got[0].Kind != "node.set" || got[0].Target != "node:10,node:11" || got[0].Count != 2 {
		t.Fatalf("%+v", got)
	}
	got = changes("node.create", json.RawMessage(`{"type":"text","text":"secret"}`), json.RawMessage(`{"id":99}`))
	if len(got) != 1 || got[0].Target != "node:99" {
		t.Fatalf("%+v", got)
	}
	b, _ := json.Marshal(changes("command.batch", json.RawMessage(`{"commands":[{"command":"text.set","params":{"id":8,"text":"secret"}},{"command":"node.create","params":{"type":"frame"}}]}`), nil))
	if strings.Contains(string(b), "secret") || !strings.Contains(string(b), "text.set") {
		t.Fatalf("%s", b)
	}
}

// Every write's targets, as the guard reads them: ids, id, parent and layer
// of every write tool and batch step, numbers or numeric strings; a $ref is
// new; anything else is refused.
func TestWriteTargets(t *testing.T) {
	for _, c := range []struct {
		tool, params string
		want         []int64
	}{
		{"node.set", `{"ids":[99,"103"],"props":{}}`, []int64{99, 103}},
		{"text.set", `{"id":"100","text":"x"}`, []int64{100}},
		{"node.create", `{"type":"text","parent":99}`, []int64{99}},
		{"instance.create", `{"component":99,"parent":"99"}`, []int64{99}},
		{"component.addProperty", `{"id":99,"name":"L","type":"text","layer":100}`, []int64{99, 100}},
		{"component.create", `{"ids":[100]}`, []int64{100}},
		{"command.batch", `{"commands":[{"command":"node.create","as":"b","params":{"type":"frame"}},{"command":"text.set","params":{"id":{"$ref":"b"},"text":"x"}},{"command":"node.set","params":{"ids":["101"]}}]}`, []int64{101}},
	} {
		var p map[string]any
		_ = json.Unmarshal([]byte(c.params), &p)
		got, err := writeTargets(c.tool, p)
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s %s: %v %v", c.tool, c.params, got, err)
		}
	}
	for _, bad := range []string{`{"ids":["Button"]}`, `{"ids":[1.5]}`, `{"ids":[true]}`, `{"ids":[{"$ref":"x","id":3}]}`} {
		var p map[string]any
		_ = json.Unmarshal([]byte(bad), &p)
		if _, err := writeTargets("node.set", p); craftagent.AsRefusal(err) == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	if got := string(withoutMainKey(json.RawMessage(`{"ids":[99],"mainComponent":true}`))); got != `{"ids":[99]}` {
		t.Fatal(got)
	}
}

// The guard fails closed: without the engine's answer a write to a layer is
// refused, saying why; a write that names no existing layer needs no answer.
func TestTheMainComponentGuardFailsClosed(t *testing.T) {
	a := &Adapter{Engine: func(context.Context, craftagent.Document) (craftengine.Engine, error) {
		return nil, errors.New("engine down")
	}}
	doc := craftagent.Document{App: App, Format: Format}
	err := a.guardMain(context.Background(), doc, "node.set", json.RawMessage(`{"ids":[101],"props":{"fill":"#2563EB"}}`), read(t, "testdata/button-component.figcraft"))
	r := craftagent.AsRefusal(err)
	if r == nil || r.Reason != craftagent.ReasonEngine || r.Retry != craftagent.RetryNever || !strings.Contains(string(mustJSON(r.Detail)), "could not tell") ||
		!strings.Contains(r.Message, "Nothing was changed") || !strings.Contains(r.Hint, "Tell the person") {
		t.Fatalf("%+v", r)
	}
	// The cause stays inside.
	if strings.Contains(string(mustJSON(r)), "engine down") {
		t.Fatalf("%+v", r)
	}
	// A busy engine is not a verdict: the same call may be sent again.
	busy := &Adapter{Engine: func(context.Context, craftagent.Document) (craftengine.Engine, error) {
		return nil, craftagent.Refuse(craftagent.ReasonBusy, nil)
	}}
	err = busy.guardMain(context.Background(), doc, "node.set", json.RawMessage(`{"ids":[101],"props":{"fill":"#2563EB"}}`), read(t, "testdata/button-component.figcraft"))
	if r := craftagent.AsRefusal(err); r == nil || r.Reason != craftagent.ReasonBusy || r.Retry != craftagent.RetrySameRequest {
		t.Fatalf("%v", err)
	}
	if err := a.guardMain(context.Background(), doc, "node.create", json.RawMessage(`{"type":"frame"}`), nil); err != nil {
		t.Fatal(err)
	}
	if err := a.guardMain(context.Background(), doc, "node.set", json.RawMessage(`{"ids":[99],"mainComponent":true}`), nil); err != nil {
		t.Fatal(err)
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

// One craft_tools search finds the tools of "Změň barvu tlačítka … a uprav
// jeho text" (D16: three searches each found one tool).
func TestSearchFindsTheButtonTools(t *testing.T) {
	var cmds []engineCommand
	if err := json.Unmarshal(read(t, "testdata/commands.json"), &cmds); err != nil {
		t.Fatal(err)
	}
	var engine []craftagent.EngineTool
	for _, c := range cmds {
		engine = append(engine, craftagent.EngineTool{Name: c.ID, Description: describe(c.ID, c.Label, c.Params)})
	}
	doc := craftagent.Document{App: App, Format: Format}
	c := craftagent.BuildCatalog(craftagent.MustPolicy(App), doc, craftagent.HandoffLease, engine, func(craftagent.PolicyTool) (bool, string) { return true, "" }, true)
	for query, want := range map[string][]string{
		"změň barvu tlačítka": {"node.set"},
		"uprav text tlačítka": {"text.set"},
		"najdi tlačítko":      {"node.find"},
		"button colour":       {"node.set"},
		"tlačítko":            {"node.find", "node.set", "text.set"},
		"text":                {"node.find", "text.set"},
	} {
		hits, _ := craftagent.Search(c, query, 10)
		var names []string
		for _, h := range hits {
			names = append(names, h.Name)
		}
		for _, w := range want {
			if !slices.Contains(names, w) {
				t.Errorf("%q: %v lacks %s", query, names, w)
			}
		}
	}
}

func TestBatchDiscoveryAtomicOptions(t *testing.T) {
	var schema struct {
		Properties struct {
			OnError  struct{ Enum []string }
			Commands struct{ MaxItems int }
		}
	}
	if err := json.Unmarshal(inputSchema(engineCommand{ID: "command.batch"}), &schema); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(schema.Properties.OnError.Enum, []string{"abort"}) || schema.Properties.Commands.MaxItems != maxBatchSteps {
		t.Fatalf("batch schema: %+v", schema)
	}
	if !strings.Contains(describe("command.batch", "", ""), "new request_id") {
		t.Fatal("missing retry guidance")
	}
}

// The start of a new document has to show command.batch and node.create, whatever is
// added to its schema.
func TestBatchFitsTheStart(t *testing.T) {
	var cmds []engineCommand
	if err := json.Unmarshal(read(t, "testdata/commands.json"), &cmds); err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, c := range cmds {
		if c.ID != "command.batch" && c.ID != "node.create" {
			continue
		}
		seen++
		if !craftagent.StartFits(App, craftagent.EngineTool{Name: c.ID, Description: describe(c.ID, c.Label, c.Params), InputSchema: inputSchema(c)}) {
			t.Errorf("the schema leaves %s out", c.ID)
		}
	}
	if seen != 2 {
		t.Errorf("%d of the tools are in the engine's list", seen)
	}
}
