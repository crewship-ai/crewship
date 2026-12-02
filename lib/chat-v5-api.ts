// Typed client surface for Chat v5 backend additions.
//
// Several backend streams add to this file. Keep each stream's code inside
// its own section so concurrent edits merge cleanly.

// ============================================================================
// BACKEND-2 · model_retry (B3), message queue (B4), credential wait (B9)
// Wire shapes: components/features/chat/v5/BACKEND-API-2.md
// ============================================================================

/** Runtime ids carried by model_retry.metadata.runtime. */
export type ModelRetryRuntime = "claude_code" | "codex" | "opencode" | (string & {})

/** Normalised retry of a model API call (chat_event type "model_retry"). */
export interface ModelRetry {
  runtime: ModelRetryRuntime
  /** 1-based attempt that is about to run; 0 when the runtime did not say. */
  attempt: number
  /** 0 when the runtime does not publish its limit. */
  maxAttempts: number
  /** Milliseconds until the retry, when known. */
  delayMs?: number
  /** Absolute time of the retry, when known. */
  retryAt?: Date
  /** rate_limit, overloaded, server_error, unreachable, no_response, reconnecting, retrying, or the runtime's own class. */
  reason: string
  /** HTTP status of the failed call; 0 when there was none or it is unknown. */
  status: number
  message?: string
}

export const MODEL_RETRY_EVENT = "model_retry"

const RUNTIME_LABELS: Record<string, string> = {
  claude_code: "Claude Code",
  codex: "Codex",
  opencode: "OpenCode",
}

function finiteInt(v: unknown): number {
  return typeof v === "number" && Number.isFinite(v) && v >= 0 ? Math.floor(v) : 0
}

/** Reads a model_retry chat_event's metadata. Returns undefined for anything else. */
export function parseModelRetry(event: { type?: unknown; metadata?: unknown }): ModelRetry | undefined {
  if (event.type !== MODEL_RETRY_EVENT || !event.metadata || typeof event.metadata !== "object") return undefined
  const m = event.metadata as Record<string, unknown>
  const retry: ModelRetry = {
    runtime: typeof m.runtime === "string" ? m.runtime : "",
    attempt: finiteInt(m.attempt),
    maxAttempts: finiteInt(m.max_attempts),
    reason: typeof m.reason === "string" ? m.reason : "",
    status: finiteInt(m.status),
  }
  const delay = finiteInt(m.delay_ms)
  if (delay > 0) retry.delayMs = delay
  if (typeof m.retry_at === "string") {
    const at = new Date(m.retry_at)
    if (!Number.isNaN(at.getTime())) retry.retryAt = at
  }
  if (typeof m.message === "string" && m.message) retry.message = m.message
  return retry
}

/** Seconds until the retry at `now`, or undefined when unknown. */
export function modelRetrySecondsLeft(retry: ModelRetry, now: Date = new Date()): number | undefined {
  const ms = retry.retryAt ? retry.retryAt.getTime() - now.getTime() : retry.delayMs
  if (ms === undefined) return undefined
  return Math.max(0, Math.ceil(ms / 1000))
}

/**
 * The chat line for a retry, e.g.
 * "Claude Code can't reach the model API (503 · overloaded). Retrying in 4 s · attempt 2 of 5".
 */
export function formatModelRetry(retry: ModelRetry, now: Date = new Date()): string {
  const runtime = RUNTIME_LABELS[retry.runtime] ?? (retry.runtime || "The agent")
  const cause = [retry.status > 0 ? String(retry.status) : "", retry.reason.replace(/_/g, " ")].filter(Boolean).join(" · ")
  let line = `${runtime} can't reach the model API${cause ? ` (${cause})` : ""}.`
  const tail: string[] = []
  const seconds = modelRetrySecondsLeft(retry, now)
  tail.push(seconds === undefined ? "Retrying" : `Retrying in ${seconds} s`)
  if (retry.attempt > 0) tail.push(retry.maxAttempts > 0 ? `attempt ${retry.attempt} of ${retry.maxAttempts}` : `attempt ${retry.attempt}`)
  line += ` ${tail.join(" · ")}`
  return line
}

/** State of a queued message. paused waits for "Send now"; starting is on its way into the transcript. */
export type ChatQueueItemState = "queued" | "paused" | "starting"

export interface ChatQueueAttachment {
  name: string
  /** Path relative to the agent's working directory (attachments/<chat>/<id>/<file>). */
  path: string
}

export interface ChatQueueItem {
  id: string
  chatId: string
  /** The author. In a group chat each item keeps its own. */
  userId: string
  content: string
  attachments: ChatQueueAttachment[]
  position: number
  state: ChatQueueItemState
  createdAt: Date
}

/** A saved message that runs automatically once its agent has a model credential (B9). */
export interface ChatCredentialWait {
  chatId: string
  messageId: string
  userId: string
  agentId: string
  provider: string
  state: "waiting" | "starting"
  createdAt: Date
}

export interface ChatQueueState {
  chatId: string
  items: ChatQueueItem[]
  /** At least one item is paused (after Stop, a failed run, or a restart). */
  paused: boolean
  credentialWaits: ChatCredentialWait[]
}

/** WebSocket frame types of the queue. */
export const QUEUE_FRAME = {
  /** Server → sender: the send was queued. */
  messageQueued: "message_queued",
  /** Server → session channel: the chat's whole queue. */
  queueUpdated: "queue_updated",
  /** Server → requesting socket: result of queue_remove / queue_send_now. */
  actionResult: "queue_action_result",
  list: "queue_list",
  remove: "queue_remove",
  sendNow: "queue_send_now",
} as const

export interface MessageQueuedAck {
  sessionId: string
  itemId: string
  position: number
  receiptId?: string
}

export interface QueueActionResult {
  sessionId: string
  itemId: string
  action: "queue_remove" | "queue_send_now"
  ok: boolean
  /** For queue_send_now: the item started at once (the chat was idle). */
  started?: boolean
  error?: "not_found" | "not_author" | "unavailable"
  requestId?: string
}

function str(v: unknown): string {
  return typeof v === "string" ? v : ""
}

function date(v: unknown): Date {
  const d = new Date(str(v))
  return Number.isNaN(d.getTime()) ? new Date(0) : d
}

function record(v: unknown): Record<string, unknown> | undefined {
  if (typeof v === "string") {
    try {
      v = JSON.parse(v)
    } catch {
      return undefined
    }
  }
  return v && typeof v === "object" && !Array.isArray(v) ? (v as Record<string, unknown>) : undefined
}

const ITEM_STATES: ReadonlySet<string> = new Set(["queued", "paused", "starting"])

function parseQueueItem(v: unknown): ChatQueueItem | undefined {
  const m = record(v)
  if (!m || !str(m.id) || !ITEM_STATES.has(str(m.state))) return undefined
  const attachments = Array.isArray(m.attachments)
    ? m.attachments.flatMap((a) => {
        const r = record(a)
        return r && str(r.path) ? [{ name: str(r.name), path: str(r.path) }] : []
      })
    : []
  return {
    id: str(m.id),
    chatId: str(m.chat_id),
    userId: str(m.user_id),
    content: str(m.content),
    attachments,
    position: finiteInt(typeof m.position === "number" && m.position < 0 ? 0 : m.position),
    state: str(m.state) as ChatQueueItemState,
    createdAt: date(m.created_at),
  }
}

function parseWait(v: unknown): ChatCredentialWait | undefined {
  const m = record(v)
  if (!m || !str(m.message_id)) return undefined
  return {
    chatId: str(m.chat_id),
    messageId: str(m.message_id),
    userId: str(m.user_id),
    agentId: str(m.agent_id),
    provider: str(m.provider),
    state: str(m.state) === "starting" ? "starting" : "waiting",
    createdAt: date(m.created_at),
  }
}

/** Reads a queue_updated payload. */
export function parseQueueState(payload: unknown): ChatQueueState | undefined {
  const m = record(payload)
  if (!m || !str(m.chat_id)) return undefined
  const items = Array.isArray(m.items) ? m.items.flatMap((i) => parseQueueItem(i) ?? []) : []
  const credentialWaits = Array.isArray(m.credential_waits) ? m.credential_waits.flatMap((w) => parseWait(w) ?? []) : []
  return { chatId: str(m.chat_id), items, paused: m.paused === true, credentialWaits }
}

/** Reads a message_queued payload. */
export function parseMessageQueued(payload: unknown): MessageQueuedAck | undefined {
  const m = record(payload)
  if (!m || !str(m.item_id) || !str(m.session_id)) return undefined
  return { sessionId: str(m.session_id), itemId: str(m.item_id), position: finiteInt(m.position), ...(str(m.receipt_id) ? { receiptId: str(m.receipt_id) } : {}) }
}

/** Reads a queue_action_result payload. */
export function parseQueueActionResult(payload: unknown): QueueActionResult | undefined {
  const m = record(payload)
  const action = str(m?.action)
  if (!m || (action !== "queue_remove" && action !== "queue_send_now")) return undefined
  const error = str(m.error)
  return {
    sessionId: str(m.session_id),
    itemId: str(m.item_id),
    action,
    ok: m.ok === true,
    ...(typeof m.started === "boolean" ? { started: m.started } : {}),
    ...(error === "not_found" || error === "not_author" || error === "unavailable" ? { error } : {}),
    ...(str(m.request_id) ? { requestId: str(m.request_id) } : {}),
  }
}

/** A frame the WebSocket hook can send. */
export type ChatV5Frame = {
  type: string
  channel: string
  payload: string
}

/** send_message that is queued instead of refused when the chat has a live run. */
export function queuedSendFrame(sessionId: string, content: string, receiptId?: string): ChatV5Frame {
  return {
    type: "send_message",
    channel: `session:${sessionId}`,
    payload: JSON.stringify({ session_id: sessionId, content, queue_if_busy: true, ...(receiptId ? { receipt_id: receiptId } : {}) }),
  }
}

export function queueListFrame(sessionId: string): ChatV5Frame {
  return { type: QUEUE_FRAME.list, channel: `session:${sessionId}`, payload: JSON.stringify({ session_id: sessionId }) }
}

export function queueRemoveFrame(sessionId: string, itemId: string, requestId?: string): ChatV5Frame {
  return { type: QUEUE_FRAME.remove, channel: `session:${sessionId}`, payload: JSON.stringify({ session_id: sessionId, item_id: itemId, ...(requestId ? { request_id: requestId } : {}) }) }
}

export function queueSendNowFrame(sessionId: string, itemId: string, requestId?: string): ChatV5Frame {
  return { type: QUEUE_FRAME.sendNow, channel: `session:${sessionId}`, payload: JSON.stringify({ session_id: sessionId, item_id: itemId, ...(requestId ? { request_id: requestId } : {}) }) }
}

/** Not-run code of a message kept because the agent had no model credential. */
export const MODEL_CREDENTIAL_MISSING = "model_credential_missing"

/**
 * True only when the server recorded an automatic run for this message, so
 * the UI may say "Your message is kept and will be answered after that."
 * Reads an error chat_event's metadata or a not-run note's metadata.
 */
export function waitsForCredential(metadata: Record<string, unknown> | undefined): boolean {
  return metadata?.waiting_for_credential === true
}

// ============================================================================
// end BACKEND-2
// ============================================================================
