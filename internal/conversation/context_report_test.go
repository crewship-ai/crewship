package conversation

import "testing"

// Chat v5 B5: the history response carries the newest live context report,
// so the meter and the summary divider survive a reload.
func TestLatestContextReport(t *testing.T) {
	report := func(tokens int) map[string]any {
		return map[string]any{"context": map[string]any{"used_tokens": tokens}}
	}
	if got := LatestContextReport(nil); got != nil {
		t.Fatalf("no messages = %v, want nil", got)
	}
	messages := []Message{
		{ID: "a1", Role: RoleAssistant, Metadata: report(100)},
		{ID: "a2", Role: RoleAssistant, Metadata: report(200)},
		{ID: "u3", Role: RoleUser},
		{ID: "a3", Role: RoleAssistant, Metadata: map[string]any{"interrupted": true}},
	}
	got := LatestContextReport(messages)
	if got == nil || got["used_tokens"] != 200 {
		t.Fatalf("newest report = %v, want the one on a2", got)
	}

	// A replaced answer's report is not the chat's current one.
	messages[1].Superseded = &Supersession{}
	got = LatestContextReport(messages)
	if got == nil || got["used_tokens"] != 100 {
		t.Fatalf("with a2 superseded = %v, want the one on a1", got)
	}

	// Metadata that is not a map, or a context that is not a map, is skipped.
	messages = []Message{
		{ID: "a1", Role: RoleAssistant, Metadata: report(100)},
		{ID: "a2", Role: RoleAssistant, Metadata: "text"},
		{ID: "a3", Role: RoleAssistant, Metadata: map[string]any{"context": "text"}},
	}
	got = LatestContextReport(messages)
	if got == nil || got["used_tokens"] != 100 {
		t.Fatalf("with odd metadata = %v, want the one on a1", got)
	}
	if got := LatestContextReport(messages[1:]); got != nil {
		t.Fatalf("only odd metadata = %v, want nil", got)
	}
}
