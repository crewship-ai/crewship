package main

import (
	"strings"
	"testing"
)

// The default transcript shows a failed run's explanation, not only the
// CLI's own "Invalid API key · Fix external API key".
func TestPrintChatTranscriptShowsErrorParts(t *testing.T) {
	msg := map[string]any{
		"role":    "assistant",
		"content": "Invalid API key · Fix external API key",
		"parts": []any{
			map[string]any{"type": "text", "content": "Invalid API key · Fix external API key"},
			map[string]any{"type": "error", "content": "Anthropic rejected the credential BAD_KEY (401), so this agent could not answer."},
			map[string]any{"type": "error", "content": "Invalid API key · Fix external API key"},
		},
	}
	out, _ := captureStdoutCov(t, func() error { printChatTranscript([]map[string]any{msg}, nil); return nil })
	if !strings.Contains(out, "Error:") || !strings.Contains(out, "rejected the credential BAD_KEY") {
		t.Fatalf("the error part is missing:\n%s", out)
	}
	if strings.Count(out, "Invalid API key") != 1 {
		t.Fatalf("an error part repeating the content was printed again:\n%s", out)
	}
}
