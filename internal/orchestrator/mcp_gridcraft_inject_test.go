package orchestrator

import (
	"context"
	"encoding/json"
	"testing"
)

func TestGridCraftMCPClaudePilotOwnsItsServerEntry(t *testing.T) {
	out, err := injectGridCraftMCPIntoClaudeJSON(`{"mcpServers":{"gridcraft":{"url":"https://example.test"},"crewship-routines":{"type":"http"}}}`)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		MCPServers map[string]struct {
			URL        string
			Headers    map[string]string
			AlwaysLoad bool
			Timeout    int
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(out), &cfg); err != nil {
		t.Fatal(err)
	}
	grid := cfg.MCPServers["gridcraft"]
	if len(cfg.MCPServers) != 2 || grid.URL != "http://127.0.0.1:9119/mcp/gridcraft" ||
		grid.Headers["Authorization"] != "Bearer ${CREWSHIP_AGENT_TOKEN}" || !grid.AlwaysLoad || grid.Timeout <= 180_000 {
		t.Fatalf("pilot MCP configuration: %s", out)
	}
	o := &Orchestrator{}
	if o.GridCraftMCPReadEnabled(t.Context(), "agent-1", "crew-1", "CLAUDE_CODE") {
		t.Fatal("pilot was enabled by default")
	}
	o.SetGridCraftMCPPilot(func(_ context.Context, agentID, crewID string) bool {
		return agentID == "agent-1" && crewID == "crew-1"
	})
	if !o.GridCraftMCPReadEnabled(t.Context(), "agent-1", "crew-1", "CLAUDE_CODE") ||
		o.GridCraftMCPReadEnabled(t.Context(), "agent-2", "crew-1", "CLAUDE_CODE") ||
		o.GridCraftMCPReadEnabled(t.Context(), "agent-1", "crew-1", "CODEX_CLI") {
		t.Fatal("pilot widened beyond its explicitly selected Claude run")
	}
}
