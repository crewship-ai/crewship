package orchestrator

import (
	"encoding/json"
)

// gridCraftMCPToolTimeoutMS is how long Claude Code waits for one GridCraft
// tool call. Its default is one minute, and opening a large workbook can take
// longer; the sidecar ends the call itself after three minutes. It does not
// lengthen the wait for the server's tool list.
const gridCraftMCPToolTimeoutMS = 190_000

func injectGridCraftMCPIntoClaudeJSON(input string) (string, error) {
	var config struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(input), &config); err != nil {
		return "", err
	}
	if config.MCPServers == nil {
		config.MCPServers = make(map[string]json.RawMessage)
	}
	entry, err := json.Marshal(map[string]any{
		"type":       "http",
		"url":        "http://" + routinesMCPSidecarAddr + "/mcp/gridcraft",
		"headers":    routinesMCPSpec().Headers,
		"alwaysLoad": true,
		"timeout":    gridCraftMCPToolTimeoutMS,
	})
	if err != nil {
		return "", err
	}
	// This name is reserved for the host during a selected run.
	config.MCPServers["gridcraft"] = entry
	out, err := json.Marshal(config)
	return string(out), err
}
