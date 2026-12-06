package sidecar

import (
	"encoding/json"
	"strings"
	"testing"
)

// A real 2026-07-28 client (Claude Code) validates tools/list's cacheScope as
// "public" or "private" and drops the whole list otherwise. The gateway answers
// tools/list itself, bypassing the SDK's normalization, so it must fill the
// field. Found on dev1: Claude Code connected but listed no tools.
func TestMCPGatewayV1_ToolsListCarriesValidCacheScope(t *testing.T) {
	for _, tc := range []struct {
		name    string
		granted bool
	}{{"granted", true}, {"not granted", false}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newGatewayHarness(t)
			up := newFakeMCPUpstream(t, eraModern, true)
			if tc.granted {
				h.authority.set("agent-a", bearerSpec("srv-1", up))
			} else {
				h.authority.set("agent-a")
			}
			tok := h.token("agent-a", "run-1")
			if code, body, _ := h.rawPost("srv-1", tok, legacyInitBody, nil); code != 200 {
				t.Fatalf("initialize = %d %s", code, body)
			}
			code, body, _ := h.rawPost("srv-1", tok, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
				map[string]string{"MCP-Protocol-Version": "2025-06-18"})
			if code != 200 {
				t.Fatalf("tools/list = %d %s", code, body)
			}
			raw := body
			if i := strings.Index(raw, "data:"); i >= 0 { // SSE framing
				raw = strings.TrimSpace(strings.SplitN(raw[i+len("data:"):], "\n", 2)[0])
			}
			var msg struct {
				Result map[string]json.RawMessage `json:"result"`
				Error  json.RawMessage            `json:"error"`
			}
			if err := json.Unmarshal([]byte(raw), &msg); err != nil || msg.Result == nil {
				t.Fatalf("tools/list response not a result: %v %s", err, body)
			}
			var scope string
			_ = json.Unmarshal(msg.Result["cacheScope"], &scope)
			if scope != "public" && scope != "private" {
				t.Fatalf("cacheScope = %q, want public or private (raw %s)", scope, raw)
			}
			if scope != "private" {
				t.Fatalf("per-caller tool list must be private, got %q", scope)
			}
		})
	}
}
