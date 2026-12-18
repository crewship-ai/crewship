// Package figcrafttest holds the FigCraft agent tools' reference scenarios on
// a real engine, run by the adapter's tests (FIGCRAFT_ENGINE_WASM) and by the
// release package gate in internal/server (-tags craftpackages).
package figcrafttest

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/craftagenttest"
	"github.com/crewship-ai/crewship/internal/craftagent/figcraft"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

func binding() craftagent.Binding {
	return craftagent.Binding{WorkspaceID: "ws", UserID: "u", AgentID: "a", CrewID: "c", RunID: "r", ChatID: "ch", MessageID: "m", Source: craftagent.SourceAttached, Write: true,
		Document: craftagent.Document{WorkspaceID: "ws", PageID: "p1", App: figcraft.App, Format: figcraft.Format, Name: "glass.figcraft", Head: 1}}
}

func call(svc *craftagent.Service, a craftagent.Adapter, b craftagent.Binding, tool, params string, base int64, id string) craftagent.Outcome {
	return svc.Call(context.Background(), a, b, craftagent.Call{Tool: tool, Params: json.RawMessage(params), BaseVersion: base, RequestID: id})
}

// Scenario runs the reference edits through craftagent.Service on engine:
// find, recolour (fill and stroke), a button component with a text property
// and an instance, the instance property, re-reads after each save, replay,
// a stale base and an engine error. sample is the upstream
// glass-and-vectors.figcraft.
func Scenario(t *testing.T, engine craftengine.Engine, sample []byte) {
	t.Run("IndividualCommands", func(t *testing.T) { individualCommands(t, engine, sample) })
	t.Helper()
	svc, store, _, notifier, _ := craftagenttest.Service(figcraft.App, sample)
	b := binding()
	a := craftagent.EngineScoped{Adapter: &figcraft.Adapter{Engine: craftagent.ContextEngine}, Engine: engine}
	_ = store

	c, err := svc.Catalog(context.Background(), a, b)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Withheld) != 0 || len(c.Tools) != len(craftagent.MustPolicy(figcraft.App).Tools) || c.Handoff != craftagent.HandoffLease {
		t.Fatalf("catalog %+v withheld %+v", c.Tools, c.Withheld)
	}

	// Find, as the agent would for "this layer": names match as substrings (Sun, Sun cut, Sun).
	out := call(svc, a, b, "node.find", `{"name":"Sun","type":"ELLIPSE","limit":5}`, 0, "")
	if out.Status != craftagent.StatusRead || !strings.Contains(string(out.Result), `"ids":[10,83,85]`) {
		t.Fatalf("find %+v %s", out, out.Result)
	}

	// Change its colour: one new version, handed to the open editor.
	out = call(svc, a, b, "node.set", `{"ids":[10],"props":{"fill":"#FF5500","stroke":"#00AA00","strokeWeight":2}}`, 1, "r-fill")
	if out.Status != craftagent.StatusSaved || out.Version != 2 || len(out.Changes) != 1 || out.Changes[0].Target != "node:10" {
		t.Fatalf("fill %+v", out)
	}
	if ev := notifier.Events; len(ev) != 1 || ev[0].Mode != craftagent.HandoffLease {
		t.Fatalf("events %+v", ev)
	}
	b.Document.Head = 2
	out = call(svc, a, b, "node.get", `{"id":10,"fields":["fills","strokes"]}`, 0, "")
	if !strings.Contains(string(out.Result), "#FF5500") || !strings.Contains(string(out.Result), "#00AA00") {
		t.Fatalf("reread %s", out.Result)
	}

	// A button component with a text property and an instance, one step.
	batch := `{"label":"Button","commands":[
		{"command":"node.create","as":"btn","params":{"type":"frame","name":"Button","parent":2,"x":800,"y":600,"width":160,"height":48,"props":{"fill":"#2255FF","cornerRadius":8}}},
		{"command":"node.create","as":"lbl","params":{"type":"text","name":"Label","parent":{"$ref":"btn"},"text":"Buy now"}},
		{"command":"layout.add","params":{"ids":[{"$ref":"btn"}],"direction":"horizontal"}},
		{"command":"component.create","params":{"ids":[{"$ref":"btn"}]}},
		{"command":"component.addProperty","params":{"id":{"$ref":"btn"},"name":"Label","type":"text","layer":{"$ref":"lbl"}}},
		{"command":"instance.create","params":{"component":{"$ref":"btn"},"parent":2,"x":800,"y":680}}]}`
	out = call(svc, a, b, "command.batch", batch, 2, "r-button")
	if out.Status != craftagent.StatusSaved || out.Version != 3 {
		t.Fatalf("batch %+v", out)
	}
	b.Document.Head = 3
	out = call(svc, a, b, "node.find", `{"component":"Button"}`, 0, "")
	var found struct{ IDs []int64 }
	if json.Unmarshal(out.Result, &found) != nil || len(found.IDs) != 1 {
		t.Fatalf("instance %s", out.Result)
	}
	inst := found.IDs[0]
	out = call(svc, a, b, "instance.setProperties", `{"ids":[`+itoa(inst)+`],"properties":{"Label":"Pay now"}}`, 3, "r-prop")
	if out.Status != craftagent.StatusSaved || out.Version != 4 {
		t.Fatalf("instance property %+v", out)
	}
	b.Document.Head = 4
	out = call(svc, a, b, "node.get", `{"id":`+itoa(inst)+`}`, 0, "")
	if !strings.Contains(string(out.Result), `"componentProperties":{"Label":"Pay now"}`) || !strings.Contains(string(out.Result), `"characters":"Pay now"`) {
		t.Fatalf("instance after reopen %s", out.Result)
	}

	// Same request again: the saved outcome, no new version.
	if again := call(svc, a, b, "instance.setProperties", `{"ids":[`+itoa(inst)+`],"properties":{"Label":"Pay now"}}`, 3, "r-prop"); !again.Replayed || again.Version != 4 {
		t.Fatalf("replay %+v", again)
	}
	// A stale base: nothing saved.
	if stale := call(svc, a, b, "text.set", `{"id":8,"text":"BANFF"}`, 3, "r-stale"); stale.Refusal == nil || stale.Refusal.Reason != craftagent.ReasonVersionMoved {
		t.Fatalf("stale %+v", stale)
	}
	// An engine error is the agent's to fix.
	if bad := call(svc, a, b, "text.set", `{"id":10,"text":"x"}`, 4, "r-bad"); bad.Refusal == nil || bad.Refusal.Reason != craftagent.ReasonInvalid {
		t.Fatalf("bad %+v", bad)
	}
}

// RefusesUnknownContent: a file holding a part and keys the pinned writer
// would drop is refused (lost_fidelity), nothing is saved, reading still works.
func RefusesUnknownContent(t *testing.T, engine craftengine.Engine, unknown []byte) {
	t.Helper()
	svc, store, _, _, _ := craftagenttest.Service(figcraft.App, unknown)
	b := binding()
	a := craftagent.EngineScoped{Adapter: &figcraft.Adapter{Engine: craftagent.ContextEngine}, Engine: engine}
	_ = store
	out := call(svc, a, b, "node.set", `{"ids":[10],"props":{"fill":"#FF5500"}}`, 1, "r-unk")
	if out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonLostFidelity || !strings.Contains(string(mustJSON(out.Refusal)), "x-future/extension.bin") {
		t.Fatalf("%+v", out)
	}
	if head, _, _ := store.Head(context.Background(), b); head != 1 {
		t.Fatalf("saved %d", head)
	}
	// Reading stays possible.
	if r := call(svc, a, b, "node.get", `{"id":10}`, 0, ""); r.Status != craftagent.StatusRead {
		t.Fatalf("read %+v", r)
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

// Exercise each exposed command directly. A successful batch alone cannot
// prove that its individual steps can be invoked in later versions.
func individualCommands(t *testing.T, e craftengine.Engine, sample []byte) {
	svc, st, _, _, _ := craftagenttest.Service(figcraft.App, sample)
	a := craftagent.EngineScoped{Adapter: &figcraft.Adapter{Engine: craftagent.ContextEngine}, Engine: e}
	b := binding()
	passed := map[string]bool{}
	run := func(tool, params string) string {
		t.Helper()
		n := int64(len(st.Versions))
		b.Document.Head = n
		pt, _ := craftagent.MustPolicy(figcraft.App).Tool(tool)
		base, id, want := int64(0), "", craftagent.StatusRead
		if pt.Access == craftagent.AccessWrite {
			base, id, want = n, "step-"+itoa(n), craftagent.StatusSaved
		}
		out := call(svc, a, b, tool, params, base, id)
		if out.Status != want || base != 0 && out.Version != n+1 {
			t.Fatalf("%s: %s %s", tool, out.Status, mustJSON(out.Refusal))
		}
		passed[tool] = true
		return string(out.Result)
	}
	find := func(params string) string {
		t.Helper()
		var x struct{ IDs []int64 }
		raw := run("node.find", params)
		if json.Unmarshal([]byte(raw), &x) != nil || len(x.IDs) != 1 {
			t.Fatalf("expected one layer, got %.300s", raw)
		}
		return itoa(x.IDs[0])
	}
	for _, tool := range []string{"page.list", "style.list", "variable.list"} {
		run(tool, "{}")
	}
	run("node.create", `{"type":"frame","name":"QA_Frame","parent":2,"width":200,"height":48}`)
	frame := find(`{"name":"QA_Frame"}`)
	run("node.create", `{"type":"text","name":"QA_Title","parent":`+frame+`,"text":"First"}`)
	label := find(`{"name":"QA_Title"}`)
	run("text.set", `{"id":`+label+`,"text":"Second"}`)
	run("node.set", `{"ids":[`+frame+`],"props":{"fill":"#2255FF"}}`)
	run("layout.add", `{"ids":[`+frame+`],"direction":"horizontal"}`)
	run("component.create", `{"ids":[`+frame+`]}`)
	run("component.addProperty", `{"id":`+frame+`,"name":"Label","type":"text","layer":`+label+`,"mainComponent":true}`)
	if !strings.Contains(run("component.list", "{}"), "QA_Frame") {
		t.Fatal("missing component")
	}
	run("instance.create", `{"component":`+frame+`,"parent":2,"x":400,"y":500}`)
	inst := find(`{"component":"QA_Frame"}`)
	run("instance.setProperties", `{"ids":[`+inst+`],"properties":{"Label":"Third"}}`)
	if !strings.Contains(run("component.properties", `{"id":`+inst+`}`), "Third") {
		t.Fatal("missing override")
	}
	if !strings.Contains(run("node.get", `{"id":`+frame+`}`), "Second") {
		t.Fatal("main component changed")
	}
	run("edit.delete", `{"ids":[`+inst+`]}`)
	if !strings.Contains(run("node.find", `{"component":"QA_Frame"}`), `"ids":[]`) {
		t.Fatal("instance still present")
	}
	run("command.batch", `{"commands":[{"command":"node.set","params":{"ids":[10],"props":{"fill":"#FF5500"}}}]}`)
	for _, tool := range craftagent.MustPolicy(figcraft.App).Tools {
		if tool.Blocked == "" && !passed[tool.Name] {
			t.Errorf("missing success for %s", tool.Name)
		}
	}
	t.Logf("%d tools succeeded", len(passed))
}
