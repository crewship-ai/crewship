/**
 * Typed client for the chat v5 server endpoints.
 *
 * Several agents add to this file. Each owns one clearly marked section; keep
 * additions inside your own section so merges stay mechanical.
 */

import { apiFetch } from "@/lib/api-fetch"
import { randomUUIDv4 } from "@/lib/random-id"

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

export type ChatStartState = "prepared" | "sent" | "not_run" | "sending"

export interface ChatStartAttachment {
  filename: string
  size: number
  /** `attachments/<chatId>/<id>/<file>`, relative to the agent's working directory. */
  path: string
  agent_path: string
}

export interface ChatStartResult {
  chat_id: string
  message_id?: string
  state: ChatStartState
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
  /** Files stored on the chat. Send one per request to stay under the 25 MB limit. */
  files?: File[]
  signal?: AbortSignal
}

const KNOWN_CODES: readonly ChatStartErrorCode[] = ["restricted_member", "attachment_failed", "in_progress", "agent_busy", "provisioning", "unavailable", "not_sent"]

export async function startAgentChat(req: ChatStartRequest): Promise<ChatStartResult> {
  const url = `/api/v1/agents/${encodeURIComponent(req.agentId)}/chats/start?workspace_id=${encodeURIComponent(req.workspaceId)}`
  let init: RequestInit
  if (req.files && req.files.length > 0) {
    const form = new FormData()
    form.append("client_request_id", req.clientRequestId)
    form.append("content", req.content ?? "")
    form.append("send", req.send ? "true" : "false")
    if (req.metadata) form.append("metadata", JSON.stringify(req.metadata))
    for (const file of req.files) form.append("file", file, file.name)
    init = { method: "POST", body: form }
  } else {
    init = {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ client_request_id: req.clientRequestId, content: req.content ?? "", send: req.send, ...(req.metadata ? { metadata: req.metadata } : {}) }),
    }
  }
  let res: Response
  try {
    res = await apiFetch(url, { ...init, signal: req.signal })
  } catch (error) {
    if (error instanceof Error && error.name === "AbortError") throw error
    throw new ChatStartError("Couldn't reach the server. Check your connection and try again.", 0, "network", null)
  }
  const body = (await res.json().catch(() => ({}))) as Partial<ChatStartResult> & { error?: string; code?: string }
  if (res.ok) {
    return {
      chat_id: String(body.chat_id ?? ""),
      ...(body.message_id ? { message_id: body.message_id } : {}),
      state: (body.state ?? "prepared") as ChatStartState,
      replayed: !!body.replayed,
      attachments: Array.isArray(body.attachments) ? body.attachments : [],
    }
  }
  const code = KNOWN_CODES.includes(body.code as ChatStartErrorCode) ? (body.code as ChatStartErrorCode) : "unknown"
  throw new ChatStartError(typeof body.error === "string" && body.error ? body.error : "The message was not sent. Try again.", res.status, code, typeof body.chat_id === "string" ? body.chat_id : null)
}

/* ======================================================= end of B10 section */
