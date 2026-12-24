package orchestrator

import (
	"fmt"
	"strings"
	"testing"
)

// Claude Code asks the model again by itself when a reply breaks off
// mid-stream. What it had started to describe is described again under a new
// ID, so the finished run is complete. A call it really made still needs its
// result, with or without a retry.
func TestClaudeStreamRetryAfterACutOffReply(t *testing.T) {
	start := func(id string) string {
		return fmt.Sprintf(`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":%q,"name":"write","input":{}}}}`, id)
	}
	call := func(id string) string {
		return fmt.Sprintf(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":%q,"name":"write","input":{}}]}}`, id)
	}
	result := func(id string) string {
		return fmt.Sprintf(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":"ok"}]}}`, id)
	}
	text := func(s string) string {
		return fmt.Sprintf(`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%q}}}`, s)
	}
	said := func(s string) string {
		return fmt.Sprintf(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":%q}]}}`, s)
	}
	const (
		begin = `{"type":"stream_event","event":{"type":"message_start"}}`
		stop  = `{"type":"stream_event","event":{"type":"message_stop"}}`
		retry = `{"type":"system","subtype":"api_retry","attempt":1,"max_retries":10,"retry_delay_ms":597,"error_status":null,"error":"unknown"}`
	)
	sub := func(line string) string { return `{"parent_tool_use_id":"task",` + line[1:] }
	for name, tc := range map[string]struct {
		lines      []string
		incomplete bool
	}{
		"call cut off and made again":        {[]string{begin, start("a"), stop, retry, begin, start("b"), call("b"), stop, result("b")}, false},
		"text cut off and written again":     {[]string{begin, text("The boat "), stop, retry, begin, text("The boat list."), said("The boat list."), stop}, false},
		"call cut off, no retry":             {[]string{begin, start("a"), stop, begin, start("b"), call("b"), stop, result("b")}, true},
		"made call lost its result":          {[]string{begin, start("a"), call("a"), stop, retry, begin, start("b"), call("b"), stop, result("b")}, true},
		"late call after the retry":          {[]string{begin, start("a"), retry, call("a"), stop}, true},
		"late call and result":               {[]string{begin, start("a"), retry, call("a"), stop, result("a")}, false},
		"call cut off in the second message": {[]string{begin, start("a"), stop, retry, begin, start("b"), stop}, true},
		"lost in an earlier reply":           {[]string{begin, start("a"), stop, begin, start("b"), stop, retry, begin, start("c"), call("c"), stop, result("c")}, true},
		"cut off twice":                      {[]string{begin, start("a"), stop, retry, begin, start("b"), stop, retry, begin, start("c"), call("c"), stop, result("c")}, false},
		"result without its call":            {[]string{begin, start("a"), stop, retry, begin, start("b"), call("b"), stop, result("b"), result("a")}, true},
		"a subagent's own lost call":         {[]string{begin, start("task"), call("task"), stop, sub(begin), sub(start("a")), sub(stop), retry, sub(begin), sub(start("b")), sub(call("b")), sub(stop), sub(result("b")), result("task")}, true},
		"retry beside a running subagent":    {[]string{begin, start("task"), call("task"), stop, sub(begin), sub(start("b")), begin, start("a"), stop, retry, sub(call("b")), sub(result("b")), result("task")}, true},
		"lost in a subagent that ended":      {[]string{begin, start("task"), call("task"), stop, sub(begin), sub(start("a")), sub(stop), result("task"), begin, start("b"), stop, retry, begin, start("c"), call("c"), stop, result("c")}, true},
		"cut off after a subagent ended":     {[]string{begin, start("task"), call("task"), stop, sub(begin), sub(start("a")), sub(call("a")), sub(stop), sub(result("a")), result("task"), begin, start("b"), stop, retry, begin, start("c"), call("c"), stop, result("c")}, false},
	} {
		t.Run(name, func(t *testing.T) {
			state, broken, shown := newClaudeStreamState(), false, ""
			for _, line := range tc.lines {
				state.parse([]byte(line), func(e AgentEvent) {
					broken = broken || e.Type == "audit_incomplete"
					if e.Type == "text" {
						shown += e.Content
					}
				})
			}
			if got := broken || state.hasUnfinishedTool(); got != tc.incomplete {
				t.Fatalf("incomplete = %v, want %v", got, tc.incomplete)
			}
			if strings.HasPrefix(name, "text") && !strings.HasSuffix(shown, "The boat list.") {
				t.Fatalf("text shown: %q", shown)
			}
		})
	}
}
