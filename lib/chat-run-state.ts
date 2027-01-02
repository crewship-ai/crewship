/**
 * Chat recovery (PRD 6.0, O1–O5): the server-confirmed facts about a chat that
 * both the history response and the WebSocket `run_state` frame carry.
 *
 * - `revision` grows with every persisted transcript line. A client that
 *   rendered revision N and hears about N+k reloads history; a history
 *   response older than what is on screen is stale and is ignored.
 * - `status` is the latest run's state as the server knows it. The chat must
 *   not guess it: "Agent is working", "Stopped" and "This reply was
 *   interrupted…" are each backed by one of these values.
 * - `partial_saved` is true only when the partial reply is confirmed saved;
 *   only then may the UI say "Everything above is saved."
 */
import { apiFetch } from "@/lib/api-fetch"
import { requireApiPathSegment } from "@/lib/api-path-segment"

export type ChatRunStatus = "running" | "completed" | "stopped" | "interrupted" | "idle"

export interface ChatRunState {
  status: ChatRunStatus
  runId?: string
  /** Transcript revision the state was derived at. Undefined from a server that does not report one. */
  revision?: number
  lastMessageId?: string
  partialSaved: boolean
  /** Why an interrupted run ended (server_restart, runtime_lost, timeout, container_stopped …), when the server says. */
  interruptCause?: string
  /** When the run was cut off, when the server says (ISO 8601). */
  interruptedAt?: string
  /** The server lost track of this run; it still holds the chat. */
  held?: boolean
  /** What became of a stop that did not simply end the run. */
  stopState?: ChatStopState
  /** The agent was found at work after a server restart, and what becomes of its reply. */
  survivedRestart?: ChatSurvivedRestart
  /** This person's own saved message runs once the crew's environment is built: the notice of that. Only in the answer to a resume. */
  environmentWait?: { content: string; metadata: Record<string, unknown> }
}

/** `reply_unknown`: nobody knows whether its output is still collected. `reply_lost`: only the earlier server could read it. */
export type ChatSurvivedRestart = "reply_unknown" | "reply_lost"

/**
 * - `refused`: the stop did not reach the agent, which goes on working.
 * - `unsupported`: the same, because stopping this agent is not verified with the server's container runtime.
 * - `unconfirmed`: nobody can say whether the agent still works.
 * - `not_allowed`: another person's run holds the chat, and this one may not stop it. Only a `cancel_result` says so.
 * - `command_may_finish`: the agent has stopped, a command it had started may still finish.
 */
export type ChatStopState = "refused" | "unsupported" | "unconfirmed" | "not_allowed" | "command_may_finish"

const STOP_STATES: ReadonlySet<unknown> = new Set<ChatStopState>(["refused", "unsupported", "unconfirmed", "command_may_finish"])

/** The stop state a `cancel_result` reason stands for. */
export function stopStateOfReason(reason: unknown): ChatStopState | undefined {
  switch (reason) {
    case "stop_refused": return "refused"
    case "stop_unsupported": return "unsupported"
    case "stop_unconfirmed": return "unconfirmed"
    case "stop_not_allowed": return "not_allowed"
    case "command_may_finish": return "command_may_finish"
    default: return undefined
  }
}

/** Stable code of a history read that failed on the server (never an empty chat). */
export const HISTORY_UNAVAILABLE_CODE = "chat_history_unavailable"

const STATUSES: ReadonlySet<string> = new Set<ChatRunStatus>(["running", "completed", "stopped", "interrupted", "idle"])

function finiteRevision(value: unknown): number | undefined {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0 ? value : undefined
}

function environmentWait(raw: unknown): Pick<ChatRunState, "environmentWait"> {
  if (!raw || typeof raw !== "object") return {}
  const { content, ...metadata } = raw as Record<string, unknown>
  return typeof content === "string" && content ? { environmentWait: { content, metadata } } : {}
}

/** Parse a `run_state` object from the history response or a WS frame payload. Unknown shapes yield null. */
export function parseChatRunState(raw: unknown): ChatRunState | null {
  if (!raw || typeof raw !== "object") return null
  const value = raw as Record<string, unknown>
  if (typeof value.status !== "string" || !STATUSES.has(value.status)) return null
  return {
    status: value.status as ChatRunStatus,
    runId: typeof value.run_id === "string" && value.run_id ? value.run_id : undefined,
    revision: finiteRevision(value.revision),
    lastMessageId: typeof value.last_message_id === "string" && value.last_message_id ? value.last_message_id : undefined,
    partialSaved: value.partial_saved === true,
    ...(typeof value.interrupt_cause === "string" && value.interrupt_cause ? { interruptCause: value.interrupt_cause } : {}),
    ...(value.held_reason === "needs_reconciliation" ? { held: true } : {}),
    ...environmentWait(value.environment_wait),
    ...(STOP_STATES.has(value.stop_state) ? { stopState: value.stop_state as ChatStopState } : {}),
    ...(value.survived_restart === "reply_unknown" || value.survived_restart === "reply_lost" ? { survivedRestart: value.survived_restart } : {}),
    ...(typeof value.interrupted_at === "string" && !Number.isNaN(Date.parse(value.interrupted_at)) ? { interruptedAt: value.interrupted_at } : {}),
  }
}

/** The revision a history response was read at (top-level `revision`, else the run state's). */
export function historyRevision(body: unknown): number | undefined {
  if (!body || typeof body !== "object") return undefined
  const value = body as Record<string, unknown>
  return finiteRevision(value.revision) ?? parseChatRunState(value.run_state)?.revision
}

/** Is `incoming` strictly newer than `known`? Unknown revisions are never "newer". */
export function isNewerRevision(incoming: number | undefined, known: number | undefined): boolean {
  return incoming !== undefined && known !== undefined && incoming > known
}

/** Is a history response at `incoming` older than what is already rendered? */
export function isStaleRevision(incoming: number | undefined, rendered: number | undefined): boolean {
  return incoming !== undefined && rendered !== undefined && incoming < rendered
}

/**
 * Explicit Stop of the caller's own restricted run (O4). Leaving the chat never
 * stops a restricted run; this does. Resolves true when a run was stopped,
 * false when there was none (or the request failed).
 */
export async function stopRestrictedRun(sessionId: string, workspaceId: string): Promise<boolean> {
  try {
    const response = await apiFetch(`/api/v1/chats/${requireApiPathSegment(sessionId)}/restricted-run/stop?workspace_id=${encodeURIComponent(workspaceId)}`, { method: "POST" })
    return response.status === 204
  } catch {
    return false
  }
}
