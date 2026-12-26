package craftagent_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/craftagenttest"
)

// An agent that called document.inspect in a Word document was told only that
// there is no such tool.
func TestAnUnknownToolNamesTheOnesThereAre(t *testing.T) {
	a := textAdapter{engine: engineAll(), savable: true}
	svc, _, _, _, _ := craftagenttest.Service("gridcraft", []byte("a"))
	out := svc.Call(t.Context(), a, binding(true), craftagent.Call{Tool: "document.read"})
	_, err := svc.Tools(t.Context(), a, binding(true), craftagent.Query{Tool: "document.read"})
	for _, r := range []*craftagent.Refusal{out.Refusal, craftagent.AsRefusal(err)} {
		if r == nil || r.Reason != craftagent.ReasonUnknownTool {
			t.Fatalf("%+v", r)
		}
		detail, _ := r.Detail.(map[string]any)
		names, _ := detail["tools"].([]string)
		if !slices.Contains(names, "read_range") || !slices.Contains(names, "set_cell") || !strings.Contains(r.Hint, "detail.tools") {
			t.Errorf("%v %q", names, r.Hint)
		}
	}
	// A run that only reads is not offered the tools that write.
	out = svc.Call(t.Context(), a, binding(false), craftagent.Call{Tool: "document.read"})
	if s := fmt.Sprint(out.Refusal.Detail); strings.Contains(s, "set_cell") || !strings.Contains(s, "read_range") {
		t.Errorf("read only: %s", s)
	}
}

type wordAdapter struct{ textAdapter }

func (wordAdapter) App() string { return "wordcraft" }

// The engine's own name of a tool leads to the tool, and the list of tools,
// where an agent took it from, does not show it.
func TestTheEnginesNameLeadsToTheTool(t *testing.T) {
	var renamed craftagent.PolicyTool
	p := craftagent.MustPolicy("wordcraft")
	for _, pt := range p.Tools {
		if pt.Name == "read_document" {
			renamed = pt
		}
	}
	if renamed.Upstream != "document.inspect" {
		t.Fatalf("read_document runs %q", renamed.Upstream)
	}
	b := binding(true)
	b.Document.App, b.Document.Format = "wordcraft", "docx"
	var engine []craftagent.EngineTool
	for _, pt := range p.Tools {
		engine = append(engine, craftagent.EngineTool{Name: pt.EngineName(), InputSchema: json.RawMessage(`{"type":"object"}`)})
	}
	a := wordAdapter{textAdapter{engine: engine, savable: true}}
	svc, _, _, _, _ := craftagenttest.Service("wordcraft", []byte("a"))
	out := svc.Call(t.Context(), a, b, craftagent.Call{Tool: "document.inspect"})
	if out.Refusal == nil || !strings.HasPrefix(out.Refusal.Hint, "Call read_document.") {
		t.Errorf("%+v", out.Refusal)
	}
	list, err := svc.Tools(t.Context(), a, b, craftagent.Query{Text: "inspect"})
	raw, _ := json.Marshal(list)
	if err != nil || !strings.Contains(string(raw), "read_document") || strings.Contains(string(raw), "document.inspect") {
		t.Errorf("%s %v", raw, err)
	}
}

// Every tool says what is missing or does not belong, also when its adapter
// refused the parameters without a word.
func TestInvalidParamsSayWhatIsWrong(t *testing.T) {
	const schema = `{"type":"object","required":["paragraph"],"properties":{"paragraph":{"type":"integer","minimum":0},"text":{"type":"string","minLength":1},
		"side":{"enum":["left","right"]},"rows":{"type":"array","maxItems":2,"items":{"type":"object","required":["to"],"properties":{"to":{"type":["string","null"]}},"additionalProperties":false}}},"additionalProperties":false}`
	engine := engineAll()
	for i := range engine {
		switch engine[i].Name {
		case "set_cell":
			engine[i].InputSchema = json.RawMessage(schema)
		case "clear_range":
			engine[i].InputSchema = json.RawMessage(strings.Replace(schema, `{"type"`, `{"description":"`+strings.Repeat("x", craftagent.MaxRefusalSchemaBytes)+`","type"`, 1))
		}
	}
	a := textAdapter{engine: engine, savable: true}
	svc, _, _, _, _ := craftagenttest.Service("gridcraft", []byte("a"))
	for i, c := range []struct{ params, want string }{
		{`{"index":0,"text":"Secret"}`, "paragraph is missing; index is not a parameter here; there are: paragraph, rows, side, text"},
		{``, "paragraph is missing"},
		{`{"paragraph":"0"}`, "paragraph must be of type integer"},
		{`{"paragraph":1.5}`, "paragraph must be of type integer"},
		{`{"paragraph":-1,"text":"","side":"top"}`, "paragraph must be at least 0; side must be one of: left, right; text must have at least 1 characters"},
		{`{"paragraph":1,"rows":[{"to":null},{"from":1}]}`, "rows[1].to is missing; rows[1].from is not a parameter here; there are: to"},
		{`{"paragraph":1,"rows":[{"to":"a"},{"to":"a"},{"to":"a"}]}`, "rows must have at most 2 items"},
		{`{"a":1,"b":1,"c":1,"d":1,"e":1,"f":1,"paragraph":1}`, "and more"},
		{`{"paragraph":1}`, "compare each with input_schema"},
		{`[]`, "params must be a JSON object"},
	} {
		for _, tool := range []string{"set_cell", "clear_range"} {
			out := svc.Call(t.Context(), a, binding(true), craftagent.Call{Tool: tool, Params: json.RawMessage(c.params), BaseVersion: 1, RequestID: fmt.Sprint(tool, i)})
			if out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonInvalid {
				t.Fatalf("%s: %+v", c.params, out)
			}
			detail, _ := out.Refusal.Detail.(map[string]string)
			if !strings.Contains(detail["problem"], c.want) || strings.Contains(detail["problem"], "Secret") {
				t.Errorf("%s %s: %q", tool, c.params, detail["problem"])
			}
		}
	}
}
