package orchestrator

import (
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/scrubber"
)

// A tool call carries its arguments in Metadata, not in Content. Both reach
// the chat, its stored history and every viewer, so both are redacted.
func TestScrubHandlerRedactsEventMetadata(t *testing.T) {
	const secret = "plain-password-value-91"
	o := &Orchestrator{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	metas := map[string]any{
		"map input":   map[string]any{"tool_id": "t1", "input": map[string]any{"command": "login --pass " + secret}},
		"list input":  map[string]any{"tool_id": "t1", "input": map[string]any{"args": []any{"--pass", secret}, "env": []string{secret}}},
		"raw json":    map[string]any{"tool_id": "t1", "input": json.RawMessage(`{"command":"login --pass ` + secret + `"}`)},
		"map key":     map[string]any{"tool_id": "t1", "input": map[string]any{secret: 1}},
		"typed value": map[string]any{"tool_id": "t1", "errors": []string{"bad " + secret}},
	}
	for name, meta := range metas {
		t.Run(name, func(t *testing.T) {
			var got []AgentEvent
			wrapped, flush := o.wrapScrubHandler(func(e AgentEvent) { got = append(got, e) }, []string{secret})
			wrapped(AgentEvent{Type: "tool_call", Content: "shell", Metadata: meta})
			flush()
			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("event no longer encodes: %v", err)
			}
			if strings.Contains(string(raw), secret) {
				t.Fatalf("metadata carries the secret: %s", raw)
			}
			if !strings.Contains(string(raw), `"tool_id":"t1"`) || !strings.Contains(string(raw), redactionMarker) {
				t.Fatalf("metadata lost its other fields or the marker: %s", raw)
			}
		})
	}
}

// The chat history keeps message parts built from the same events, so a reload
// must not bring back what the live view redacted.
func TestScrubHandlerKeepsSecretOutOfStoredParts(t *testing.T) {
	const secret = "plain-password-value-92"
	o := &Orchestrator{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	parts := conversation.NewPartAccumulator()
	wrapped, flush := o.wrapScrubHandler(func(e AgentEvent) { parts.Add(e.Type, e.Content, e.Metadata) }, []string{secret})
	input := map[string]any{"command": "login --pass " + secret}
	wrapped(AgentEvent{Type: "tool_call", Content: "Bash", Metadata: map[string]any{"tool_id": "t1", "tool_name": "Bash", "input": input}})
	wrapped(AgentEvent{Type: "tool_result", Content: "ok", Metadata: map[string]any{"tool_id": "t1"}})
	flush()
	raw, err := json.Marshal(parts.Parts())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) || !strings.Contains(string(raw), redactionMarker) {
		t.Fatalf("stored parts: %s", raw)
	}
	if input["command"] != "login --pass "+secret {
		t.Fatal("the parser's own map was modified")
	}
}

func TestScrubHandlerLeavesCleanMetadataAlone(t *testing.T) {
	o := &Orchestrator{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	meta := map[string]any{"input": map[string]any{"command": "ls 👩\u200d💻"}, "n": 3, "raw": json.RawMessage(`{"b":1,"a":12345678901234567890}`)}
	want, _ := json.Marshal(meta)
	var got AgentEvent
	wrapped, _ := o.wrapScrubHandler(func(e AgentEvent) { got = e }, []string{"some-secret-value"})
	wrapped(AgentEvent{Type: "tool_call", Content: "shell", Metadata: meta})
	have, _ := json.Marshal(got.Metadata)
	if string(have) != string(want) {
		t.Fatalf("clean metadata changed: %s, want %s", have, want)
	}
}

func TestSecretFieldName(t *testing.T) {
	for _, name := range []string{"password", "PASSWORD", "db_password", "newPassword", "password2", "passwordConfirmation", "api_key", "apiKey", "APIKey", "apikey",
		"X-Api-Key", "OPENAI_API_KEY", "token", "accessToken", "access_token", "GITHUB_TOKEN", "client_secret", "clientsecret", "secret", "secretKey", "privateKey",
		"Authorization", "proxy-authorization", "credentials", "token_value"} {
		if !secretFieldName(name) {
			t.Errorf("%q should be a secret field", name)
		}
	}
	for _, name := range []string{"", "_", "input_tokens", "max_tokens", "tokens", "token_count", "context_tokens", "tokenizer", "next_page_token", "pageToken",
		"secret_name", "password_policy", "key", "primary_key", "cacheKey", "keyboard", "author", "authorizationUrl", "2", "secretary"} {
		if secretFieldName(name) {
			t.Errorf("%q should not be a secret field", name)
		}
	}
}

// A value under a secret name is redacted even when no pattern and no known
// credential matches it.
func TestScrubHandlerRedactsSecretFields(t *testing.T) {
	const secret = "blue zebra 7"
	o := &Orchestrator{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	type typed struct {
		APIKey string `json:"apiKey"`
		Rows   int    `json:"rows"`
	}
	for name, input := range map[string]any{
		"flat":          map[string]any{"password": secret},
		"nested":        map[string]any{"db": []any{map[string]any{"Client_Secret": secret}}},
		"list value":    map[string]any{"api_keys": []string{secret}},
		"object value":  map[string]any{"credentials": map[string]any{"user": secret}},
		"typed":         typed{APIKey: secret, Rows: 3},
		"typed map":     map[string]string{"Authorization": secret},
		"raw json":      json.RawMessage(`{"token":"` + secret + `"}`),
		"json text":     `{"config":{"access_token":"` + secret + `"}}`,
		"header list":   map[string]any{"headers": []any{map[string]any{"name": "Authorization", "value": secret}}},
		"beside a flag": map[string]any{"secret": secret, "token": true},
	} {
		t.Run(name, func(t *testing.T) {
			var got AgentEvent
			wrapped, _ := o.wrapScrubHandler(func(e AgentEvent) {
				if e.Type == "tool_call" {
					got = e
				}
			}, nil)
			wrapped(AgentEvent{Type: "tool_call", Content: "x", Metadata: map[string]any{"tool_id": "t1", "input": input}})
			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), secret) || !strings.Contains(string(raw), redactionMarker) || !strings.Contains(string(raw), `"tool_id":"t1"`) {
				t.Errorf("event = %s", raw)
			}
		})
	}

	clean := map[string]any{"input_tokens": 12, "max_tokens": json.Number("4096"), "token": 3, "secret": false, "password": "", "api_key": nil, "secret_name": "prod-db",
		"raw": json.RawMessage(`{ "token_count" : 1 }`), "text": `{ "b":1, "a":2 }`}
	if out, hit := scrubEventMetadata(scrubber.New(), clean); hit {
		t.Errorf("clean metadata changed: %v", out)
	}
	if out, _ := scrubEventMetadata(scrubber.New(), map[string]any{"password": 123456}); out.(map[string]any)["password"] != redactionMarker {
		t.Errorf("numeric password kept: %v", out)
	}
}
