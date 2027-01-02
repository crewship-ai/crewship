package orchestrator

import (
	"strconv"
	"testing"
	"time"
)

func collectRetryEvents(parse func(EventHandler)) []AgentEvent {
	var got []AgentEvent
	parse(func(e AgentEvent) { got = append(got, e) })
	return got
}

func lastModelRetry(t *testing.T, got []AgentEvent) map[string]interface{} {
	t.Helper()
	var found []AgentEvent
	for _, e := range got {
		if e.Type == ModelRetryEventType {
			found = append(found, e)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want exactly one model_retry event, got %d in %+v", len(found), got)
	}
	meta, ok := found[0].Metadata.(map[string]interface{})
	if !ok {
		t.Fatalf("model_retry metadata is %T", found[0].Metadata)
	}
	return meta
}

// Claude Code reports every field; all of them reach the normalised event.
func TestModelRetry_Claude_AllFields(t *testing.T) {
	line := []byte(`{"type":"system","subtype":"api_retry","attempt":2,"max_retries":5,"retry_delay_ms":4000,"error_status":503,"error":"overloaded"}`)
	before := time.Now()
	got := collectRetryEvents(func(h EventHandler) { parseClaudeCodeStreamJSON(line, h) })
	if got[0].Type != "system" {
		t.Fatalf("the runtime's own system event must stay first: %+v", got)
	}
	meta := lastModelRetry(t, got)
	if meta["runtime"] != "claude_code" || meta["attempt"] != 2 || meta["max_attempts"] != 5 ||
		meta["delay_ms"] != int64(4000) || meta["status"] != 503 || meta["reason"] != "overloaded" {
		t.Fatalf("normalised fields wrong: %+v", meta)
	}
	retryAt, err := time.Parse(time.RFC3339Nano, meta["retry_at"].(string))
	if err != nil {
		t.Fatalf("retry_at: %v", err)
	}
	if d := retryAt.Sub(before); d < 3900*time.Millisecond || d > 6*time.Second {
		t.Fatalf("retry_at not about 4 s ahead: %v", d)
	}
}

// No HTTP response at all: error_status is null and no_response carries the
// wait. The reason says the API could not be reached.
func TestModelRetry_Claude_NoResponse(t *testing.T) {
	line := []byte(`{"type":"system","subtype":"api_retry","attempt":1,"max_retries":10,"error_status":null,"no_response":{"waited_ms":30000,"retry_wait_ms":2000}}`)
	meta := lastModelRetry(t, collectRetryEvents(func(h EventHandler) { parseClaudeCodeStreamJSON(line, h) }))
	if meta["status"] != 0 || meta["reason"] != "no_response" || meta["delay_ms"] != int64(2000) {
		t.Fatalf("no-response retry wrong: %+v", meta)
	}
}

// Codex says only "Reconnecting... n/m"; attempt and maximum are parsed, the
// wait stays unknown.
func TestModelRetry_Codex_AttemptAndMax(t *testing.T) {
	line := []byte(`{"type":"error","message":"Reconnecting... 2/5 (unexpected status 503 Service Unavailable)"}`)
	got := collectRetryEvents(func(h EventHandler) { parseCodexStreamJSON(line, h) })
	if got[0].Type != "system" {
		t.Fatalf("the codex_reconnecting system event must stay first: %+v", got)
	}
	meta := lastModelRetry(t, got)
	if meta["runtime"] != "codex" || meta["attempt"] != 2 || meta["max_attempts"] != 5 ||
		meta["status"] != 503 || meta["reason"] != "server_error" {
		t.Fatalf("codex retry wrong: %+v", meta)
	}
	if _, ok := meta["delay_ms"]; ok {
		t.Fatalf("codex reports no delay; none may be invented: %+v", meta)
	}
}

func TestModelRetry_Codex_PlainReconnect(t *testing.T) {
	line := []byte(`{"type":"error","message":"Reconnecting… 1/4"}`)
	meta := lastModelRetry(t, collectRetryEvents(func(h EventHandler) { parseCodexStreamJSON(line, h) }))
	if meta["attempt"] != 1 || meta["max_attempts"] != 4 || meta["status"] != 0 || meta["reason"] != "reconnecting" {
		t.Fatalf("plain reconnect wrong: %+v", meta)
	}
}

// A non-retry Codex error is never reported as a retry.
func TestModelRetry_Codex_FatalErrorIsNotRetry(t *testing.T) {
	line := []byte(`{"type":"error","message":"authentication failed"}`)
	for _, e := range collectRetryEvents(func(h EventHandler) { parseCodexStreamJSON(line, h) }) {
		if e.Type == ModelRetryEventType {
			t.Fatalf("fatal error reported as retry: %+v", e)
		}
	}
}

// OpenCode `retry` used to fall into the default branch and lose attempt and
// nextRetryAt. Both now reach the system event and the normalised one.
func TestModelRetry_OpenCode_RetryEnvelope(t *testing.T) {
	next := time.Now().Add(4 * time.Second).UnixMilli()
	line := []byte(`{"type":"retry","sessionID":"s1","attempt":2,"nextRetryAt":` + strconv.FormatInt(next, 10) + `,"error":{"name":"APIError","data":{"message":"Overloaded","statusCode":529}}}`)
	got := collectRetryEvents(func(h EventHandler) { newOpenCodeStreamParser().parseLine(line, h) })
	if len(got) != 2 || got[0].Type != "system" {
		t.Fatalf("want system + model_retry, got %+v", got)
	}
	sys := got[0].Metadata.(map[string]interface{})
	if sys["subtype"] != "retry" || sys["attempt"] != 2 || sys["next_retry_at"] == nil {
		t.Fatalf("system retry event lost fields: %+v", sys)
	}
	meta := lastModelRetry(t, got)
	if meta["runtime"] != "opencode" || meta["attempt"] != 2 || meta["max_attempts"] != 0 ||
		meta["status"] != 529 || meta["reason"] != "overloaded" {
		t.Fatalf("opencode retry wrong: %+v", meta)
	}
	if d, _ := meta["delay_ms"].(int64); d < 3000 || d > 4100 {
		t.Fatalf("delay_ms not derived from nextRetryAt: %+v", meta)
	}
}

// The v2 parser (delta text) handles retry the same way.
func TestModelRetry_OpenCodeV2_RFC3339AndStringError(t *testing.T) {
	at := time.Now().Add(10 * time.Second).UTC().Format(time.RFC3339Nano)
	line := []byte(`{"type":"retry","attempt":3,"nextRetryAt":"` + at + `","error":"fetch failed"}`)
	meta := lastModelRetry(t, collectRetryEvents(func(h EventHandler) { newOpenCodeV2StreamParser().parseLine(line, h) }))
	if meta["attempt"] != 3 || meta["reason"] != "unreachable" || meta["retry_at"] == nil {
		t.Fatalf("v2 retry wrong: %+v", meta)
	}
}
