package api

import "testing"

func TestAppendAssignmentTextSeparatesBlocksAroundToolCalls(t *testing.T) {
	type step struct {
		text     string
		newBlock bool
	}
	cases := []struct {
		name  string
		steps []step
		want  string
	}{
		{"deltas of one block stay joined", []step{{"I'll create ", false}, {"that issue.", false}}, "I'll create that issue."},
		{"a tool call between blocks adds a blank line", []step{{"I'll create that issue for you now.", false}, {"ENG-6", true}}, "I'll create that issue for you now.\n\nENG-6"},
		{"an existing newline is completed, not doubled", []step{{"Done.\n", false}, {"ENG-6", true}}, "Done.\n\nENG-6"},
		{"an existing blank line is kept as is", []step{{"Done.", false}, {"\n\nENG-6", true}}, "Done.\n\nENG-6"},
		{"a tool call before any text adds nothing", []step{{"ENG-6", true}}, "ENG-6"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var parts []string
			for _, s := range tc.steps {
				parts = appendAssignmentText(parts, s.text, s.newBlock)
			}
			if got := joinAssignmentOutput(parts); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}
