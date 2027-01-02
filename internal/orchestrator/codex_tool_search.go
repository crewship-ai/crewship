package orchestrator

// codexToolSearchNote is for Codex alone: it lists no MCP tool at first, only a
// search for them, so a model that is not told takes a tool for missing or
// reaches for the shell.
func codexToolSearchNote(req AgentRunRequest) string {
	if req.CLIAdapter != (codexAdapter{}).Name() {
		return ""
	}
	memory := ""
	if req.MemoryEnabled {
		memory = "your memory (memory.search, memory.read), "
	}
	return "\n\n[TOOLS ON DEMAND]\nYour Crewship tools are not listed until you search for them with tool_search. " +
		"Search by name before you say that a tool is missing and before you use the shell instead. There are tools for " + memory +
		"routines and documents (save_routine_draft, doc_create), questions to a person (ask_person), " +
		"what to remember from a chat (propose_memory), and issues and work for other agents (crewship-issues). " +
		"A tool that the search does not find is not available in this run.\n[END TOOLS ON DEMAND]"
}
