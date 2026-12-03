package chatbridge

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/orchestrator"
)

func TestTurnStepCounter(t *testing.T) {
	c := &turnStepCounter{}
	for _, e := range []orchestrator.AgentEvent{
		{Type: "tool_call", Metadata: map[string]any{"tool_id": "t1"}},
		{Type: "tool_call", Metadata: map[string]any{"tool_id": "t1"}}, // same call, final input
		{Type: "tool_result", Metadata: map[string]any{"tool_use_id": "t1"}},
		{Type: "tool_call", Metadata: map[string]any{"tool_id": "t2"}},
		{Type: "tool_call"}, // no id: counted
		{Type: orchestrator.ModelRetryEventType, Metadata: map[string]any{"attempt": 1}},
		{Type: orchestrator.ModelRetryEventType, Metadata: map[string]any{"attempt": 1}}, // repeated announcement
		{Type: orchestrator.ModelRetryEventType, Metadata: map[string]any{"attempt": float64(2)}},
		{Type: orchestrator.ModelRetryEventType}, // attempt unknown: counted
		{Type: "text", Content: "done"},
	} {
		c.observe(e)
	}
	meta := map[string]any{"duration_ms": 10}
	c.stamp(meta)
	if meta["steps"] != 3 || meta["retries"] != 3 || meta["duration_ms"] != 10 {
		t.Fatalf("stamped %v, want steps 3, retries 3", meta)
	}
	empty := map[string]any{}
	(&turnStepCounter{}).stamp(empty)
	if empty["steps"] != 0 || empty["retries"] != 0 {
		t.Fatalf("a turn without tools or retries says 0, got %v", empty)
	}
}
