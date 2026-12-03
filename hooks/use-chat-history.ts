"use client"

/**
 * The chat history read (chat recovery, PRD 6.0 O1–O3), extracted from
 * ChatPanel so its outcomes are explicit and testable:
 *
 * - `ok`: the server read the transcript. `messages` may be empty: a chat with
 *   nothing written yet is a legitimate empty conversation.
 * - `error`: the read failed (5xx, network, unparsable body) after retries.
 *   This is NEVER an empty chat: the caller keeps the transcript it shows and,
 *   on a fresh mount, shows "Couldn't load this conversation".
 * - `not_found`: 404. The server answers it for a missing chat and for one the
 *   person may not read alike; the UI must not tell the two apart.
 * - `denied`: 401/403, or a 404 for a chat this panel already confirmed exists.
 */
import { apiFetch } from "@/lib/api-fetch"
import { historyRevision, parseChatRunState, type ChatRunState } from "@/lib/chat-run-state"
import type { HistoryPart } from "@/hooks/use-chat"
import { parseContextReport, type ContextReport } from "@/lib/chat-v5-api"

export type HistoryMessage = {
  id: string
  author_user_id?: string
  role: string
  content: string
  parts?: HistoryPart[]
  checkpoint?: unknown
  run_id?: string
  ts: string
  native_craft_instruction?: boolean
  // An ask-form submission carries its envelope in message metadata; the
  // renderer reads it through askProvenanceForTurn. See ChatPanel.
  metadata?: Record<string, unknown>
  /**
   * The run's result events as saved (model, duration_ms, usage,
   * total_cost_usd, steps, retries). Folded into `parts` as a "result" part
   * by withRunResult, so the end-of-reply line (V6) reads them after a reload
   * the same way it reads the live result event.
   */
  run_results?: HistoryPart[]
}

/**
 * Chat v5 V6: the saved run result becomes the turn's "result" part. Only the
 * metadata travels (the result text repeats the reply). A message without
 * structured parts is left alone; it renders from its content as before.
 */
export function withRunResult(message: HistoryMessage): HistoryMessage {
  const results = Array.isArray(message.run_results) ? message.run_results : []
  const last = results.findLast((r) => r && typeof r === "object" && r.metadata && typeof r.metadata === "object")
  if (!last || message.role !== "assistant" || !message.parts?.length) return message
  if (message.parts.some((part) => part.type === "result")) return message
  return { ...message, parts: [...message.parts, { type: "result", content: "", metadata: last.metadata }] }
}

export type ChatHistoryResult =
  | { kind: "ok"; messages: HistoryMessage[]; incompleteAudit: boolean; revision?: number; runState: ChatRunState | null; context?: ContextReport | null }
  | { kind: "error"; status?: number; code?: string; requestId?: string; at: Date }
  | { kind: "not_found" }
  | { kind: "denied" }

type Attempt = ChatHistoryResult | { kind: "retry"; status?: number; code?: string; requestId?: string }

export interface ChatHistoryRequest {
  sessionSegment: string
  workspaceId: string
  /** Messages already proved this chat exists: a 404 now means access was lost. */
  sourceWasConfirmed: () => boolean
  isCancelled: () => boolean
  /** Attempts before giving up (default 3). */
  attempts?: number
  /** Delay before attempt n (n ≥ 1). Tests pass () => 0. */
  backoffMs?: (attempt: number) => number
}

async function fetchOnce(req: ChatHistoryRequest): Promise<Attempt> {
  try {
    const sourceWasConfirmed = req.sourceWasConfirmed()
    const r = await apiFetch(`/api/v1/chats/${req.sessionSegment}/messages?workspace_id=${encodeURIComponent(req.workspaceId)}`)
    if (r.status === 401 || r.status === 403) return { kind: "denied" }
    if (r.status === 404) return sourceWasConfirmed ? { kind: "denied" } : { kind: "not_found" }
    if (!r.ok) {
      let code: string | undefined
      let requestId: string | undefined = r.headers?.get?.("X-Request-Id") ?? undefined
      try {
        const body = await r.json() as Record<string, unknown>
        if (typeof body?.code === "string") code = body.code
        if (typeof body?.request_id === "string") requestId = body.request_id
      } catch { /* a non-JSON error body still is an error */ }
      return { kind: "retry", status: r.status, code, requestId }
    }
    const data = await r.json() as Record<string, unknown> | null
    const messages = Array.isArray(data?.messages) ? data.messages as HistoryMessage[] : data?.messages == null ? [] : null
    if (messages === null) return { kind: "retry", status: r.status }
    return {
      kind: "ok",
      messages: messages.map(withRunResult),
      incompleteAudit: r.headers?.get?.("X-Crewship-Chat-Audit-Incomplete") === "true",
      revision: historyRevision(data),
      runState: parseChatRunState(data?.run_state),
      context: parseContextReport(data?.context),
    }
  } catch {
    return { kind: "retry" }
  }
}

/** Read a chat's history with a couple of retries on transient failures. */
export async function loadChatHistory(req: ChatHistoryRequest): Promise<ChatHistoryResult | null> {
  const attempts = req.attempts ?? 3
  const backoff = req.backoffMs ?? ((attempt: number) => 300 * attempt)
  let last: Attempt = { kind: "retry" }
  for (let attempt = 0; attempt < attempts && !req.isCancelled(); attempt++) {
    if (attempt > 0) {
      const wait = backoff(attempt)
      if (wait > 0) await new Promise((resolve) => setTimeout(resolve, wait))
    }
    last = await fetchOnce(req)
    if (last.kind !== "retry") break
  }
  if (req.isCancelled()) return null
  if (last.kind === "retry") return { kind: "error", status: last.status, code: last.code, requestId: last.requestId, at: new Date() }
  return last
}
