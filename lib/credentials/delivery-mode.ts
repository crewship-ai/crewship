/**
 * How a credential reaches an agent — the admin-visible delivery mode
 * (credentials PRD 1.0 §1, M-02). The server computes it with
 * creddelivery.Decide (internal/api/credentials_mode.go); this module only
 * names it for people.
 *
 *   PROTECTED  the value stays in the sidecar or on the server
 *   EXCEPTION  the agent's process receives the value in plaintext, approved
 *   REFUSED    a run that needs it fails before the value is decrypted
 */

export type DeliveryMode = "PROTECTED" | "EXCEPTION" | "REFUSED"

export interface AgentDeliveryException {
  reason: string
  approved_by: string
  approved_at: string
}

export interface DeliveryModeMeta {
  label: string
  /** What the mode means for a run, in one sentence. */
  consequence: string
  badgeClass: string
}

export const DELIVERY_MODES: Record<DeliveryMode, DeliveryModeMeta> = {
  PROTECTED: {
    label: "Protected",
    consequence: "The value stays in the sidecar; the agent only gets a placeholder or a sidecar address.",
    badgeClass: "border-success/40 bg-success/10 text-success",
  },
  EXCEPTION: {
    label: "Exception",
    consequence: "The agent's process receives the value in plaintext. Every delivery is audited.",
    badgeClass: "border-warn/50 bg-warn/10 text-warn",
  },
  REFUSED: {
    label: "Refused",
    consequence: "A run that needs this credential fails before the value is decrypted.",
    badgeClass: "border-destructive/40 bg-destructive/10 text-destructive",
  },
}

/**
 * A Claude subscription setup-token reaches the agent process as a long-lived
 * token (owner decision D6). Its exception and mode are named with this label;
 * the Czech wording of the decision is "Dlouhodobý token dostupný procesu
 * agenta" (the UI is English-only).
 */
export const LONG_LIVED_AGENT_TOKEN_LABEL = "Long-lived token available to the agent process"

/** creddelivery reasons of the Claude setup-token. */
export const LONG_LIVED_TOKEN_EXCEPTION_REASON = "long_lived_agent_token_exception"
export const LONG_LIVED_TOKEN_NO_EXCEPTION_REASON = "long_lived_agent_token_no_exception"
export const SEALED_LONG_LIVED_TOKEN_REASON = "sealed_long_lived_agent_token"

/** The chip label: the mode, or the long-lived token label for that exception. */
export function deliveryModeLabel(mode: DeliveryMode, reason: string | null | undefined): string {
  if (mode === "EXCEPTION" && reason === LONG_LIVED_TOKEN_EXCEPTION_REASON) return LONG_LIVED_AGENT_TOKEN_LABEL
  return DELIVERY_MODES[mode].label
}

/** Whether the reason concerns a Claude setup-token (any of its three states). */
export function isLongLivedTokenReason(reason: string | null | undefined): boolean {
  return (
    reason === LONG_LIVED_TOKEN_EXCEPTION_REASON ||
    reason === LONG_LIVED_TOKEN_NO_EXCEPTION_REASON ||
    reason === SEALED_LONG_LIVED_TOKEN_REASON
  )
}

export function isDeliveryMode(value: unknown): value is DeliveryMode {
  return value === "PROTECTED" || value === "EXCEPTION" || value === "REFUSED"
}

/** Server reasons (creddelivery.Reason*), worded for the person who must act. */
const REASONS: Record<string, string> = {
  sidecar: "Delivered through the sidecar.",
  server_side: "Used on the server only.",
  sealed_agent_plaintext: "Sealed: it may reach agents only through the sidecar, and this path has none.",
  sealed_no_human: "Sealed: no person can see it.",
  provider_login_system_exception: "Codex or Gemini sign-in: no protected path exists yet, so it is delivered as a system exception.",
  [LONG_LIVED_TOKEN_EXCEPTION_REASON]: `${LONG_LIVED_AGENT_TOKEN_LABEL}: an admin approved it with a reason.`,
  [LONG_LIVED_TOKEN_NO_EXCEPTION_REASON]: `${LONG_LIVED_AGENT_TOKEN_LABEL}: it needs an exception approved by an owner or admin, with a reason.`,
  [SEALED_LONG_LIVED_TOKEN_REASON]: "Sealed long-lived Claude token: it cannot be given to the agent process.",
  handle_only: "Handle only: it is never delivered as a value.",
  admin_exception: "An admin approved plaintext delivery.",
  no_protected_path: "No protected path exists for this use, and no exception is approved.",
  unknown_consumer: "Crewship does not know how this credential would be delivered.",
  approved_destination: "Sent by a routine to a destination an owner or admin approved.",
  unapproved_destination: "A routine step would send it to a destination no owner or admin approved.",
  sealed_unapproved_destination: "Sealed: a routine step may send it only after an owner or admin approved that step.",
  keeper_handle: "Keeper is on: an agent holding this credential can have Keeper put it into one command in its container.",
}

export function deliveryReasonText(reason: string | null | undefined): string {
  if (!reason) return ""
  return REASONS[reason] ?? reason
}

/** Consumers (creddelivery.Consumer*), as a short phrase. */
const CONSUMERS: Record<string, string> = {
  sidecar_proxy: "LLM proxy",
  mcp_gateway: "MCP gateway",
  agent_env: "agent environment",
  peer_query_agent_env: "agent environment in an agent-to-agent query",
  agent_file: "agent file",
  stdio_mcp: "stdio MCP server",
  keeper: "Keeper command",
  outbound_http: "routine HTTP request",
  crew_service: "crew service container",
}

export function deliveryConsumerText(consumer: string): string {
  return CONSUMERS[consumer] ?? consumer
}

/**
 * The agent-to-agent query line (server: credentialPeerQueryLine). A peer
 * query runs the queried agent without a sidecar path, so a key the crew's
 * runs keep in the sidecar would go into that agent's environment. Shown on
 * its own line; a refusal fails only that query, not the crew's runs, so it
 * does not change the credential's mode.
 */
export interface PeerQueryLine {
  consumer: string
  mode: string
  reason: string
  /** exception | warned | refused: what happens under the current rollout flag. */
  outcome: string
}

const PEER_QUERY_OUTCOMES: Record<string, string> = {
  refused: "Agent-to-agent queries: refused – the key would have to go into the queried agent's environment.",
  warned:
    "Agent-to-agent queries: delivered into the queried agent's environment with a warning in the audit timeline; refused once credentials.delivery_v2 is on.",
  exception: "Agent-to-agent queries: delivered into the queried agent's environment under the approved exception.",
}

export function peerQueryLineText(line: PeerQueryLine | null | undefined): string {
  if (!line) return ""
  return PEER_QUERY_OUTCOMES[line.outcome] ?? `Agent-to-agent queries: ${line.outcome}`
}

/**
 * The crew service line (server: credentialConsumerLine, consumer
 * crew_service). A service whose env_refs name the credential gets its value
 * in the service container's environment. Shown on its own line like the
 * peer query; a refusal leaves the service's slot empty, so only an
 * exception changes the credential's mode.
 */
export type CrewServiceLine = PeerQueryLine

const CREW_SERVICE_OUTCOMES: Record<string, string> = {
  refused: "Crew services: withheld – a service's env_refs name it, and the service starts without it.",
  warned:
    "Crew services: delivered in plaintext to the service image (the crew service container's environment), with a warning in the audit timeline; refused once credentials.delivery_v2 is on.",
  exception: "Crew services: delivered into a crew service container's environment under the approved exception.",
}

export function crewServiceLineText(line: CrewServiceLine | null | undefined): string {
  if (!line) return ""
  return CREW_SERVICE_OUTCOMES[line.outcome] ?? `Crew services: ${line.outcome}`
}

/**
 * Whether an exception can be approved for this credential at all. The server
 * refuses SEALED (M-03) and handle-only with 422; the UI does not offer it.
 */
export function canApproveException(c: { sensitivity?: string | null; delivery_reason?: string | null }): boolean {
  if (c.sensitivity === "SEALED") return false
  if (c.delivery_reason === "handle_only" || c.delivery_reason === "sealed_agent_plaintext" || c.delivery_reason === SEALED_LONG_LIVED_TOKEN_REASON) return false
  return true
}

export const MAX_EXCEPTION_REASON_LENGTH = 1000

function agentDeliveryUrl(workspaceId: string, credentialId: string): string {
  return `/api/v1/credentials/${encodeURIComponent(credentialId)}/agent-delivery/exception?workspace_id=${encodeURIComponent(workspaceId)}`
}

export interface AgentDeliveryState {
  credential_id: string
  agent_delivery: string
  reason: string
  approved_by: string
  approved_at: string
  delivery_mode: DeliveryMode
  delivery_reason: string
}

type Fetcher = (input: string, init?: RequestInit) => Promise<Response>

async function readState(res: Response, fallback: string): Promise<AgentDeliveryState> {
  const data = (await res.json().catch(() => ({}))) as Partial<AgentDeliveryState> & { error?: string }
  if (!res.ok) throw new Error(typeof data.error === "string" ? data.error : `${fallback} (HTTP ${res.status}).`)
  return data as AgentDeliveryState
}

export async function approveAgentDeliveryException(fetcher: Fetcher, workspaceId: string, credentialId: string, reason: string): Promise<AgentDeliveryState> {
  const res = await fetcher(agentDeliveryUrl(workspaceId, credentialId), {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ reason: reason.trim() }),
  })
  return readState(res, "The exception was not approved")
}

export async function withdrawAgentDeliveryException(fetcher: Fetcher, workspaceId: string, credentialId: string): Promise<AgentDeliveryState> {
  const res = await fetcher(agentDeliveryUrl(workspaceId, credentialId), { method: "DELETE" })
  return readState(res, "The exception was not withdrawn")
}
