package orchestrator

import (
	"encoding/json"
)

func injectHostedCraftMCPIntoClaudeJSON(input, application string) (string, error) {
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
		"url":        "http://" + routinesMCPSidecarAddr + "/mcp/" + application,
		"headers":    routinesMCPSpec().Headers,
		"alwaysLoad": true,
	})
	if err != nil {
		return "", err
	}
	// This name is reserved for the host during a selected run.
	config.MCPServers[application] = entry
	out, err := json.Marshal(config)
	return string(out), err
}
