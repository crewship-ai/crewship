package orchestrator

// This host-only selection restricts the original agent CLI to one fixed MCP
// server. It grants no document authority: every operation needs the current
// confirmed attempt and original human mandate checked by the host.
const nativeCraftMCP = `{"mcpServers":{"crewship-craft":{"type":"http","url":"http://127.0.0.1:9119/mcp/craft-native","headers":{"Authorization":"Bearer ${CREWSHIP_AGENT_TOKEN}"},"alwaysLoad":true}}}`

// craftAgentToolsMCP is the same server with the tools a chat has for the
// document (craft_tools, craft_call) instead of craft_read and craft_apply.
const craftAgentToolsMCP = `{"mcpServers":{"crewship-craft":{"type":"http","url":"http://127.0.0.1:9119/mcp/craft-native?tools=document","headers":{"Authorization":"Bearer ${CREWSHIP_AGENT_TOKEN}"},"alwaysLoad":true}}}`

// WithCraftAgentTools is WithNativeCraftTools with the document's own tools.
func (r AgentRunRequest) WithCraftAgentTools() (AgentRunRequest, error) {
	selected, err := r.WithNativeCraftTools()
	selected.craftAgentTools = err == nil
	return selected, err
}

func (r AgentRunRequest) WithNativeCraftTools() (AgentRunRequest, error) {
	if r.mooringDocumentTools || !ValidRunID(r.RunID) {
		return AgentRunRequest{}, ErrPrivateRunUnqualified
	}
	selected, err := r.WithMooringDocumentTools()
	if err != nil {
		return AgentRunRequest{}, err
	}
	selected.mooringDocumentTools = false
	selected.nativeCraftTools = true
	return selected, nil
}

func privateDocumentMCP(r AgentRunRequest) string {
	if r.nativeCraftTools && !r.mooringDocumentTools {
		if r.craftAgentTools {
			return craftAgentToolsMCP
		}
		return nativeCraftMCP
	}
	return mooringDocumentMCP
}
