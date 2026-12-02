// Typed client for the chat v5 answer-version routes (B1) and the context
// summary (B5). Contract: components/features/chat/v5/BACKEND-API.md.

import { apiFetch } from "@/lib/api-fetch"
import { requireApiPathSegment } from "@/lib/api-path-segment"
import { randomUUIDv4 } from "@/lib/random-id"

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
  revision: string
}

export interface RerunConflict {
  error: string
  reason: RerunConflictReason
  revision?: string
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

function chatBase(target: ChatTarget, route: string): string {
  const path = `/api/v1/agents/${requireApiPathSegment(target.agentId)}/chats/${requireApiPathSegment(target.chatId)}/${route}`
  return target.workspaceId ? `${path}?workspace_id=${encodeURIComponent(target.workspaceId)}` : path
}

const wait = (ms: number) => new Promise<void>(resolve => setTimeout(resolve, ms))

async function postRerun(target: ChatTarget, route: string, body: Record<string, unknown>, options: RerunOptions = {}): Promise<RerunResult> {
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
export function answerAgain(target: ChatTarget, turnId: string, expectedRevision?: string, options?: RerunOptions): Promise<RerunResult> {
  return postRerun(target, "answer-again", { turn_id: turnId, ...(expectedRevision ? { expected_revision: expectedRevision } : {}) }, options)
}

/** Replace the person's last message (and its answer) and run the edit. */
export function editLastMessage(target: ChatTarget, messageId: string, content: string, expectedRevision?: string, options?: RerunOptions): Promise<RerunResult> {
  return postRerun(target, "edit-last", { message_id: messageId, content, ...(expectedRevision ? { expected_revision: expectedRevision } : {}) }, options)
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
}
