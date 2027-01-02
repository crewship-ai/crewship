package orchestrator

import (
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func TestCodexWebSearchInputs(t *testing.T) {
	for _, tc := range []struct{ name, fields, input, result string }{
		{"null args", `"args":null,"query":"notes"`, `{"query":"notes"}`, "Searched: notes"},
		{"invalid args", `"args":"ignored","query":"notes"`, `{"query":"notes"}`, "Searched: notes"},
		{"single", `"action":{"type":"search","queries":[" ","notes"]}`, `{"query":"notes"}`, "Searched: notes"},
		{"direct wins", `"args":{"query":"ignored"},"query":"notes"`, `{"query":"notes"}`, "Searched: notes"},
		{"legacy", `"args":{"query":"notes","other":"ignored"}`, `{"query":"notes"}`, "Searched: notes"},
		{"search", `"query":"","action":{"type":"search","query":"notes","url":"ignored"}`, `{"query":"notes"}`, "Searched: notes"},
		{"list", `"action":{"type":"search","queries":["one","two"]}`, `{"queries":["one","two"]}`, "Searched: one\nSearched: two"},
		{"missing", `"aggregated_output":"ignored"`, "null", ""},
		{"blank", `"query":"  ","args":{}`, "null", ""},
		{"invalid", `"query":42,"args":["ignored"]`, "null", ""},
		{"invalid list", `"action":{"type":"search","queries":["ignored",42]}`, "null", ""},
		{"open", `"action":{"type":"open_page","url":"ignored"},"query":"ignored"`, "null", ""},
		{"find", `"action":{"type":"find_in_page","pattern":"ignored","url":"ignored"}`, "null", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := func(phase string) string {
				return `{"type":"item.` + phase + `","item":{"type":"web_search","id":"a",` + tc.fields + `}}`
			}
			events, _, _ := replayCodex(t, line("started"), line("updated"), line("completed"))
			if len(events) != 2 || events[0].Type != "tool_call" || events[1].Type != "tool_result" {
				t.Fatalf("expected one pair, got %d events", len(events))
			}
			input, err := json.Marshal(metaMap(events[0])["input"])
			if err != nil || string(input) != tc.input || events[1].Content != tc.result {
				t.Errorf("input %s, result %q", input, events[1].Content)
			}
		})
	}
}

func TestCodexWebSearchParallelLateQuery(t *testing.T) {
	events, spans, _ := replayCodex(t,
		`{"type":"item.started","item":{"type":"web_search","id":"a"}}`,
		`{"type":"item.started","item":{"type":"web_search","id":"b"}}`,
		`{"type":"item.completed","item":{"type":"web_search","id":"b","args":{"query":"late notes"}}}`,
		`{"type":"item.completed","item":{"type":"web_search","id":"a"}}`)
	if len(events) != 4 || len(spans) != 2 || spans[0].Status != "ok" || spans[1].Status != "ok" {
		t.Fatal("expected two complete spans")
	}
	for i, id := range []string{"a", "b"} {
		call, result := events[i], events[3-i]
		if call.Type != "tool_call" || metaMap(call)["tool_id"] != id || metaMap(call)["input"] != nil || result.Type != "tool_result" || metaMap(result)["tool_use_id"] != id {
			t.Fatal("unpaired search")
		}
	}
	raw, err := json.Marshal(spans)
	if err != nil || strings.Contains(string(raw), "late notes") || events[2].Content != "Searched: late notes" || events[3].Content != "" {
		t.Fatal("late query missing or copied outside its result")
	}
}

func TestCodexWebSearchScrub(t *testing.T) {
	var logs strings.Builder
	o := &Orchestrator{logger: slog.New(slog.NewTextHandler(&logs, nil))}
	var got []AgentEvent
	wrapped, flush := o.wrapScrubHandler(func(e AgentEvent) {
		if strings.HasPrefix(e.Type, "tool_") {
			got = append(got, e)
		}
	}, []string{"synthetic-value-123"})
	for _, line := range []string{
		`{"type":"item.started","item":{"id":"a","type":"web_search","args":{"query":"notes synthetic-value-123","extra":"unrelated"}}}`,
		`{"type":"item.completed","item":{"id":"a","type":"web_search"}}`,
		`{"type":"item.started","item":{"id":"b","type":"web_search"}}`,
		`{"type":"item.completed","item":{"id":"b","type":"web_search","action":{"type":"search","queries":["notes","synthetic-value-123"]}}}`,
	} {
		parseCodexStreamJSON([]byte(line), wrapped)
	}
	flush()
	if len(got) != 4 {
		t.Fatal("expected two pairs")
	}
	raw, err := json.Marshal(got)
	output := string(raw) + logs.String()
	if err != nil || strings.Contains(output, "synthetic-value-123") || strings.Contains(output, "unrelated") || strings.Contains(logs.String(), "notes") {
		t.Fatal("unexpected search data in output or logs")
	}
	for _, e := range []AgentEvent{got[0], got[3]} {
		raw, err := json.Marshal(e)
		if err != nil || !strings.Contains(string(raw), "notes") || !strings.Contains(string(raw), redactionMarker) {
			t.Fatal("expected scrubbed search")
		}
	}
}
