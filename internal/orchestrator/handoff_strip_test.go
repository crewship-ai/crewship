package orchestrator

import "testing"

func TestStripHandoff(t *testing.T) {
	cases := []struct {
		name, in, want string
		parsed         bool
		outcome        string
	}{
		{"multiline", "Here is the answer.\n\n---HANDOFF---\nsummary: answered\nconfidence: medium\nartifacts: none\noutcome: NO_CHANGE\n---END HANDOFF---\n", "Here is the answer.", true, "NO_CHANGE"},
		{"inline", "Done. ---HANDOFF--- summary: x confidence: medium artifacts: none outcome: NO_CHANGE ---END HANDOFF---", "Done.", false, ""},
		{"rule before block", "Answer\n\n---\n\n---HANDOFF---\nsummary: s\nconfidence: high\n---END HANDOFF---", "Answer", true, ""},
		{"unterminated", "Answer\n---HANDOFF---\nsummary: s\nconfidence: hi", "Answer", false, ""},
		{"two blocks", "A ---HANDOFF---\nsummary: a\n---END HANDOFF--- B\n---HANDOFF---\nsummary: b\nconfidence: low\n---END HANDOFF---", "A  B", true, ""},
		{"none", "Plain reply --- with a rule", "Plain reply --- with a rule", false, ""},
		{"only block", "---HANDOFF---\nsummary: s\nconfidence: low\n---END HANDOFF---", "", true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, data := StripHandoff(tc.in)
			if got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
			if data.Parsed != tc.parsed || data.Outcome != tc.outcome {
				t.Fatalf("data %+v", data)
			}
		})
	}
}
