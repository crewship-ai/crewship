export interface AgentSummary {
  id: string
  name: string
  slug: string
  status: string
  role_title: string | null
  description?: string | null
  /** Straight from the API, stored rows included — normalised at render. */
  agent_role: string
  avatar_seed?: string | null
  avatar_style?: string | null
  /** Stored avatar render (#1297); null means generate from the seed. */
  avatar_url?: string | null
  llm_provider?: string | null
  llm_model?: string | null
  _count?: { skills: number; credentials: number }
  crew_id?: string | null
  cli_adapter?: string | null
  tool_profile?: string | null
  /** Temporary hire lifecycle (absent on permanent agents). */
  ephemeral?: boolean
  expires_at?: string | null
  expired_at?: string | null
  hire_reason?: string | null
  /** Remember between runs (the agents list carries it). */
  memory_enabled?: boolean
}

export interface CrewRecord {
  id: string
  workspace_id: string
  name: string
  slug: string
  description: string | null
  color: string | null
  icon: string | null
  avatar_style: string | null
  issue_prefix: string | null
  /** The CONFIGURED egress policy — the operator's intent, as stored. */
  network_apply_state?: "saved" | "pending_idle" | "applied_on_next_start" | "active" | "apply_failed"
  network_apply_error?: string
  network_mode: string
  /** #1648 — whether the server's container provider actually applies
   *  network_mode. Optional so a client talking to an older backend renders
   *  the mode plainly rather than claiming it is unenforced. */
  network_mode_enforced?: boolean
  /** The provider's own words for what is missing. Present only when
   *  network_mode_enforced is false. */
  network_mode_unenforced_reason?: string
  allowed_domains: string[] | string | null
  /** #1377 — crews.allow_private_endpoints (v135). Optional so a client
   *  talking to an older backend hides the toggle instead of showing it off. */
  allow_private_endpoints?: boolean
  container_memory_mb: number
  container_cpus: number
  container_ttl_hours: number | null
  runtime_image: string | null
  /** Left out for a person who may not change the crew; see `environment`. */
  devcontainer_config?: string | null
  mcp_config_json?: string | null
  services_json?: string | null
  mise_config?: string | null
  /** What everyone who sees the crew may know about its environment. */
  environment?: CrewEnvironmentSummary
  escalation_config: string | null
  cached_image: string | null
  /** How many temporary hires may run at once (0–100). */
  max_ephemeral_agents?: number
  created_at: string
  updated_at: string
  _count?: { agents: number; members: number }
}

export interface CrewEnvironmentSummary {
  /** False when the full configuration was left out of the response. */
  configuration_visible: boolean
  configured: boolean
  privileged: boolean
  features: string[]
  tools: Array<{ name: string; version: string }>
}

export interface MissionData {
  id: string
  title: string
  status: string
  crew_id: string
  created_at: string
}

export interface IssuesSnapshot {
  Backlog: number
  Todo: number
  InProgress: number
  InReview: number
  Done: number
}

export interface IssueRow {
  id: string
  identifier: string | null
  title: string
  status: string
  created_at?: string
}

/** A crew-scoped MCP server as GET /crews/{id}/integrations returns it.
 *  The Settings tab used to read `type` and `status`, two fields the API
 *  never sent, so both rendered blank while auth_status said "missing". */
export interface CrewIntegration {
  id: string
  name: string
  display_name: string
  transport: string
  endpoint: string | null
  enabled: boolean
  agent_binding_count: number
  /** "connected", "missing", "expired", "none" */
  auth_status: string
}

export interface MemberUser {
  id: string
  email: string
  full_name: string | null
  avatar_url: string | null
}

export interface CrewMemberRow {
  id: string
  crew_id: string
  user_id: string
  created_at: string
  user?: MemberUser | null
}

export function formatMemory(mb: number): string {
  if (!Number.isFinite(mb) || mb <= 0) return "—"
  if (mb < 1024) return `${mb} MB`
  const gb = mb / 1024
  return gb >= 10 ? `${gb.toFixed(0)} GB` : `${gb.toFixed(1)} GB`
}

export function issueStatusColor(status: string | undefined): string {
  const s = (status ?? "").toLowerCase()
  if (s.includes("progress")) return "bg-primary"
  if (s.includes("review")) return "bg-warn"
  if (s.includes("done") || s.includes("closed") || s.includes("complete")) return "bg-success"
  if (s.includes("blocked") || s.includes("error") || s.includes("cancel")) return "bg-destructive"
  if (s.includes("todo")) return "bg-muted-foreground"
  return "bg-muted-foreground"
}
