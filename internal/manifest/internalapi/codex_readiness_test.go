package internalapi

import (
	"context"
	"strings"
	"testing"
)

type readinessClient struct {
	Client
	path, body string
}

func (c *readinessClient) Get(_ context.Context, path string) (*Response, error) {
	c.path = path
	return &Response{StatusCode: 200, Body: strings.NewReader(c.body)}, nil
}
func TestCodexSelection(t *testing.T) {
	c := &readinessClient{body: `{"codex_readiness":{"state":"blocked","reasons":["mount"]}}`}
	grant := true
	if _, err := CodexSelection(t.Context(), c, "c", "CODEX_CLI", "CODING", false, &grant); err == nil {
		t.Fatal("target consent overrode a host block")
	}
	c.path = ""
	for _, tc := range []struct{ adapter, profile string }{{"CODEX_CLI", "MINIMAL"}, {"CLAUDE_CODE", "FULL"}} {
		if note, err := CodexSelection(t.Context(), c, "c", tc.adapter, tc.profile, false, nil); err != nil || note != "" || c.path != "" {
			t.Fatalf("%v %s", err, note)
		}
	}
	if _, err := CodexSelection(t.Context(), c, "c", "CODEX_CLI", "FULL", false, nil); err == nil || !strings.Contains(err.Error(), "mount") || c.path != "/api/v1/crews/c?codex_readiness=1" {
		t.Fatalf("%v %s", err, c.path)
	}
	if note, err := CodexSelection(t.Context(), c, "c", "CODEX_CLI", "FULL", true, nil); err != nil || !strings.Contains(note, "blocked") {
		t.Fatalf("%v %s", err, note)
	}
	c.body = `{"codex_readiness":{"state":"shell_verified"}}`
	if note, err := CodexSelection(t.Context(), c, "c", "CODEX_CLI", "FULL", false, nil); err != nil || !strings.Contains(note, "unknown") {
		t.Fatalf("unscoped verification %v %s", err, note)
	}
	c.body = "{}"
	if note, err := CodexSelection(t.Context(), c, "c", "CODEX_CLI", "FULL", false, nil); err == nil {
		t.Fatalf("missing server report: %v %s", err, note)
	}
}
