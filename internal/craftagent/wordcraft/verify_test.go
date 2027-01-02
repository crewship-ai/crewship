package wordcraft

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// These run without an engine: the host's own checks and the planning, over
// small native documents in WordCraft's serde shape.

func para(text string, extra ...string) map[string]any {
	b := map[string]any{"kind": "para", "text": text, "runs": []any{map[string]any{"len": len(text)}}}
	for i := 0; i+1 < len(extra); i += 2 {
		var v any
		_ = json.Unmarshal([]byte(extra[i+1]), &v)
		b[extra[i]] = v
	}
	return b
}

func doc(body ...map[string]any) map[string]any {
	return map[string]any{
		"body":        body,
		"styles":      map[string]any{"styles": []any{map[string]any{"id": "Normal"}, map[string]any{"id": "TableGrid"}}},
		"settings":    map[string]any{"zoom": 100},
		"media":       map[string]any{"image1.png": "iVBORw0KGgo="},
		"passthrough": map[string]any{"customXml/item1.xml": "PGxhYmVsLz4="},
		"core":        map[string]any{"revision": 1},
	}
}

func base() map[string]any {
	return doc(
		para("Project brief", "props", `{"style":"Heading1"}`),
		para("Second paragraph."),
		para("￼Picture paragraph", "objects", `[{"type":"picture","media":"image1.png"}]`),
		para("Keep chat files."),
	)
}

func raw(t *testing.T, d map[string]any) []byte {
	t.Helper()
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func body(d map[string]any) []map[string]any { return d["body"].([]map[string]any) }

func reason(err error) string {
	var r *craftagent.Refusal
	if errors.As(err, &r) {
		return r.Reason
	}
	if err != nil {
		return "other"
	}
	return ""
}

func TestVerifyAcceptsOnlyWhatTheToolChanges(t *testing.T) {
	for name, c := range map[string]struct {
		tool   string
		change func(d map[string]any)
		want   string
	}{
		"one paragraph rewritten": {"rewrite_paragraph", func(d map[string]any) {
			body(d)[1] = para("New text.")
			d["core"] = map[string]any{"revision": 2}
		}, ""},
		"two paragraphs changed": {"rewrite_paragraph", func(d map[string]any) {
			body(d)[1], body(d)[3] = para("New."), para("Also new.")
		}, craftagent.ReasonLostFidelity},
		"a picture dropped": {"rewrite_paragraph", func(d map[string]any) { body(d)[2] = para("Picture paragraph") }, craftagent.ReasonLostFidelity},
		"media changed":     {"format_text", func(d map[string]any) { d["media"] = map[string]any{} }, craftagent.ReasonLostFidelity},
		"passthrough lost":  {"replace_text", func(d map[string]any) { delete(d, "passthrough") }, craftagent.ReasonLostFidelity},
		"settings changed":  {"set_paragraph_style", func(d map[string]any) { d["settings"] = map[string]any{"zoom": 90} }, craftagent.ReasonLostFidelity},
		"styles by a style": {"set_paragraph_style", func(d map[string]any) {
			d["styles"] = map[string]any{"styles": []any{map[string]any{"id": "Normal"}, map[string]any{"id": "Heading2"}}}
			body(d)[3] = para("Keep chat files.", "props", `{"style":"Heading2"}`)
		}, ""},
		"styles by format": {"format_text", func(d map[string]any) {
			d["styles"] = map[string]any{"styles": []any{}}
		}, craftagent.ReasonLostFidelity},
		"numbering by a list": {"set_list", func(d map[string]any) {
			d["numbering"] = map[string]any{"nums": []any{1}}
			body(d)[1] = para("Second paragraph.", "props", `{"numbering":{"num":1,"level":0}}`)
		}, ""},
		"replace everywhere": {"replace_text", func(d map[string]any) {
			body(d)[1], body(d)[3] = para("Second section."), para("Keep chat sections.")
			d["parts"] = map[string]any{"1": "header"}
		}, ""},
		"a block changed kind": {"replace_text", func(d map[string]any) {
			body(d)[1] = map[string]any{"kind": "table", "rows": []any{}}
		}, craftagent.ReasonLostFidelity},
		"a paragraph inserted": {"insert_paragraph", func(d map[string]any) {
			b := body(d)
			d["body"] = append(append(append([]map[string]any{}, b[:2]...), para("Inserted.")), b[2:]...)
		}, ""},
		"inserted, the paragraph before keeps its text": {"insert_paragraph", func(d map[string]any) {
			b := body(d)
			d["body"] = append(append(append([]map[string]any{}, b[0], para("Second paragraph.", "mark", `{"bold":true}`)), para("Inserted.")), b[2:]...)
		}, ""},
		"inserted and another changed": {"insert_paragraph", func(d map[string]any) {
			b := body(d)
			d["body"] = append(append(append([]map[string]any{}, b[:2]...), para("Inserted.")), b[2], para("Changed."))
		}, craftagent.ReasonLostFidelity},
		"inserted twice": {"insert_paragraph", func(d map[string]any) {
			b := body(d)
			d["body"] = append(append(append([]map[string]any{}, b[:2]...), para("One."), para("Two.")), b[2:]...)
		}, craftagent.ReasonLostFidelity},
		"a table and the paragraph after it": {"insert_table", func(d map[string]any) {
			b := body(d)
			d["body"] = append(append(append([]map[string]any{}, b...), map[string]any{"kind": "table", "rows": []any{}}), para(""))
		}, ""},
		"a paragraph is no table": {"insert_table", func(d map[string]any) {
			b := body(d)
			d["body"] = append(append([]map[string]any{}, b...), para("x"))
		}, craftagent.ReasonLostFidelity},
	} {
		t.Run(name, func(t *testing.T) {
			before := raw(t, base())
			d := base()
			c.change(d)
			if got := reason(verify(c.tool, before, raw(t, d))); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
	if reason(verify("delete_everything", raw(t, base()), raw(t, base()))) != craftagent.ReasonUnknownTool {
		t.Fatal("a tool without rules verified")
	}
}

func TestCompareKeptReportsUnchangedAndLosses(t *testing.T) {
	before := raw(t, base())
	d := base()
	d["core"] = map[string]any{"revision": 9}
	same, losses, err := compareKept(before, raw(t, d))
	if err != nil || !same || len(losses) != 0 {
		t.Fatalf("only core changed: %v %v %v", same, losses, err)
	}
	d["passthrough"] = map[string]any{}
	same, losses, _ = compareKept(before, raw(t, d))
	if same || len(losses) != 1 || losses[0].Part != "passthrough:customXml/item1.xml" {
		t.Fatalf("%v %+v", same, losses)
	}
}

func TestPlansPlaceCommandsOnTheNamedParagraph(t *testing.T) {
	d := base()
	body(d)[3] = para("Žluťoučký kůň úpěl, kůň!")
	d["body"] = append(body(d), para("Tracked", "runs", `[{"len":7,"props":{"ins":0}}]`))
	m, err := parseModel(raw(t, d))
	if err != nil {
		t.Fatal(err)
	}
	commands := func(p plan) string {
		b, _ := json.Marshal(p.commands)
		return string(b)
	}
	// Engine offsets are UTF-8 bytes: the second "kůň" starts at byte 28.
	p, err := planFormat(m, json.RawMessage(`{"paragraph":3,"text":"kůň","occurrence":2,"bold":true,"underline":false}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := commands(p); got != `[{"command":"select.range","params":{"anchor":{"block":3,"off":28},"focus":{"block":3,"off":33}}},{"command":"format.set","params":{"props":{"bold":true,"underline":"none"}}}]` {
		t.Fatal(got)
	}
	for name, c := range map[string]struct {
		plan   func(*model, json.RawMessage) (plan, error)
		params string
		want   string
	}{
		"objects":           {planRewrite, `{"paragraph":2,"text":"x"}`, craftagent.ReasonInvalid},
		"tracked":           {planRewrite, `{"paragraph":4,"text":"x"}`, craftagent.ReasonInvalid},
		"past the end":      {planStyle, `{"paragraph":5,"style":"Normal"}`, craftagent.ReasonInvalid},
		"negative":          {planList, `{"paragraph":-1,"kind":"bullet"}`, craftagent.ReasonInvalid},
		"no such text":      {planFormat, `{"paragraph":3,"text":"pes","bold":true}`, craftagent.ReasonInvalid},
		"object character":  {planInsert, `{"after":1,"text":"a￼b"}`, craftagent.ReasonInvalid},
		"control character": {planReplace, `{"find":"a","replace":"b\u0007"}`, craftagent.ReasonInvalid},
		"extra field":       {planTable, `{"after":1,"rows":[["a"]],"style":"Fancy"}`, craftagent.ReasonInvalid},
		"bad list kind":     {planList, `{"paragraph":1,"kind":"roman"}`, craftagent.ReasonInvalid},
	} {
		if _, err := c.plan(m, json.RawMessage(c.params)); reason(err) != c.want {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The wrong tool is named with the right one, not with "do not work around it".
	_, err = planRewrite(m, json.RawMessage(`{"paragraph":2,"text":"x"}`))
	if r := craftagent.AsRefusal(err); r == nil || r.Retry != craftagent.RetryFix || !strings.Contains(r.Hint, "replace_text") || strings.Contains(r.Hint, "work around") {
		t.Fatalf("%+v", r)
	}
	p, err = planReplace(m, json.RawMessage(`{"find":"^p","replace":"$1"}`))
	if err != nil || !strings.Contains(commands(p), `"special":false`) {
		t.Fatalf("replace must be literal: %s %v", commands(p), err)
	}
	// The file has Table Grid but not the engine's default table style.
	p, err = planTable(m, json.RawMessage(`{"after":1,"rows":[["a","b"]]}`))
	if err != nil || !strings.Contains(commands(p), `"style":"TableGrid"`) || len(p.warnings) != 1 {
		t.Fatalf("%s %v", commands(p), err)
	}
	// Rewriting with the same text runs nothing.
	if p, err := planRewrite(m, json.RawMessage(`{"paragraph":1,"text":"Second paragraph."}`)); err != nil || len(p.commands) != 0 {
		t.Fatalf("%v %v", p, err)
	}
}

func TestEveryPolicyToolHasAnAdapterSpec(t *testing.T) {
	for _, pt := range craftagent.MustPolicy(App).Tools {
		spec, ok := tools[pt.Name]
		if !ok {
			t.Errorf("policy tool %s has no spec", pt.Name)
			continue
		}
		if (pt.Access == craftagent.AccessWrite) != (spec.plan != nil) {
			t.Errorf("%s: access %s but plan %v", pt.Name, pt.Access, spec.plan != nil)
		}
		if _, ok := mayChange[pt.Name]; pt.Access == craftagent.AccessWrite && !ok {
			t.Errorf("%s: no verification rule", pt.Name)
		}
		found := false
		for _, id := range spec.engine {
			found = found || id == pt.EngineName()
		}
		if !found {
			t.Errorf("%s: upstream %s is not among the commands it runs %v", pt.Name, pt.EngineName(), spec.engine)
		}
		if !json.Valid([]byte(spec.schema)) {
			t.Errorf("%s: schema", pt.Name)
		}
	}
	if len(tools) != len(craftagent.MustPolicy(App).Tools) {
		t.Errorf("adapter specs %d, policy tools %d", len(tools), len(craftagent.MustPolicy(App).Tools))
	}
}

// A document whose import left markup out (importDropped, recorded by the
// engine's convert) is not written by the agent: the refusal says why and
// which parts, before any engine runs, and read_document says so up front.
func TestTheAgentDoesNotWriteADocumentWhoseImportLeftMarkupOut(t *testing.T) {
	d := base()
	d["importDropped"] = []any{map[string]any{"part": "word/document.xml", "namespaces": []any{"urn:x-zz"}}}
	raw, _ := json.Marshal(d)
	a := &Adapter{} // no engine: the refusal comes first
	_, err := a.Write(t.Context(), craftagent.Document{Format: "docx"}, craftagent.Call{Tool: "replace_text", Params: json.RawMessage(`{"find":"brief","replace":"plan"}`)}, raw)
	var r *craftagent.Refusal
	if !errors.As(err, &r) || r.Reason != craftagent.ReasonLostFidelity {
		t.Fatalf("refusal %v", err)
	}
	detail, _ := json.Marshal(r.Detail)
	if !strings.Contains(string(detail), `"part":"word/document.xml"`) || !strings.Contains(string(detail), "urn:x-zz") {
		t.Fatalf("detail %s", detail)
	}
	out, err := readResult([]byte(`{"blocks":[{"index":0,"type":"para","text":"Project brief"}],"pages":1,"comments":0}`), readParams{Limit: 10}, []mooring.WordDroppedMarkup{{Part: "word/document.xml", Namespaces: []string{"urn:x-zz"}}}, nil, nil, false)
	if err != nil || !strings.Contains(string(out), `"writable":false`) || !strings.Contains(string(out), "urn:x-zz") {
		t.Fatalf("read %s %v", out, err)
	}
	// A whole import reads as before.
	out, _ = readResult([]byte(`{"blocks":[],"pages":1,"comments":0}`), readParams{Limit: 10}, nil, nil, nil, false)
	if strings.Contains(string(out), "writable") {
		t.Fatalf("read %s", out)
	}
	// importDropped is the import's record: no tool may change it.
	changed := base()
	changed["importDropped"] = []any{}
	if _, losses, err := compareKept(raw, mustJSON(t, changed)); err != nil || len(losses) == 0 {
		t.Fatalf("losses %v %v", losses, err)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// rewrite_paragraph with runs: one text per run, written back to front so each
// run keeps its formatting; anything else is refused before the engine.
func TestRewriteByRunsKeepsEachRunsPlace(t *testing.T) {
	d := doc(para("Plain bold end", "runs", `[{"len":6},{"len":5,"props":{"bold":true}},{"len":3}]`))
	raw, _ := json.Marshal(d)
	m, err := parseModel(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.body[0].runFormats(); len(got) != 3 || got[1]["text"] != "bold " {
		t.Fatalf("runs %+v", got)
	}
	pl, err := planRewrite(m, json.RawMessage(`{"paragraph":0,"runs":["Simple ","strong ","end"]}`))
	if err != nil {
		t.Fatal(err)
	}
	// Run 3 is the same, so only runs 2 then 1, from the back.
	if len(pl.commands) != 4 || !strings.Contains(string(pl.commands[0].params), `"off":6`) || !strings.Contains(string(pl.commands[1].params), `strong `) || !strings.Contains(string(pl.commands[3].params), `Simple `) {
		t.Fatalf("commands %+v", pl.commands)
	}
	for _, bad := range []string{`{"paragraph":0,"runs":["a","b"]}`, `{"paragraph":0,"runs":["a","","c"]}`, `{"paragraph":0,"text":"x","runs":["a","b","c"]}`, `{"paragraph":0}`} {
		var r *craftagent.Refusal
		if _, err := planRewrite(m, json.RawMessage(bad)); !errors.As(err, &r) || r.Reason != craftagent.ReasonInvalid {
			t.Errorf("%s: %v", bad, err)
		}
	}
	// One run only, or runs all formatted alike: nothing to list.
	one := doc(para("Same", "runs", `[{"len":2,"props":{"bold":true}},{"len":2,"props":{"bold":true}}]`))
	raw, _ = json.Marshal(one)
	m, _ = parseModel(raw)
	if m.body[0].runFormats() != nil {
		t.Fatal("alike runs listed")
	}
}

func TestParagraphNumberIncludesHeadingAndSkipsTableAcrossPages(t *testing.T) {
	out, err := readResult([]byte(`{"blocks":[{"index":0,"type":"paragraph","style":"Heading1","text":"Title"},{"index":1,"type":"table"},{"index":2,"type":"paragraph","text":"Body"}]}`), readParams{Start: 1, Limit: 2}, nil, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Blocks []struct {
			Index  int `json:"index"`
			Number int `json:"paragraph_number"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(out, &doc); err != nil || len(doc.Blocks) != 2 || doc.Blocks[0].Number != 0 || doc.Blocks[1].Index != 2 || doc.Blocks[1].Number != 2 {
		t.Fatalf("numbering %s: %v", out, err)
	}
}

func TestRewriteProtectsMixedFormatting(t *testing.T) {
	before := raw(t, doc(para("A bold", "runs", `[{"len":2},{"len":4,"props":{"bold":true}}]`)))
	m, err := parseModel(before)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := planRewrite(m, json.RawMessage(`{"paragraph":0,"text":"A word"}`)); reason(err) != craftagent.ReasonInvalid {
		t.Fatalf("plain rewrite: %v", err)
	}
	for _, test := range []struct {
		runs string
		want string
	}{
		{`[{"len":4},{"len":4,"props":{"bold":true}}]`, ""},
		{`[{"len":8}]`, craftagent.ReasonLostFidelity},
		{`[{"len":4},{"len":4,"props":{"italic":true}}]`, craftagent.ReasonLostFidelity},
	} {
		after := raw(t, doc(para("New word", "runs", test.runs)))
		if err := verify("rewrite_paragraph", before, after); reason(err) != test.want {
			t.Errorf("runs %s: %v", test.runs, err)
		}
	}
}

func TestRewriteNestedColour(t *testing.T) {
	before := raw(t, doc(para("A B", "runs", `[{"len":2},{"len":1,"props":{"italic":true,"color":{"Rgb":[31,78,121]}}}]`)))
	after := raw(t, doc(para("C D", "runs", `[{"len":2},{"len":1,"props":{"italic":true,"color":{"Rgb":[31,78,121]}}}]`)))
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, after, "", "  "); err != nil {
		t.Fatal(err)
	}
	if err := verify("rewrite_paragraph", before, pretty.Bytes()); err != nil {
		t.Fatal(err)
	}
	changed := bytes.Replace(pretty.Bytes(), []byte("121"), []byte("122"), 1)
	if err := verify("rewrite_paragraph", before, changed); reason(err) != craftagent.ReasonLostFidelity {
		t.Fatalf("changed colour: %v", err)
	}
}

func TestStartOnNewPageChangesOnlyTheNamedParagraph(t *testing.T) {
	on := json.RawMessage(`{"paragraph":1}`)
	set := func(i int, props string) func(map[string]any) {
		return func(d map[string]any) { body(d)[i]["props"] = json.RawMessage(props) }
	}
	for name, c := range map[string]struct {
		params string
		change func(map[string]any)
		want   string
	}{
		"set":                   {`{"paragraph":1}`, set(1, `{"pageBreakBefore":true}`), ""},
		"taken off":             {`{"paragraph":1,"enabled":false}`, set(1, `{"pageBreakBefore":false}`), ""},
		"not set":               {`{"paragraph":1}`, func(map[string]any) {}, craftagent.ReasonLostFidelity},
		"the opposite":          {`{"paragraph":1}`, set(1, `{"pageBreakBefore":false}`), craftagent.ReasonLostFidelity},
		"off but left out":      {`{"paragraph":1,"enabled":false}`, func(map[string]any) {}, craftagent.ReasonLostFidelity},
		"another paragraph":     {`{"paragraph":1}`, set(3, `{"pageBreakBefore":true}`), craftagent.ReasonLostFidelity},
		"another property also": {`{"paragraph":1}`, set(1, `{"pageBreakBefore":true,"align":"center"}`), craftagent.ReasonLostFidelity},
		"its text also": {`{"paragraph":1}`, func(d map[string]any) {
			body(d)[1] = para("Other.", "props", `{"pageBreakBefore":true}`)
		}, craftagent.ReasonLostFidelity},
		"another paragraph also": {`{"paragraph":1}`, func(d map[string]any) {
			set(1, `{"pageBreakBefore":true}`)(d)
			body(d)[3] = para("Changed.")
		}, craftagent.ReasonLostFidelity},
		"a paragraph more": {`{"paragraph":1}`, func(d map[string]any) {
			set(1, `{"pageBreakBefore":true}`)(d)
			d["body"] = append(body(d), para(""))
		}, craftagent.ReasonLostFidelity},
		"a style also": {`{"paragraph":1}`, func(d map[string]any) {
			set(1, `{"pageBreakBefore":true}`)(d)
			d["styles"] = map[string]any{"styles": []any{}}
		}, craftagent.ReasonLostFidelity},
	} {
		t.Run(name, func(t *testing.T) {
			d := base()
			c.change(d)
			err := (&Adapter{}).Verify(t.Context(), craftagent.Document{}, craftagent.Tool{Name: "start_on_new_page"},
				craftagent.Call{Params: json.RawMessage(c.params)}, raw(t, base()), raw(t, d))
			if got := reason(err); got != c.want {
				t.Fatalf("got %q, want %q: %v", got, c.want, err)
			}
		})
	}

	m, err := parseModel(raw(t, base()))
	if err != nil {
		t.Fatal(err)
	}
	p, err := planNewPage(m, on)
	if got, _ := json.Marshal(p.commands); err != nil || string(got) != `[{"command":"caret.set","params":{"pos":{"block":1,"off":0}}},{"command":"para.pageBreakBefore","params":{"value":true}}]` {
		t.Fatalf("%s %v", got, err)
	}
	m.body = append(m.body, block{Kind: "table"})
	for name, params := range map[string]string{
		"no paragraph":  `{}`,
		"past the end":  `{"paragraph":99}`,
		"in a table":    `{"paragraph":` + strconv.Itoa(len(m.body)-1) + `}`,
		"extra field":   `{"paragraph":1,"cell":2}`,
		"no true value": `{"paragraph":1,"enabled":"yes"}`,
	} {
		if _, err := planNewPage(m, json.RawMessage(params)); reason(err) != craftagent.ReasonInvalid {
			t.Errorf("%s: %v", name, err)
		}
	}
}
