package orchestrator

import "strings"

const (
	handoffStartMarker = "---HANDOFF---"
	handoffEndMarker   = "---END HANDOFF---"
)

// StripHandoff removes the HANDOFF result-contract blocks from text meant
// for people. The block is host protocol (AssignmentOutcomeInstructions):
// the host reads it from the stored assignment result, a person never needs
// to see it. Every complete block is removed, and so is an unterminated
// block that runs to the end of the text. The parsed data of the last
// complete block is returned so callers can keep it as metadata.
func StripHandoff(text string) (string, HandoffData) {
	data := parseHandoff(text)
	if !strings.Contains(text, handoffStartMarker) {
		return text, data
	}
	var b strings.Builder
	rest := text
	for {
		start := strings.Index(rest, handoffStartMarker)
		if start < 0 {
			b.WriteString(rest)
			break
		}
		b.WriteString(rest[:start])
		after := rest[start+len(handoffStartMarker):]
		end := strings.Index(after, handoffEndMarker)
		if end < 0 {
			// Unterminated trailing block: the model was cut off or forgot
			// the end marker. Nothing after the start marker is prose.
			break
		}
		rest = after[end+len(handoffEndMarker):]
	}
	out := strings.TrimSpace(b.String())
	// A Markdown rule left right before the removed block reads as a stray
	// divider at the end of the reply.
	for _, rule := range []string{"---", "***", "___"} {
		if out == rule || strings.HasSuffix(out, "\n"+rule) {
			out = strings.TrimSpace(strings.TrimSuffix(out, rule))
		}
	}
	return out, data
}
