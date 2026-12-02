"use client"

import { AgentMemoryTab } from "../../../right-panel-tabs/agent-memory-tab"

/**
 * P8: what the agent remembers (agent and crew notes) and the viewer's own preferences, which can be changed and
 * forgotten here. Writing a new free-text memory needs a server endpoint that does not exist yet (README).
 */
export function V5MemoryTab({ agentId, workspaceId }: { agentId: string; workspaceId: string | null }) {
  return <AgentMemoryTab agentId={agentId} workspaceId={workspaceId} />
}
