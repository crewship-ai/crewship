package main

import "testing"

func TestDatasetNotRunTurnFindsOnlyAnUnansweredBusyPrompt(t *testing.T) {
	turn := datasetChatTurn{prompt: "Write a short handoff."}
	user := map[string]any{"id": "m1", "role": "user", "content": turn.prompt}
	note := map[string]any{"id": "notrun-m1", "role": "system", "content": "Your message was saved but did not run: the agent is busy with another run."}
	reply := map[string]any{"id": "m2", "role": "assistant", "content": "Handoff: ..."}
	other := map[string]any{"id": "m0", "role": "user", "content": "something else"}
	for name, tc := range map[string]struct {
		rows []map[string]any
		want string
	}{
		"busy":             {[]map[string]any{user, note}, "m1"},
		"answered":         {[]map[string]any{user, note, reply}, ""},
		"running":          {[]map[string]any{user}, ""},
		"other prompt":     {[]map[string]any{other, {"id": "notrun-m0", "role": "system"}}, ""},
		"empty":            {nil, ""},
		"answer then note": {[]map[string]any{user, reply, note}, ""},
	} {
		if got, _ := datasetNotRunTurn(tc.rows, turn); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

func TestSeedDatasetRetriesOriginalLegacyPrompt(t *testing.T) {
	turn := datasetChatTurn{prompt: "Current prompt", legacyPrompt: "Original prompt"}
	rows := []map[string]any{
		{"role": "user", "id": "p", "content": turn.legacyPrompt},
		{"role": "system", "id": "notrun-p"},
	}
	if id, text := datasetNotRunTurn(rows, turn); id != "p" || text != turn.legacyPrompt {
		t.Fatalf("retry selected %q with text %q", id, text)
	}
}
