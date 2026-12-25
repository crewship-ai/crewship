package wordcraft

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

func blockBase() map[string]any {
	d := base()
	d["styles"] = map[string]any{"styles": []any{
		map[string]any{"id": "Normal", "name": "Normal", "kind": "paragraph"},
		map[string]any{"id": "Heading1", "name": "Heading 1", "kind": "paragraph"},
		map[string]any{"id": "Title", "name": "Title", "kind": "paragraph"},
	}}
	d["numbering"] = map[string]any{"abstracts": []any{}, "nums": []any{}}
	return d
}

// inserted is the base with the request's blocks after paragraph 1, as the
// engine writes them.
func inserted() map[string]any {
	d := blockBase()
	d["numbering"] = map[string]any{
		"abstracts": []any{map[string]any{"id": 0, "levels": []any{map[string]any{"format": "decimal"}}}},
		"nums":      []any{map[string]any{"id": 1, "abstract": 0}},
	}
	cell := func(s string) any { return map[string]any{"blocks": []any{para(s)}} }
	b := body(d)
	d["body"] = append(append(append([]map[string]any{}, b[:2]...),
		para("Scope", "props", `{"style":"Heading1","pageBreakBefore":true}`),
		para("one", "props", `{"style":"ListParagraph","numbering":{"num":1,"level":0}}`),
		para("two", "props", `{"style":"ListParagraph","numbering":{"num":1,"level":0}}`),
		map[string]any{"kind": "table", "rows": []any{map[string]any{"cells": []any{cell("A"), cell("B")}}}},
		para("After", "props", `{"align":"center"}`),
	), b[2:]...)
	return d
}

const blocksRequest = `{"after":1,"blocks":[{"text":"Scope","style":"heading 1","new_page":true},{"items":["one","two"],"numbered":true},{"rows":[["A","B"]]},{"text":"After","align":"center"}]}`

func TestInsertBlocksSavesOnlyWhatWasAskedFor(t *testing.T) {
	at := func(i int, key string, value any) func(map[string]any) {
		return func(d map[string]any) { body(d)[i][key] = value }
	}
	for name, c := range map[string]struct {
		change func(map[string]any)
		want   string
	}{
		"as asked":                  {func(map[string]any) {}, ""},
		"the mark before it":        {at(1, "mark", json.RawMessage(`{"bold":true}`)), ""},
		"text corrected":            {at(3, "text", "One"), craftagent.ReasonLostFidelity},
		"the wrong style":           {at(2, "props", json.RawMessage(`{"style":"Title","pageBreakBefore":true}`)), craftagent.ReasonLostFidelity},
		"no new page":               {at(2, "props", json.RawMessage(`{"style":"Heading1"}`)), craftagent.ReasonLostFidelity},
		"a new page nobody wanted":  {at(6, "props", json.RawMessage(`{"align":"center","pageBreakBefore":true}`)), craftagent.ReasonLostFidelity},
		"not aligned":               {at(6, "props", json.RawMessage(`{}`)), craftagent.ReasonLostFidelity},
		"not in the list":           {at(4, "props", json.RawMessage(`{"style":"ListParagraph"}`)), craftagent.ReasonLostFidelity},
		"a list split in two":       {at(4, "props", json.RawMessage(`{"numbering":{"num":2,"level":0}}`)), craftagent.ReasonLostFidelity},
		"a cell differs":            {at(5, "rows", []any{map[string]any{"cells": []any{map[string]any{"blocks": []any{para("A")}}, map[string]any{"blocks": []any{para("X")}}}}}), craftagent.ReasonLostFidelity},
		"the paragraph before":      {at(1, "text", "Second paragraph!"), craftagent.ReasonLostFidelity},
		"the formatting before":     {at(1, "props", json.RawMessage(`{"align":"center"}`)), craftagent.ReasonLostFidelity},
		"the text after":            {func(d map[string]any) { body(d)[len(body(d))-1]["text"] = "Changed." }, craftagent.ReasonLostFidelity},
		"a paragraph too many":      {func(d map[string]any) { d["body"] = append(body(d), para("")) }, craftagent.ReasonLostFidelity},
		"a paragraph of the person": {func(d map[string]any) { d["body"] = append(body(d)[:7:7], body(d)[8:]...) }, craftagent.ReasonLostFidelity},
		"a new style": {func(d map[string]any) {
			s := d["styles"].(map[string]any)
			s["styles"] = append(s["styles"].([]any), map[string]any{"id": "ListParagraph", "kind": "paragraph"})
		}, ""},
		"a style changed": {func(d map[string]any) {
			d["styles"].(map[string]any)["styles"].([]any)[0].(map[string]any)["name"] = "Body"
		}, craftagent.ReasonLostFidelity},
		"a style lost": {func(d map[string]any) {
			s := d["styles"].(map[string]any)
			s["styles"] = s["styles"].([]any)[:2]
		}, craftagent.ReasonLostFidelity},
		"bullets for numbers": {func(d map[string]any) {
			d["numbering"].(map[string]any)["abstracts"] = []any{map[string]any{"id": 0, "levels": []any{map[string]any{"format": "bullet"}}}}
		}, craftagent.ReasonLostFidelity},
		"settings": {func(d map[string]any) { d["settings"] = map[string]any{"zoom": 90} }, craftagent.ReasonLostFidelity},
	} {
		t.Run(name, func(t *testing.T) {
			d := inserted()
			c.change(d)
			err := (&Adapter{}).Verify(t.Context(), craftagent.Document{}, craftagent.Tool{Name: "insert_blocks"},
				craftagent.Call{Params: json.RawMessage(blocksRequest)}, raw(t, blockBase()), raw(t, d))
			if got := reason(err); got != c.want {
				t.Fatalf("got %q, want %q: %v", got, c.want, err)
			}
		})
	}
}

func TestInsertBlocksNamesWhatIsWrong(t *testing.T) {
	m, err := parseModel(raw(t, blockBase()))
	if err != nil {
		t.Fatal(err)
	}
	for params, want := range map[string]string{
		`{"after":1,"blocks":[],"page_number":"middle"}`:                                 "page_number is",
		`{"after":1,"blocks":[],"page_header":"a\nb"}`:                                   "single line",
		`{"after":1,"blocks":[{"rows":[["a","b"]],"columns":["right"]}]}`:                "one alignment for each column",
		`{"after":1,"blocks":[{"rows":[["a"]],"columns":["top"]}]}`:                      "columns are left",
		`{"after":1,"blocks":[{"text":"a","columns":["right"]}]}`:                        "block 0: numbered",
		`{"after":1,"blocks":[]}`:                                                        "1 to 100 blocks",
		`{"after":99,"blocks":[{"text":"a"}]}`:                                           "no paragraph 99",
		`{"after":1,"blocks":[{"text":"a"},{}]}`:                                         "block 1: give exactly one",
		`{"after":1,"blocks":[{"text":"a","rows":[["b"]]}]}`:                             "block 0: give exactly one",
		`{"after":1,"blocks":[{"text":"a\nb"}]}`:                                         "block 0: text is a single line",
		`{"after":1,"blocks":[{"items":["a"],"style":"Title"}]}`:                         "block 0: style",
		`{"after":1,"blocks":[{"text":"a","numbered":true}]}`:                            "block 0: numbered",
		`{"after":1,"blocks":[{"text":"a","align":"middle"}]}`:                           "block 0: align",
		`{"after":1,"blocks":[{"rows":[["a"]]},{"rows":[["b"]]}]}`:                       "block 1: put a paragraph",
		`{"after":1,"blocks":[{"rows":[["a","b"],["c"]]}]}`:                              "every row",
		`{"after":1,"blocks":[{"text":"a","style":"` + strings.Repeat("s", 200) + `"}]}`: "block 0: style",
	} {
		_, err := planBlocks(m, json.RawMessage(params))
		r := craftagent.AsRefusal(err)
		if err == nil || r.Reason != craftagent.ReasonInvalid {
			t.Errorf("%s: %v", params, err)
			continue
		}
		if detail, _ := json.Marshal(r.Detail); !strings.Contains(string(detail), want) {
			t.Errorf("%s: %s, want %q", params, detail, want)
		}
	}
	long, _ := json.Marshal(map[string]any{"after": 1, "blocks": []any{map[string]any{"items": make401()}}})
	if _, err := planBlocks(m, long); reason(err) != craftagent.ReasonTooLarge {
		t.Errorf("401 paragraphs: %v", err)
	}
}

func make401() []string {
	out := make([]string, maxBlockParagraphs+1)
	for i := range out {
		out[i] = "item"
	}
	return out
}

func TestStyleNamesTheAgentMayUse(t *testing.T) {
	d := blockBase()
	s := d["styles"].(map[string]any)
	s["styles"] = append(s["styles"].([]any), map[string]any{"id": "Citt", "name": "Citát", "kind": "paragraph"})
	m, err := parseModel(raw(t, d))
	if err != nil {
		t.Fatal(err)
	}
	for named, want := range map[string]string{"Title": "Title", "title": "Title", "Heading 1": "Heading 1", "heading1": "Heading1",
		"Název": "Title", "Nadpis 1": "Heading 1", "nadpis 2": "Heading 2", "Normální": "Normal",
		"Citát": "Citát", // the document's own style wins
		"Moje":  "Moje"} {
		if got := m.styleName(named); got != want {
			t.Errorf("%s: %s, want %s", named, got, want)
		}
	}
	if err := m.unknownStyle([]string{"Title", "Heading 1"}); err != nil {
		t.Error(err)
	}
	r := craftagent.AsRefusal(m.unknownStyle([]string{"Title", "Moje"}))
	if detail, _ := json.Marshal(r.Detail); r.Reason != craftagent.ReasonInvalid || !strings.Contains(string(detail), "Moje") || !strings.Contains(string(detail), `"Citát"`) {
		t.Errorf("%s %s", r.Reason, detail)
	}
}

// The answer places every block where verifyBlocks looked for it, says nothing
// of the text and stays short.
func TestInsertBlocksSaysWhatIsStored(t *testing.T) {
	m, err := parseModel(raw(t, blockBase()))
	if err != nil {
		t.Fatal(err)
	}
	stored := func(params string) (string, map[string]any) {
		t.Helper()
		p, err := planBlocks(m, json.RawMessage(params))
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := json.Unmarshal(p.stored, &out); err != nil || out["checked"] == nil {
			t.Fatalf("%s: %v", p.stored, err)
		}
		delete(out, "checked")
		rest, _ := json.Marshal(out)
		return string(rest), out
	}
	if got, _ := stored(blocksRequest); got != `{"first":2,"last":6,"lists":[{"first":3,"items":2,"numbered":true}],"new_page":[2],"styles":{"Heading1":1,"Normal":1},"tables":[{"columns":2,"index":5,"rows":1}]}` {
		t.Error(got)
	}
	if got, _ := stored(`{"after":1,"blocks":[{"items":["a"]},{"items":["b","c"]},{"rows":[["x"]]}]}`); got != `{"first":2,"last":6,"lists":[{"first":2,"items":1},{"first":3,"items":2}],"tables":[{"columns":1,"index":5,"rows":1}]}` {
		t.Error(got)
	}
	var many []any
	for i := range maxBlocks / 2 {
		many = append(many, map[string]any{"text": "a", "new_page": true, "style": strings.Repeat("s", 60) + strconv.Itoa(i)}, map[string]any{"rows": [][]string{{"a"}}})
	}
	long, _ := json.Marshal(map[string]any{"after": 1, "blocks": many})
	p, err := planBlocks(m, long)
	if err != nil || len(p.stored) > maxStoredBytes || !strings.Contains(string(p.stored), `"styles_count":50`) || !strings.Contains(string(p.stored), `"tables_count":50`) {
		t.Errorf("%d bytes: %s %v", len(p.stored), p.stored, err)
	}
}

// paged is a base with the engine's own page properties, and what the engine makes of a request for all three.
func paged() (map[string]any, map[string]any) {
	section := func(header, footer any) map[string]any {
		return map[string]any{"pageW": 595.3, "headers": map[string]any{"default": header, "first": nil, "even": nil}, "footers": map[string]any{"default": footer, "first": nil, "even": nil}}
	}
	was, now := blockBase(), blockBase()
	was["lastSection"], was["parts"] = section(nil, nil), map[string]any{"1": map[string]any{"kind": "comment"}}
	number := para("\ufffc", "props", `{"style":"Footer","align":"right"}`, "objects", `[{"type":"field","instr":"PAGE","result":"1"}]`)
	now["lastSection"] = section(2, 3)
	now["parts"] = map[string]any{"1": map[string]any{"kind": "comment"}, "2": map[string]any{"kind": "header", "blocks": []any{para("Nahoře")}},
		"3": map[string]any{"kind": "footer", "blocks": []any{para("Dole"), number}}}
	return was, now
}

func TestInsertBlocksSetsThePageAskedForAndNoOther(t *testing.T) {
	const request = `{"after":1,"blocks":[],"page_header":"Nahoře","page_footer":"Dole","page_number":"right"}`
	check := func(params string, was, now map[string]any) error {
		return (&Adapter{}).Verify(t.Context(), craftagent.Document{}, craftagent.Tool{Name: "insert_blocks"}, craftagent.Call{Params: json.RawMessage(params)}, raw(t, was), raw(t, now))
	}
	part := func(d map[string]any, id string) map[string]any {
		return d["parts"].(map[string]any)[id].(map[string]any)
	}
	for name, c := range map[string]struct {
		change func(map[string]any)
		want   string
	}{
		"as asked":         {func(map[string]any) {}, ""},
		"another text":     {func(d map[string]any) { part(d, "2")["blocks"] = []any{para("Jinak")} }, craftagent.ReasonLostFidelity},
		"no number":        {func(d map[string]any) { part(d, "3")["blocks"] = []any{para("Dole")} }, craftagent.ReasonLostFidelity},
		"a comment lost":   {func(d map[string]any) { delete(d["parts"].(map[string]any), "1") }, craftagent.ReasonLostFidelity},
		"a part too many":  {func(d map[string]any) { d["parts"].(map[string]any)["9"] = map[string]any{"kind": "footer"} }, craftagent.ReasonLostFidelity},
		"the page resized": {func(d map[string]any) { d["lastSection"].(map[string]any)["pageW"] = 100 }, craftagent.ReasonLostFidelity},
	} {
		was, now := paged()
		c.change(now)
		if got := reason(check(request, was, now)); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	was, now := paged()
	if got := reason(check(`{"after":1,"blocks":[],"page_header":"Nahoře"}`, was, now)); got != craftagent.ReasonLostFidelity {
		t.Errorf("a footer nobody asked for: %q", got)
	}
	// What the document has is not written over.
	if got := reason(check(request, now, now)); got != craftagent.ReasonInvalid {
		t.Errorf("a second header: %q", got)
	}
	m, err := parseModel(raw(t, was))
	if err != nil {
		t.Fatal(err)
	}
	p, err := planBlocks(m, json.RawMessage(request))
	if err != nil || len(p.commands) != 3 || !strings.Contains(string(p.stored), `"page":{"footer":true,"header":true,"number":true}`) {
		t.Errorf("%+v %s %v", p.commands, p.stored, err)
	}
	body(was)[0]["section"] = map[string]any{"pageW": 100}
	if got := reason(check(request, was, now)); got != craftagent.ReasonInvalid {
		t.Errorf("several sections: %q", got)
	}
}

func TestAlignedColumnsAreCompared(t *testing.T) {
	request := strings.Replace(blocksRequest, `[["A","B"]]`, `[["A","B"]],"columns":["left","right"]`, 1)
	for align, want := range map[string]string{"right": "", "": craftagent.ReasonLostFidelity, "center": craftagent.ReasonLostFidelity} {
		d := inserted()
		body(d)[5]["rows"] = []any{map[string]any{"cells": []any{map[string]any{"blocks": []any{para("A")}}, map[string]any{"blocks": []any{para("B", "props", `{"align":"`+align+`"}`)}}}}}
		err := (&Adapter{}).Verify(t.Context(), craftagent.Document{}, craftagent.Tool{Name: "insert_blocks"}, craftagent.Call{Params: json.RawMessage(request)}, raw(t, blockBase()), raw(t, d))
		if got := reason(err); got != want {
			t.Errorf("%q: %q, want %q", align, got, want)
		}
	}
}

// The start of a new document has to show insert_blocks, whatever is
// added to its schema.
func TestInsertBlocksFitsTheStart(t *testing.T) {
	spec := tools["insert_blocks"]
	if !craftagent.StartFits(App, craftagent.EngineTool{Name: "insert_blocks", Description: spec.description, InputSchema: json.RawMessage(spec.schema)}) {
		t.Errorf("%d bytes of schema leave insert_blocks out", len(spec.schema)+len(spec.description))
	}
}
