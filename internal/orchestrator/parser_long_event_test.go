package orchestrator

import (
	"strings"
	"testing"
)

// Exercise each CLI's parser after line framing, including per-stream state.
func TestCLIParsersLongEventThenShort(t *testing.T) {
	long := strings.Repeat("界", 350000)
	for name, template := range map[string]string{
		"CLAUDE_CODE":   `{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"BODY"}}}`,
		"CURSOR_CLI":    `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"BODY"}]}}`,
		"OPENCODE":      `{"type":"text","sessionID":"s1","part":{"id":"PART","text":"BODY"}}`,
		"CODEX_CLI":     `{"type":"item.completed","item":{"id":"PART","type":"agent_message","text":"BODY"}}`,
		"GEMINI_CLI":    `{"type":"message","role":"assistant","content":"BODY"}`,
		"FACTORY_DROID": `{"type":"message","role":"assistant","id":"PART","text":"BODY","session_id":"d1"}`,
	} {
		t.Run(name, func(t *testing.T) {
			adapter := getAdapter(name)
			parse := adapter.ParseStreamLine
			if factory, ok := adapter.(streamLineParserFactory); ok {
				parse = factory.NewStreamLineParser()
			}
			for i, want := range []string{long, "next"} {
				line := strings.NewReplacer("PART", []string{"first", "second"}[i], "BODY", want).Replace(template)
				var texts []string
				parse([]byte(line), func(e AgentEvent) {
					if e.Type == "text" {
						texts = append(texts, e.Content)
					}
				})
				if len(texts) != 1 || texts[0] != want {
					t.Fatalf("event %d: expected one intact text of %d bytes, got %d text events", i, len(want), len(texts))
				}
			}
		})
	}
}
