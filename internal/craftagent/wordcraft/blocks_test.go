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
