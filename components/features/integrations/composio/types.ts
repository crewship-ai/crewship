// Shared types for the Composio integrations surface
// (`components/features/integrations/composio-integrations.tsx` + the tab
// sub-components in this folder). Mirrors the JSON shapes served by the
// /api/v1/integrations/composio/* handlers (internal/api/composio_handler.go)
// and the agents list (internal/api/agents_query.go).

export type Toolkit = { slug: string; logo?: string }

export type AuthConfig = { id: string; name: string; status: string; toolkit: Toolkit }

export type ConnectedAccount = {
  id: string
  user_id: string
  status: string
  toolkit: Toolkit
}

export type UserInventory = {
  user_id: string
  connected_accounts: ConnectedAccount[]
}

export type Inventory = {
  enabled: boolean
  auth_configs: AuthConfig[]
  users: UserInventory[]
}

export type ToolkitInfo = {
  slug: string
  name: string
  meta: {
    description?: string
    logo?: string
    tools_count?: number
    categories?: { name: string }[]
  }
}

export type ToolkitsResp = { enabled: boolean; total: number; toolkits: ToolkitInfo[] }

export type ReconnectApp = { agent_id: string; agent_name: string; agent_slug: string; toolkit: string; mode: BindingMode }

export type ComposioSettings = {
  configured: boolean
  source: string
  label?: string
  /** Apps an upgrade switched off wait for a manager to connect them again. */
  reconnect?: boolean
  /** Which ones; only an owner or admin gets the list. */
  reconnect_apps?: ReconnectApp[]
  /** A stored key that is not used; saving a key replaces it. */
  suspended_key?: boolean
  base_url?: string
}

// Agent (subset of /api/v1/agents) — only the fields the integrations surface
// renders. crew is nested per the agents handler response. avatar_seed /
// avatar_style (and the crew's avatar_style fallback) feed getAgentAvatarUrl so
// the agent-access list shows the same DiceBear avatar as the rest of the app.
export type AgentLite = {
  id: string
  name: string
  slug: string
  avatar_seed?: string | null
  avatar_style?: string | null
  /** Stored avatar render (#1297); null means generate from the seed. */
  avatar_url?: string | null
  crew?: { name: string; avatar_style?: string | null } | null
}

// Scope of an agent↔app grant. "full" = every tool on the toolkit, "read" =
// the read-only subset, "custom" = a hand-picked tool list.
export type BindingMode = "full" | "read" | "custom"

// One Composio binding on an agent (GET .../agents/{id}/bind → {bindings:[…]}).
// Each binding is now per-toolkit with a scope mode; `tools` is only populated
// for custom-mode grants (and only when the backend echoes it back).
export type AgentBinding = {
  toolkit: string
  mode: BindingMode
  user_id: string
  endpoint: string
  tools?: string[]
  tools_hash?: string
  /** Switched off: the agent does not get the app until it is connected again. */
  suspended?: boolean
}

// agentId → its Composio bindings.
export type AgentBindingsMap = Record<string, AgentBinding[]>

export type Tool = {
  slug: string
  name: string
  description: string
  toolkit: Toolkit
}

export type ToolsResp = { enabled: boolean; total: number; tools: Tool[] }

export type TriggerType = {
  slug: string
  name: string
  description: string
  type: string
  toolkit: Toolkit
}

export type TriggerTypesResp = { enabled: boolean; total: number; triggers: TriggerType[] }

export type TriggerInstance = {
  id: string
  trigger_name: string
  user_id: string
  connected_account_id: string
  disabled_at?: string
}

export type ActiveTriggersResp = { enabled: boolean; triggers: TriggerInstance[] }

export type TabKey =
  | "catalog"
  | "accounts"
  | "agents"
  | "tools"
  | "triggers"
  | "mcp"
