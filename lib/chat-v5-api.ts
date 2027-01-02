/**
 * Typed client for the chat v5 server endpoints.
 *
 * Several agents add to this file. Each owns one clearly marked section; keep
 * additions inside your own section so merges stay mechanical.
 */

import { lostRunNotice } from "@/lib/chat-not-run"
import { uploadAnswerRefusal, uploadFailureLabel } from "@/lib/chat-attachment-queue"
import { chatTimestampSchema } from "@/lib/chat-event-contract"
import { apiFetch } from "@/lib/api-fetch"
import { randomUUIDv4 } from "@/lib/random-id"
import { requireApiPathSegment } from "@/lib/api-path-segment"

/* ==========================================================================
 * B10 · first send of a new agent chat (LIST+NEW)
 * POST /api/v1/agents/{agentId}/chats/start
 *
 * One client request id carries the whole first send. The first request that
 * names it creates the chat; every later request with it continues that chat,
 * so a double click or a retry after a timeout never makes a second chat or a
 * second message. The step can be split: `send: false` with one file per call
 * stores files, the browser may import a workbook into a Sheet tied to the
 * chat, and `send: true` sends the message once.
 * ======================================================================== */

/** `queued`: the agent was busy with another run; the message waits in the new chat's queue (`item_id`) and runs once the agent is free. */
export type ChatStartState = "prepared" | "sent" | "not_run" | "sending" | "queued"

export interface ChatStartAttachment {
  /** The attachment's id; the agent reads a blob attachment by it. */
  id: string
  filename: string
  size: number
  /** `attachments/<chatId>/<id>/<file>`: the reference the message names. */
  path: string
  /** The file inside the crew container; empty for a blob attachment. */
  agent_path: string
  /** `blob`: stored outside every container. `output`: a file in the agent's tree (older uploads). */
  storage: "blob" | "output"
}

export interface ChatStartResult {
  chat_id: string
  message_id?: string
  state: ChatStartState
  /** The queue item of a queued first message (state `queued`). */
  item_id?: string
  /** An earlier request with the same key already did this. */
  replayed: boolean
  attachments: ChatStartAttachment[]
}

/** Machine-readable refusal codes the server names. */
export type ChatStartErrorCode =
  | "restricted_member"
  | "attachment_failed"
  | "in_progress"
  | "agent_busy"
  | "provisioning"
  | "unavailable"
  | "not_sent"
  | "network"
  | "unknown"

export class ChatStartError extends Error {
  /** The chat this request already created, when it got that far. A retry with the same key resumes it. */
  readonly chatId: string | null
  readonly status: number
  readonly code: ChatStartErrorCode
  constructor(message: string, status: number, code: ChatStartErrorCode, chatId: string | null) {
    super(message)
    this.name = "ChatStartError"
    this.status = status
    this.code = code
    this.chatId = chatId
  }
  /** True when the same request may simply be sent again. */
  get retryable(): boolean {
    return this.code !== "restricted_member" && this.status !== 400 && this.status !== 403 && this.status !== 404 && this.status !== 413
  }
}

/** A fresh idempotency key for one first send. Keep it until the send succeeds. */
export function newChatStartKey(): string {
  return `cs_${randomUUIDv4().replace(/-/g, "")}`
}

export interface ChatStartRequest {
  workspaceId: string
  agentId: string
  clientRequestId: string
  /** The exact message content; required when `send` is true. */
  content?: string
  send: boolean
  /** Message metadata, validated by the server like a socket send's. */
  metadata?: Record<string, unknown>
  /** Files stored on the chat. The server checks each file and the combined size. */
  files?: File[]
  signal?: AbortSignal
}

const KNOWN_CODES: readonly ChatStartErrorCode[] = ["restricted_member", "attachment_failed", "in_progress", "agent_busy", "provisioning", "unavailable", "not_sent"]

/** A picked file the server did not confirm. The message must not go out without it. */
export function fileNotAttached(name: string, reason: string, status: number, chatId: string | null): ChatStartError {
  return new ChatStartError(`The message was not sent: ${name} is not attached (${uploadFailureLabel(reason, name)}).`, status, "attachment_failed", chatId)
}

export async function startAgentChat(req: ChatStartRequest): Promise<ChatStartResult> {
  const url = `/api/v1/agents/${encodeURIComponent(req.agentId)}/chats/start?workspace_id=${encodeURIComponent(req.workspaceId)}`
  let init: RequestInit
  if (req.files && req.files.length > 0) {
    const form = new FormData()
    form.append("client_request_id", req.clientRequestId)
    form.append("content", req.content ?? "")
    form.append("send", req.send ? "true" : "false")
    form.append("queue_if_busy", "true")
    if (req.metadata) form.append("metadata", JSON.stringify(req.metadata))
    for (const file of req.files) form.append("file", file, file.name)
    init = { method: "POST", body: form }
  } else {
    init = {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ client_request_id: req.clientRequestId, content: req.content ?? "", send: req.send, queue_if_busy: true, ...(req.metadata ? { metadata: req.metadata } : {}) }),
    }
  }
  let res: Response
  try {
    res = await apiFetch(url, { ...init, signal: req.signal })
  } catch (error) {
    if (error instanceof Error && error.name === "AbortError") throw error
    throw new ChatStartError("Couldn't reach the server. Check your connection and try again.", 0, "network", null)
  }
  let json = true
  const body = (await res.json().catch((error: unknown) => {
    if (error instanceof Error && error.name === "AbortError") throw error
    json = false
    return {}
  })) as Partial<ChatStartResult> & { error?: string; code?: string }
  // A sign-in page or a proxy answers with HTML, sometimes even with 200.
  const foreign = req.files?.length && !json ? uploadAnswerRefusal(res.status, false) : undefined
  if (foreign) throw fileNotAttached(req.files![0].name, foreign, res.status, null)
  if (res.ok) {
    return {
      chat_id: String(body.chat_id ?? ""),
      ...(body.message_id ? { message_id: body.message_id } : {}),
      ...(body.item_id ? { item_id: String(body.item_id) } : {}),
      state: (body.state ?? "prepared") as ChatStartState,
      replayed: !!body.replayed,
      attachments: Array.isArray(body.attachments) ? body.attachments : [],
    }
  }
  const code = KNOWN_CODES.includes(body.code as ChatStartErrorCode) ? (body.code as ChatStartErrorCode) : "unknown"
  if (res.status === 409 && code === "agent_busy" && typeof body.error === "string" && lostRunNotice(body.error)) {
    throw new ChatStartError("An earlier run may still be active. Check the conversation before sending again.", res.status, code, typeof body.chat_id === "string" ? body.chat_id : null)
  }
  throw new ChatStartError(typeof body.error === "string" && body.error ? body.error : "The message was not sent. Try again.", res.status, code, typeof body.chat_id === "string" ? body.chat_id : null)
}

/* ======================================================= end of B10 section */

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
  /** Known reasons for a paused item. Never forward arbitrary server text. */
  notRunReason?: "author_busy" | "authority_required" | "authority_revoked"
  /** Only a valid server time. Older servers can omit it. */
  createdAt?: Date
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
  /** Saved messages that start on their own once the crew or the server has a free run place. */
  placeWaits?: ChatCredentialWait[]
  /**
   * Why `queued` items do not start although nothing runs in the chat
   * (`held_reason`), e.g. "model_credential_missing". Absent when nothing
   * holds them. Unknown values are kept so the UI can show a generic hold.
   */
  heldReason?: string
}

/** WebSocket frame types of the queue. */
export const QUEUE_FRAME = {
  /** Server → sender: the send was queued. */
  messageQueued: "message_queued",
  /**
   * Server → sender: the send repeated a client_message_id the server had
   * already accepted (safe retry). Nothing ran again; the original is named.
   */
  messageAccepted: "message_accepted",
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
  /** True when this ack answers a repeat of a send still waiting in the queue. */
  duplicate?: boolean
}

/**
 * The answer to a send that repeated an accepted client_message_id and no
 * longer waits in the queue: `saved` (the original is a transcript message)
 * or `removed` (it was queued and removed before it ran).
 */
export interface MessageAcceptedAck {
  sessionId: string
  status: "saved" | "removed"
  clientMessageId?: string
  messageId?: string
  itemId?: string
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
  const received = chatTimestampSchema.safeParse(m.created_at)
  const reason = m.state === "paused" ? m.not_run_reason : undefined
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
    ...(reason === "author_busy" || reason === "authority_required" || reason === "authority_revoked"
      ? { notRunReason: reason } : {}),
    createdAt: received.success ? new Date(received.data) : undefined,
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
  const placeWaits = Array.isArray(m.place_waits) ? m.place_waits.flatMap((w) => parseWait(w) ?? []) : []
  const heldReason = str(m.held_reason)
  return { chatId: str(m.chat_id), items, paused: m.paused === true, credentialWaits, ...(placeWaits.length ? { placeWaits } : {}), ...(heldReason ? { heldReason } : {}) }
}

/** Reads a message_queued payload. */
export function parseMessageQueued(payload: unknown): MessageQueuedAck | undefined {
  const m = record(payload)
  if (!m || !str(m.item_id) || !str(m.session_id)) return undefined
  return { sessionId: str(m.session_id), itemId: str(m.item_id), position: finiteInt(m.position), ...(str(m.receipt_id) ? { receiptId: str(m.receipt_id) } : {}), ...(m.duplicate === true ? { duplicate: true } : {}) }
}

/** Reads a message_accepted payload (a repeated send, safe retry). */
export function parseMessageAccepted(payload: unknown): MessageAcceptedAck | undefined {
  const m = record(payload)
  const status = str(m?.status)
  if (!m || !str(m.session_id) || m.duplicate !== true || (status !== "saved" && status !== "removed")) return undefined
  return {
    sessionId: str(m.session_id),
    status,
    ...(str(m.client_message_id) ? { clientMessageId: str(m.client_message_id) } : {}),
    ...(str(m.message_id) ? { messageId: str(m.message_id) } : {}),
    ...(str(m.item_id) ? { itemId: str(m.item_id) } : {}),
    ...(str(m.receipt_id) ? { receiptId: str(m.receipt_id) } : {}),
  }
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

/** Per-send opt-ins of a Chat v5 client. A send without them gets the pre-v5 server behaviour exactly. */
export const CHAT_V5_SEND_OPT_INS = {
  /** B4 / serial mailbox: when the chat or its agent is busy, queue the message (private message_queued ack) instead of refusing it. */
  queue_if_busy: true,
  /** B9: keep a message whose agent has no model credential and run it once a credential is added. */
  defer_on_missing_credential: true,
  /** B8: pass attachments to runtimes that take files natively. */
  native_attachments: true,
  /** OpenCode --thinking, so reasoning streams. */
  stream_reasoning: true,
} as const

/** send_message that is queued instead of refused when the chat has a live run. */
export function queuedSendFrame(sessionId: string, content: string, receiptId?: string, clientMessageId?: string): ChatV5Frame {
  return {
    type: "send_message",
    channel: `session:${sessionId}`,
    payload: JSON.stringify({
      session_id: sessionId,
      content,
      ...CHAT_V5_SEND_OPT_INS,
      ...(receiptId ? { receipt_id: receiptId } : {}),
      ...(clientMessageId ? { client_message_id: clientMessageId } : {}),
    }),
  }
}

/**
 * Stable send_message.client_message_id per composed message. The same chat
 * and text get the same id until the server confirms the send (settle), so a
 * send that did not leave, or whose answer was lost in a reconnect, is sent
 * again under the same id and the server's mailbox does not queue it twice.
 * A different text, chat, or a confirmed send starts a new id.
 */
export interface ClientMessageIds {
  idFor(sessionId: string, content: string, draftId?: string): string
  settle(id: string | undefined): void
  /** An unconfirmed message went back to the box: the same words keep its id. */
  adopt(sessionId: string, content: string, id: string, since?: number): void
  /** When this id was first given out. */
  since(id: string): number | undefined
}

/** An id is not given out again after this: the server remembers one for 30
 *  days, and a send may still be repeated for a day after it was made. */
export const CLIENT_MESSAGE_ID_REUSE_MS = 28 * 24 * 60 * 60 * 1000

export function createClientMessageIds(newId: () => string): ClientMessageIds {
  let current: { sessionId: string; content: string; id: string; since: number } | null = null
  return {
    idFor(sessionId, content, draftId) {
      if (!current || current.sessionId !== sessionId || current.content !== content || Date.now() - current.since > CLIENT_MESSAGE_ID_REUSE_MS) {
        current = { sessionId, content, id: draftId ?? newId(), since: Date.now() }
      }
      return current.id
    },
    settle(id) {
      if (id && current?.id === id) current = null
    },
    adopt(sessionId, content, id, since = Date.now()) {
      current = { sessionId, content, id, since }
    },
    since: (id) => (current?.id === id ? current.since : undefined),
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

/** K3: the standing approval a decision card offers (decision.always_allow). */
export interface DecisionAlwaysAllow {
  kind: "routine_gate"
  /** "Always allow in <scope_label>". */
  scope_label: string
  pipeline_slug: string
  step_id: string
  definition_hash: string
  prior_approvals: number
}

export type AlwaysAllowResult =
  | { ok: true; grantId: string }
  | { ok: false; reason: "changed" | "exists" | "forbidden" | "failed"; message: string }

/**
 * Records "Always allow in <place>" through the routine trust endpoint. A
 * routine edited since the card was shown answers "changed" (the hash no
 * longer matches); the gate then still asks.
 */
export async function recordAlwaysAllow(workspaceId: string, allow: DecisionAlwaysAllow): Promise<AlwaysAllowResult> {
  let res: Response
  try {
    res = await apiFetch(`/api/v1/workspaces/${encodeURIComponent(workspaceId)}/pipelines/${encodeURIComponent(allow.pipeline_slug)}/trust`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ step_id: allow.step_id, definition_hash: allow.definition_hash, prior_approvals: allow.prior_approvals, reason: "Always allow, from the chat" }),
    })
  } catch {
    return { ok: false, reason: "failed", message: "Couldn't reach the server. Try again." }
  }
  const body = (await res.json().catch(() => ({}))) as { id?: unknown; error?: unknown }
  const message = typeof body.error === "string" ? body.error : "Couldn't save the rule. Try again."
  if (res.ok) return { ok: true, grantId: typeof body.id === "string" ? body.id : "" }
  if (res.status === 409) return { ok: false, reason: message.includes("already trusted") ? "exists" : "changed", message }
  if (res.status === 403) return { ok: false, reason: "forbidden", message }
  return { ok: false, reason: "failed", message }
}

// ---- V3 · agent card (GET /api/v1/agents/{agentId}/card) ----

export interface AgentCardTool {
  name: string
  display_name: string
  /** "workspace" or "crew": where the MCP server is defined. */
  scope: string
}

export interface AgentCardSkill {
  name: string
  display_name: string
  slug: string
  enabled: boolean
}

export interface AgentCardMemory {
  state: "available" | "empty" | "unavailable" | (string & {})
  count: number
  last_updated_at: string | null
}

export interface AgentCard {
  agent_id: string
  adapter: string
  provider: string
  model: string
  /** CLI version the agent's last finished run reported; null before any. */
  runtime_version: string | null
  runtime_version_at: string | null
  tool_profile: string | null
  tools: AgentCardTool[]
  memory: AgentCardMemory
  skills: AgentCardSkill[]
}

/** The agent card in one read. Throws on a non-2xx (404: not in this workspace). */
export async function fetchAgentCard(agentId: string): Promise<AgentCard> {
  const id = requireApiPathSegment(agentId)
  const response = await apiFetch(`/api/v1/agents/${id}/card`)
  if (!response.ok) throw new Error(`agent card: ${response.status}`)
  return await response.json() as AgentCard
}

// ---- V15 · attachments recorded on the saved user message ----

/** One entry of a saved user message's metadata.attachments. */
export interface MessageAttachment {
  id: string
  filename: string
  content_type: string
  size_bytes: number
  /** Agent-relative path, as named in the message text. */
  path: string
  /** Permission-checked bytes: images and PDFs inline, others download. */
  preview_url: string
}

/** The attachments a saved user message carries; [] when none or malformed. */
export function parseMessageAttachments(metadata: Record<string, unknown> | undefined): MessageAttachment[] {
  const list = metadata?.attachments
  if (!Array.isArray(list)) return []
  const out: MessageAttachment[] = []
  for (const item of list) {
    if (!item || typeof item !== "object") continue
    const v = item as Record<string, unknown>
    if (typeof v.id !== "string" || typeof v.preview_url !== "string" || !v.preview_url.startsWith("/api/v1/")) continue
    out.push({
      id: v.id,
      filename: typeof v.filename === "string" ? v.filename : "",
      content_type: typeof v.content_type === "string" ? v.content_type : "",
      size_bytes: typeof v.size_bytes === "number" && v.size_bytes >= 0 ? v.size_bytes : 0,
      path: typeof v.path === "string" ? v.path : "",
      preview_url: v.preview_url,
    })
  }
  return out
}

// ---- K5 · routine cost per run (GET .../pipelines/{slug}/cost-estimate) ----

export type RoutineCostMethod = "recent_runs" | "agent_history" | "no_model_steps" | "unknown" | (string & {})

export interface RoutineCostEstimate {
  /** USD per run. null = unknown; absent = the viewer may not see costs. */
  estimate_usd?: number | null
  method: RoutineCostMethod
  sample_runs: number
  /** One sentence on how the estimate was computed. */
  basis: string
  unknown_steps?: string[]
}

export async function fetchRoutineCostEstimate(workspaceId: string, slug: string): Promise<RoutineCostEstimate> {
  const ws = requireApiPathSegment(workspaceId)
  const s = requireApiPathSegment(slug)
  const response = await apiFetch(`/api/v1/workspaces/${ws}/pipelines/${s}/cost-estimate`)
  if (!response.ok) throw new Error(`routine cost estimate: ${response.status}`)
  return await response.json() as RoutineCostEstimate
}

// ---- N4 · private channel (POST /api/v1/conversations) ----

export type ConversationVisibility = "public" | "private"

/** Body for a private channel: listed, read and notified for its members only;
 *  the creator adds members (POST .../participants); agents are refused (400).
 *  Responses carry `visibility` and `access_scope: "participants"`. */
export function privateChannelBody(title: string, memberIds: string[]): { kind: "channel"; visibility: ConversationVisibility; title: string; member_ids: string[] } {
  return { kind: "channel", visibility: "private", title: title.trim(), member_ids: memberIds }
}

// ---- P6 · who can open the Artifacts panel's items ----

export type ArtifactsAudienceReason =
  | "no_crew" | "agent_files_workspace_readable" | "page_shared_beyond_chat" | "page_unknown" | "too_many_members" | (string & {})

export interface ChatArtifactsAudience {
  /** true only when "Only people in this chat and <crew_name> can open these." is true. */
  audience_confirmed: boolean
  crew_name: string
  /** Workspace members outside the chat and the crew who can open the agent's files; null when not counted. */
  outside_readers: number | null
  reasons: ArtifactsAudienceReason[]
}

/** Pass the page ids the panel lists under "Made in this chat" (at most 10). */
export async function fetchChatArtifactsAudience(chatId: string, workspaceId: string, pageIds: readonly string[] = []): Promise<ChatArtifactsAudience> {
  const id = requireApiPathSegment(chatId)
  const query = new URLSearchParams({ workspace_id: workspaceId })
  for (const page of pageIds.slice(0, 10)) query.append("page_id", page)
  const response = await apiFetch(`/api/v1/chats/${id}/artifacts-audience?${query.toString()}`)
  if (!response.ok) throw new Error(`artifacts audience: ${response.status}`)
  return await response.json() as ChatArtifactsAudience
}

// ============================================================================
// end BACKEND-2
// ============================================================================

// ============================================================================
// BACKEND-1 · answer again / edit last message (B1), context report (B5)
// Wire shapes: components/features/chat/v5/BACKEND-API.md
// ============================================================================

export type RerunKind = "answer_again" | "edit_last"

export type RerunConflictReason =
  | "not_last_turn"
  | "conversation_changed"
  | "run_active"
  | "agent_busy"
  | "unsupported_chat"
  | "unsupported_turn"
  | "environment_not_ready"

export interface RerunAccepted {
  status: "accepted"
  kind: RerunKind
  run_id: string
  trigger_message_id: string
  superseded_message_ids: string[]
  revision: number
}

export interface RerunConflict {
  error: string
  reason: RerunConflictReason
  revision?: number
}

export type RerunResult =
  | { ok: true; accepted: RerunAccepted; replayed: boolean }
  | { ok: false; status: number; conflict?: RerunConflict; message: string }

export interface ChatTarget {
  agentId: string
  chatId: string
  workspaceId?: string | null
}

export interface RerunOptions {
  sendOptIns?: typeof CHAT_V5_SEND_OPT_INS
  /** Reuse one key for every retry of the same action. Generated when absent. */
  idempotencyKey?: string
  /** Retries after a network failure or a 503 "still starting"; default 2. */
  retries?: number
  /** Delay between retries in ms; default 750. */
  retryDelayMs?: number
}

const REASON_TEXT: Record<RerunConflictReason, string> = {
  not_last_turn: "Only the last answer can be answered again, and only your last message can be edited.",
  conversation_changed: "This conversation changed in the meantime. The latest version is shown.",
  run_active: "A reply is still running. Wait for it to finish, or stop it first.",
  agent_busy: "The agent is busy with another task. Try again once it is free.",
  unsupported_chat: "Group chats do not keep answer versions.",
  unsupported_turn: "This message cannot be repeated. Send it again as a new message.",
  environment_not_ready: "The agent's environment is not ready yet. Send a message to start it.",
}

/** User-facing sentence for a refused rerun. */
export function rerunConflictMessage(conflict?: RerunConflict): string {
  if (conflict && conflict.reason in REASON_TEXT) return REASON_TEXT[conflict.reason]
  return conflict?.error || "The new version could not start."
}

export function newIdempotencyKey(): string {
  return randomUUIDv4()
}

type ChatRoute = "answer-again" | "edit-last" | "context-summary"

function chatBase(target: ChatTarget, route: ChatRoute): string {
  const agentId = requireApiPathSegment(target.agentId)
  const chatId = requireApiPathSegment(target.chatId)
  // Each path written out, so the route scanner matches it to a registered route.
  const path = route === "answer-again" ? `/api/v1/agents/${agentId}/chats/${chatId}/answer-again`
    : route === "edit-last" ? `/api/v1/agents/${agentId}/chats/${chatId}/edit-last`
    : `/api/v1/agents/${agentId}/chats/${chatId}/context-summary`
  return target.workspaceId ? `${path}?workspace_id=${encodeURIComponent(target.workspaceId)}` : path
}

/** The v5 send opt-ins a rerun honours (a rerun is never kept waiting). */
function rerunOptIns(sendOptIns?: typeof CHAT_V5_SEND_OPT_INS): { native_attachments?: true; stream_reasoning?: true } {
  const { native_attachments, stream_reasoning } = sendOptIns ?? {}
  return { ...(native_attachments ? { native_attachments } : {}), ...(stream_reasoning ? { stream_reasoning } : {}) }
}

const wait = (ms: number) => new Promise<void>(resolve => setTimeout(resolve, ms))

async function postRerun(target: ChatTarget, route: "answer-again" | "edit-last", body: Record<string, unknown>, options: RerunOptions = {}): Promise<RerunResult> {
  const key = options.idempotencyKey ?? newIdempotencyKey()
  const retries = Math.max(0, options.retries ?? 2)
  const delay = options.retryDelayMs ?? 750
  let lastMessage = "The new version could not start."
  for (let attempt = 0; attempt <= retries; attempt++) {
    if (attempt > 0) await wait(delay)
    let response: Response
    try {
      response = await apiFetch(chatBase(target, route), {
        method: "POST",
        headers: { "Content-Type": "application/json", "Idempotency-Key": key },
        body: JSON.stringify(body),
      })
    } catch {
      // The request may have reached the server: the same key makes the
      // retry return that outcome instead of starting a second run.
      lastMessage = "Not connected — try again when chat reconnects."
      continue
    }
    const payload: unknown = await response.json().catch(() => undefined)
    if (response.status === 202) {
      return { ok: true, accepted: payload as RerunAccepted, replayed: response.headers.get("Idempotent-Replayed") === "true" }
    }
    if (response.status === 409) {
      const conflict = payload as RerunConflict | undefined
      return { ok: false, status: 409, conflict, message: rerunConflictMessage(conflict) }
    }
    const error = payload && typeof payload === "object" && "error" in payload && typeof (payload as { error: unknown }).error === "string"
      ? (payload as { error: string }).error
      : lastMessage
    if (response.status === 503) {
      lastMessage = error
      continue
    }
    return { ok: false, status: response.status, message: error }
  }
  return { ok: false, status: 0, message: lastMessage }
}

/** Answer the last finished turn again. turnId: the answer's message or run
 *  id, or the person's last message id when it has no answer. */
export function answerAgain(target: ChatTarget, turnId: string, expectedRevision?: number, options?: RerunOptions): Promise<RerunResult> {
  return postRerun(target, "answer-again", { turn_id: turnId, ...(expectedRevision !== undefined ? { expected_revision: expectedRevision } : {}), ...rerunOptIns(options?.sendOptIns) }, options)
}

/** Replace the person's last message (and its answer) and run the edit. */
export function editLastMessage(target: ChatTarget, messageId: string, content: string, expectedRevision?: number, options?: RerunOptions): Promise<RerunResult> {
  return postRerun(target, "edit-last", { message_id: messageId, content, ...(expectedRevision !== undefined ? { expected_revision: expectedRevision } : {}), ...rerunOptIns(options?.sendOptIns) }, options)
}

export interface ContextSummary {
  available: boolean
  run_id?: string
  summarized_messages?: number
  summary?: string
  created_at?: string
}

/** The latest summary of older messages composed into the chat's context. */
export async function fetchContextSummary(target: ChatTarget): Promise<ContextSummary> {
  const response = await apiFetch(chatBase(target, "context-summary"))
  if (!response.ok) throw new Error(`context summary: ${response.status}`)
  return await response.json() as ContextSummary
}

/** Context report carried by the context_report event, the saved answer's
 *  metadata.context and the history response's context. */
export interface ContextReport {
  history_messages: number
  summarized_messages: number
  dropped_messages: number
  summarized: boolean
  summary_available: boolean
  history_tokens: number
  history_budget_tokens: number
  prompt_tokens: number
  window_tokens: number
  model: string
  /** What the runtime reported the model read on its last call (0 when not reported yet). */
  measured_tokens: number
  /** "call": one model call (Claude Code, OpenCode). "turn": summed over the turn's calls (Codex), an over-count when tools ran. */
  measured_scope: "call" | "turn" | ""
}

export const CONTEXT_REPORT_EVENT = "context_report"

/** The context size to show: the runtime's per-call figure when it reported one, else the estimate. */
export function contextTokensOf(report: ContextReport): { tokens: number; measured: boolean } {
  return report.measured_scope === "call" && report.measured_tokens > 0
    ? { tokens: report.measured_tokens, measured: true }
    : { tokens: report.prompt_tokens, measured: false }
}

const count = (v: unknown) => (typeof v === "number" && Number.isFinite(v) && v >= 0 ? v : 0)

/** A context report from the event metadata, metadata.context or history
 *  context; null when the value is not one. */
export function parseContextReport(value: unknown): ContextReport | null {
  if (!value || typeof value !== "object") return null
  const v = value as Record<string, unknown>
  if (typeof v.prompt_tokens !== "number" && typeof v.history_messages !== "number") return null
  return {
    history_messages: count(v.history_messages),
    summarized_messages: count(v.summarized_messages),
    dropped_messages: count(v.dropped_messages),
    summarized: v.summarized === true,
    summary_available: v.summary_available === true,
    history_tokens: count(v.history_tokens),
    history_budget_tokens: count(v.history_budget_tokens),
    prompt_tokens: count(v.prompt_tokens),
    window_tokens: count(v.window_tokens),
    model: typeof v.model === "string" ? v.model : "",
    measured_tokens: count(v.measured_tokens),
    measured_scope: v.measured_scope === "call" || v.measured_scope === "turn" ? v.measured_scope : "",
  }
}

/** A message of `?versions=1` history that an answer again or edit replaced. */
export interface SupersededInfo {
  at?: string
  reason?: "answer_again" | "edit" | string
  record_id?: string
  by_run_id?: string
  by_message_id?: string
}

// ============================================================================
// end BACKEND-1
// ============================================================================

// ============================================================================
// BACKEND-3 · approval action (K3/D1), interruption cause (V11/D2),
// end-of-reply counts (V6/D3)
// ============================================================================

/** K3: the action fields a decision card may carry (lib/chat-e2-cards.ts validates them). */
export interface DecisionActionFields {
  /** Completes "Allow <agent> to …?": "comment on CRE-12", "answer in this chat". */
  action_summary?: string
  /** Who the action reaches: "Reply in this chat · 3 people". */
  audience?: string
  /** The payload the action would send or write; never the person's own message. */
  action_preview?: string
}

/** V11: why a stopped or interrupted run ended (run_state.interrupt_cause). */
export type RunInterruptCause = "server_restart" | "runtime_lost" | "timeout" | "container_stopped" | "stopped_by_person"

/** V11: extra run_state fields of the history response and the run_state frame. */
export interface RunInterruptInfo {
  interrupt_cause?: RunInterruptCause
  /** RFC3339 UTC. */
  interrupted_at?: string
  /** User id of the person who stopped the run (interrupt_cause stopped_by_person). */
  stopped_by?: string
}

const INTERRUPT_CAUSES: ReadonlySet<string> = new Set(["server_restart", "runtime_lost", "timeout", "container_stopped", "stopped_by_person"])

/** Reads the V11 fields of a run_state value; {} when absent or malformed. */
export function parseRunInterrupt(runState: unknown): RunInterruptInfo {
  const m = record(runState)
  if (!m) return {}
  const out: RunInterruptInfo = {}
  if (INTERRUPT_CAUSES.has(str(m.interrupt_cause))) out.interrupt_cause = str(m.interrupt_cause) as RunInterruptCause
  if (str(m.interrupted_at) && !Number.isNaN(Date.parse(str(m.interrupted_at)))) out.interrupted_at = str(m.interrupted_at)
  if (str(m.stopped_by)) out.stopped_by = str(m.stopped_by)
  return out
}

/** V6: per-turn counts on the result event's metadata and the saved run_results[].metadata. */
export interface TurnCounts {
  /** Tool calls the turn made. */
  steps: number
  /** Model retries the runtime announced. */
  retries: number
}

/** Reads steps/retries from result metadata; undefined when the server did not send them (older turns). */
export function parseTurnCounts(metadata: unknown): TurnCounts | undefined {
  const m = record(metadata)
  if (!m || typeof m.steps !== "number" || typeof m.retries !== "number") return undefined
  return { steps: finiteInt(m.steps), retries: finiteInt(m.retries) }
}

// ============================================================================
// end BACKEND-3
// ============================================================================

/* ==========================================================================
 * Remember from this chat
 * GET, POST /api/v1/agents/{agentId}/chats/{chatId}/memory-saves
 * DELETE   /api/v1/agents/{agentId}/chats/{chatId}/memory-saves/{saveId}
 *
 * The agent proposes with propose_memory (nothing is written); the person
 * saves the card in one request, idempotent by the proposal id, and Undo
 * removes exactly those lines.
 * ======================================================================== */

export type MemoryDestination = "agent" | "you" | "crew"

/** What a send asks for in metadata.memory_review. */
export type MemoryReviewScope = { scope: "all" } | { scope: "since"; since: string }

export const MEMORY_REVIEW_TEXT = "Remember from this chat"

export interface ChatMemorySaveItem {
  destination: MemoryDestination
  entry: string
  mutation_id?: string
  /** False for an About-you line the notes already held; Undo leaves it. */
  added: boolean
}

export interface ChatMemorySave {
  id: string
  operation_id: string
  state: "saved" | "undone"
  items: ChatMemorySaveItem[]
  counts: Record<MemoryDestination, number>
  saved_at?: string
  undone_at?: string
  idempotent?: boolean
}

export interface ChatMemorySaveList {
  saves: ChatMemorySave[]
  last_saved_at?: string
}

/** A refused save, with the line it was about when the server named one. */
export class ChatMemorySaveError extends Error {
  constructor(message: string, readonly status: number, readonly index?: number, readonly code?: string) {
    super(message)
    this.name = "ChatMemorySaveError"
  }
}

function memorySavesPath(agentId: string, chatId: string, saveId?: string): string {
  const base = `/api/v1/agents/${requireApiPathSegment(agentId)}/chats/${requireApiPathSegment(chatId)}/memory-saves`
  return saveId ? `${base}/${requireApiPathSegment(saveId)}` : base
}

/** Why a save or Undo was refused, in words for the person. */
export function chatMemorySaveMessage(status: number, body: { error?: string; code?: string; kind?: string } | null): string {
  if (status === 409 && body?.code === "personal_memory_off") return "Your personal memory is off, so nothing about you can be saved. Move that line or turn it on in your privacy settings."
  if (status === 409 && body?.code === "save_undone") return "That save was undone. Save again to write it."
  if (status === 409 && body?.code === "save_in_progress") return "This is still saving. Try again in a moment."
  if (status === 422) return body?.kind === "scrubber" ? "This looks like a password or key. Keep secrets in the Vault." : body?.kind === "cap" ? "That memory is full. Remove something in Manage memory first." : "Memory refused this line."
  if (status === 403) return "You don't have permission to save there. Choose About you instead."
  if (status === 404) return "This chat is no longer available."
  if (status === 503 && body?.code === "memory_sidecar_upgrade_required" && body.error) return body.error
  if (status === 400) return body?.error || "This can't be saved."
  return "Memory couldn't be saved. Try again."
}

async function memorySaveResult(response: Response): Promise<ChatMemorySave> {
  const body = await response.json().catch(() => null) as (ChatMemorySave & { error?: string; code?: string; kind?: string; index?: number }) | null
  if (!response.ok) throw new ChatMemorySaveError(chatMemorySaveMessage(response.status, body), response.status, typeof body?.index === "number" ? body.index : undefined, typeof body?.code === "string" ? body.code : undefined)
  return body as ChatMemorySave
}

export async function listChatMemorySaves(target: { agentId: string; chatId: string; workspaceId: string }, signal?: AbortSignal): Promise<ChatMemorySaveList> {
  const response = await apiFetch(`${memorySavesPath(target.agentId, target.chatId)}?workspace_id=${encodeURIComponent(target.workspaceId)}`, { signal })
  if (!response.ok) throw new ChatMemorySaveError(chatMemorySaveMessage(response.status, null), response.status)
  const body = await response.json() as ChatMemorySaveList
  return { saves: Array.isArray(body?.saves) ? body.saves : [], last_saved_at: body?.last_saved_at }
}

export async function saveChatMemory(target: { agentId: string; chatId: string; workspaceId: string }, operationId: string, items: { text: string; destination: MemoryDestination }[]): Promise<ChatMemorySave> {
  const response = await apiFetch(`${memorySavesPath(target.agentId, target.chatId)}?workspace_id=${encodeURIComponent(target.workspaceId)}`, {
    method: "POST", headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ operation_id: operationId, items }),
  })
  return memorySaveResult(response)
}

export async function undoChatMemorySave(target: { agentId: string; chatId: string; workspaceId: string }, saveId: string): Promise<ChatMemorySave> {
  const response = await apiFetch(`${memorySavesPath(target.agentId, target.chatId, saveId)}?workspace_id=${encodeURIComponent(target.workspaceId)}`, { method: "DELETE" })
  return memorySaveResult(response)
}

/** The intent a remember send carries; undefined for any other message. */
export function memoryReviewOf(metadata: Record<string, unknown> | undefined): MemoryReviewScope | undefined {
  const raw = metadata?.memory_review
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) return undefined
  const value = raw as { scope?: unknown; since?: unknown }
  if (value.scope === "since" && typeof value.since === "string") return { scope: "since", since: value.since }
  return value.scope === undefined || value.scope === "all" ? { scope: "all" } : undefined
}
