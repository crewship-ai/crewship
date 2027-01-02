package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgentCard(t *testing.T) {
	rig := peerTestSetup(t)
	db := rig.db
	execOrFatal(t, db, `UPDATE agents SET cli_adapter = 'CLAUDE_CODE', llm_provider = 'ANTHROPIC', llm_model = 'claude-sonnet-4-5', tool_profile = 'full' WHERE id = 'a1'`)
	execOrFatal(t, db, `INSERT INTO skills (id, name, slug, display_name, description) VALUES ('sk1', 'digest', 'digest', 'Weekly digest', 'd')`)
	execOrFatal(t, db, `INSERT INTO agent_skills (id, agent_id, skill_id, enabled) VALUES ('as1', 'a1', 'sk1', 1)`)
	execOrFatal(t, db, `INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, transport, endpoint, env_json, enabled)
		VALUES ('mcp1', 'ws1', 'github', 'GitHub', 'http', 'https://example.test', '{"TOKEN":"secret-in-config"}', 1)`)
	for i, v := range []string{"2.1.0", "2.1.5"} {
		ts := []string{"2026-11-30T10:00:00.000Z", "2026-12-01T10:00:00.000Z"}[i]
		execOrFatal(t, db, `INSERT INTO journal_entries (id, workspace_id, crew_id, agent_id, ts, entry_type, actor_type, summary, payload)
			VALUES (?, 'ws1', 'crew1', 'a1', ?, 'run.completed', 'orchestrator', 'done', ?)`,
			"je-"+v, ts, `{"metadata":{"cli_version":"`+v+`"}}`)
	}
	dir := filepath.Join(rig.output, "crews", rig.crewID, "agents", "alice", ".memory")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"AGENT.md", "lessons.md"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("private memory text"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	persona := NewPersonaHandler(db, newTestLogger(), rig.output, nil)
	h := NewAgentCardHandler(db, newTestLogger(), persona, NewIntegrationHandler(db, newTestLogger()))
	rec := httptest.NewRecorder()
	h.Card(rec, rig.req(t, "GET", "", map[string]string{"agentId": "a1"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	var card agentCardResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &card); err != nil {
		t.Fatal(err)
	}
	if card.Adapter != "CLAUDE_CODE" || card.Model != "claude-sonnet-4-5" || card.ToolProfile == nil || *card.ToolProfile != "full" {
		t.Fatalf("identity %+v", card)
	}
	if card.RuntimeVersion == nil || *card.RuntimeVersion != "2.1.5" {
		t.Fatalf("runtime version %v, want the last run's 2.1.5", card.RuntimeVersion)
	}
	if len(card.Tools) != 1 || card.Tools[0].Name != "github" || card.Tools[0].DisplayName != "GitHub" {
		t.Fatalf("tools %+v", card.Tools)
	}
	if len(card.Skills) != 1 || card.Skills[0].Name != "digest" || card.Skills[0].DisplayName != "Weekly digest" || !card.Skills[0].Enabled {
		t.Fatalf("skills %+v", card.Skills)
	}
	if card.Memory.State != "available" || card.Memory.Count != 2 || card.Memory.LastUpdatedAt == nil {
		t.Fatalf("memory %+v", card.Memory)
	}
	for _, leak := range []string{"private memory text", "secret-in-config", "example.test"} {
		if strings.Contains(body, leak) {
			t.Fatalf("card carries %q: %s", leak, body)
		}
	}

	// Another workspace's agent is not found.
	req := rig.req(t, "GET", "", map[string]string{"agentId": "a1"})
	req = req.WithContext(context.WithValue(req.Context(), ctxWorkspaceID, "other-workspace"))
	rec = httptest.NewRecorder()
	h.Card(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-workspace %d", rec.Code)
	}
}

// Before any run and with no memory, the card says so instead of guessing.
func TestAgentCard_Empty(t *testing.T) {
	rig := peerTestSetup(t)
	h := NewAgentCardHandler(rig.db, newTestLogger(), NewPersonaHandler(rig.db, newTestLogger(), rig.output, nil), NewIntegrationHandler(rig.db, newTestLogger()))
	rec := httptest.NewRecorder()
	h.Card(rec, rig.req(t, "GET", "", map[string]string{"agentId": "a1"}))
	var card agentCardResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &card); err != nil {
		t.Fatal(err)
	}
	if card.RuntimeVersion != nil || card.Memory.Count != 0 || card.Memory.State != "empty" || card.Tools == nil || card.Skills == nil {
		t.Fatalf("empty card %+v (%s)", card, rec.Body.String())
	}
}
