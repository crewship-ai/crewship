package orchestrator

import (
	"encoding/json"
	"time"
)

// Chat v5 B5/V14: the context meter estimates the prompt before the run. Each
// runtime also reports what the model actually read; the parsers turn that
// into one context_usage event so the chat can show the measured figure.
//
//   - Claude Code: every main-agent assistant message carries the usage of
//     its API call. Context = input + cache creation + cache read. Scope "call".
//   - OpenCode: every step_finish carries the step's tokens. Context is input
//     plus cache read and cache write. Scope "call".
//   - Codex: turn.completed carries the usage summed over the turn's model
//     calls (input_tokens includes the cached part). Exact for a turn with one
//     call, an over-count for a turn that used tools. Scope "turn".
const (
	ContextUsageEventType = "context_usage"
	ContextUsageScopeCall = "call"
	ContextUsageScopeTurn = "turn"
)

func contextUsageEvent(tokens int, scope string) AgentEvent {
	return AgentEvent{
		Type:      ContextUsageEventType,
		Metadata:  map[string]any{"context_tokens": tokens, "scope": scope},
		Timestamp: time.Now(),
	}
}

// ClaudeCompactBoundarySubtype is the system line Claude Code writes when it
// compacts the conversation mid-session (auto or /compact). The next call
// reads the shorter, compacted context.
const ClaudeCompactBoundarySubtype = "compact_boundary"

// IsContextCompactionEvent reports a runtime's own compaction of the main
// conversation: after it a smaller measured context is real, not a partial
// call.
func IsContextCompactionEvent(e AgentEvent) bool {
	if e.Type != "system" {
		return false
	}
	m, _ := e.Metadata.(map[string]any)
	if m == nil {
		return false
	}
	if parent, _ := m["parent_tool_use_id"].(string); parent != "" {
		return false
	}
	subtype, _ := m["subtype"].(string)
	return subtype == ClaudeCompactBoundarySubtype
}

// ContextUsageFromEvent reads a context_usage event.
func ContextUsageFromEvent(e AgentEvent) (tokens int, scope string, ok bool) {
	if e.Type != ContextUsageEventType {
		return 0, "", false
	}
	m, _ := e.Metadata.(map[string]any)
	if m == nil {
		return 0, "", false
	}
	tokens = usageInt(m["context_tokens"])
	scope, _ = m["scope"].(string)
	return tokens, scope, tokens > 0
}

// usageInt reads a token count as decoded from JSON (float64), as a
// json.Number, or as an int set in Go.
func usageInt(v any) int {
	switch n := v.(type) {
	case float64:
		if n > 0 {
			return int(n)
		}
	case int:
		if n > 0 {
			return n
		}
	case int64:
		if n > 0 {
			return int(n)
		}
	case json.Number:
		if i, err := n.Int64(); err == nil && i > 0 {
			return int(i)
		}
	}
	return 0
}

// claudeCallContextTokens reads the usage of one assistant message line. Only
// a call whose usage counts the cached prompt (cache read or creation above
// zero) is the main model call that read the whole conversation: Claude Code
// caches its system prompt on every such call. A usage without them (an early
// partial message, a call that did not carry the prompt) reports a fraction
// of the context and is ignored, so the chat keeps its estimate.
func claudeCallContextTokens(message json.RawMessage) int {
	if len(message) == 0 {
		return 0
	}
	var m struct {
		Usage map[string]any `json:"usage"`
	}
	if json.Unmarshal(message, &m) != nil || m.Usage == nil {
		return 0
	}
	cached := usageInt(m.Usage["cache_creation_input_tokens"]) + usageInt(m.Usage["cache_read_input_tokens"])
	if cached == 0 {
		return 0
	}
	return usageInt(m.Usage["input_tokens"]) + cached
}

// opencodeStepContextTokens reads a step_finish tokens map.
func opencodeStepContextTokens(tokens map[string]any) int {
	n := usageInt(tokens["input"])
	if cache, ok := tokens["cache"].(map[string]any); ok {
		n += usageInt(cache["read"]) + usageInt(cache["write"])
	}
	return n
}
