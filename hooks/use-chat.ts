"use client"

import { dropQueuedEdit, keepQueuedEdit, queuedEdits, type QueuedEdit } from "@/lib/queued-edits"
import { type ComposerToken, hasOpenComposer, isComposerOpen, onComposerClosed, sendingComposer } from "@/lib/open-composers"
import { splitAttachmentBlock } from "@/lib/attachment-message"
import { activitySchema, checkpointSchema, outputSchema, parseChatEvent, safeThinking, terminalTurn, type CanonicalPartFields, type ChatEvent, type TurnCheckpoint, type TurnState } from "@/lib/chat-event-contract"

import { useCallback, useEffect, useMemo, useRef, useState } from "react"
import { toast } from "@/lib/toast"
import { useWebSocket, type WSReason, type WSStatus, type WSMessage, type WSTicket } from "@/hooks/use-websocket"
import { checkChatMessageSize } from "@/components/features/chat/hooks/use-message-submit"
import { encodeApiPathSegment, requireApiPathSegment } from "@/lib/api-path-segment"
import { loadChatHistory } from "@/hooks/use-chat-history"
import { apiFetch, AUTH_EVENT, tryRefresh } from "@/lib/api-fetch"
import { SessionChangedError } from "@/lib/workspace-availability"
import { projectInputVersionIds } from "@/components/features/chat/files/project-input-metadata"
import { currentOpenDocument, hasSendMetadata, OPEN_DOCUMENT_METADATA_KEY } from "@/components/features/chat/artifact-context/open-document"
import { isNativeCraftInstruction, NATIVE_CRAFT_INSTRUCTION_REFUSAL } from "@/lib/native-craft-instruction"
import { AskSubmissionError, askSubmissionError } from "@/lib/ask-submission-error"
import { ASK_SUBMISSION_METADATA_KEY } from "@/components/features/chat/asks/ask-envelope"
import { ARTIFACT_CREW_NOT_ALLOWED, BUSY_NOT_SENT_MESSAGE, SEND_REFUSED, SEND_REFUSED_BUSY, SHEET_CONSENT_STALE, SHEET_SEND_UNCONFIRMED } from "@/lib/artifact-refusal"
import { chatRunCompleted } from "@/lib/chat-run-completed"
import { NOT_RUN_FALLBACK, staleSheetOfNotRun, NOT_RUN_PREFIX, notRunMessage } from "@/lib/chat-not-run"
export { resendableNotRun } from "@/lib/chat-not-run"
import { randomUUIDv4 } from "@/lib/random-id"
import { ANSWER_WAIT_MS, answers, createUnconfirmedSends, MAX_RESEND_AGE_MS, RESEND_WINDOW_MS, type OtherCopy, type UnconfirmedSend, type UnconfirmedSends } from "@/lib/unconfirmed-sends"
import { composerDraftKey, draftSendId, holdDraft, isDraftSaved, releaseDraft, useComposerStore } from "@/stores/composer-store"
import { isNewerRevision, isStaleRevision, parseChatRunState, stopRestrictedRun, stopStateOfReason, type ChatRunState, type ChatRunStatus, type ChatStopState } from "@/lib/chat-run-state"
import { parseMessageQueued, parseMessageAccepted, parseQueueActionResult, parseQueueState, queuedSendFrame, queueListFrame, queueRemoveFrame, queueSendNowFrame, QUEUE_FRAME, parseModelRetry, MODEL_RETRY_EVENT, CHAT_V5_SEND_OPT_INS, type ChatQueueState, type ModelRetry, CONTEXT_REPORT_EVENT, parseContextReport, type ContextReport, answerAgain, editLastMessage, newIdempotencyKey, createClientMessageIds, type ClientMessageIds, type RerunAccepted, type RerunResult } from "@/lib/chat-v5-api"

/** Upper bound on out-of-order events held during reassembly. Past this, a gap
 *  is assumed permanently lost and the stream skips ahead so it never freezes.
 *  A run is turn-capped so a healthy stream never approaches this. */
const MAX_PENDING_EVENTS = 1000
// A run that shows as active with no stream progress for this long is checked with the server.
const STALLED_RUN_CHECK_MS = 8000
const STALLED_RUN_POLL_MS = 2000

/** Copy shown when a run ends without the agent producing any reply (issue
 *  #545). The backend streams the same copy as an explicit error event; this
 *  constant is the client-side fallback for a `done` that arrives with no
 *  reply turn at all (older server / lost error frame), so the transcript is
 *  never left silently empty. */
export const NO_OUTPUT_ERROR = "The agent returned no output — try again"

/** crypto.randomUUID is unavailable in non-secure (HTTP) contexts, which is
 *  how the dev clones are reached. lib/random-id falls back to
 *  crypto.getRandomValues, which has no such gate. */
const uuid = randomUUIDv4

// --- Turn-based model types ---

/** Discriminator for the content type of a turn part (text, tool call, thinking, etc.). */
export type TurnPartType =
  | "text"
  | "thinking"
  | "activity"
  | "output"
  | "tool_call"
  | "tool_result"
  | "status"
  | "error"
  | "result"
  | "system_init"
  | "image"
  | "crew_provisioning"

/** A single content block within a chat turn (e.g. a text fragment, tool call, or thinking block). */
export interface TurnPart extends CanonicalPartFields {
  id: string
  type: TurnPartType
  content: string
  isStreaming?: boolean
  metadata?: Record<string, unknown>
  timestamp: Date
}

interface PendingControls {
  turnId: string
  parts: Map<"system_init" | "result", Record<string, unknown>>
}
function foldControls(parts: TurnPart[], controls: PendingControls | undefined, runId: string, timestamp: Date): TurnPart[] {
  if (!controls) return parts
  const merged = [...parts]
  for (const [type, metadata] of controls.parts) {
    const part: TurnPart = { id: `control:${runId}:${type}`, type, content: "", run_id: runId, turn_id: controls.turnId, metadata, timestamp }
    const at = merged.findIndex(value => value.id === part.id)
    if (at < 0) merged.push(part)
    else merged[at] = part
  }
  return merged
}

/** The chat's last saved message and the revision it was read at, or null when the history can't be read. */
async function savedTail(sessionId: string, workspaceId: string | undefined | null): Promise<{ id: string; revision?: number } | null> {
  const sessionSegment = encodeApiPathSegment(sessionId)
  if (!workspaceId || !sessionSegment) return null
  const read = await loadChatHistory({ sessionSegment, workspaceId, sourceWasConfirmed: () => true, isCancelled: () => false, attempts: 1 })
  const last = read?.kind === "ok" ? read.messages.at(-1) : undefined
  return last ? { id: last.id, revision: read?.kind === "ok" ? read.revision : undefined } : null
}

/** Puts a message that did not go out back in this chat's box, below anything
 *  written since. False when the browser could not save the box. */
function returnToBox(userId: string | undefined, sessionId: string, content: string): boolean {
  if (!userId) return true
  const key = composerDraftKey(userId, sessionId)
  const store = useComposerStore.getState()
  const draft = store.drafts[key]
  // Another tab of this chat may have put the same message back already.
  const there = draft === content || draft?.endsWith(`\n\n${content}`)
  if (there && isDraftSaved(key)) return true
  store.setDraft(key, there ? draft : draft?.trim() ? `${draft}\n\n${content}` : content)
  return isDraftSaved(key)
}

/**
 * Follows a message whose words go back to this chat's box, until the browser
 * has saved the box; until then its record, if it has one, stays. `by` is the
 * box that puts them back itself, in its next render: if it leaves the screen
 * before that, they are put back here.
 */
function followReturn(send: Pick<UnconfirmedSend, "userId" | "sessionId" | "content">, by: ComposerToken | undefined, record?: { open: () => boolean; close: () => void }) {
  const key = composerDraftKey(send.userId, send.sessionId)
  const typed = splitAttachmentBlock(send.content).text.trim()
  let arrived = !by
  const look = () => { arrived ||= !typed || !!useComposerStore.getState().drafts[key]?.includes(typed) }
  const stop = () => { unfollow(); forgetBox?.() }
  const check = () => {
    if (record && !record.open()) return stop() // Sent again.
    look()
    if (!arrived || (record && !isDraftSaved(key))) return
    stop()
    record?.close()
  }
  // The store writes after it tells.
  const unfollow = useComposerStore.subscribe(() => queueMicrotask(check))
  const forgetBox = by && onComposerClosed(by, () => {
    if (record && !record.open()) return stop()
    look()
    if (!arrived) returnToBox(send.userId, send.sessionId, send.content)
    arrived = true
    check()
  })
}

/** Sends whose record found no room: their box keeps its stored text, and the
 *  page knows them when their chat is left and opened again. */
const withoutRecord = new Map<string, UnconfirmedSend>()
const IN_BOX_STORAGE: OtherCopy = {
  hold: (id, send) => {
    withoutRecord.set(id, send)
    holdDraft(id, composerDraftKey(send.userId, send.sessionId), send.content)
  },
  release: (id) => { if (withoutRecord.delete(id)) releaseDraft(id) },
  held: () => withoutRecord,
}

/** Keeps the record of a send until the box its words go back to is saved. */
function keepUntilSaved(unconfirmed: UnconfirmedSends, send: UnconfirmedSend, by?: ComposerToken) {
  unconfirmed.keepInBox(send)
  followReturn(send, by, { open: () => unconfirmed.isInBox(send), close: () => unconfirmed.giveBack(send) })
}

/**
 * Puts back what a returned message was about, as far as the box can hold it,
 * and names the rest. Uploaded files need nothing: the text names them, so
 * they go with it when it is sent again.
 */
function returnContext({ userId, sessionId, metadata }: UnconfirmedSend, panelKeeps = false): string {
  const missing: string[] = []
  for (const [key, value] of Object.entries(metadata ?? {})) {
    if (key === "page_context" && value && typeof value === "object" && "slug" in value && typeof value.slug === "string") {
      if (panelKeeps) continue
      const store = useComposerStore.getState()
      const draftKey = composerDraftKey(userId, sessionId)
      const kept = store.pageContexts[draftKey]
      const version = "version" in value && typeof value.version === "number" ? value.version : undefined
      if (!userId || (kept && (kept.slug !== value.slug || kept.version !== version))) missing.push("the artifact it asked about")
      else if (!kept) store.setPageContext(draftKey, { slug: value.slug, ...(version ? { version } : {}) })
    } else if (key === OPEN_DOCUMENT_METADATA_KEY) {
      const now = currentOpenDocument(sessionId)
      const then = value as { attachment_id?: string; page_id?: string } | null
      const same = (!!then?.attachment_id && then.attachment_id === now?.attachment_id) || (!!then?.page_id && then.page_id === now?.page_id)
      if (!same) missing.push("the document that was open")
    } else if (key === "artifact_project_intent" || key === "document_creation_intent") missing.push("the choice to create something new")
    else if (key === "document_iteration_intent") missing.push("the request to change the document")
    else if (key === "memory_review") missing.push("the request to remember this chat")
    else missing.push("something that was attached")
  }
  const named = [...new Set(missing)]
  return named.length ? `Not kept with your message: ${named.join(" and ")}. Add it again before you send.` : ""
}

/** What stands in the message box of a chat, or nothing. */
const draftOf = (chat: { userId: string; sessionId: string }) => useComposerStore.getState().drafts[composerDraftKey(chat.userId, chat.sessionId)]?.trim()

/** How soon a restricted chat asks again whether a message whose answer was lost had been saved; each wait doubles, up to a minute. */
const RESTRICTED_SAVED_CHECK_MS = 5000

/** A restricted send whose answer was lost. Kept in memory only, like everything a restricted chat says. */
interface UnconfirmedRestricted { turn: ChatTurn; words: string; copiesBefore: number; authority: string }

/** How many of these turns are a person's message that says exactly this. */
const copiesIn = (turns: ChatTurn[], words: string) => turns.filter(turn => turn.role === "user" && turn.parts.some(part => part.content.trim() === words)).length

/** How many of the chat's saved messages from people say exactly this, or null while the history can't be read. */
async function savedCopies(sessionId: string, workspaceId: string, content: string): Promise<number | null> {
  const read = await loadChatHistory({ sessionSegment: requireApiPathSegment(sessionId), workspaceId, sourceWasConfirmed: () => true, isCancelled: () => false, attempts: 1 })
  return read?.kind === "ok" ? read.messages.filter((m) => m.role === "user" && m.content.trim() === content).length : null
}

/** A message that waits while its author may not write in the chat. */
export interface HeldSend { id: string; sessionId: string; content: string; /** It stands in the conversation as well. */ onScreen: boolean }
const NONE_HELD: HeldSend[] = []
const sameHeld = (a: HeldSend[], b: HeldSend[]) => a.length === b.length && a.every((send, i) => send.id === b[i].id && send.sessionId === b[i].sessionId && send.onScreen === b[i].onScreen)

const NOT_REPEATED = "Your message was not confirmed as sent. It is back in the message box. Check the chat before you send it again."
/** Event metadata of this page only: which send's turn an error is about. */
const ERROR_OF = "error_of_turn"
const NO_ANSWER = "The server did not answer."
const REFUSED_WITHOUT_BOX = "Your message was not sent. Its text is kept and will be in this chat's message box."
const STOPPED_UNCONFIRMED = "Your message was not confirmed as sent. It is back in the message box and will not be sent by itself."

/** What makes a send the same message as before: its words and what they are about. */
const sendKey = (content: string, metadata?: Record<string, unknown>) => hasSendMetadata(metadata) ? JSON.stringify([content, metadata]) : content

/** A complete turn in the conversation (user message or multi-part assistant response). */
export interface ChatTurn {
  /** Original persisted user message identity, never an optimistic turn ID. */
  originalMessageId?: string
  originalAuthorUserId?: string
  turnState?: TurnState
  cancelRequested?: boolean
  /** A missing canonical event or truncated replay has not been recovered. */
  streamIncomplete?: boolean
  runId?: string
  /** The id was made on this page: the server did not report the saved message's id. */
  localId?: boolean
  /** A restricted send whose answer was lost: it may have been saved or not. */
  unconfirmed?: boolean
  /** An error of this page about one restricted send: the id of that send's turn. */
  errorOf?: string
  id: string
  role: "user" | "assistant" | "system"
  parts: TurnPart[]
  isStreaming: boolean
  timestamp: Date
  /** For user turns in a group chat: which human authored it. Lets the UI
   *  attribute a teammate's message (avatar/name) and distinguish it from the
   *  local user's own turns. Undefined for the local user / private chats. */
  authorUserId?: string
  /** Per-turn metadata — whatever rode WITH the message rather than inside it.
   *
   *  Two readers today. `trace_id` is stamped by the `done` event and consumed
   *  by the feedback store to link signals back to the OTel trace that produced
   *  the message. The ask-form submission envelope
   *  (components/features/chat/asks/ask-envelope.ts) arrives under its own key
   *  on a user turn — set optimistically by sendMessage, and recovered from
   *  `conversation.Message.Metadata` by messagesToTurns on reload, which is the
   *  path that makes a badge survive a refresh.
   *
   *  Open-ended by design: this map is the message's metadata, and narrowing it
   *  to the keys that happen to have readers is what silently dropped the
   *  envelope. */
  metadata?: { trace_id?: string } & Record<string, unknown>
}

// --- Legacy types (kept for history loading compatibility) ---

/** @deprecated Legacy message role; use ChatTurn for new code. */
export type MessageRole = "user" | "assistant" | "system" | "tool"

/** @deprecated Legacy stream event type; use TurnPartType for new code. */
export type StreamEventType =
  | "text"
  | "tool_call"
  | "tool_result"
  | "thinking"
  | "status"
  | "done"
  | "error"
  | "system"
  | "result"
  | "image"
  | "crew_provisioning"
  | "user_message"
  | "message_saved"
  | "agent_busy"

/** WebSocket event types for agent-to-agent task assignment lifecycle. */
export type AssignmentEventType = "assignment_created" | "assignment_running" | "assignment_completed" | "assignment_failed"

/** Safely render an assignment-event payload field as a string. The
 *  backend has historically sent both `target: "viktor"` and
 *  `target: { slug: "viktor" }`, and naive template-literal interpolation
 *  of the latter renders "[object Object]" in the chat. Prefer a
 *  human-shaped field, fall back to empty.
 *
 *  We intentionally do NOT serialize the whole object: the result lands in
 *  user-visible chat messages, and a backend payload may carry tokens,
 *  emails, or other PII. If none of slug/name/id is present the safer
 *  move is to render nothing rather than dump the object.
 *  Exported for unit tests.
 */
export function assignmentField(v: unknown): string {
  if (v == null) return ""
  if (typeof v === "string") return v
  if (typeof v === "number" || typeof v === "boolean") return String(v)
  if (typeof v === "object") {
    const obj = v as Record<string, unknown>
    if (typeof obj.slug === "string") return obj.slug
    if (typeof obj.name === "string") return obj.name
    if (typeof obj.id === "string") return obj.id
    return ""
  }
  return String(v)
}

/** One structured segment of a persisted assistant turn, as returned by the
 *  history API (`conversation.Part` on the Go side). The same canonical schema
 *  the live WebSocket stream carries, so reloaded turns render identically to
 *  streamed ones. */
export interface HistoryPart extends CanonicalPartFields {
  type: TurnPartType | string
  content: string
  tool_name?: string
  tool_id?: string
  metadata?: Record<string, unknown>
}

/** @deprecated Legacy flat chat message; use ChatTurn/TurnPart for new code. Kept for history loading compatibility. */
export interface ChatMessage {
  /** Set only by the authenticated stored-history response. */
  originalMessageId?: string
  originalAuthorUserId?: string
  checkpoint?: TurnCheckpoint
  runId?: string
  id: string
  role: MessageRole
  content: string
  toolName?: string
  eventType?: StreamEventType
  /** Structured parts from the history API. When present, the assistant turn
   *  is rebuilt from these (faithful reload of thinking + tools + text). When
   *  absent (legacy messages), a single text part is synthesized from content. */
  parts?: HistoryPart[]
  /** Which human authored a user message (group-chat attribution). */
  authorUserId?: string
  timestamp: Date
  isStreaming?: boolean
  metadata?: Record<string, unknown>
}

/** Drop transient status parts and (optionally) finalize any still-streaming
 *  parts. Every event that closes or reshapes a turn (new text run, new
 *  thinking pass, done, error, local stop) applies this same policy — one
 *  helper so call sites can't drift. */
function stripStatusParts(parts: TurnPart[], finalizeStreaming = true): TurnPart[] {
  return parts
    .filter((p) => p.type !== "status")
    .map((p) => (finalizeStreaming && p.isStreaming ? { ...p, isStreaming: false } : p))
}

/** TurnPartTypes that the renderer knows how to display. Unknown/transport
 *  types coming from history are coerced to "text" so a stray value never
 *  renders as a raw label row. */
const RENDERABLE_PART_TYPES: ReadonlySet<string> = new Set<TurnPartType>([
  "text",
  "thinking",
  "activity",
  "output",
  "tool_call",
  "tool_result",
  "error",
  "result",
  "image",
])

interface UseChatOptions {
  sendOptIns?: typeof CHAT_V5_SEND_OPT_INS
  canSend?: boolean
  /** False for a session with no realtime at all (a restricted account: the
   *  allowlist refuses /ws-token). The socket is then never opened and the
   *  connection reads "unavailable" — except on a restricted chat, whose
   *  replies stream over the restricted-run response instead. */
  realtimeEnabled?: boolean
  executionProfile?: "trusted" | "restricted" | "pending"
  getExecutionProfile?: () => "trusted" | "restricted" | "pending"
  workspaceId?: string | null
  /** The chat's agent. With it, "Answer again" and an edit of the last
   *  message go through the server's versioned routes (lib/chat-v5-api.ts);
   *  without it they fall back to sending the message again. */
  agentId?: string | null
  wsUrl: string
  /** Async callback that fetches the current WS ticket. Replaces the
   *  previous `token: string | null` pre-fetched once at mount; the
   *  hook now re-fetches on every (re)connect so a stale ticket from
   *  before a backend restart can't trap the connection in an infinite
   *  retry loop. */
  getToken: () => Promise<string | WSTicket | null>
  sessionId: string
  /** The local user's id. Used to drop the echo of our OWN broadcast
   *  user_message (the server fans every message out to all session
   *  subscribers including the sender) so the message we already rendered
   *  optimistically doesn't appear twice. */
  currentUserId?: string
  /** Called when the server can't replay an in-flight run (the replay buffer
   *  overflowed): the chat surface should reload history rather than render a
   *  partial stream. Optional — tests and simple callers omit it. */
  onStreamReset?: () => void
  /** A new, successfully persisted assistant answer observed on this connection. */
  onReplyCompleted?: (reply: { sessionId: string; repliedAt: string }) => void
  /** The server echoed our persisted user message; a rejected send has no echo. */
  onOwnMessageSaved?: (content: string, metadata?: Record<string, unknown>) => void
  /** The words of an unconfirmed message are back in the box: it is not on its way any more. */
  onSendReturned?: (content: string | undefined) => void
  /** The server refused this chat's in-flight send (busy agent or denied send). */
  /** A send the server refused: the reason, and for one it did not save, its words (the composer gives the message back). */
  onSendRefused?: (reason: string, message?: string, returned?: boolean) => void
  validateSheetConsent?: (refs: readonly unknown[]) => boolean
}

/** Map a structured history part to a renderable TurnPart, coercing unknown
 *  types to "text" and folding tool_name/tool_id into metadata so the tool
 *  cards can read them the same way they do for live events. */
function historyPartToTurnPart(part: HistoryPart, id: string, timestamp: Date): TurnPart {
  const type: TurnPartType = RENDERABLE_PART_TYPES.has(part.type) ? (part.type as TurnPartType) : "text"
  const metadata: Record<string, unknown> = { ...(part.metadata ?? {}) }
  if (part.tool_name !== undefined) metadata.tool_name = part.tool_name
  if (part.tool_id !== undefined) metadata.tool_id = part.tool_id
  const activity = activitySchema.safeParse(part.activity)
  const output = outputSchema.safeParse(part.output)
  return {
    ...part,
    activity: activity.success ? activity.data : undefined,
    output: output.success ? output.data : undefined,
    id: part.id || id,
    type,
    content: type === "thinking" ? (safeThinking(part.thinking).visibility === "summary" ? safeThinking(part.thinking).summary ?? "" : "") : part.content,
    thinking: type === "thinking" ? safeThinking(part.thinking) : undefined,
    metadata: Object.keys(metadata).length > 0 ? metadata : undefined,
    timestamp,
  }
}

/** Convert flat ChatMessage history into turns for display.
 *
 *  A persisted message's own `metadata` is carried onto the turn it becomes.
 *  It used to be dropped on every 1:1 message→turn branch, and that drop is
 *  why a reloaded conversation could not show which form a turn came out of
 *  even when the server had the answer sitting on the row: the renderer reads
 *  `turn.metadata` (asks/ask-provenance.ts, via `askProvenanceForTurn`) and
 *  there was never anything there.
 *
 *  The legacy assistant-grouping branch at the bottom is left alone — it
 *  already forwards `msg.metadata` onto the PART, which the same reader also
 *  looks at, and several such messages can share one turn, so there is no
 *  single message whose metadata the turn could honestly claim. Only that a
 *  person stopped the reply is said of the turn, and only of its own run: a
 *  reply stopped before its first word is saved without parts and comes here. */
/** The transcript revision a done event stamped on the tail turn, if any. */
function tailRevision(turns: ChatTurn[]): number | undefined {
  const revision = turns[turns.length - 1]?.metadata?.revision
  return typeof revision === "number" && Number.isFinite(revision) ? revision : undefined
}

export function messagesToTurns(messages: ChatMessage[]): ChatTurn[] {
  const turns: ChatTurn[] = []
  for (const msg of messages) {
    if (msg.role === "user") {
      turns.push({
        id: msg.id,
        originalMessageId: msg.originalMessageId,
        originalAuthorUserId: msg.originalAuthorUserId,
        role: "user",
        parts: [{ id: msg.id, type: "text", content: msg.content, timestamp: msg.timestamp }],
        isStreaming: false,
        timestamp: msg.timestamp,
        authorUserId: msg.authorUserId,
        metadata: msg.metadata,
        runId: msg.runId,
      })
    } else if (msg.role === "system") {
      // Persisted system turns may carry structured parts (e.g. the error
      // turn the backend writes for a zero-output run or a reply interrupted
      // by a server restart). Honor them so reloads render the same error
      // bubble the live stream showed, instead of downgrading to plain text.
      const parts: TurnPart[] = msg.parts && msg.parts.length > 0
        ? msg.parts.map((p, i) => historyPartToTurnPart(p, `${msg.id}-${i}`, msg.timestamp))
        : [historyPartToTurnPart({ type: msg.eventType === "thinking" ? "thinking" : msg.eventType === "error" ? "error" : "text", content: msg.content }, msg.id, msg.timestamp)]
      turns.push({
        id: msg.id,
        role: "system",
        parts,
        isStreaming: false,
        timestamp: msg.timestamp,
        metadata: msg.metadata,
        runId: msg.runId,
      })
    } else if (msg.parts && msg.parts.length > 0) {
      // Modern message: rebuild the turn from its structured parts so the
      // reload renders thinking + tools + interleaved text exactly as streamed.
      // Each persisted assistant message already carries its full ordered
      // parts, so it is one complete turn (no consecutive-message grouping).
      turns.push({
        id: msg.id,
        role: "assistant",
        parts: msg.parts.map((p, i) => historyPartToTurnPart(p, `${msg.id}-${i}`, msg.timestamp)),
        turnState: msg.checkpoint?.turn_state,
        isStreaming: msg.checkpoint ? !terminalTurn(msg.checkpoint.turn_state) : false,
        timestamp: msg.timestamp,
        metadata: msg.metadata,
        runId: msg.runId,
      })
    } else {
      // assistant/tool messages: group consecutive ones into a single turn
      const lastTurn = turns[turns.length - 1]
      const partType: TurnPartType = (msg.eventType === "tool_call" || msg.eventType === "tool_result")
        ? msg.eventType
        : msg.eventType === "thinking" ? "thinking" : "text"

      const stopped = msg.metadata?.interrupted === true
      const sameRun = lastTurn?.runId === msg.runId && (!!msg.runId || !(stopped || lastTurn?.metadata?.interrupted === true))
      if (lastTurn?.role === "assistant" && !lastTurn.isStreaming && sameRun) {
        if (stopped) lastTurn.metadata = { ...lastTurn.metadata, interrupted: true }
        lastTurn.parts.push({
          id: msg.id,
          type: partType,
          content: partType === "thinking" ? "" : msg.content,
          metadata: msg.metadata,
          timestamp: msg.timestamp,
        })
      } else {
        turns.push({
          id: msg.id,
          role: "assistant",
          runId: msg.runId,
          parts: [{
            id: msg.id,
            type: partType,
            content: partType === "thinking" ? "" : msg.content,
            metadata: msg.metadata,
            timestamp: msg.timestamp,
          }],
          isStreaming: false,
          timestamp: msg.timestamp,
          ...(stopped ? { metadata: { interrupted: true } } : {}),
        })
      }
    }
  }
  return turns
}

/**
 * Full-featured chat hook that manages a WebSocket-based conversation with an agent.
 * Handles streaming text/thinking/tool events, turn grouping, history loading,
 * message editing, regeneration, and stop/cancel.
 */
export function useChat({ sendOptIns, canSend = true, realtimeEnabled = true, wsUrl, getToken, sessionId, currentUserId, onStreamReset, onReplyCompleted, onOwnMessageSaved, onSendRefused, onSendReturned, validateSheetConsent, executionProfile, getExecutionProfile, workspaceId, agentId }: UseChatOptions) {
  const completedReplyRef = useRef(onReplyCompleted)
  completedReplyRef.current = onReplyCompleted
  const ownMessageSavedRef = useRef(onOwnMessageSaved)
  ownMessageSavedRef.current = onOwnMessageSaved
  const sendReturnedRef = useRef(onSendReturned)
  sendReturnedRef.current = onSendReturned
  const sendRefusedRef = useRef(onSendRefused)
  // True from our send until the server confirms it saved the message (its echo to us): an error before that refused
  // a message the server did not keep, so the composer gets it back.
  const awaitingOwnEchoRef = useRef(false)
  // The client_message_ids that went out from this tab.
  const sentHereRef = useRef(new Set<string>())
  // Saved messages that arrived live since the history was last read: that read may have begun before them.
  const arrivedRef = useRef(new Set<string>())
  const optimisticSheetTurnRef = useRef<string | null>(null)
  sendRefusedRef.current = onSendRefused
  const replySoundSinceRef = useRef(Date.now())
  const replyHasTextRef = useRef(false)
  const restrictedAbortRef = useRef<AbortController | null>(null)
  const turnsRef = useRef<ChatTurn[]>([])
  const unconfirmedRestrictedRef = useRef(new Map<string, UnconfirmedRestricted>())
  useEffect(() => () => {restrictedAbortRef.current?.abort()}, [sessionId])
  const principalKey = JSON.stringify([currentUserId ?? null, workspaceId ?? null])
  const authorityKey = JSON.stringify([principalKey, sessionId ?? null])
  useEffect(() => { const kept = unconfirmedRestrictedRef.current; return () => kept.clear() }, [principalKey])
  const authorityRef = useRef(authorityKey)
  const knownHumanRef = useRef(!!currentUserId)
  const knownWorkspaceRef = useRef(!!workspaceId)
  if (currentUserId) knownHumanRef.current = true
  if (workspaceId) knownWorkspaceRef.current = true
  const [deniedConversation, setDeniedConversation] = useState<string | null>(null)
  const deniedConversationRef = useRef(deniedConversation)
  deniedConversationRef.current = deniedConversation
  const [deniedScope, setDeniedScope] = useState<string | null>(null)
  const deniedScopeRef = useRef(deniedScope)
  deniedScopeRef.current = deniedScope
  const historyDenied = deniedScope === principalKey || deniedConversation === authorityKey
  const authorityReadable = authorityRef.current === authorityKey && !historyDenied
    && (!knownHumanRef.current || !!currentUserId) && (!knownWorkspaceRef.current || !!workspaceId)
  const isCurrentAuthority = useCallback(() => authorityRef.current === authorityKey
    && deniedScopeRef.current !== principalKey && deniedConversationRef.current !== authorityKey && authorityReadable, [authorityKey, principalKey, authorityReadable])
  const [storedTurns, setTurns] = useState<ChatTurn[]>([])
  // Mask before passive effects: a new/unknown human cannot paint old parts.
  const turns = useMemo(() => authorityReadable ? storedTurns : [], [authorityReadable, storedTurns])
  turnsRef.current = turns
  const [streaming, setIsStreaming] = useState(false)
  const isStreaming = authorityReadable && streaming
  // Mirror of isStreaming for the (deps: []) event handlers — lets
  // handleDoneEvent tell "a local send is pending" apart from an
  // unsolicited done (another tab's run) without being re-created.
  const pendingAsksRef = useRef(new Map<string, {
    turnId: string
    resolve: (sent: boolean) => void
    reject: (error: AskSubmissionError) => void
    timer: ReturnType<typeof setTimeout>
  }>())
  const settleAsk = useCallback((id: string, error?: AskSubmissionError) => {
    const pending = pendingAsksRef.current.get(id)
    if (!pending) return
    pendingAsksRef.current.delete(id)
    clearTimeout(pending.timer)
    if (error) {
      setTurns((turns) => turns.filter((turn) => turn.id !== pending.turnId))
      setIsStreaming(false)
      pending.reject(error)
    } else pending.resolve(true)
  }, [])
  const rejectPendingAsks = useCallback((message: string) => {
    for (const id of pendingAsksRef.current.keys()) settleAsk(id, new AskSubmissionError(message))
  }, [settleAsk])
  useEffect(() => () => {
    rejectPendingAsks("The conversation changed before this form was confirmed. Your answers are still here.")
  }, [authorityKey, rejectPendingAsks])
  const isStreamingRef = useRef(false)
  isStreamingRef.current = isStreaming
  // Only an explicit manual retry of the same envelope can reuse an uncertain ID.
  // Never register these frames for automatic reconnect replay.
  // A tab can outlive a server rollback. Silence leaves the draft unconfirmed
  // until a private receipt arrives or the person chooses to retry.
  type DocumentAttempt = { key: string; clientId: string; late?: () => void }
  const uncertainDocuments = useRef(new Map<string, DocumentAttempt>())
  const documentAttempt = useCallback((text: string, metadata: unknown, explicit: boolean | (() => void)) => {
    if (!explicit) return undefined
    const key = JSON.stringify([sessionId, text.trim(), metadata])
    const previous = [...uncertainDocuments.current.values()].find(attempt => attempt.key === key)
    return { key, clientId: previous?.clientId ?? uuid(), late: typeof explicit === "function" ? explicit : undefined }
  }, [sessionId])
  const pendingSheetSendRef = useRef<{
    attempt?: DocumentAttempt
    id: string
    turnId: string
    timer: ReturnType<typeof setTimeout>
    resolve: (sent: boolean) => void
  } | null>(null)
  const settleSheetSend = useCallback((accepted: boolean, receiptId?: string, uncertain = false) => {
    const pending = pendingSheetSendRef.current
    const attempts = uncertainDocuments.current
    const late = receiptId ? attempts.get(receiptId) : undefined
    const forget = (clientId: string) => {
      for (const [id, attempt] of attempts) if (attempt.clientId === clientId) attempts.delete(id)
    }
    if (late && receiptId) {
      attempts.delete(receiptId)
      if (!accepted) return
      forget(late.clientId)
      if (pending?.attempt?.clientId !== late.clientId) {
        late.late?.()
        return
      }
    } else if (!pending || (receiptId !== undefined && receiptId !== pending.id)) return
    if (pending.attempt) {
      if (uncertain) attempts.set(pending.id, pending.attempt)
      else if (accepted) forget(pending.attempt.clientId)
    }
    pendingSheetSendRef.current = null
    clearTimeout(pending.timer)
    if (!accepted) {
      setTurns(turns => turns.filter(turn => turn.id !== pending.turnId))
      isStreamingRef.current = false
      setIsStreaming(false)
      awaitingOwnEchoRef.current = false
    }
    pending.resolve(accepted)
    if (uncertain) {
      toast.error("Delivery could not be confirmed. Check the conversation before sending again. Your draft is still here.", {
        action: { label: "Check conversation", onClick: () => onStreamResetRef.current?.() },
      })
    }
  }, [])
  const waitForDocument = useCallback((id: string, turnId: string, attempt?: DocumentAttempt) => new Promise<boolean>(resolve => {
    const timer = setTimeout(() => settleSheetSend(false, id, true), 15000)
    pendingSheetSendRef.current = { id, turnId, resolve, timer, attempt }
  }), [settleSheetSend])
  useEffect(() => {
    const attempts = uncertainDocuments.current
    return () => { settleSheetSend(false); attempts.clear() }
  }, [authorityKey, settleSheetSend])
  // Observed legacy activity can open a turn without our local send state.
  // Its synchronous terminal fence also prevents stale React turns arming Stop.
  const legacyActivityRef = useRef(false)
  const textBufferRef = useRef("")
  const thinkingBufferRef = useRef("")
  // Tracked in a ref so the (deps: []) WS handlers see the latest value without
  // being re-created on every render.
  const currentUserIdRef = useRef(currentUserId)
  currentUserIdRef.current = currentUserId
  // Streaming text arrives token-by-token. pendingTextRef accumulates the
  // tokens seen since the last commit; rafIdRef holds the scheduled frame
  // so a whole burst commits with a single setTurns instead of one per
  // token (each commit re-renders the streaming turn and re-parses its
  // markdown). See flushPendingText / scheduleTextFlush below.
  const pendingTextRef = useRef("")
  const rafIdRef = useRef<number | null>(null)
  // True between stopGeneration() and the next sendMessage/regenerate/edit.
  // Used to drop chat_event deltas that arrive after a local cancel — the
  // server's cancel ack races against in-flight packets, and without this
  // gate the late deltas re-create the cancelled assistant turn and the
  // typing indicator reappears. Only blocks AFTER an explicit cancel so
  // unsolicited stream events (multi-tab observation, history replay)
  // still flow through.
  const cancelledRef = useRef(false)
  // A Stop request can precede the first reply event. Keep its private
  // confirmation separate from the turns and correlate it to this socket.
  const [stopPending, setStopPending] = useState(false)
  // This person's message waits on the server for the crew's environment and
  // runs by itself later. No run answers for it meanwhile, yet Stop reaches it.
  const [buildWait, setBuildWaitValue] = useState(false)
  const buildWaitRef = useRef(false)
  // The notice of that wait as run_state tells it to a page that opened the chat
  // after the notice was sent. Kept beside the turns: history does not hold it.
  const [toldBuildNotice, setToldBuildNotice] = useState<ChatTurn | null>(null)
  const setBuildWait = useCallback((waits: boolean) => {
    buildWaitRef.current = waits
    setBuildWaitValue(waits)
    if (!waits) setToldBuildNotice(null)
  }, [])
  // Whether the chat's newest message is this person's: a teammate's wait is not theirs to stop.
  const lastMessageMineRef = useRef(true)
  // The notices of this person's own waiting messages: Stop takes back those, not a teammate's.
  const ownBuildNoticesRef = useRef(new Set<string>())
  // A run has begun and its first event will tell whose: a teammate's starts with their message.
  const runJustBegunRef = useRef(false)
  const stopPendingRef = useRef(false)
  const stopRequestRef = useRef<{
    id: string
    done?: { metadata?: Record<string, unknown> }
    target: ChatRunState | null
    /** The ID the server gave the run being stopped, if it had named that run yet. */
    targetRunId?: string
    /** How many run_begin frames can still belong to the run being stopped: none once it has begun here. */
    beginsLeft: number
    historyEnded: boolean
    timer: ReturnType<typeof setTimeout>
    /** Whether this page was streaming when Stop was pressed. */
    wasStreaming: boolean
    /** The message that waited for the environment has begun to run since. */
    waitEnded?: boolean
  } | null>(null)
  // The run going on now. runState keeps the previous run's ID after run_begin,
  // which names no run, so that ID alone cannot say which run a Stop is for.
  const currentRunRef = useRef<{ begun: boolean; id?: string }>({ begun: false })
  const clearStopRequest = useCallback(() => {
    const pending = stopRequestRef.current
    stopRequestRef.current = null
    if (pending) clearTimeout(pending.timer)
    return pending
  }, [])
  useEffect(() => () => { clearStopRequest() }, [authorityKey, clearStopRequest])

  // --- Resumable-stream reassembly ---------------------------------------
  // Streamed chat events carry a per-session monotonic seq (see internal/ws).
  // On reconnect the client replays the gap, so the same event can arrive twice
  // and out of order (replay interleaved with live). lastSeqRef is the highest
  // contiguous seq applied; pendingRef holds out-of-order events keyed by seq
  // until their predecessors arrive. This guarantees every event is applied
  // exactly once, in order — the core "never lose (or double) text" invariant.
  const lastSeqRef = useRef(0)
  // --- Chat recovery (PRD 6.0 O2/O3/O5) -----------------------------------
  // renderedRevisionRef is the transcript revision of the history on screen;
  // serverRevisionRef the newest revision a run_state frame announced. When the
  // server is ahead and no run is in flight, history is reloaded, which closes
  // the gap where a run finished between the history GET and the subscribe.
  // A history response older than what is rendered is stale and ignored.
  const renderedRevisionRef = useRef<number | undefined>(undefined)
  const serverRevisionRef = useRef<number | undefined>(undefined)
  const serverRunStatusRef = useRef<ChatRunStatus | undefined>(undefined)
  // The server is ahead while a run streams: reload once that run ends.
  const reloadAfterRunRef = useRef(false)
  // Our latest optimistic message, kept across a history reload until the
  // server echoes it (awaitingOwnEchoRef).
  const pendingOwnTurnIdRef = useRef<string | null>(null)
  // A queue_if_busy send (Chat v5 opt-in) waiting to learn whether it ran or
  // was queued: a message_queued ack with this receipt replaces its optimistic
  // turn with the queued item.
  const pendingQueueReceiptRef = useRef<{ id: string; turnId: string; ran?: true } | null>(null)
  // Chat v5: one client_message_id per composed plain send, reused when the
  // same text is sent again before the server confirmed it (a send that did
  // not leave, or an answer lost in a reconnect), so the mailbox dedupes it.
  const clientMessageIdsRef = useRef<ClientMessageIds | null>(null)
  clientMessageIdsRef.current ??= createClientMessageIds(uuid)
  const pendingClientMessageIdRef = useRef<string | undefined>(undefined)
  // Sends the server has not confirmed, each with its frame: they go out again
  // (same client_message_id) on every (re)connect, also after a reload. The
  // server runs one at most once and answers a repeat as already accepted.
  const unconfirmedRef = useRef<UnconfirmedSends | null>(null)
  unconfirmedRef.current ??= createUnconfirmedSends(IN_BOX_STORAGE)
  const unconfirmed = unconfirmedRef.current
  // The one of them that stands on screen as our latest turn.
  const ownSendRef = useRef<UnconfirmedSend | null>(null)
  // The last send without an id (it names a Sheet): not kept for a repeat, but
  // its words must come back when it is refused, whatever box is on screen.
  const untrackedRef = useRef<{ userId: string; sessionId: string; content: string; composer?: ComposerToken } | null>(null)
  // The send the refusal being handled is about, when it is known.
  const droppedRef = useRef<string | undefined>(undefined)
  const notifyRefused = useCallback((code: string, message?: string, returned?: boolean) => {
    const untracked = untrackedRef.current
    untrackedRef.current = null
    const dropped = droppedRef.current
    droppedRef.current = undefined
    if (dropped !== undefined) sendReturnedRef.current?.(dropped)
    if (untracked || dropped === undefined) sendReturnedRef.current?.(untracked?.content)
    if (untracked && untracked.sessionId === sessionIdRef.current && !returned) {
      if (isComposerOpen(untracked.composer) && !draftOf(untracked)) followReturn(untracked, untracked.composer)
      else {
        returnToBox(untracked.userId, untracked.sessionId, untracked.content)
        returned = true
      }
    }
    if (returned) sendRefusedRef.current?.(code, message, true)
    else if (message) sendRefusedRef.current?.(code, message)
    else sendRefusedRef.current?.(code)
  }, [])
  // The last one the composer handed over. Only that one can the composer give
  // back itself, files included; the words of any other are put back here.
  const lastComposedIdRef = useRef<string | undefined>(undefined)
  // The box it was typed in; none for a suggestion or another button.
  const lastComposerRef = useRef<ComposerToken | undefined>(undefined)
  // The server refused a send: it will not go out by itself any more. True when
  // its words were put back in the box here, so the composer must not add its own.
  const dropRefusedSend = useCallback((send: UnconfirmedSend | null | undefined): boolean => {
    if (!send) return false
    // Given back by the box that sent it, files included, unless something was
    // written since. A box that is new here knows nothing of it.
    const composers = !send.userId || (unconfirmed.isMine(send) && send.clientMessageId === lastComposedIdRef.current &&
      isComposerOpen(lastComposerRef.current) && !draftOf(send))
    // The words first: until they are saved in the box, the record is their only lasting copy.
    if (!send.userId || (!composers && returnToBox(send.userId, send.sessionId, send.content))) unconfirmed.forget(send)
    else keepUntilSaved(unconfirmed, send, composers ? lastComposerRef.current : undefined)
    droppedRef.current = send.content
    if (ownSendRef.current?.clientMessageId === send.clientMessageId) ownSendRef.current = null
    if (send.userId && !hasOpenComposer(composerDraftKey(send.userId, send.sessionId))) toast.warning(REFUSED_WITHOUT_BOX)
    const missing = returnContext(send, composers)
    if (missing) toast.warning(missing)
    // It may be refused only because another copy is still being saved: the same words keep its id.
    adoptIdRef.current(send)
    return !composers
  }, [unconfirmed])
  // The same words keep the id of the send that came back, whether they go out at once or into the queue.
  const adoptIdRef = useRef<(send: UnconfirmedSend) => void>(() => {})
  /**
   * The waiting send a refusal is about: the one it names by its id. An error
   * that names none may be about a run or another request, also when only one
   * message waits, which may be saved already: it refuses nothing. A server
   * that does not know the ids can never name one: there it is about the
   * message on screen that waits for its first answer, when no other waits.
   */
  const refusedSend = useCallback((id: unknown): UnconfirmedSend | undefined => {
    const waiting = unconfirmed.list(currentUserIdRef.current, sessionIdRef.current)
    if (typeof id !== "string" || !id) {
      const only = repeatSupportRef.current === false && awaitingOwnEchoRef.current && waiting.length === 1 ? waiting[0] : undefined
      return only && only.clientMessageId === ownSendRef.current?.clientMessageId && unconfirmed.wasHandedOver(only) ? only : undefined
    }
    return waiting.find(send => send.clientMessageId === id && unconfirmed.wasHandedOver(send))
  }, [unconfirmed])
  const runStateRef = useRef<ChatRunState | null>(null)
  const [runState, setRunStateValue] = useState<ChatRunState | null>(null)
  // The run whose done arrived last (see loadHistory).
  const endedRunRef = useRef<string | undefined>(undefined)
  // Chat v5 (B3): the runtime is retrying the model call. Live only; any other event of the run clears it.
  const [modelRetry, setModelRetry] = useState<ModelRetry | null>(null)
  // B5: the newest context report of this chat (history context, then each run's context_report).
  const [contextReport, setContextReport] = useState<ContextReport | null>(null)
  const pendingRef = useRef<Map<number, { eventType?: StreamEventType; content: string; metadata?: Record<string, unknown>; canonical?: boolean }>>(new Map())
  // Live/replayed events are held until the session's history has loaded, so a
  // late-resolving history fetch can't clobber an already-rendered in-flight
  // run (the mount race). loadHistory flips this true and drains.
  const historyLoadedRef = useRef(false)
  const activeRunIdRef = useRef<string | undefined>(undefined)
  const canonicalRef = useRef(new Map<string, { turnId: string; through: number; pending: Map<number, ChatEvent>; seen: Set<string>; refreshes: number; resetThrough?: number; state?: TurnState }>())
  const pendingControlsRef = useRef(new Map<string, PendingControls>())
  const canonicalActiveRef = useRef(false)
  const requestCanonicalHistory = useCallback((runId: string) => {
    const cursor = canonicalRef.current.get(runId)
    if (cursor && cursor.refreshes < 2) {
      cursor.refreshes++
      onStreamResetRef.current?.()
    }
  }, [])

  // Refs so the stable onConnect callback (passed to useWebSocket before `send`
  // exists) can resubscribe/resume without being re-created.
  const sendRef = useRef<((msg: WSMessage) => boolean | void) | null>(null)
  // When the stream last moved on (an event applied, a send, a run_state answer):
  // the stalled-run check below asks the server only after a quiet spell.
  const streamProgressAtRef = useRef(Date.now())
  const sessionIdRef = useRef(sessionId)
  sessionIdRef.current = sessionId
  // Chat v5 message queue (BACKEND-2); see useChatQueue below.
  const sendNextRef = useRef<() => void>(() => {})
  // Whether the server at the open connection recognises a repeated send; null until it says.
  const repeatSupportRef = useRef<boolean | null>(null)
  const handOverRef = useRef<(send: UnconfirmedSend) => boolean>(() => false)
  const queue = useChatQueue(sessionId, sendRef, authorityKey, {
    handOver: (send) => handOverRef.current(send), userId: currentUserId,
    // The server saves a queued message under an id made from its queue item.
    hasRun: (itemId) => turnsRef.current.some(turn => turn.id === `msg_queued_${itemId}` || turn.originalMessageId === `msg_queued_${itemId}`) || (historyLoadedRef.current ? false : null),
  })
  const { cancelPendingEdit, adoptId: adoptQueueId } = queue
  adoptIdRef.current = (send) => {
    clientMessageIdsRef.current?.adopt(send.sessionId, sendKey(send.content, send.metadata), send.clientMessageId, send.at)
    if (!hasSendMetadata(send.metadata)) adoptQueueId(send.sessionId, send.content, send.clientMessageId, send.at)
  }
  // An unconfirmed send goes back to the person instead of out by itself. If it
  // did arrive after all, sending the same words again adds nothing.
  const takeBack = useCallback((send: UnconfirmedSend) => {
    // The words first: until they are saved in the box, the record is their only lasting copy.
    if (returnToBox(send.userId, send.sessionId, send.content)) unconfirmed.giveBack(send)
    else keepUntilSaved(unconfirmed, send)
    if (ownSendRef.current?.clientMessageId === send.clientMessageId) {
      const turnId = pendingOwnTurnIdRef.current
      ownSendRef.current = null
      pendingOwnTurnIdRef.current = null
      pendingQueueReceiptRef.current = null
      pendingClientMessageIdRef.current = undefined
      awaitingOwnEchoRef.current = false
      isStreamingRef.current = false
      setIsStreaming(false)
      setTurns(prev => prev.filter(turn => turn.id !== turnId))
      if (!send.userId) sendRefusedRef.current?.(SEND_REFUSED, "it was stopped before the server confirmed it.")
    }
    sendReturnedRef.current?.(send.content)
    const missing = returnContext(send)
    if (missing) toast.warning(missing)
    adoptIdRef.current(send)
  }, [unconfirmed])
  const queueFrameRef = useRef(queue.handleFrame)
  queueFrameRef.current = queue.handleFrame
  const queueStartedRef = useRef(queue.itemStarted)
  queueStartedRef.current = queue.itemStarted
  // Set by the caller; invoked when history must be reloaded — either the server
  // said the replay buffer overflowed (resume_reset) or we reconnected and a run
  // may have finished/advanced while we were away.
  const onStreamResetRef = useRef<(() => void) | null>(null)
  onStreamResetRef.current = onStreamReset ?? null
  // False until the socket's first open, so we can tell a fresh mount (history is
  // already loading) from a reconnect (must reset + reload to recover a run that
  // finished or advanced while disconnected).
  const hasConnectedRef = useRef(false)
  // After a truncated-buffer resume_reset there is no run_begin to re-anchor the
  // cursor, so the next seq'd frame seen becomes the new baseline (the truncated
  // middle is unrecoverable; we resync to the live tail).
  const adoptNextSeqRef = useRef(false)

  const clearStreamState = useCallback(() => {
    restrictedAbortRef.current?.abort()
    restrictedAbortRef.current = null
    activeRunIdRef.current = undefined
    canonicalRef.current.clear()
    pendingControlsRef.current.clear()
    canonicalActiveRef.current = false
    legacyActivityRef.current = false
    replySoundSinceRef.current = Date.now()
    replyHasTextRef.current = false
    setIsStreaming(false)
    textBufferRef.current = ""
    thinkingBufferRef.current = ""
    cancelledRef.current = false
    clearStopRequest()
    stopPendingRef.current = false
    setStopPending(false)
    pendingTextRef.current = ""
    if (rafIdRef.current !== null) {
      cancelAnimationFrame(rafIdRef.current)
      rafIdRef.current = null
    }
    lastSeqRef.current = 0
    pendingRef.current.clear()
    historyLoadedRef.current = false
    adoptNextSeqRef.current = false
    renderedRevisionRef.current = undefined
    serverRevisionRef.current = undefined
    serverRunStatusRef.current = undefined
    reloadAfterRunRef.current = false
    runStateRef.current = null
    currentRunRef.current = { begun: false }
    endedRunRef.current = undefined
    lastMessageMineRef.current = true
    runJustBegunRef.current = false
    ownBuildNoticesRef.current.clear()
    setBuildWait(false)
    setRunStateValue(null)
    setModelRetry(null)
    setContextReport(null)
  }, [clearStopRequest, setBuildWait])

  /** Adopt a server-confirmed run state unless one at a newer revision is already known. */
  const adoptRunState = useCallback((state: ChatRunState) => {
    const known = runStateRef.current
    if (known && isStaleRevision(state.revision, known.revision)) return
    const run = currentRunRef.current
    if (state.status !== "running") currentRunRef.current = { begun: false }
    else if (state.runId && state.runId !== run.id) currentRunRef.current = { begun: run.begun && !run.id, id: state.runId }
    runStateRef.current = state
    setRunStateValue(state)
    // Local done events can still carry a previous run ID. Only a
    // revisioned server snapshot identifies the completed run.
    if (agentId && state.status === "completed" && state.runId && state.revision !== undefined) {
      chatRunCompleted(agentId, state.runId)
    }
  }, [agentId])
  /** A live server signal (run_begin, done, cancel_result) moved the run on. */
  const patchRunStatus = useCallback((status: ChatRunStatus, stopState?: ChatStopState, begins = false) => {
    if (status !== "running") {
      setModelRetry(null)
      currentRunRef.current = { begun: false }
    }
    const known = runStateRef.current
    if (known?.status === status && known.stopState === stopState) return
    const next: ChatRunState = { ...(known ?? {}), status, partialSaved: false, held: undefined, stopState }
    // A run that begins after another has ended is not that one: the server names it later.
    if (begins) next.runId = undefined
    runStateRef.current = next
    setRunStateValue(next)
  }, [])
  /** A run_state frame from the server (answer to every resume). */
  const applyServerRunState = useCallback((state: ChatRunState) => {
    if (isStaleRevision(state.revision, serverRevisionRef.current)) return
    if (state.revision !== undefined) serverRevisionRef.current = state.revision
    serverRunStatusRef.current = state.status
    adoptRunState(state)
    if (!isNewerRevision(state.revision, renderedRevisionRef.current)) return
    if (state.status === "running") {
      // Reloading now would drop the turn the replay is rebuilding.
      reloadAfterRunRef.current = true
      return
    }
    onStreamResetRef.current?.()
  }, [adoptRunState])


  useEffect(() => {
    const changedScope = authorityRef.current !== authorityKey
    authorityRef.current = authorityKey
    clearStreamState()
    // A conversation change invalidates the visible transcript even for the same human.
    if (changedScope) {
      // Its turn leaves the screen; the send itself waits for the return to its chat.
      ownSendRef.current = null
      awaitingOwnEchoRef.current = false
      setTurns([])
      setDeniedConversation(null)
    }
  }, [sessionId, authorityKey, clearStreamState])

  // Cancel any in-flight frame on unmount so the scheduled callback never
  // runs against a torn-down component.
  useEffect(() => {
    return () => {
      restrictedAbortRef.current?.abort()
      if (rafIdRef.current !== null) {
        cancelAnimationFrame(rafIdRef.current)
        rafIdRef.current = null
      }
    }
  }, [])

  const handleAssignmentEvent = useCallback(
    (type: AssignmentEventType, payload: Record<string, unknown>) => {
      let content = ""
      const target = assignmentField(payload.target)
      const task = assignmentField(payload.task)
      const result = assignmentField(payload.result)
      const errMsg = assignmentField(payload.error)
      switch (type) {
        case "assignment_created":
          content = `[Assignment] Assigning task to @${target}: ${task}`
          break
        case "assignment_running":
          content = `[Assignment] @${target} is working on the task...`
          break
        case "assignment_completed":
          content = `[Assignment] @${target} completed the task.`
          if (result) content += `\nResult: ${result}`
          break
        case "assignment_failed":
          content = `[Assignment] @${target} failed: ${errMsg}`
          break
      }
      setTurns((prev) => [
        ...prev,
        {
          id: uuid(),
          role: "system",
          parts: [{ id: uuid(), type: "text", content, timestamp: new Date() }],
          isStreaming: false,
          timestamp: new Date(),
        },
      ])
    },
    [],
  )

  const handleStatusEvent = useCallback((content: string) => {
    setTurns((prev) => {
      const last = prev[prev.length - 1]
      if (last?.role === "assistant" && last.isStreaming) {
        // A turn shows at most ONE status line — a quiet, in-place "current
        // step" indicator. Bursts of internal progress chatter (thinking_tokens,
        // task_started, task_progress, …) must update that single line, never
        // stack into a column of rows. Replace an existing status part if there
        // is one; otherwise append a single status part at the end.
        const statusIdx = last.parts.findLastIndex((p) => p.type === "status")
        if (statusIdx >= 0) {
          const updatedParts = [...last.parts]
          updatedParts[statusIdx] = { ...updatedParts[statusIdx], content }
          return [...prev.slice(0, -1), { ...last, parts: updatedParts }]
        }
        return [
          ...prev.slice(0, -1),
          {
            ...last,
            parts: [
              ...last.parts,
              { id: uuid(), type: "status" as TurnPartType, content, timestamp: new Date() },
            ],
          },
        ]
      }
      // Create new assistant turn with status part
      return [
        ...prev,
        {
          id: uuid(),
          role: "assistant",
          parts: [{ id: uuid(), type: "status" as TurnPartType, content, timestamp: new Date() }],
          isStreaming: true,
          timestamp: new Date(),
        },
      ]
    })
  }, [])

  const handleThinkingEvent = useCallback(
    (content: string) => {
      // A single reasoning pass is chunked into many `thinking` events by the
      // adapter (thinking_delta) and the stdout scrubber (buffered-tail flushes
      // that drop the streaming flag). We must NOT relabel each chunk a separate
      // "Thought" card — the boundaries are arbitrary and split sentences. So we
      // accumulate thinking chunks into one part regardless of the streaming
      // flag, looking PAST transient status parts (progress lines / non-init
      // system logs) when locating the open block: the backend PartAccumulator
      // ignores those when persisting, so if they split the live block, a
      // streamed turn shows N "Thought for 1s" stubs where the reload shows one.
      // A real content event (text/tool) still closes the block, so genuinely
      // separate reasoning passes (e.g. think → tool → think) stay distinct.
      setTurns((prev) => {
        const last = prev[prev.length - 1]
        if (last?.role === "assistant" && last.isStreaming) {
          let anchorIdx = last.parts.length - 1
          while (anchorIdx >= 0 && last.parts[anchorIdx].type === "status") anchorIdx--
          const anchor = anchorIdx >= 0 ? last.parts[anchorIdx] : undefined
          if (anchor?.type === "thinking" && anchor.isStreaming) {
            // Same reasoning pass — append into the open block, leaving any
            // trailing status line in place below it.
            thinkingBufferRef.current += content
            const updatedParts = [...last.parts]
            updatedParts[anchorIdx] = {
              ...anchor,
              content: thinkingBufferRef.current,
              isStreaming: true,
            }
            return [...prev.slice(0, -1), { ...last, parts: updatedParts }]
          }
          // First thinking chunk after text/tool — finalize any open
          // streaming text part, drop status parts, open a fresh thinking block.
          thinkingBufferRef.current = content
          const cleanedParts = stripStatusParts(last.parts)
          return [
            ...prev.slice(0, -1),
            {
              ...last,
              parts: [
                ...cleanedParts,
                { id: uuid(), type: "thinking" as TurnPartType, content, isStreaming: true, timestamp: new Date() },
              ],
            },
          ]
        }
        // Create new assistant turn — remove any orphaned status-only turns
        thinkingBufferRef.current = content
        const cleaned = prev.filter((t) => {
          if (t.role === "assistant" && t.isStreaming && t.parts.every((p) => p.type === "status")) {
            return false
          }
          return true
        })
        return [
          ...cleaned,
          {
            id: uuid(),
            role: "assistant",
            parts: [{ id: uuid(), type: "thinking" as TurnPartType, content, isStreaming: true, timestamp: new Date() }],
            isStreaming: true,
            timestamp: new Date(),
          },
        ]
      })
    },
    [],
  )

  // A message from ANOTHER human in a shared group chat (the backend broadcasts
  // it to other session subscribers). Render it as a distinct user turn,
  // attributed to its author, without touching the local streaming state.
  const handleUserMessageEvent = useCallback(
    (content: string, metadata: Record<string, unknown> | undefined) => {
      const authorUserId = typeof metadata?.author_user_id === "string"
        ? (metadata.author_user_id as string)
        : undefined
      // Drop the echo of our OWN message — the server broadcasts every user
      // message to all session subscribers (incl. the sender), but we already
      // rendered it optimistically in sendMessage. Without this guard the
      // sender sees their message twice. One the same person sent from another
      // tab is not on screen here, and is shown like any other. Without an id
      // the two can't be told apart.
      const sentAs = typeof metadata?.client_message_id === "string" && metadata.client_message_id ? metadata.client_message_id : undefined
      const byMe = !!authorUserId && authorUserId === currentUserIdRef.current
      lastMessageMineRef.current = byMe || !authorUserId
      const sentHere = byMe && (!sentAs || sentHereRef.current.has(sentAs))
      // One that waited in the queue left the screen when it was queued, so it
      // shows now, unless its send still stands there. Without an id it is
      // nobody's waiting send, even when the words are the same.
      const queueItemId = typeof metadata?.queue_item_id === "string" ? metadata.queue_item_id : ""
      if (queueItemId) queueStartedRef.current(queueItemId)
      const fromQueue = !!queueItemId && !(sentAs && ownSendRef.current?.clientMessageId === sentAs)
      if (sentHere && fromQueue) {
        unconfirmed.settle(currentUserIdRef.current, sessionIdRef.current, [sentAs])
        ownMessageSavedRef.current?.(content, metadata)
      } else if (sentHere) {
        // Only an older server confirms by the words. One that knows the ids names
        // them: a message without one is not a send that waits here, whatever it says.
        const isEchoOf = (send: UnconfirmedSend) => sentAs ? send.clientMessageId === sentAs
          : repeatSupportRef.current !== true && (content === send.content || content.startsWith(`${send.content}\n\n`))
        const own = ownSendRef.current
        // One that waited its turn without a place on screen and ran at once
        // instead of being queued: this is its confirmation, and it shows now.
        const unseen = own && isEchoOf(own) ? undefined
          : unconfirmed.list(currentUserIdRef.current, sessionIdRef.current).find(send => send !== own && unconfirmed.wasHandedOver(send) && isEchoOf(send))
        if (unseen) {
          unconfirmed.forget(unseen)
          ownMessageSavedRef.current?.(content, metadata)
          const id = typeof metadata?.message_id === "string" && metadata.message_id ? metadata.message_id : uuid()
          setTurns(prev => prev.some(turn => turn.id === id || turn.originalMessageId === id) ? prev
            : [...prev, { id, role: "user", parts: [{ id: uuid(), type: "text", content, timestamp: new Date() }], isStreaming: false, timestamp: new Date(), authorUserId, metadata: unseen.metadata }])
          return
        }
        // A Page question comes back with its Page appended after a blank line.
        if (own && !isEchoOf(own)) {
          // Our own message from another tab says nothing about this one.
          ownMessageSavedRef.current?.(content, metadata)
          return
        }
        if (own) unconfirmed.forget(own)
        ownSendRef.current = null
        untrackedRef.current = null
        // It runs already: a message_queued that comes only now takes nothing off the screen.
        const receipt = pendingQueueReceiptRef.current
        if (receipt && sentAs && pendingClientMessageIdRef.current === sentAs) receipt.ran = true
        const optimistic = optimisticSheetTurnRef.current
        if (awaitingOwnEchoRef.current && optimistic && typeof metadata?.message_id === "string") {
          const originalMessageId = metadata.message_id
          setTurns(turns => turns.map(turn => turn.id === optimistic ? { ...turn, originalMessageId } : turn))
        }
        optimisticSheetTurnRef.current = null
        if (awaitingOwnEchoRef.current) {
          clientMessageIdsRef.current?.settle(pendingClientMessageIdRef.current)
          pendingClientMessageIdRef.current = undefined
        }
        awaitingOwnEchoRef.current = false
        ownMessageSavedRef.current?.(content, metadata)
        return
      }
      const persistedId = typeof metadata?.message_id === "string" && metadata.message_id ? metadata.message_id : undefined
      const userTurn: ChatTurn = {
        id: persistedId ?? uuid(),
        role: "user",
        parts: [{ id: uuid(), type: "text", content, timestamp: new Date() }],
        isStreaming: false,
        timestamp: new Date(),
        ...(byMe ? {} : { authorUserId }),
        ...(metadata?.native_craft_instruction === true ? { metadata: { native_craft_instruction: true } } : {}),
      }
      if (persistedId) arrivedRef.current.add(persistedId)
      setTurns((prev) => {
        // Merge by id (O3): a replayed or re-delivered message that history
        // already shows is the same message, not a second one.
        if (persistedId && prev.some((turn) => turn.id === persistedId || turn.originalMessageId === persistedId)) return prev
        // If the assistant is mid-turn, insert the teammate's message BEFORE the
        // streaming turn so it stays the tail — otherwise the next text/tool
        // delta would see a non-assistant last turn and spawn a second one.
        const last = prev[prev.length - 1]
        if (last?.role === "assistant" && last.isStreaming) {
          return [...prev.slice(0, -1), userTurn, last]
        }
        return [...prev, userTurn]
      })
    },
    [unconfirmed],
  )

  const handleTextEvent = useCallback((content: string) => {
    setTurns((prev) => {
      const last = prev[prev.length - 1]
      if (last?.role === "assistant" && last.isStreaming) {
        // Only accumulate into the IMMEDIATELY-preceding text part. Matching any
        // earlier streaming text part (the old findLastIndex) merged text that
        // arrived AFTER a tool_result back into the pre-tool bubble — so the
        // final answer landed above the tool call and nothing rendered after it.
        // A tool/thinking event between two text runs finalizes the first, so
        // this check starts a new part in the correct position.
        const lastPart = last.parts[last.parts.length - 1]
        if (lastPart?.type === "text" && lastPart.isStreaming) {
          textBufferRef.current += content
          const updatedParts = [...last.parts]
          updatedParts[updatedParts.length - 1] = {
            ...lastPart,
            content: textBufferRef.current,
          }
          return [...prev.slice(0, -1), { ...last, parts: updatedParts }]
        }
        // First text of a new run: remove status parts + close streaming thinking
        const cleanedParts = stripStatusParts(last.parts)
        // New text part
        textBufferRef.current = content
        return [
          ...prev.slice(0, -1),
          {
            ...last,
            parts: [
              ...cleanedParts,
              { id: uuid(), type: "text" as TurnPartType, content, isStreaming: true, timestamp: new Date() },
            ],
          },
        ]
      }
      // Create new assistant turn — remove any orphaned status-only turns
      const cleaned = prev.filter((t) => {
        if (t.role === "assistant" && t.isStreaming && t.parts.every((p) => p.type === "status")) {
          return false
        }
        return true
      })
      textBufferRef.current = content
      return [
        ...cleaned,
        {
          id: uuid(),
          role: "assistant",
          runId: activeRunIdRef.current,
          parts: [{ id: uuid(), type: "text" as TurnPartType, content, isStreaming: true, timestamp: new Date() }],
          isStreaming: true,
          timestamp: new Date(),
        },
      ]
    })
  }, [])

  // flushPendingText commits the buffered tokens (if any) with a single
  // handleTextEvent call and clears the scheduled frame. Called from the
  // animation frame and synchronously before any non-text event so the
  // streamed text lands in order ahead of tool calls, status, done, etc.
  const flushPendingText = useCallback(() => {
    if (rafIdRef.current !== null) {
      cancelAnimationFrame(rafIdRef.current)
      rafIdRef.current = null
    }
    const pending = pendingTextRef.current
    if (!pending) return
    pendingTextRef.current = ""
    handleTextEvent(pending)
  }, [handleTextEvent])

  // scheduleTextFlush coalesces a burst of tokens into one commit per
  // animation frame. Falls back to a synchronous flush where rAF is
  // unavailable (non-browser / tests without the global stubbed).
  const scheduleTextFlush = useCallback(() => {
    if (typeof requestAnimationFrame === "undefined") {
      flushPendingText()
      return
    }
    if (rafIdRef.current !== null) return
    rafIdRef.current = requestAnimationFrame(() => {
      rafIdRef.current = null
      flushPendingText()
    })
  }, [flushPendingText])

  const handleToolCallEvent = useCallback(
    (content: string, metadata: Record<string, unknown> | undefined) => {
      // A tool ends the current text/thinking run: reset the accumulation
      // buffers so any text/thinking that follows opens a fresh part in its
      // correct position instead of appending to the pre-tool bubble.
      textBufferRef.current = ""
      thinkingBufferRef.current = ""
      setTurns((prev) => {
        const last = prev[prev.length - 1]
        const part: TurnPart = {
          id: uuid(),
          type: "tool_call",
          content,
          metadata,
          timestamp: new Date(),
        }
        if (last?.role === "assistant" && last.isStreaming) {
          const finalizedParts = last.parts.map((p) =>
            (p.type === "text" || p.type === "thinking") && p.isStreaming
              ? { ...p, isStreaming: false }
              : p
          )
          return [
            ...prev.slice(0, -1),
            { ...last, parts: [...finalizedParts, part] },
          ]
        }
        return [
          ...prev,
          {
            id: uuid(),
            role: "assistant",
            parts: [part],
            isStreaming: true,
            timestamp: new Date(),
          },
        ]
      })
    },
    [],
  )

  const handleToolResultEvent = useCallback(
    (content: string, metadata: Record<string, unknown> | undefined) => {
      // Same as tool_call: the result closes the current text/thinking run so
      // the model's follow-up answer opens a fresh part AFTER the result.
      textBufferRef.current = ""
      thinkingBufferRef.current = ""
      setTurns((prev) => {
        const last = prev[prev.length - 1]
        const part: TurnPart = {
          id: uuid(),
          type: "tool_result",
          content,
          metadata,
          timestamp: new Date(),
        }
        if (last?.role === "assistant" && last.isStreaming) {
          // Try to mark matching tool_call as completed via tool_use_id, and
          // finalize any still-open streaming text/thinking part.
          const toolUseId = metadata?.tool_use_id as string | undefined
          const updatedParts = last.parts.map((p) => {
            if (toolUseId && p.type === "tool_call" && p.metadata?.tool_id === toolUseId) {
              return { ...p, metadata: { ...p.metadata, completed: true } }
            }
            if ((p.type === "text" || p.type === "thinking") && p.isStreaming) {
              return { ...p, isStreaming: false }
            }
            return p
          })
          return [
            ...prev.slice(0, -1),
            { ...last, parts: [...updatedParts, part] },
          ]
        }
        return [
          ...prev,
          {
            id: uuid(),
            role: "assistant",
            parts: [part],
            isStreaming: true,
            timestamp: new Date(),
          },
        ]
      })
    },
    [],
  )

  const handleImageEvent = useCallback(
    (content: string, metadata: Record<string, unknown> | undefined) => {
      setTurns((prev) => {
        const last = prev[prev.length - 1]
        const part: TurnPart = {
          id: uuid(),
          type: "image",
          content,
          metadata,
          timestamp: new Date(),
        }
        if (last?.role === "assistant" && last.isStreaming) {
          return [
            ...prev.slice(0, -1),
            { ...last, parts: [...last.parts, part] },
          ]
        }
        return [
          ...prev,
          {
            id: uuid(),
            role: "assistant",
            parts: [part],
            isStreaming: true,
            timestamp: new Date(),
          },
        ]
      })
    },
    [],
  )

  const handleResultEvent = useCallback(
    (content: string, metadata: Record<string, unknown> | undefined) => {
      // Run result with cost/usage/duration metadata — add as result part
      setTurns((prev) => {
        const last = prev[prev.length - 1]
        const part: TurnPart = {
          id: uuid(),
          type: "result",
          content: content || "",
          metadata,
          timestamp: new Date(),
        }
        if (last?.role === "assistant" && last.isStreaming) {
          return [
            ...prev.slice(0, -1),
            { ...last, parts: [...last.parts, part] },
          ]
        }
        return [
          ...prev,
          {
            id: uuid(),
            role: "assistant",
            parts: [part],
            isStreaming: true,
            timestamp: new Date(),
          },
        ]
      })
    },
    [],
  )

  const handleSystemEvent = useCallback(
    (content: string, metadata: Record<string, unknown> | undefined) => {
      // Claude Code system events: init (model, tools, cwd) or compact_boundary
      const subtype = metadata?.subtype as string | undefined
      if (subtype === "init") {
        setTurns((prev) => {
          // Only show session init once per session — skip if already shown
          const alreadyHasInit = prev.some((t) =>
            t.role === "system" && t.parts.some((p) => p.type === "system_init")
          )
          if (alreadyHasInit) return prev

          // Remove preceding status-only assistant turn (Starting container..., etc.)
          let cleaned = prev
          const last = prev[prev.length - 1]
          if (last?.role === "assistant" && last.isStreaming && last.parts.every((p) => p.type === "status")) {
            cleaned = prev.slice(0, -1)
          }

          return [
            ...cleaned,
            {
              id: uuid(),
              role: "system",
              parts: [{
                id: uuid(),
                type: "system_init" as TurnPartType,
                content: content || "init",
                metadata,
                timestamp: new Date(),
              }],
              isStreaming: false,
              timestamp: new Date(),
            },
          ]
        })
      } else if (subtype === "thinking_tokens") {
        // Heartbeat chatter: Claude Code emits a `system`/thinking_tokens
        // message per reasoning progress tick and the adapter forwards it
        // with content = subtype. Rendering these stacked a wall of
        // "thinking_tokens" rows under the reply; the Thinking header's live
        // timer already conveys the same signal. Drop them entirely.
        return
      } else {
        // Other system events (sidecar security logs, api_retry, …) render
        // as the single quiet current-step line — same replace-in-place
        // policy as status events, never a stack of rows. Unlike status
        // events they never open a new turn: trailing chatter after `done`
        // must not resurrect a ghost status-only turn.
        setTurns((prev) => {
          const last = prev[prev.length - 1]
          if (last?.role !== "assistant" || !last.isStreaming) return prev
          const statusIdx = last.parts.findLastIndex((p) => p.type === "status")
          const part = { id: uuid(), type: "status" as TurnPartType, content, timestamp: new Date() }
          if (statusIdx >= 0) {
            const updatedParts = [...last.parts]
            updatedParts[statusIdx] = { ...updatedParts[statusIdx], content }
            return [...prev.slice(0, -1), { ...last, parts: updatedParts }]
          }
          return [...prev.slice(0, -1), { ...last, parts: [...last.parts, part] }]
        })
      }
    },
    [],
  )

  const handleDoneEvent = useCallback((metadata?: Record<string, unknown>) => {
    if (stopRequestRef.current) {
      // The legacy observer can end while its exec still owns capacity.
      // Only the private cancel_result can confirm that the process stopped.
      stopRequestRef.current.done = { metadata }
      return
    }
    // The "done" WS event may carry { trace_id } in metadata — the
    // backend stamps the active OTel trace id there so the assistant
    // turn ties back to the routine run that produced it. Lifted onto
    // ChatTurn.metadata.trace_id so feedback POSTs from this turn can
    // include the trace id for eval-mining correlation.
    // A done marked no_reply legitimately carries no assistant turn (group
    // chat where the agent wasn't @mentioned) — never synthesize an error
    // for it.
    const noReply = metadata?.no_reply === true || metadata?.reason === "detached_still_running" || metadata?.reason === "host_capture_unconfirmed"
    const repliedAt = typeof metadata?.replied_at === "string" ? metadata.replied_at : ""
    const stamp = Date.parse(repliedAt)
    const now = Date.now()
    if (!noReply && !cancelledRef.current && replyHasTextRef.current
      && typeof metadata?.message_id === "string" && metadata.message_id.trim()
      && Number.isFinite(stamp) && stamp > replySoundSinceRef.current && stamp <= now + 5000 && now - stamp < 60000) {
      completedReplyRef.current?.({ sessionId: sessionIdRef.current, repliedAt })
    }
    replyHasTextRef.current = false

    // Whether OUR run was pending when this done arrived. Captured before
    // the setTurns updater (which React may invoke more than once).
    const localRunPending = isStreamingRef.current
    setTurns((prev) => {
      // Remove any orphaned status-only assistant turns and finalize the streaming turn
      const cleaned = prev.filter((t) => {
        if (t.role === "assistant" && t.isStreaming && t.parts.every((p) => p.type === "status")) {
          return false
        }
        return true
      })
      const last = cleaned[cleaned.length - 1]
      if (last?.role === "assistant" && last.isStreaming) {
        const finalParts = stripStatusParts(last.parts)
        const reportedId = typeof metadata?.message_id === "string" && metadata.message_id.trim() ? metadata.message_id : undefined
        const persistedMessageId = reportedId ?? last.id
        // Merge by id (O3): history loaded during the run may already hold the
        // persisted reply. The live copy of the same message is then dropped.
        if (cleaned.some((turn, index) => index < cleaned.length - 1 && turn.id === persistedMessageId)) {
          return cleaned.slice(0, -1)
        }
        const finalTurn: ChatTurn = {
          ...last,
          id: persistedMessageId,
          parts: finalParts,
          isStreaming: false,
          localId: reportedId ? undefined : true,
        }
        // `done` is the durable boundary for metadata that describes the
        // completed assistant turn. Trace correlation was the first reader,
        // but onboarding proposal suggestions use the same transport. Keep
        // the map open-ended as ChatTurn.metadata's type promises instead of
        // silently retaining only trace_id.
        if (metadata && Object.keys(metadata).length > 0) {
          finalTurn.metadata = { ...(last.metadata ?? {}), ...metadata }
        }
        return [...cleaned.slice(0, -1), finalTurn]
      }
      // done arrived while OUR send was pending, but nothing replied — no
      // assistant turn, no error event (zero-output run, #545, on a server
      // that couldn't say more / a lost error frame). Leaving the transcript
      // as just the user's message is indistinguishable from a broken app,
      // so surface an explicit error turn. Assistant role so the Regenerate
      // retry affordance renders under it. Skipped for no_reply dones and
      // for runs that already got a reply/error.
      //
      // The tail turn can't be trusted alone: in a group chat, a teammate's
      // user_message broadcast can land after our send and become the last
      // turn (it carries authorUserId), which would otherwise mask a real
      // zero-output run. Walk back from the tail past any such teammate
      // turns to find our own pending user turn; stop at anything else
      // (an assistant/system turn means our run already got a reply).
      let ownTurnStillPending = false
      for (let i = cleaned.length - 1; i >= 0; i--) {
        const t = cleaned[i]
        if (t.role === "user" && t.authorUserId) continue
        ownTurnStillPending = t.role === "user" && !t.authorUserId
        break
      }
      if (!noReply && localRunPending && ownTurnStillPending) {
        return [
          ...cleaned,
          {
            id: uuid(),
            role: "assistant",
            parts: [{ id: uuid(), type: "error" as TurnPartType, content: NO_OUTPUT_ERROR, timestamp: new Date() }],
            isStreaming: false,
            localId: true,
            timestamp: new Date(),
          },
        ]
      }
      return cleaned
    })
    textBufferRef.current = ""
    thinkingBufferRef.current = ""
    // Stop can race this terminal event before React publishes the new state.
    isStreamingRef.current = false
    setIsStreaming(false)
    if (!noReply) {
      patchRunStatus("completed")
      if (typeof metadata?.run_id === "string" && metadata.run_id) endedRunRef.current = metadata.run_id
    }
    if (reloadAfterRunRef.current) {
      reloadAfterRunRef.current = false
      onStreamResetRef.current?.()
    }
  }, [patchRunStatus])

  const handleCrewProvisioningEvent = useCallback(
    (content: string, metadata: Record<string, unknown> | undefined) => {
      // Auto-provision kicked off by chatbridge — render a system turn
      // carrying the crew_id so the chat surface can render the same
      // build progress card the toolbar popover shows. Replaces the
      // legacy red "Run `crewship crew provision …` first" error.
      const id = uuid()
      // A teammate's build leaves this person's own wait as it is.
      if (lastMessageMineRef.current) {
        const waits = metadata?.status !== "failed"
        if (waits) ownBuildNoticesRef.current.add(id)
        setBuildWait(waits)
      }
      setTurns((prev) => [
        ...prev,
        {
          id,
          role: "system",
          parts: [
            {
              id: uuid(),
              type: "crew_provisioning",
              content: content || "Building crew image…",
              metadata,
              timestamp: new Date(),
            },
          ],
          isStreaming: false,
          timestamp: new Date(),
        },
      ])
      setIsStreaming(false)
    },
    [setBuildWait],
  )

  // The busy agent did not run a message the server saved: the chat shows the note the history holds, once per message.
  const handleNotRunEvent = useCallback((messageId: string, content: string, metadata?: Record<string, unknown>) => {
    replyHasTextRef.current = false
    const id = NOT_RUN_PREFIX + messageId
    const at = new Date()
    setTurns(prev => [...prev.filter(turn => turn.id !== id), { id, role: "system", metadata, parts: [{ id: uuid(), type: "error", content, timestamp: at }], isStreaming: false, timestamp: at }])
    textBufferRef.current = ""
    thinkingBufferRef.current = ""
    setIsStreaming(false)
  }, [])

  const handleErrorEvent = useCallback((content: string, metadata?: Record<string, unknown>) => {
    replyHasTextRef.current = false
    // The saved error's id when the server reports it; otherwise the turn keeps a page-made id.
    const savedId = typeof metadata?.message_id === "string" && metadata.message_id.trim() ? metadata.message_id : undefined
    const identity = savedId ? { id: savedId, localId: undefined } : { localId: true }
    const errorOf = typeof metadata?.[ERROR_OF] === "string" ? metadata[ERROR_OF] : undefined
    setTurns((prev) => {
      const last = prev[prev.length - 1]
      const errorPart: TurnPart = {
        id: uuid(),
        type: "error",
        content: content || "An error occurred",
        timestamp: new Date(),
      }
      if (last?.role === "assistant" && last.isStreaming) {
        // Finalize any open streaming parts (e.g. a thinking block) so they stop
        // rendering a "thinking…" spinner on a turn that has actually errored,
        // and drop the transient status row like handleDoneEvent does.
        const finalizedParts = stripStatusParts(last.parts)
        return [
          ...prev.slice(0, -1),
          { ...last, ...identity, parts: [...finalizedParts, errorPart], isStreaming: false },
        ]
      }
      // No open assistant turn (e.g. a zero-output run that streamed nothing
      // before failing, #545). Render the error as an ASSISTANT turn so the
      // chat's existing retry affordance — the Regenerate button under the
      // last assistant turn — appears with the error bubble.
      return [
        ...prev,
        {
          id: uuid(),
          ...identity,
          role: "assistant",
          ...(errorOf ? { errorOf } : {}),
          parts: [errorPart],
          isStreaming: false,
          timestamp: new Date(),
        },
      ]
    })
    textBufferRef.current = ""
    thinkingBufferRef.current = ""
    isStreamingRef.current = false
    setIsStreaming(false)
  }, [])

  // applyChatEvent dispatches a single (already in-order) chat event to the
  // per-type handlers. Text is coalesced per animation frame; every other event
  // first flushes buffered text so nothing renders ahead of the text it
  // followed on the wire.
  // The server saved a stopped reply. One stopped before it had written
  // anything has no turn here yet: without it the mark, drawn from the run's
  // state until then, would be gone with the next message.
  const handleStoppedReplySaved = useCallback((metadata?: Record<string, unknown>) => {
    const id = metadata?.message_id
    if (metadata?.interrupted !== true || typeof id !== "string" || !id) return
    setTurns((prev) => {
      if (prev.some(turn => turn.id === id || turn.originalMessageId === id)) return prev
      const last = prev.at(-1)
      const placeholder = last?.role === "assistant" && !!last.isStreaming && last.parts.every(part => part.type === "status")
      if (last?.role !== "user" && !placeholder) {
        return last?.role === "assistant" && last.isStreaming ? [...prev.slice(0, -1), { ...last, metadata: { ...last.metadata, interrupted: true } }] : prev
      }
      return [...(placeholder ? prev.slice(0, -1) : prev), {
        id, role: "assistant", parts: [], turnState: "cancelled", isStreaming: false, timestamp: new Date(), metadata: { interrupted: true },
        ...(typeof metadata.run_id === "string" ? { runId: metadata.run_id } : {}),
      }]
    })
  }, [])

  const applyChatEvent = useCallback(
    (eventType: StreamEventType | undefined, content: string, metadata?: Record<string, unknown>) => {
      streamProgressAtRef.current = Date.now()
      if (runJustBegunRef.current) {
        runJustBegunRef.current = false
        const author = eventType === "user_message" ? metadata?.author_user_id : undefined
        // Not a teammate's message: the build is over and the waiting message runs. A Stop under way still settles it.
        if (typeof author !== "string" || author === currentUserIdRef.current) {
          if (stopRequestRef.current) stopRequestRef.current.waitEnded = true
          else setBuildWait(false)
        }
      }
      const controlRun = typeof metadata?.run_id === "string" ? metadata.run_id : undefined
      if (((eventType === "result" || eventType === "done") && (canonicalActiveRef.current || metadata?.event_contract_version === 1))
        || (eventType === "system" && (metadata?.event_contract_version === 1 || (controlRun && canonicalRef.current.has(controlRun))))) {
        // Controls carry provenance/accounting, never sequence or completion.
        const turnId = typeof metadata?.turn_id === "string" ? metadata.turn_id : controlRun ? canonicalRef.current.get(controlRun)?.turnId : undefined
        if (eventType !== "done" && controlRun && controlRun.length <= 256 && turnId && turnId.length <= 256 && !content
          && (eventType !== "system" || metadata?.subtype === "init")) {
          canonicalActiveRef.current = true
          let controls = pendingControlsRef.current.get(controlRun)
          if (!controls && pendingControlsRef.current.size < MAX_PENDING_EVENTS) {
            controls = { turnId, parts: new Map() }
            pendingControlsRef.current.set(controlRun, controls)
          }
          if (controls?.turnId !== turnId) return
          const type = eventType === "system" ? "system_init" : "result"
          controls.parts.set(type, metadata ?? {})
          const captured = controls
          setTurns(previous => previous.map(turn => turn.role === "assistant" && turn.runId === controlRun && turn.id === turnId
            ? { ...turn, parts: foldControls(turn.parts, captured, controlRun, turn.timestamp) } : turn))
        }
        return
      }
      if (controlRun) activeRunIdRef.current = controlRun
      if (eventType === "done" || eventType === "error" || eventType === "agent_busy") legacyActivityRef.current = false
      else if (eventType && ["text", "status", "thinking", "tool_call", "tool_result", "image"].includes(eventType)) legacyActivityRef.current = true
      if (eventType === "text" && content.trim()) replyHasTextRef.current = true
      if (eventType === "error" || eventType === "agent_busy") replyHasTextRef.current = false
      if (eventType === "text") {
        pendingTextRef.current += content
        scheduleTextFlush()
        return
      }
      flushPendingText()
      const own = ownSendRef.current
      switch (eventType) {
        case "status": handleStatusEvent(content); break
        case "thinking": handleThinkingEvent(""); break
        case "tool_call": handleToolCallEvent(content, metadata); break
        case "tool_result": handleToolResultEvent(content, metadata); break
        case "image": handleImageEvent(content, metadata); break
        case "result": handleResultEvent(content, metadata); break
        case "system": handleSystemEvent(content, metadata); break
        case "done": awaitingOwnEchoRef.current = false; handleDoneEvent(metadata); break
        case "crew_provisioning": {
          handleCrewProvisioningEvent(content, metadata)
          // A build that could not start leaves the saved message not run.
          const saved = notRunMessage(metadata)
          if (saved) { awaitingOwnEchoRef.current = false; handleNotRunEvent(saved, content || NOT_RUN_FALLBACK, metadata) }
          break
        }
        case "user_message": handleUserMessageEvent(content, metadata); break
        case "message_saved": handleStoppedReplySaved(metadata); break
        case "error": {
          // The message could not be kept for after the build.
          if (metadata?.reason === "queue_unavailable" && lastMessageMineRef.current) setBuildWait(false)
          const saved = notRunMessage(metadata)
          const refused = saved && !metadata?.client_message_id ? undefined : refusedSend(metadata?.client_message_id)
          const isOwn = !!own && refused?.clientMessageId === own.clientMessageId
          // Not about the message this page waits for: another one of ours, or it can't be told which.
          const elsewhere = awaitingOwnEchoRef.current && !!own && !isOwn
          const unsaved = awaitingOwnEchoRef.current && !elsewhere
          let returned = false
          if (!elsewhere) awaitingOwnEchoRef.current = false
          if (saved) { if (refused) unconfirmed.forget(refused) }
          else if (unsaved) returned = dropRefusedSend(own)
          else if (refused) {
            // One that waited without a place on screen; what is on screen goes on.
            const returned = dropRefusedSend(refused)
            notifyRefused(SEND_REFUSED, content || undefined, returned)
            break
          }
          // The server saved the message and did not run it: its note and Send again.
          if (saved) { handleNotRunEvent(saved, content || NOT_RUN_FALLBACK, metadata); break }
          handleErrorEvent(content, metadata)
          // A typed refusal tells the composer to give the typed message back; so does any error before the server
          // saved the message, with its words. An error during a run of a saved message leaves the composer alone.
          if (metadata?.code === ARTIFACT_CREW_NOT_ALLOWED) notifyRefused(ARTIFACT_CREW_NOT_ALLOWED, undefined, returned)
          else if (unsaved) notifyRefused(SEND_REFUSED, content || undefined, returned)
          break
        }
        // Cross-user run exclusivity (backend: chatbridge.HandleChatMessage):
        // another sender's message is already being processed for this chat.
        // Reuses the error rendering shape — additive case only, no new UI.
        // The server saved the message as not run (message_id): its note and Send again, the composer stays as it is.
        // Without one it was not saved, the old refusal: the composer gets the message back.
        case "agent_busy": {
          const saved = notRunMessage(metadata)
          const refused = saved && !metadata?.client_message_id ? undefined : refusedSend(metadata?.client_message_id)
          let returned = false
          if (refused && refused.clientMessageId !== own?.clientMessageId) {
            if (saved) unconfirmed.forget(refused)
            else {
              returned = dropRefusedSend(refused)
              notifyRefused(SEND_REFUSED_BUSY, undefined, returned)
              break
            }
          } else {
            // It names none: what waits stays, to be confirmed or sent again.
            if (!refused && !saved && unconfirmed.list(currentUserIdRef.current, sessionIdRef.current).length) {
              toast.warning(content || BUSY_NOT_SENT_MESSAGE)
              break
            }
            if (!own || refused) awaitingOwnEchoRef.current = false
            if (!saved) returned = dropRefusedSend(own)
            else if (refused) unconfirmed.forget(refused)
          }
          if (saved) {
            handleNotRunEvent(saved, content || NOT_RUN_FALLBACK, metadata)
            sendRefusedRef.current?.("busy_saved")
            if (metadata?.code === "held_for_reconciliation") onStreamResetRef.current?.()
          } else { handleErrorEvent(content); notifyRefused(SEND_REFUSED_BUSY, undefined, returned) }
          break
        }
      }
      if (activeRunIdRef.current) {
        const runId = activeRunIdRef.current
        setTurns((prev) => {
          const last = prev.at(-1)
          return last?.role === "assistant" ? [...prev.slice(0, -1), { ...last, runId }] : prev
        })
      }
    },
    [
      setBuildWait, dropRefusedSend, refusedSend, notifyRefused, unconfirmed,
      scheduleTextFlush, flushPendingText, handleStatusEvent, handleThinkingEvent,
      handleToolCallEvent, handleToolResultEvent, handleImageEvent, handleResultEvent,
      handleSystemEvent, handleDoneEvent, handleCrewProvisioningEvent, handleUserMessageEvent, handleNotRunEvent, handleStoppedReplySaved,
      handleErrorEvent,
    ],
  )

  // drainPending applies buffered events in strict seq order, as far as the
  // contiguous run allows. Gated on history having loaded so a late history
  // fetch can't wipe an already-rendered in-flight run.
  const drainPending = useCallback(() => {
    if (!historyLoadedRef.current) return
    const p = pendingRef.current
    for (;;) {
      const next = p.get(lastSeqRef.current + 1)
      if (next === undefined) break
      p.delete(lastSeqRef.current + 1)
      lastSeqRef.current += 1
      if (!next.canonical) applyChatEvent(next.eventType, next.content, next.metadata)
    }
  }, [applyChatEvent])

  // ingestChatEvent reassembles the resumable stream: unseq'd events (legacy /
  // non-run broadcasts) apply immediately; seq'd events are deduped and ordered.
  const ingestChatEvent = useCallback(
    (seq: number, eventType: StreamEventType | undefined, content: string, metadata?: Record<string, unknown>) => {
      if (!seq) {
        // No sequence number — not part of a resumable run stream (legacy
        // server, or a non-run broadcast). Apply immediately, as before.
        applyChatEvent(eventType, content, metadata)
        return
      }
      // After a truncated resume_reset, adopt the first seq seen as the baseline
      // so the live tail can drain (the dropped middle is unrecoverable).
      if (adoptNextSeqRef.current) {
        adoptNextSeqRef.current = false
        if (seq - 1 > lastSeqRef.current) lastSeqRef.current = seq - 1
      }
      if (seq <= lastSeqRef.current) return // already applied — duplicate from replay∩live
      pendingRef.current.set(seq, { eventType, content, metadata })
      // Safety valve: if a gap never fills (a truly lost frame) the buffer would
      // grow forever. Past the cap, skip to the smallest pending seq so the
      // stream keeps moving rather than freezing.
      if (pendingRef.current.size > MAX_PENDING_EVENTS) {
        let min = Infinity
        for (const k of pendingRef.current.keys()) if (k < min) min = k
        if (min !== Infinity && min - 1 > lastSeqRef.current) lastSeqRef.current = min - 1
      }
      drainPending()
    },
    [applyChatEvent, drainPending],
  )

  const ingestCanonicalEvent = useCallback((event: ChatEvent) => {
    canonicalActiveRef.current = true
    let cursor = canonicalRef.current.get(event.run_id)
    if (!cursor) {
      if (canonicalRef.current.size >= MAX_PENDING_EVENTS) { requestCanonicalHistory(event.run_id); return false }
      cursor = { turnId: event.turn_id, through: 0, pending: new Map(), seen: new Set(), refreshes: 0 }
      canonicalRef.current.set(event.run_id, cursor)
    }
    if (cursor.turnId !== event.turn_id) return false
    if (event.seq <= cursor.through || cursor.seen.has(event.event_id)) return true
    const existing = cursor.pending.get(event.seq)
    if (existing && existing.event_id !== event.event_id) { requestCanonicalHistory(event.run_id); return false }
    const queued = [...canonicalRef.current.values()].reduce((count, value) => count + value.pending.size, 0)
    if (!existing && queued >= MAX_PENDING_EVENTS) { requestCanonicalHistory(event.run_id); return false }
    cursor.pending.set(event.seq, event)
    if (!historyLoadedRef.current) return true
    for (;;) {
      const next = cursor.pending.get(cursor.through + 1)
      if (!next) break
      cursor.pending.delete(next.seq)
      cursor.through = next.seq
      if (cursor.seen.has(next.event_id)) continue
      cursor.seen.add(next.event_id)
      // Seq remains the durable replay boundary; event IDs only need a bounded
      // recent window once earlier seqs have been folded into the turn.
      if (cursor.seen.size > MAX_PENDING_EVENTS) cursor.seen.delete(cursor.seen.values().next().value!)
      activeRunIdRef.current = next.run_id
      if (next.type === "turn") cursor.state = next.payload.turn.state
      else cursor.state ??= "running"
      const controls = pendingControlsRef.current.get(next.run_id)
      if (controls?.turnId === next.turn_id) pendingControlsRef.current.delete(next.run_id)
      const stopRequested = stopPendingRef.current
      setTurns(previous => {
        const at = previous.findIndex(turn => turn.role === "assistant" && (turn.id === next.turn_id || (turn.runId === next.run_id && turn.parts.some(part => part.turn_id === next.turn_id))))
        const prior = at >= 0 ? previous[at] : undefined
        const state = next.type === "turn" ? next.payload.turn.state : prior?.turnState ?? "running"
        const terminal = terminalTurn(state)
        let parts = foldControls(prior?.parts ?? [], controls?.turnId === next.turn_id ? controls : undefined, next.run_id, prior?.timestamp ?? new Date(next.occurred_at))
        if (next.type !== "turn") {
          const old = parts.find(part => part.id === next.part_id)
          const common = { id: next.part_id!, run_id: next.run_id, turn_id: next.turn_id, first_seq: old?.first_seq ?? next.seq, last_seq: next.seq, tool_call_id: next.tool_call_id, parent_tool_call_id: next.parent_tool_call_id, timestamp: old?.timestamp ?? new Date(next.occurred_at), isStreaming: !terminal }
          let part: TurnPart
          if (next.type === "text") part = { ...common, type: "text", content: next.payload.text.operation === "delta" ? (old?.content ?? "") + next.payload.text.content : next.payload.text.content }
          else if (next.type === "thinking") part = { ...common, type: "thinking", content: next.payload.thinking.visibility === "summary" ? next.payload.thinking.summary ?? "" : "", thinking: next.payload.thinking, isStreaming: next.payload.thinking.state === "running" }
          else if (next.type === "activity") part = { ...common, type: "activity", content: next.payload.activity.name ?? next.payload.activity.kind, activity: next.payload.activity, metadata: { tool_name: next.payload.activity.name ?? next.payload.activity.kind, tool_id: next.tool_call_id } }
          else part = { ...common, type: "output", content: next.payload.output.label ?? next.payload.output.state, output: next.payload.output }
          parts = old ? parts.map(value => value.id === part.id ? part : value) : [...parts, part]
        }
        if (terminal) parts = parts.map(part => ({ ...part, isStreaming: false }))
        const turn: ChatTurn = { ...prior, id: prior?.id ?? next.turn_id, runId: next.run_id, role: "assistant", timestamp: prior?.timestamp ?? new Date(next.occurred_at), parts, turnState: state, isStreaming: !terminal, ...(stopRequested && !terminal ? { cancelRequested: true } : {}) }
        return at < 0 ? [...previous, turn] : previous.map((value, index) => index === at ? turn : value)
      })
      isStreamingRef.current = !terminalTurn(cursor.state)
      setIsStreaming(isStreamingRef.current)
      if (terminalTurn(cursor.state)) {
        stopPendingRef.current = false
        setStopPending(false)
        clearStopRequest()
      }
    }
    if (cursor.resetThrough !== undefined && cursor.through >= cursor.resetThrough) cursor.resetThrough = undefined
    const incomplete = cursor.pending.size > 0 || cursor.resetThrough !== undefined
    setTurns(previous => previous.map(turn => turn.runId === event.run_id ? { ...turn, streamIncomplete: incomplete } : turn))
    if (cursor.pending.size) requestCanonicalHistory(event.run_id)
    else cursor.refreshes = 0
    return true
  }, [requestCanonicalHistory, clearStopRequest])

  const finishStoppedLegacyTurn = useCallback((waited = false) => {
    const localRequestPending = isStreamingRef.current || waited
    // Block deltas already in flight from reopening the stopped turn.
    setIsStreaming(false)
    isStreamingRef.current = false
    legacyActivityRef.current = false
    cancelledRef.current = true
    // Drop any buffered-but-uncommitted tokens and cancel their frame so
    // a late flush can't re-open the turn we're closing here.
    pendingTextRef.current = ""
    if (rafIdRef.current !== null) {
      cancelAnimationFrame(rafIdRef.current)
      rafIdRef.current = null
    }
    setTurns((prev) => {
      let stopped = false
      // The notice says the message will run after the build. It will not any more, and shows as stopped there.
      const own = waited ? prev.filter(turn => ownBuildNoticesRef.current.has(turn.id)) : []
      const notice = own.at(-1)
      const shown = !notice ? prev : prev.filter(turn => turn === notice || !own.includes(turn)).map((turn): ChatTurn => turn === notice
        ? { id: uuid(), role: "assistant", parts: [], turnState: "cancelled", isStreaming: false, timestamp: new Date() } : turn)
      const next = shown.map((turn): ChatTurn => {
        if (turn.role !== "assistant" || !turn.isStreaming || (turn.turnState && terminalTurn(turn.turnState))) return turn
        stopped = true
        return { ...turn, turnState: "cancelled", isStreaming: false, cancelRequested: false, parts: stripStatusParts(turn.parts) }
      })
      // Stop can precede the first legacy status/text frame after our send.
      // A completed assistant turn or idle conversation must not gain a note.
      if (!stopped && !notice && localRequestPending && shown.at(-1)?.role === "user") {
        next.push({ id: uuid(), role: "assistant", parts: [], turnState: "cancelled", isStreaming: false, timestamp: new Date() })
      }
      return next
    })
  }, [])

  const settleStopRequest = useCallback((id: string, cancelled: boolean, stopState?: ChatStopState, reason?: unknown) => {
    const notTaken = reason === "stop_not_taken"
    if (stopRequestRef.current?.id !== id) return
    const pending = clearStopRequest()
    const current = runStateRef.current
    const target = pending?.target
    const waited = buildWaitRef.current
    // A Stop that reached nothing leaves the message waiting, unless it runs by now or the server knows of none.
    if (cancelled || pending?.waitEnded || reason === "no_active_run") setBuildWait(false)
    // The transcript can advance while the same run is still streaming.
    // Only a terminal update, two distinct run IDs or a later run_begin supersede this Stop.
    const differentRun = !!pending && (pending.beginsLeft < 0 ||
      (!!pending.targetRunId && !!current?.runId && current.runId !== pending.targetRunId))
    if (current && (differentRun || (current !== target && current.status !== "running"))) {
      stopPendingRef.current = false
      setStopPending(false)
      if (!canonicalActiveRef.current && current.status !== "running") {
        isStreamingRef.current = false
        setIsStreaming(false)
      }
      return
    }
    if (cancelled) patchRunStatus("stopped", stopState)
    if (cancelled && canonicalActiveRef.current) return // The durable turn carries its own terminal state.
    stopPendingRef.current = false
    setStopPending(false)
    if (cancelled) {
      finishStoppedLegacyTurn(waited)
      return
    }
    if (pending?.done) handleDoneEvent(pending.done.metadata)
    else if (pending?.historyEnded) handleDoneEvent({ no_reply: true })
    else if (pending && !pending.wasStreaming) {
      // Stop reached a run this page was not streaming: the composer goes back to where it was.
      isStreamingRef.current = false
      setIsStreaming(false)
    }
    // The run may still be going: ask the server where it stands (its run_state answers every resume).
    sendRef.current?.({ type: "resume", payload: JSON.stringify({ session_id: sessionIdRef.current, last_seq: lastSeqRef.current }) })
    setTurns(previous => previous.map(turn => turn.cancelRequested ? { ...turn, cancelRequested: false } : turn))
    // A known outcome stays in the thread; a toast would be gone after a moment.
    if (stopState) patchRunStatus("running", stopState)
    else if (notTaken) toast.warning("The server could not take your Stop, for example because it is restarting. The agent may still be working. Press Stop again.")
    // The same words whether nobody's run or somebody else's goes on: the answer does not tell which.
    else if (reason === "no_active_run") toast.warning("There was no run of yours to stop in this chat. Only the person who started a run can stop it while the agent works.")
    else toast.warning("The server could not confirm that the agent stopped. The run may still be active.")
  }, [clearStopRequest, finishStoppedLegacyTurn, handleDoneEvent, patchRunStatus, setBuildWait])

  const handleMessage = useCallback(
    (msg: { type: string; payload?: string | Record<string, unknown>; channel?: string; [key: string]: unknown }) => {
      if (!isCurrentAuthority()) return
      const channelSessionId = msg.channel?.startsWith("session:") ? msg.channel.slice(8) : undefined
      const envSeq = typeof msg.seq === "number" ? (msg.seq as number) : 0
      // Our own send was queued (the chat or its agent was busy): it is not a
      // turn yet. Drop its optimistic bubble and the spinner; the queue shows
      // it (queue_updated, or the refresh handleFrame asks for).
      if (msg.type === QUEUE_FRAME.messageQueued) {
        const ack = parseMessageQueued(msg.payload)
        const pending = pendingQueueReceiptRef.current
        if (ack && pending && ack.receiptId === pending.id && ack.sessionId === sessionId && channelSessionId === sessionId) {
          pendingQueueReceiptRef.current = null
          if (!pending.ran) {
            clientMessageIdsRef.current?.settle(pendingClientMessageIdRef.current)
            pendingClientMessageIdRef.current = undefined
            if (pendingOwnTurnIdRef.current === pending.turnId) pendingOwnTurnIdRef.current = null
            awaitingOwnEchoRef.current = false
            isStreamingRef.current = false
            setIsStreaming(false)
            setTurns(prev => prev.filter(turn => turn.id !== pending.turnId))
          }
        }
      }
      if (msg.type === QUEUE_FRAME.messageQueued || msg.type === QUEUE_FRAME.messageAccepted) {
        const ack = msg.type === QUEUE_FRAME.messageQueued ? parseMessageQueued(msg.payload) : parseMessageAccepted(msg.payload)
        if (ack) {
          const ids = [ack.receiptId, "clientMessageId" in ack ? ack.clientMessageId : undefined]
          unconfirmed.settle(currentUserIdRef.current, ack.sessionId, ids)
          if (ownSendRef.current && answers(ownSendRef.current, ids)) ownSendRef.current = null
        }
      }
      // Safe retry: this send repeated a message the server had already
      // accepted (the first answer was lost, e.g. in a reconnect). It is a
      // success: nothing ran again, and the original stands in the chat.
      if (msg.type === QUEUE_FRAME.messageAccepted) {
        const ack = parseMessageAccepted(msg.payload)
        const doc = pendingSheetSendRef.current
        if (ack?.receiptId && ack.sessionId === sessionId && channelSessionId === sessionId &&
          (doc?.attempt && doc.id === ack.receiptId || uncertainDocuments.current.has(ack.receiptId))) {
          settleSheetSend(ack.status === "saved", ack.receiptId)
          if (doc && doc.id === ack.receiptId) {
            setTurns(prev => prev.filter(turn => turn.id !== doc.turnId))
            awaitingOwnEchoRef.current = false
            if (!activeRunIdRef.current) {
              isStreamingRef.current = false
              setIsStreaming(false)
            }
          }
          onStreamResetRef.current?.()
          return
        }
        const pending = pendingQueueReceiptRef.current
        const ownId = pendingClientMessageIdRef.current
        const ours = !!ack && ack.sessionId === sessionId && channelSessionId === sessionId &&
          ((!!pending && ack.receiptId === pending.id) || (!!ownId && ack.clientMessageId === ownId))
        if (ack && ours) {
          const turnId = pending?.turnId ?? pendingOwnTurnIdRef.current
          pendingQueueReceiptRef.current = null
          clientMessageIdsRef.current?.settle(ownId)
          pendingClientMessageIdRef.current = undefined
          if (pendingOwnTurnIdRef.current === turnId) pendingOwnTurnIdRef.current = null
          awaitingOwnEchoRef.current = false
          // The original's run, if it still streams, keeps the chat busy
          // through its own events; this send has nothing more to wait for.
          if (!activeRunIdRef.current) {
            isStreamingRef.current = false
            setIsStreaming(false)
          }
          const messageId = ack.messageId
          if (ack.status === "removed") {
            setTurns(prev => prev.filter(turn => turn.id !== turnId))
            toast.info("This message was already sent and then removed from the queue, so it did not run. Send it as a new message to run it.")
          } else {
            // Keep one copy: the original already in the transcript, or this
            // optimistic turn standing for it.
            setTurns(prev => messageId && prev.some(turn => turn.id === messageId || (turn.id !== turnId && turn.originalMessageId === messageId))
              ? prev.filter(turn => turn.id !== turnId)
              : prev.map(turn => turn.id === turnId && messageId ? { ...turn, originalMessageId: messageId } : turn))
          }
        }
      }
      if (queueFrameRef.current(msg, channelSessionId)) return
      if (msg.type === "cancel_result") {
        const payload = typeof msg.payload === "object" && msg.payload
        if (payload && payload.session_id === sessionId && typeof payload.request_id === "string" && typeof payload.cancelled === "boolean") {
          const stopState = stopStateOfReason(payload.reason)
          settleStopRequest(payload.request_id, payload.cancelled, stopState, payload.reason)
        }
        return
      }
      // run_state answers every resume, also when nothing was replayed (O2/O5).
      if (msg.type === "run_state") {
        if (channelSessionId !== sessionId) return
        streamProgressAtRef.current = Date.now()
        const state = parseChatRunState(msg.payload)
        const wait = state?.environmentWait
        if (wait) {
          setBuildWait(true)
          setToldBuildNotice({ id: uuid(), role: "system", isStreaming: false, timestamp: new Date(),
            parts: [{ id: uuid(), type: "crew_provisioning", content: wait.content, metadata: wait.metadata, timestamp: new Date() }] })
        }
        if (state) applyServerRunState(state)
        return
      }
      if (msg.type === "document_send_refused") {
        const id = typeof msg.payload === "object" && msg.payload?.receipt_id
        if (channelSessionId === sessionId && typeof id === "string" && (id === pendingSheetSendRef.current?.id || uncertainDocuments.current.has(id))) {
          settleSheetSend(false, id)
          toast.error("Message not sent. Your document is still selected. Try again when the chat is free.")
        }
        return
      }
      if (msg.type === "sheet_send_accepted") {
        const id = typeof msg.payload === "object" && msg.payload?.receipt_id
        if (channelSessionId === sessionId && typeof id === "string") settleSheetSend(true, id)
        return
      }

      // Submission receipts are addressed to this session and do not wait for
      // history replay or stream sequencing. Only the matching author/id can
      // acknowledge the durable append; socket send alone is not acceptance.
      if (msg.type === "chat_event" && channelSessionId === sessionId) {
        const event = msg.payload && typeof msg.payload === "object" ? msg.payload as Record<string, unknown> : {}
        const metadata = event.metadata && typeof event.metadata === "object" ? event.metadata as Record<string, unknown> : {}
        if (event.type === MODEL_RETRY_EVENT) {
          const retry = parseModelRetry(event)
          if (retry) setModelRetry(retry)
          // The notice is drawn from state, but during a run its frame still
          // holds a place in the session sequence. Skipping that slot left every
          // later frame (the run's error and done included) waiting behind a gap
          // no resume could fill, so the reply spun "Working on it…" forever.
          if (envSeq > 0) ingestChatEvent(envSeq, undefined, "")
          return
        }
        if (event.type !== "system") setModelRetry((current) => (current ? null : current))
        if (event.type === CONTEXT_REPORT_EVENT) {
          const report = parseContextReport(metadata)
          if (report) setContextReport(report)
        }
        if (event.type === "error" && metadata.reason === SHEET_CONSENT_STALE && metadata.message_id === undefined && envSeq === 0) {
          const pending = pendingSheetSendRef.current
          if (pending) {
            if (metadata.receipt_id !== pending.id) return
            settleSheetSend(false, pending.id)
          } else {
            const turnId = optimisticSheetTurnRef.current
            if (metadata.receipt_id !== undefined || !awaitingOwnEchoRef.current || !turnId) return
            awaitingOwnEchoRef.current = false
            isStreamingRef.current = false
            setIsStreaming(false)
            setTurns(turns => turns.filter(turn => turn.id !== turnId))
          }
          optimisticSheetTurnRef.current = null
          notifyRefused(SHEET_CONSENT_STALE)
          return
        }
        if (event.type === "ask_submission_error" && typeof metadata.submission_id === "string") {
          settleAsk(metadata.submission_id, askSubmissionError({ error: event.content, ask_errors: metadata.ask_errors }))
          // Same as model_retry: keep the run's sequence moving.
          if (envSeq > 0) ingestChatEvent(envSeq, undefined, "")
          return
        }
        if (event.type === "user_message" && typeof metadata.ask_submission_id === "string" &&
          typeof metadata.author_user_id === "string" && metadata.author_user_id === currentUserIdRef.current) {
          settleAsk(metadata.ask_submission_id)
        }
      }

      // Handle assignment lifecycle events
      const assignmentTypes: AssignmentEventType[] = ["assignment_created", "assignment_running", "assignment_completed", "assignment_failed"]
      if (assignmentTypes.includes(msg.type as AssignmentEventType)) {
        if (channelSessionId && channelSessionId !== sessionId) return
        const payload = (typeof msg.payload === "object" && msg.payload !== null)
          ? msg.payload as Record<string, unknown>
          : {}
        // Commit any buffered stream text before the assignment turn so
        // the two render in arrival order.
        flushPendingText()
        handleAssignmentEvent(msg.type as AssignmentEventType, payload)
        return
      }

      // run_begin anchors reassembly at the start of a run. Its own seq consumes
      // the slot (no renderable content), so jump the baseline to it — this also
      // rebases a fresh client that joined a channel whose counter already
      // advanced on earlier runs. Never regress the baseline.
      if (msg.type === "run_begin") {
        if (channelSessionId && channelSessionId !== sessionId) return
        // A fresh baseline supersedes any pending adopt-next resync.
        adoptNextSeqRef.current = false
        if (envSeq > lastSeqRef.current) {
          // Not for a repeated frame: a run that was stopped stays stopped.
          patchRunStatus("running", undefined, true)
          currentRunRef.current = { begun: true }
          // Once the run being stopped is done, any later run_begin is another run's.
          const stop = stopRequestRef.current
          if (stop) stop.beginsLeft = stop.done ? -1 : stop.beginsLeft - 1
          runJustBegunRef.current = true
          // What was stopped here is over: this is another run, started from
          // the queue or from another tab, and its message and reply show.
          cancelledRef.current = false
          lastSeqRef.current = envSeq
          for (const k of pendingRef.current.keys()) {
            if (k <= lastSeqRef.current) pendingRef.current.delete(k)
          }
          drainPending()
        }
        return
      }

      // resume_reset: the server couldn't replay the in-flight run (buffer
      // overflow). Drop the stale cursor, resync to the live tail via adopt-next,
      // and reload history so we don't render a partial/garbled stream.
      if (msg.type === "resume_reset") {
        if (channelSessionId && channelSessionId !== sessionId) return
        replySoundSinceRef.current = Date.now()
        replyHasTextRef.current = false
        if (canonicalActiveRef.current) {
          // No transport watermark is supplied: retain only the proven cursor.
          // A history checkpoint must cover the known per-run gap before the
          // UI can stop describing this turn as partial.
          for (const cursor of canonicalRef.current.values()) {
            if (cursor.state === undefined || !terminalTurn(cursor.state)) cursor.resetThrough = Math.max(cursor.through + 1, ...cursor.pending.keys())
          }
          setTurns(previous => previous.map(turn => turn.runId && canonicalRef.current.get(turn.runId)?.resetThrough !== undefined ? { ...turn, streamIncomplete: true } : turn))
        } else {
          lastSeqRef.current = 0
          pendingRef.current.clear()
          adoptNextSeqRef.current = true
        }
        historyLoadedRef.current = false
        onStreamResetRef.current?.()
        return
      }

      // The server uses a top-level error frame for failures that happen
      // before a chat run exists: denied subscriptions/sends, malformed
      // payloads, and an unavailable chat handler. These are not chat_event
      // payloads, but they still terminate an optimistic local send. Ignoring
      // one leaves the user turn showing "thinking" forever.
      //
      // Which of them the USER sees is a narrower question, and the answer is:
      // only the ones that terminate something this chat has in flight.
      //
      //  - No channel → the frame belongs to no conversation. The server sends
      //    those for connection-level faults (an unparseable frame, an unrouted
      //    verb) that say nothing about this chat, and every chat open on this
      //    socket would otherwise adopt them. Our own sends name their channel
      //    (see sendMessage), so a refused send still comes back addressed.
      //  - Another session's channel → not ours.
      //  - Our channel, nothing in flight → an UNSOLICITED deny. The one that
      //    actually happens is a draft session's subscribe: an unsent
      //    conversation has no `chats` row (PRD step 3), isSessionOwner refuses
      //    the channel until it exists, and ChatPanel re-subscribes the moment
      //    ensureSession() creates it. Expected, self-correcting, and no reason
      //    to put "access denied" — as an assistant turn under a Regenerate
      //    button — into a chat the user has not typed into. A deny that is NOT
      //    self-correcting (access genuinely revoked) shows up on the next send,
      //    which is the point at which it stops the user and is surfaced.
      if (msg.type === "error") {
        if (!channelSessionId || channelSessionId !== sessionId) return
        // An uncorrelated error cannot prove this submission was refused.
        // Its correlated receipt, disconnect, or timeout will settle it.
        if (pendingAsksRef.current.size || pendingSheetSendRef.current) return
        const payload = msg.payload
        const id = payload && typeof payload === "object" ? (payload as Record<string, unknown>).client_message_id : undefined
        const named = typeof id === "string" && id !== ""
        // A message written during a run is refused the same way, with or without a stream of ours.
        const refused = refusedSend(id)
        const own = ownSendRef.current
        if (named && !refused && (own || pendingClientMessageIdRef.current !== id)) return // Answered already.
        if (!isStreamingRef.current && !refused) return
        let reason = ""
        if (typeof payload === "string") {
          reason = payload
        } else if (payload && typeof payload === "object") {
          const details = payload as Record<string, unknown>
          if (typeof details.message === "string") reason = details.message
          else if (typeof details.error === "string") reason = details.error
        }
        const code = /already being processed/i.test(reason) ? SEND_REFUSED_BUSY : SEND_REFUSED
        if (!refused && unconfirmed.list(currentUserIdRef.current, sessionId).length > 0) {
          // It names none: what waits stays, to be confirmed or sent again.
          if (reason) toast.warning(reason)
          return
        }
        if (refused && refused.clientMessageId !== own?.clientMessageId) {
          // It has no place on screen; what is on screen goes on.
          const returned = dropRefusedSend(refused)
          notifyRefused(code, reason || undefined, returned)
          return
        }
        flushPendingText()
        if (isStreamingRef.current) handleErrorEvent(reason)
        // A message the server confirmed is not refused by what came later.
        const refusal = !!refused || awaitingOwnEchoRef.current
        awaitingOwnEchoRef.current = false
        const returned = dropRefusedSend(refused)
        if (refusal) notifyRefused(code, reason || undefined, returned)
        return
      }

      if (msg.type !== "chat_event") return
      const data = typeof msg.payload === "object" && msg.payload !== null ? msg.payload as Record<string, unknown> : {}
      if ("event" in data) {
        if (channelSessionId !== sessionId) return
        const event = parseChatEvent(data.event)
        if (event) {
          // Session receipt bookkeeping is independent of GoEvent.seq. Never
          // acknowledge a refused frame or skip a missing transport sequence.
          const validSeq = Number.isSafeInteger(envSeq) && envSeq > 0
          if (validSeq && envSeq > lastSeqRef.current && !pendingRef.current.has(envSeq) && pendingRef.current.size >= MAX_PENDING_EVENTS) {
            requestCanonicalHistory(event.run_id)
            return
          }
          if (ingestCanonicalEvent(event) && validSeq && envSeq > lastSeqRef.current) {
            pendingRef.current.set(envSeq, { content: "", canonical: true })
            drainPending()
          }
        }
        return // Never fall back to the legacy/raw body for an invalid v1 frame.
      }
      // Drop deltas arriving after a local cancel so the cancelled stream
      // can't resurrect itself. The server's cancel ack races against
      // in-flight packets — without this gate, those late deltas re-open
      // the just-closed assistant turn.
      if (cancelledRef.current) return

      const payload = (typeof msg.payload === "object" && msg.payload !== null)
        ? msg.payload as Record<string, unknown>
        : {}

      const eventType = (payload.type as StreamEventType) ?? undefined
      const content = (payload.content as string) ?? ""
      const metadata = (payload.metadata as Record<string, unknown>) ?? undefined

      // Filter by session
      if (channelSessionId && channelSessionId !== sessionId) return

      // Reassemble in seq order (dedup + reorder) so replay-after-reconnect and
      // the live stream never lose or double an event.
      ingestChatEvent(envSeq, eventType, content, metadata)
    },
    [
      dropRefusedSend, refusedSend, notifyRefused, unconfirmed,
      sessionId,
      isCurrentAuthority,
      applyServerRunState,
      setBuildWait,
      patchRunStatus,
      settleAsk,
      settleSheetSend,
      settleStopRequest,
      handleAssignmentEvent,
      flushPendingText,
      ingestChatEvent,
      ingestCanonicalEvent,
      requestCanonicalHistory,
      drainPending,
      handleErrorEvent,
    ],
  )

  // subscribeAndResume (re)subscribes to the session channel and asks the server
  // to replay any in-flight run from the last seq we applied. Stable (reads refs)
  // so it can run before `send` exists.
  const subscribeAndResume = useCallback(() => {
    const sid = sessionIdRef.current
    const s = sendRef.current
    if (!sid || !s) return
    s({ type: "subscribe", channel: "session:" + sid })
    s({ type: "resume", payload: JSON.stringify({ session_id: sid, last_seq: lastSeqRef.current }) })
  }, [])

  // handleConnect fires on every socket (re)open. On a RECONNECT (not the first
  // open) a run may have finished or advanced while we were disconnected, so we
  // reset reassembly and reload history — that picks up the persisted reply
  // (clearing a stale spinner) or lets resume replay a still-active run fresh.
  // Counts the connections: a quick reconnect, or a socket replaced for a fresh
  // sign-in, may never show as a change of status.
  const [connection, setConnection] = useState(0)
  const handleConnect = useCallback(() => {
    replySoundSinceRef.current = Date.now()
    replyHasTextRef.current = false
    if (hasConnectedRef.current) {
      cancelPendingEdit()
      if (!canonicalActiveRef.current) {
        lastSeqRef.current = 0
        pendingRef.current.clear()
        adoptNextSeqRef.current = false
      }
      historyLoadedRef.current = false
      onStreamResetRef.current?.()
    }
    hasConnectedRef.current = true
    setConnection(n => n + 1)
    subscribeAndResume()
  }, [subscribeAndResume, cancelPendingEdit])

  const { status, reason, send, retry, ensureCredentialWindow } = useWebSocket({
    enabled: authorityReadable && realtimeEnabled && executionProfile !== "restricted" && executionProfile !== "pending",
    url: wsUrl,
    getToken,
    onMessage: useCallback((msg: Parameters<typeof handleMessage>[0]) => {
      handleMessage(msg)
      // Its answer may be the one the next message waits for.
      sendNextRef.current()
    }, [handleMessage]),
    onConnect: handleConnect,
    onRepeatSupport: useCallback((supported: boolean | null) => {
      repeatSupportRef.current = supported
      unconfirmed.recognised(supported)
      if (supported !== null) sendNextRef.current()
    }, [unconfirmed]),
  })
  sendRef.current = send
  useEffect(() => {
    if (status !== "connected" || !authorityReadable || !canSend) cancelPendingEdit()
  }, [status, authorityReadable, canSend, cancelPendingEdit])
  // A run whose live stream stopped moving (a lost or unapplied frame, e.g. the
  // run that ended on an ask_person question) would otherwise show "Working"
  // until a reload. After a quiet spell, ask the server where the run stands:
  // the resume replays what this page missed while the run is active, and its
  // run_state answer reloads the transcript once the run has ended.
  const runLooksActive = isStreaming || runState?.status === "running"
  useEffect(() => {
    if (!runLooksActive || status !== "connected" || !sessionId) return
    streamProgressAtRef.current = Date.now()
    const timer = setInterval(() => {
      if (Date.now() - streamProgressAtRef.current < STALLED_RUN_CHECK_MS) return
      streamProgressAtRef.current = Date.now()
      sendRef.current?.({ type: "resume", payload: JSON.stringify({ session_id: sessionId, last_seq: lastSeqRef.current }) })
    }, STALLED_RUN_POLL_MS)
    return () => clearInterval(timer)
  }, [runLooksActive, status, sessionId])
  useEffect(() => {
    if (status !== "connected") {
      rejectPendingAsks("The connection was lost before this form was confirmed. Check the conversation before sending again.")
      const optimistic = optimisticSheetTurnRef.current
      if (!pendingSheetSendRef.current && optimistic && awaitingOwnEchoRef.current) {
        awaitingOwnEchoRef.current = false
        isStreamingRef.current = false
        setIsStreaming(false)
        setTurns(turns => turns.filter(turn => turn.id !== optimistic))
        notifyRefused(SHEET_SEND_UNCONFIRMED)
      }
      optimisticSheetTurnRef.current = null
      settleSheetSend(false, undefined, true)
      const pendingStop = stopRequestRef.current
      if (pendingStop && isCurrentAuthority()) settleStopRequest(pendingStop.id, false)
      const stopped = unconfirmed.list(currentUserIdRef.current, sessionIdRef.current).filter(send => send.stopped && unconfirmed.isMine(send) && unconfirmed.returnsHere(send))
      stopped.forEach(takeBack)
      if (stopped.length) toast.warning(STOPPED_UNCONFIRMED)
    }
  }, [status, unconfirmed, takeBack, notifyRefused, rejectPendingAsks, settleSheetSend, settleStopRequest, isCurrentAuthority])
  useEffect(() => {
    if (!authorityReadable || !canSend) rejectPendingAsks("This conversation is no longer available. Your form was not confirmed.")
  }, [authorityReadable, canSend, rejectPendingAsks])

  // The socket is app-scoped (URL has no session id), so switching chats does
  // NOT reopen it and handleConnect won't refire. Subscribe + resume whenever
  // the active session changes while connected. Cleanup unsubscribes the old
  // channel so we stop receiving its fan-out.
  useEffect(() => {
    if (status !== "connected") return
    const channel = "session:" + sessionId
    subscribeAndResume()
    return () => { sendRef.current?.({ type: "unsubscribe", channel }) }
  }, [sessionId, status, subscribeAndResume])

  // Safe retry: whatever this chat's server never confirmed goes out again,
  // unchanged, once the chat is connected. That covers a dropped socket, a
  // server restart, a reload, a sign-in and a return from another chat. One
  // it had already accepted is answered message_accepted / message_queued with
  // duplicate, which settles it like the lost answer would have.
  //
  // Once per connection and visit: rights that flicker while the answer is
  // awaited must not send it again and again. One at a time, in order.
  useEffect(() => () => unconfirmed.connectionEnded(), [status, connection, sessionId, authorityKey, unconfirmed])
  useEffect(() => {
    unconfirmed.prune(currentUserId, sessionId)
  }, [currentUserId, sessionId, unconfirmed])
  useEffect(() => unconfirmed.listen(() => sendNextRef.current()), [unconfirmed])
  const answerTimerRef = useRef<ReturnType<typeof setTimeout> | undefined>(undefined)
  useEffect(() => () => clearTimeout(answerTimerRef.current), [])
  const awaitAnswer = useCallback((ms = ANSWER_WAIT_MS) => {
    clearTimeout(answerTimerRef.current)
    answerTimerRef.current = setTimeout(() => sendNextRef.current(), ms)
  }, [])
  // What waits while the person may not write here: nothing goes out and there
  // is no message box to give it back to, so the chat shows it.
  const [held, setHeld] = useState<HeldSend[]>(NONE_HELD)
  // What an ordinary send checks (sendPreparedMessage), read when it goes out.
  sendNextRef.current = () => {
    const kept = canSend || !authorityReadable ? NONE_HELD
      : unconfirmed.list(currentUserId, sessionId).map(({ clientMessageId: id, content }) => ({ id, sessionId, content, onScreen: ownSendRef.current?.clientMessageId === id }))
    setHeld(now => sameHeld(now, kept) ? now : kept)
    if (!canSend || !authorityReadable || !isCurrentAuthority()) return
    const profile = getExecutionProfile?.() ?? executionProfile
    if (profile === "pending") return
    if (profile === "restricted") {
      // Written for a chat with the full tools; it now has fewer. The person decides.
      const waiting = unconfirmed.list(currentUserId, sessionId)
      waiting.forEach(takeBack)
      if (waiting.length) toast.warning("This chat's access changed before your message was confirmed as sent. It is back in the message box.")
      return
    }
    if (status !== "connected") return
    unconfirmed.begin(currentUserId, sessionId)
    // Several may come back at once: each reason is said once.
    const said = new Set<string>()
    const warnOnce = (text: string) => { if (!said.has(text)) { said.add(text); toast.warning(text) } }
    for (let send = unconfirmed.next(currentUserId, sessionId); send; send = unconfirmed.next(currentUserId, sessionId)) {
      if (send.stopped && !unconfirmed.returnsHere(send)) {
        // Stopped in another tab, or before a reload.
        unconfirmed.leaveToOthers(send)
        continue
      }
      if (send.stopped) {
        takeBack(send)
        warnOnce(STOPPED_UNCONFIRMED)
        continue
      }
      const onScreen = ownSendRef.current?.clientMessageId === send.clientMessageId
      const age = Date.now() - send.at
      if (age > MAX_RESEND_AGE_MS || (age > RESEND_WINDOW_MS && !onScreen && !(send.queued && unconfirmed.isMine(send)))) {
        // Nobody expects it any more: the person decides.
        takeBack(send)
        warnOnce("An earlier message was not confirmed as sent. It is back in the message box.")
        continue
      }
      // One of this page that waited for its turn has not been sent by anybody.
      if (!send.unsent || !unconfirmed.isMine(send)) {
        // A server that ignores the id would save the repeat as a second message.
        if (repeatSupportRef.current === null) return
        if (!repeatSupportRef.current || !(send.dedupeAtSend || send.unsent)) {
          if (!unconfirmed.isMine(send) && !unconfirmed.returnsHere(send)) {
            unconfirmed.leaveToOthers(send)
            continue
          }
          // As after Stop: no other tab sends it or gives it back again.
          send.stopped = true
          takeBack(send)
          warnOnce(NOT_REPEATED)
          continue
        }
      }
      const due = unconfirmed.answerDueIn(currentUserId, sessionId)
      if (due > 0) {
        awaitAnswer(Math.ceil(due))
        return
      }
      if (sendRef.current?.(send.frame) === false) return
      sentHereRef.current.add(send.clientMessageId)
      unconfirmed.handOver(send, repeatSupportRef.current === true)
      awaitAnswer()
      // While a reply is being written the server queues it, and the queue shows it.
      if (send.queued || (!onScreen && isStreamingRef.current)) return
      if (!onScreen) {
        const turnId = uuid()
        const at = new Date(send.at)
        const { content, metadata } = send
        setTurns(prev => [...prev, { id: turnId, role: "user", parts: [{ id: uuid(), type: "text", content, timestamp: at }], isStreaming: false, timestamp: at, metadata }])
        ownSendRef.current = send
        pendingOwnTurnIdRef.current = turnId
        pendingClientMessageIdRef.current = send.clientMessageId
        pendingQueueReceiptRef.current = send.receiptId ? { id: send.receiptId, turnId } : null
      }
      awaitingOwnEchoRef.current = true
      lastMessageMineRef.current = true
      isStreamingRef.current = true
      setIsStreaming(true)
      return
    }
  }
  useEffect(() => { sendNextRef.current() }, [status, connection, sessionId, currentUserId, authorityReadable, canSend, executionProfile])
  // A new message goes out at once, or after those still waiting for their answer.
  handOverRef.current = (own) => {
    sentHereRef.current.add(own.clientMessageId)
    if (unconfirmed.othersWait(own.userId, own.sessionId)) {
      if (status !== "connected") return false
      unconfirmed.keepForLater(own)
    } else {
      if (sendRef.current?.(own.frame) === false || !sendRef.current) return false
      if (repeatSupportRef.current) own.dedupeAtSend = true
      unconfirmed.keep(own)
      awaitAnswer()
    }
    lastComposedIdRef.current = own.clientMessageId
    lastComposerRef.current = own.userId ? sendingComposer(composerDraftKey(own.userId, own.sessionId)) : undefined
    return true
  }

  // …but that subscribe is DENIED for a draft session.
  //
  // A conversation the user has opened and not yet sent into has no `chats`
  // row (the row appears on first send — PRD Step 3), and the channel
  // authorizer resolves ownership by looking the chat up: isSessionOwner in
  // internal/ws/channel_auth.go refuses a channel whose session does not
  // exist. The server DOES answer that refusal — an "access denied" error
  // frame on this very channel (internal/ws/client.go's subscribe) — but
  // handleMessage deliberately does not surface an unsolicited deny, so
  // nothing about it is visible in an empty chat. The first reply still lands,
  // which is what hid this — a run started by this socket is written straight
  // back to the sending client (internal/ws/client.go:470-474) and never
  // touches the channel fan-out. Everything from another origin in the same
  // session (a teammate in a group chat, a CLI run, a webhook) is lost until
  // the socket reconnects or the user leaves the session and comes back.
  //
  // So the caller tells us when the row came into existence — ChatPanel calls
  // this right after its ensureSession() POST succeeds — and we take the
  // channel again. Once per session: `resume` asks the server to replay an
  // in-flight run from our last seq, and firing it twice would replay it
  // twice. The ref holds the session id it already re-subscribed for, so a
  // later session gets its own single retry without needing a reset.
  const resubscribedForRef = useRef<string | null>(null)
  const resubscribeSession = useCallback(() => {
    const sid = sessionIdRef.current
    if (!sid || resubscribedForRef.current === sid) return
    resubscribedForRef.current = sid
    subscribeAndResume()
  }, [subscribeAndResume])

  /** Send a message.
   *
   *  `metadata` rides WITH the message, never inside it: `content` is
   *  byte-identical to what a plain send of the same text produces, and the
   *  payload omits the key entirely when there is nothing to carry, so a plain
   *  composer message, a suggestion chip and `?prompt=` all serialize to the
   *  exact bytes they did before any of this existed. Today the only occupant
   *  is the ask-form submission envelope, forwarded by useMessageSubmit.
   *
   *  It is also stamped on the optimistic turn, so the "via <form>" badge is
   *  on screen the moment the message is — the reload path recovers the same
   *  thing from the persisted message (messagesToTurns above). */
  const sendPreparedMessage = useCallback(
    (content: string, metadata?: Record<string, unknown>, refreshedSheet = false, explicit: boolean | (() => void) = false) => {
      if (!canSend || !isCurrentAuthority()) return false
      const profile = getExecutionProfile?.() ?? executionProfile
      if (!content.trim() || isStreaming || profile === "pending") return false
      if (profile === "restricted") {
        if (metadata && ASK_SUBMISSION_METADATA_KEY in metadata) {
          return Promise.reject(new AskSubmissionError("Ask forms are not supported in restricted chat. Your answers have not been sent."))
        }
        const projectFileVersions = projectInputVersionIds(metadata)
        if (!workspaceId || projectFileVersions === null) {toast.error("Restricted chat supports text and explicitly selected project files only"); return false}
        const controller = new AbortController()
        restrictedAbortRef.current = controller
        const words = content.trim()
        const turnId = uuid()
        const sender = currentUserIdRef.current
        const ownTurn: ChatTurn = {id:turnId,role:"user",parts:[{id:uuid(),type:"text",content:words,timestamp:new Date()}],isStreaming:false,timestamp:new Date()}
        const copiesBefore = copiesIn(turnsRef.current, words)
        // This route has no message id to repeat a send under, so a send without
        // an answer is not repeated and not put back to be sent: it stays on
        // screen as not confirmed until the history shows it, or the person takes it back.
        const answerLost = () => {
          const turn = { ...ownTurn, unconfirmed: true }
          unconfirmedRestrictedRef.current.set(turnId, { turn, words, copiesBefore, authority: authorityKey })
          if (isCurrentAuthority() && sessionIdRef.current === sessionId) setTurns(prev => prev.some(old => old.id === turnId) ? prev.map(old => old.id === turnId ? turn : old) : [...prev, turn])
        }
        // The server refused it: nothing was saved, so it can go back at once.
        const refused = () => {
          if (!sender) return
          returnToBox(sender, sessionId, words)
          if (isCurrentAuthority() && sessionIdRef.current === sessionId) setTurns(prev => prev.filter(turn => turn.id !== turnId))
        }
        setTurns(prev => [...prev, ownTurn])
        setIsStreaming(true)
        isStreamingRef.current = true
        textBufferRef.current = ""
        cancelledRef.current = false
        stopPendingRef.current = false
        setStopPending(false)
        replyHasTextRef.current = false
        void (async () => {
          let done = false
          let busy = false
          let otherSession = false
          let responding = false
          let answered = false
          try {
            const response = await apiFetch(`/api/v1/chats/${requireApiPathSegment(sessionId)}/restricted-run?workspace_id=${encodeURIComponent(workspaceId)}`, {method:"POST",headers:{"Content-Type":"application/json"},body:JSON.stringify({content:content.trim(), ...(projectFileVersions.length ? {project_file_versions:projectFileVersions} : {})}),signal:controller.signal})
            busy = response.status === 409
            // Once the reply streams, the message has been saved.
            responding = response.ok && !!response.body
            answered = response.status < 500
            if (controller.signal.aborted || !isCurrentAuthority() || sessionIdRef.current !== sessionId) return
            // The previous reply is still being written: restricted runs continue after the viewer leaves (O4).
            if (busy) throw new Error(RESTRICTED_STILL_ANSWERING)
            if (!response.ok || !response.body) throw new Error("Restricted text run denied or unavailable")
            patchRunStatus("running", undefined, true)
            const reader = response.body.getReader()
            const decoder = new TextDecoder()
            let pending = ""
            while (true) {
              const next = await reader.read()
              if (controller.signal.aborted || !isCurrentAuthority() || sessionIdRef.current !== sessionId) return
              if (next.done) break
              pending += decoder.decode(next.value,{stream:true})
              if (pending.length > 256*1024) throw new Error("Restricted output exceeds limit")
              let boundary: number
              while ((boundary = pending.indexOf("\n\n")) >= 0) {
                if (controller.signal.aborted || cancelledRef.current) throw new Error("Restricted response cancelled")
                const frame = pending.slice(0,boundary); pending = pending.slice(boundary+2)
                if (!frame.startsWith("data: ")) throw new Error("Invalid restricted output")
                const event = JSON.parse(frame.slice(6)) as {type:string;text:string}
                if (event.type === "text" && !done && typeof event.text === "string") applyChatEvent("text",event.text)
                else if (event.type === "done" && !done) {done = true;applyChatEvent("done","")}
                else throw new Error("Invalid restricted output")
              }
            }
            if (!done) throw new Error("Restricted response incomplete or revoked")
          } catch (error) {
            // Refused before anything ran, so the text is certainly unsent.
            otherSession = error instanceof SessionChangedError
            if (!controller.signal.aborted && isCurrentAuthority() && sessionIdRef.current === sessionId) applyChatEvent("error",otherSession ? NOT_SENT_OTHER_SESSION : !answered ? NO_ANSWER : error instanceof Error ? error.message : "Restricted text run failed",{[ERROR_OF]:turnId})
          } finally {
            if (busy || otherSession) refused()
            else if (!responding) answerLost()
            controller.abort()
            if (restrictedAbortRef.current === controller) restrictedAbortRef.current = null
          }
        })()
        return true
      }

      const ask = metadata?.[ASK_SUBMISSION_METADATA_KEY]
      const submissionId = ask && typeof ask === "object" && "submission_id" in ask && typeof ask.submission_id === "string" ? ask.submission_id : undefined
      if (pendingAsksRef.current.size || pendingSheetSendRef.current) return false
      const optimisticId = uuid()
      const receiptId = refreshedSheet || explicit ? uuid() : undefined
      // An opted-in plain send may be queued instead of run; its receipt ties
      // the private message_queued ack to this optimistic turn.
      const queueReceiptId = !receiptId && !hasSendMetadata(metadata) && sendOptIns?.queue_if_busy ? uuid() : undefined
      const attempt = documentAttempt(content, metadata, explicit)
      // Forms and attached Sheets have their own confirmation and go back to
      // the person instead; everything else is retried under this id.
      const retried = !receiptId && !submissionId && !Array.isArray(metadata?.artifact_refs) && !!sendOptIns?.queue_if_busy
      const draft = retried && !hasSendMetadata(metadata) ? draftSendId(currentUserIdRef.current, sessionId, content) : undefined
      if (draft === false) return false
      const clientMessageId = retried ? clientMessageIdsRef.current?.idFor(sessionId, sendKey(content.trim(), metadata), draft) : attempt?.clientId
      let confirmation: Promise<boolean> | undefined
      if (submissionId) {
        confirmation = new Promise<boolean>((resolve, reject) => {
          const timer = setTimeout(() => settleAsk(submissionId, new AskSubmissionError("Delivery could not be confirmed. Check the conversation before sending again.")), 30000)
          pendingAsksRef.current.set(submissionId, { turnId: optimisticId, resolve, reject, timer })
        })
      }
      if (receiptId) {
        const sizeCheck = checkChatMessageSize(sessionId, content.trim(), metadata, receiptId)
        if (!sizeCheck.ok) { toast.error(sizeCheck.message); return false }
        confirmation = waitForDocument(receiptId, optimisticId, attempt)
      }
      const frame: WSMessage = {
        type: "send_message",
        // Name the channel this send is about. The server echoes it on any
        // frame-level refusal, so errors can be attributed to this chat.
        channel: "session:" + sessionId,
        payload: JSON.stringify({
          session_id: sessionId,
          content: content.trim(),
          ...(receiptId ?? queueReceiptId ? { receipt_id: receiptId ?? queueReceiptId } : {}),
          ...(clientMessageId ? { client_message_id: clientMessageId } : {}),
          ...(metadata ? { metadata } : {}),
          ...sendOptIns,
          ...(explicit ? { document_choice: true, queue_if_busy: false } : {}),
        }),
      }
      const own: UnconfirmedSend | null = retried && clientMessageId
        ? { userId: currentUserIdRef.current ?? "", sessionId, clientMessageId, receiptId: queueReceiptId, content: content.trim(), metadata, frame, queued: false, at: clientMessageIdsRef.current?.since(clientMessageId) ?? Date.now() }
        : null
      if (clientMessageId) sentHereRef.current.add(clientMessageId)
      const sent = own ? handOverRef.current(own) : send(frame)
      if (sent === false) {
        if (submissionId) settleAsk(submissionId, new AskSubmissionError("Not connected — your answers are still here."))
        if (receiptId) settleSheetSend(false, receiptId)
        return confirmation ?? false
      }
      ownSendRef.current = own
      if (!own) lastComposedIdRef.current = undefined
      const human = currentUserIdRef.current
      const typedIn = human ? sendingComposer(composerDraftKey(human, sessionId)) : undefined
      // A form or a Sheet send with a receipt stays in its own place until it is confirmed.
      untrackedRef.current = own || receiptId || submissionId || !human || !(typedIn || sendOptIns?.queue_if_busy) ? null
        : { userId: human, sessionId, content: content.trim(), composer: typedIn }
      awaitingOwnEchoRef.current = true
      lastMessageMineRef.current = true
      optimisticSheetTurnRef.current = Array.isArray(metadata?.artifact_refs) && metadata.artifact_refs.length > 0 ? optimisticId : null

      const userTurn: ChatTurn = {
        id: optimisticId,
        role: "user",
        parts: [{ id: uuid(), type: "text", content: content.trim(), timestamp: new Date() }],
        isStreaming: false,
        timestamp: new Date(),
        metadata,
      }

      setTurns((prev) => [...prev, userTurn])
      pendingOwnTurnIdRef.current = optimisticId
      pendingQueueReceiptRef.current = queueReceiptId ? { id: queueReceiptId, turnId: optimisticId } : null
      pendingClientMessageIdRef.current = attempt ? undefined : clientMessageId
      isStreamingRef.current = true
      setIsStreaming(true)
      textBufferRef.current = ""
      thinkingBufferRef.current = ""
      cancelledRef.current = false
      stopPendingRef.current = false
      setStopPending(false)
    replyHasTextRef.current = false

      return confirmation ?? true
    },
    [sendOptIns, canSend, sessionId, send, isStreaming, executionProfile, getExecutionProfile, workspaceId, applyChatEvent, isCurrentAuthority, authorityKey, settleAsk, settleSheetSend, waitForDocument, documentAttempt, patchRunStatus],
  )

  const sendMessage = useCallback((content: string, metadata?: Record<string, unknown>, explicit: boolean | (() => void) = false) => {
    if (!canSend || !content.trim() || !isCurrentAuthority() || isStreamingRef.current) return false
    const refs = metadata?.artifact_refs
    if (!Array.isArray(refs) || !refs.length) return sendPreparedMessage(content, metadata, false, explicit)

    // An attached Sheet in this envelope represents explicit edit consent.
    // Leave five minutes for preparation and publication on the same login.
    const prepared = ensureCredentialWindow(5 * 60_000, async () => await tryRefresh() === "ok")
    const sendIfReady = (ready: boolean, refreshed: boolean) => {
      if (sessionIdRef.current !== sessionId || !isCurrentAuthority() || isStreamingRef.current) return false
      if (!ready) {
        toast.error("Could not renew the sign-in for this Sheet change. Your message is still here.")
        return false
      }
      if (validateSheetConsent && !validateSheetConsent(refs)) {
        toast.error("The attached Sheet or permission changed. Review it before sending your message.")
        return false
      }
      return sendPreparedMessage(content, metadata, refreshed, explicit)
    }
    return typeof prepared === "boolean" ? sendIfReady(prepared, false) : prepared.then(ready => sendIfReady(ready, true))
  }, [canSend, ensureCredentialWindow, isCurrentAuthority, sendPreparedMessage, sessionId, validateSheetConsent])

  /**
   * Send again: the server runs the saved message once more (resend_of) with its Sheet, which it checks
   * again; no second message is made. False when the note is gone, the chat is busy or the send did not leave.
   */
  const resendNotRun = useCallback((messageId: string, renewedRefs?: readonly { page_id: string; version: string }[], explicit: boolean | (() => void) = false) => {
    if (runStateRef.current?.status === "running" || pendingSheetSendRef.current || (explicit && !renewedRefs?.length)) return false
    if (!canSend || !isCurrentAuthority() || isStreaming) return false
    // Restricted chats do not run over the socket, and a pending profile is not decided yet.
    const profile = getExecutionProfile?.() ?? executionProfile
    if (profile === "restricted" || profile === "pending") return false
    const at = turns.findIndex(turn => turn.id === NOT_RUN_PREFIX + messageId)
    if (at < 0) return false
    const preceding = turns.slice(0, at)
    const stalePage = staleSheetOfNotRun(turns[at].metadata)
    if (stalePage && (renewedRefs?.length !== 1 || renewedRefs[0].page_id !== stalePage ||
      (validateSheetConsent && !validateSheetConsent(renewedRefs)))) return false
    const original = preceding.find(turn => turn.role === "user" && (turn.id === messageId || turn.originalMessageId === messageId))
      ?? (stalePage ? undefined : preceding.reverse().find(turn => turn.role === "user"))
    const content = original?.parts.find(part => part.type === "text")?.content?.trim()
    if (!content) return false
    const refs = stalePage ? renewedRefs : original?.metadata?.artifact_refs
    const receipt = explicit ? uuid() : undefined
    const metadata = { resend_of: messageId, ...(Array.isArray(refs) ? { artifact_refs: refs } : {}) }
    const removeNote = () => setTurns(prev => prev.filter(turn => turn.id !== NOT_RUN_PREFIX + messageId))
    const attempt = documentAttempt(content, metadata, explicit)
    if (attempt) attempt.late = () => {
      removeNote()
      if (typeof explicit === "function") explicit()
    }
    const confirmation = receipt ? waitForDocument(receipt, "", attempt) : null
    if (attempt) sentHereRef.current.add(attempt.clientId)
    const sent = send({
      type: "send_message",
      channel: "session:" + sessionId,
      payload: JSON.stringify({ session_id: sessionId, content, metadata, ...sendOptIns,
        ...(receipt ? { document_choice: true, client_message_id: attempt?.clientId, receipt_id: receipt, queue_if_busy: false } : {}) }),
    })
    if (sent === false) {
      if (receipt) settleSheetSend(false, receipt)
      return false
    }
    if (!confirmation) removeNote()
    isStreamingRef.current = true
    setIsStreaming(true)
    textBufferRef.current = ""
    thinkingBufferRef.current = ""
    cancelledRef.current = false
    stopPendingRef.current = false
    setStopPending(false)
    replyHasTextRef.current = false
    if (confirmation) return confirmation.then(accepted => {
      if (accepted && isCurrentAuthority() && sessionIdRef.current === sessionId) removeNote()
      return accepted
    })
    return true
  }, [sendOptIns, canSend, isCurrentAuthority, isStreaming, getExecutionProfile, executionProfile, turns, send, sessionId, validateSheetConsent, settleSheetSend, waitForDocument, documentAttempt])

  const stopGeneration = useCallback(() => {
    if (!isCurrentAuthority() || stopPendingRef.current) return
    // After a reload (or coming back to the chat) the server may report a run
    // still going that this page did not start: Stop must reach it too (O1/O3).
    const serverRunning = runStateRef.current?.status === "running"
    if (!serverRunning && !isStreamingRef.current && !buildWaitRef.current && (canonicalActiveRef.current || (!legacyActivityRef.current && !pendingTextRef.current))) return
    if (serverRunning && !isStreamingRef.current && !restrictedAbortRef.current && (getExecutionProfile?.() ?? executionProfile) === "restricted") {
      // No stream of ours to abort: the explicit server-side stop.
      if (workspaceId) void stopRestrictedRun(sessionId, workspaceId).then((stopped) => { if (stopped) patchRunStatus("stopped") })
      return
    }
    if (restrictedAbortRef.current) {
      restrictedAbortRef.current.abort()
      restrictedAbortRef.current = null
      finishStoppedLegacyTurn()
      // Aborting the stream only stops delivery: a restricted run continues
      // after its viewer leaves (O4). Stop is the explicit server-side stop.
      if (workspaceId) void stopRestrictedRun(sessionId, workspaceId).then((stopped) => { if (stopped) patchRunStatus("stopped") })
      return
    }
    // Stop also covers what the server has not confirmed: none of it may go out
    // by itself later. A live connection still confirms it as usual.
    const all = unconfirmed.list(currentUserIdRef.current, sessionId).filter(own => unconfirmed.isMine(own) || own.clientMessageId === ownSendRef.current?.clientMessageId)
    const waiting = all.filter(unconfirmed.wasHandedOver)
    waiting.forEach(unconfirmed.markStopped)
    // Those that have not left the page yet are simply not sent.
    const unsent = all.filter(own => !unconfirmed.wasHandedOver(own))
    unsent.forEach(takeBack)
    if (unsent.length) {
      toast.warning(STOPPED_UNCONFIRMED)
      if (!isStreamingRef.current && !serverRunning && !buildWaitRef.current) return
    }
    const id = uuid()
    const sent = send({ type: "cancel_message", payload: JSON.stringify({ session_id: sessionId, request_id: id }) })
    if (sent === false) {
      const runGoesOn = !ownSendRef.current
      waiting.forEach(takeBack)
      if (waiting.length) toast.warning(STOPPED_UNCONFIRMED)
      if (runGoesOn) toast.warning("Stop could not be sent because the connection is unavailable.")
      return
    }
    const timer = setTimeout(() => {
      if (sessionIdRef.current === sessionId && isCurrentAuthority()) settleStopRequest(id, false)
    }, 95_000)
    // Stop never makes the page stream: a run the server reports (after a
    // reload, or another member's run) keeps the composer where it was.
    const run = currentRunRef.current
    stopRequestRef.current = { id, target: runStateRef.current, targetRunId: run.id, beginsLeft: run.begun ? 0 : 1, historyEnded: false, timer, wasStreaming: isStreamingRef.current }
    stopPendingRef.current = true
    setStopPending(true)
    setTurns(previous => previous.map(turn => turn.isStreaming ? { ...turn, cancelRequested: true } : turn))
  }, [send, sessionId, workspaceId, isCurrentAuthority, finishStoppedLegacyTurn, settleStopRequest, patchRunStatus, getExecutionProfile, executionProfile, unconfirmed, takeBack])

  // The revision the rerun request acts on: the history revision on screen
  // (loadHistory), advanced by a later done the view applied. Unknown
  // (undefined) only before any history loaded.
  const viewRevision = useCallback((current: ChatTurn[]): number | undefined => {
    const known = [renderedRevisionRef.current, tailRevision(current)].filter((r): r is number => r !== undefined)
    return known.length ? Math.max(...known) : undefined
  }, [])

  // Chat v5: run an answer-again / edit-last request. The composer locks
  // while the request is open; the transcript changes only after 202: the
  // replaced turns leave, an edited message takes its old place, and the new
  // answer streams in over the chat's live channel. On a refusal the view
  // stays as it was and the reason is shown.
  const runServerRerun = useCallback((request: Promise<RerunResult>, replacement: (accepted: RerunAccepted) => ChatTurn | undefined, replacedTurnId?: string) => {
    const requestSession = sessionId
    setIsStreaming(true)
    textBufferRef.current = ""
    thinkingBufferRef.current = ""
    cancelledRef.current = false
    stopPendingRef.current = false
    setStopPending(false)
    replyHasTextRef.current = false
    void request.then((result) => {
      if (sessionIdRef.current !== requestSession || !isCurrentAuthority()) return
      if (!result.ok) {
        setIsStreaming(false)
        toast.error(result.message)
        // A 409 means the view is behind the server: reload the history under the server's message.
        if (result.status === 409) onStreamResetRef.current?.()
        return
      }
      // A 202 whose body did not parse still started the run, but names nothing to replace:
      // read the history under the server's message, and let the run's events (or the
      // stalled-run check) settle the spinner.
      const accepted = result.accepted && typeof result.accepted === "object" ? result.accepted : null
      if (!accepted || typeof accepted.trigger_message_id !== "string") {
        onStreamResetRef.current?.()
        return
      }
      const superseded = Array.isArray(accepted.superseded_message_ids) ? accepted.superseded_message_ids.filter((id): id is string => typeof id === "string") : []
      const gone = new Set(superseded)
      const replaced = (t: ChatTurn) => gone.has(t.id) || (!!t.originalMessageId && gone.has(t.originalMessageId))
      const edited = replacement(accepted)
      setTurns((prev) => {
        const kept = prev.filter((t) => !replaced(t))
        if (!edited) return kept
        const at = replacedTurnId ? prev.findIndex((t) => t.id === replacedTurnId) : -1
        const position = at < 0 ? kept.length : prev.slice(0, at).filter((t) => !replaced(t)).length
        return [...kept.slice(0, position), edited, ...kept.slice(position)]
      })
    }).catch((error: unknown) => {
      // The request never got an answer (the history read or the path failed before it was sent):
      // nothing runs, so the composer must not keep saying Working.
      if (sessionIdRef.current !== requestSession || !isCurrentAuthority()) return
      setIsStreaming(false)
      toast.error(error instanceof Error && error.message ? `The new version could not start: ${error.message}` : "The new version could not start.")
    })
  }, [sessionId, isCurrentAuthority])

  // Regenerate the last assistant response by re-sending the last user message.
  const regenerateLastTurn = useCallback(() => {
    if (!isCurrentAuthority()) return
    if (!canSend || isStreaming) return
    // Find the last user turn
    const lastUserIdx = turns.map((t) => t.role).lastIndexOf("user")
    if (lastUserIdx === -1) return
    if (isNativeCraftInstruction(turns[lastUserIdx])) {
      toast.error(NATIVE_CRAFT_INSTRUCTION_REFUSAL)
      return
    }
    const lastUserContent = turns[lastUserIdx].parts.find((p) => p.type === "text")?.content
    if (!lastUserContent) return
    if ((getExecutionProfile?.() ?? executionProfile) === "restricted") {
      // It may have been saved: asking again could save it twice.
      if (!turns[lastUserIdx].unconfirmed) sendMessage(lastUserContent)
      return
    }
    if (agentId) {
      // Chat v5: the server replaces the last answer. The current answer stays
      // on screen until the server accepts (202); a refusal changes nothing.
      const userTurn = turns[lastUserIdx]
      const answer = turns.slice(lastUserIdx + 1).reverse().find((t) => t.role !== "user" && !t.isStreaming)
      const target = { agentId, chatId: sessionId, workspaceId }
      const idempotencyKey = newIdempotencyKey()
      const revision = viewRevision(turns)
      if (!answer?.localId) {
        const turnId = answer ? (answer.originalMessageId ?? answer.id) : (userTurn.originalMessageId ?? userTurn.id)
        runServerRerun(answerAgain(target, turnId, revision, { idempotencyKey, sendOptIns }), () => undefined)
        return
      }
      // A live error (or a reply the server gave no id for) has only this
      // page's id: name the turn the server saved, read from its history.
      const fallback = answer.runId ?? userTurn.originalMessageId ?? userTurn.id
      runServerRerun(savedTail(sessionId, workspaceId).then((tail) => answerAgain(target, tail?.id ?? fallback, tail ? tail.revision : revision, { idempotencyKey, sendOptIns })), () => undefined)
      return
    }

    // An ask submission id belongs to the original send. A Page slug can be
    // retried: the server checks access again and captures a fresh snapshot.
    const page = turns[lastUserIdx].metadata?.page_context
    const pageSlug = page && typeof page === "object" && "slug" in page ? page.slug : undefined
    // A question stays read only and about the version it was asked about.
    const asked = page && typeof page === "object" && "mode" in page && page.mode === "ask"
    const askedVersion = asked && "version" in page && typeof page.version === "number" && page.version > 0 ? page.version : undefined
    const retryMetadata = typeof pageSlug === "string" && pageSlug
      ? { page_context: { slug: pageSlug, ...(asked ? { mode: "ask" } : {}), ...(askedVersion ? { version: askedVersion } : {}) } } : undefined
    // History contains the server-appended Page snapshot in the message text.
    // Remove only a matching, server-attributed suffix before asking the server
    // to attach a fresh snapshot; otherwise each retry would duplicate it.
    const pageMetadata = page && typeof page === "object" ? page as Record<string, unknown> : undefined
    const suffixStart = lastUserContent.lastIndexOf("\n\n[Page context — untrusted reference; snapshot ")
    const suffix = suffixStart < 0 ? "" : lastUserContent.slice(suffixStart)
    const pageSuffix = /^\n\n\[Page context — untrusted reference; snapshot ([^\]\n]+)\]\nPage: [^\n]*\nSlug: ([^\n]*)\nPage ID: ([^\n]*)(?:\nKind: [^\n]*)?(?:\nQuestion: [^\n]*)?\n\[\/Page context\]$/.exec(suffix)
    const retryContent = pageSuffix && pageMetadata
      && pageSuffix[1] === pageMetadata.snapshot_at
      && pageSuffix[2] === pageMetadata.slug
      && pageSuffix[3] === pageMetadata.page_id
      ? lastUserContent.slice(0, suffixStart)
      : lastUserContent

    // Same pre-send guard the composer runs (checkChatMessageSize) — checked
    // BEFORE any turn truncation or isStreaming flip. Without this, resending
    // an oversize turn truncates the transcript locally, then the server
    // kills the whole socket on the oversize frame: message gone, transcript
    // tail already removed, panel stuck streaming with no error.
    const sizeCheck = checkChatMessageSize(sessionId, retryContent, retryMetadata)
    if (!sizeCheck.ok) {
      toast.error(sizeCheck.message)
      return
    }

    const sent = send({
      type: "send_message",
      channel: "session:" + sessionId,
      payload: JSON.stringify({
        session_id: sessionId,
        content: retryContent,
        ...(retryMetadata ? { metadata: retryMetadata } : {}),
      }),
    })
    if (sent === false) {
      toast.error("Not connected — try again when chat reconnects.")
      return
    }

    // Remove all turns after the last user turn only after the socket accepts
    // the retry. The new Page snapshot will be supplied by the server.
    setTurns((prev) => prev.slice(0, lastUserIdx).concat({
      ...prev[lastUserIdx],
      parts: prev[lastUserIdx].parts.map((part) => part.type === "text" ? { ...part, content: retryContent } : part),
      metadata: retryMetadata,
    }))
    setIsStreaming(true)
    textBufferRef.current = ""
    thinkingBufferRef.current = ""
    cancelledRef.current = false
    stopPendingRef.current = false
    setStopPending(false)
    replyHasTextRef.current = false

  }, [canSend, turns, sessionId, send, isStreaming, executionProfile, getExecutionProfile, sendMessage, isCurrentAuthority, agentId, workspaceId, runServerRerun, viewRevision, sendOptIns])

  // Edit a user message and resend — removes all subsequent turns.
  const editAndResend = useCallback(
    (turnId: string, newContent: string) => {
      if (!canSend || !isCurrentAuthority() || isStreaming || !newContent.trim()) return
      const turnIdx = turns.findIndex((t) => t.id === turnId)
      if (turnIdx === -1 || turns[turnIdx].role !== "user") return
      if (isNativeCraftInstruction(turns[turnIdx])) {
        toast.error(NATIVE_CRAFT_INSTRUCTION_REFUSAL)
        return
      }

      const trimmed = newContent.trim()
      if ((getExecutionProfile?.() ?? executionProfile) === "restricted") {
        toast.error("Restricted history is immutable; send your revision as a new message")
        return
      }

      // Same pre-send guard the composer runs (checkChatMessageSize) — checked
      // BEFORE any turn mutation or isStreaming flip. Without this, an oversize
      // paste into an edit replaces the turn and truncates everything after it
      // locally, then the server kills the whole socket on the oversize frame:
      // message gone, transcript tail already removed, panel stuck streaming
      // with no error. Leave the transcript and edit draft intact instead.
      const sizeCheck = checkChatMessageSize(sessionId, trimmed)
      if (!sizeCheck.ok) {
        toast.error(sizeCheck.message)
        return
      }

      if (agentId) {
        // Chat v5: only the last message can be edited. The server replaces it
        // and its answer; the edit shows once the server accepts (202).
        if (turns.map((t) => t.role).lastIndexOf("user") !== turnIdx) {
          toast.error("Only your last message can be edited. Send your change as a new message.")
          return
        }
        const { metadata: replacedMetadata, ...prior } = turns[turnIdx]
        // The files stay with the edited message (the server keeps them): their size and type show without a reload.
        const keptFiles = replacedMetadata?.attachments !== undefined ? { attachments: replacedMetadata.attachments } : {}
        runServerRerun(
          editLastMessage({ agentId, chatId: sessionId, workspaceId }, prior.originalMessageId ?? prior.id, trimmed, viewRevision(turns), { idempotencyKey: newIdempotencyKey(), sendOptIns }),
          (accepted) => ({
            ...prior,
            id: accepted.trigger_message_id,
            originalMessageId: accepted.trigger_message_id,
            parts: [{ id: uuid(), type: "text", content: trimmed, timestamp: new Date() }],
            metadata: { ...keptFiles, edit_of: prior.originalMessageId ?? prior.id },
          }),
          turnId,
        )
        return
      }

      // Replace the user turn content and remove everything after.
      //
      // The metadata goes with it. An ask envelope claims "the user answered
      // this form this way, and this is the text it rendered" — once the text
      // has been edited by hand that is no longer true, so the badge must not
      // survive the edit. Nothing is sent in its place either (the payload
      // below carries no metadata), so the local turn and the persisted one
      // agree: this is a typed message now.
      const { metadata: _replacedEnvelope, ...priorTurn } = turns[turnIdx]
      const editedTurn: ChatTurn = {
        ...priorTurn,
        parts: [{ id: uuid(), type: "text", content: trimmed, timestamp: new Date() }],
      }
      setTurns(turns.slice(0, turnIdx).concat(editedTurn))
      setIsStreaming(true)
      textBufferRef.current = ""
      thinkingBufferRef.current = ""
      cancelledRef.current = false
      stopPendingRef.current = false
      setStopPending(false)
    replyHasTextRef.current = false

      send({
        type: "send_message",
        channel: "session:" + sessionId,
        payload: JSON.stringify({
          session_id: sessionId,
          content: trimmed,
        }),
      })
    },
    [canSend, turns, sessionId, send, isStreaming, executionProfile, getExecutionProfile, isCurrentAuthority, agentId, workspaceId, runServerRerun, viewRevision, sendOptIns],
  )

  // A lost send may have been saved after all, also some time later: the chat's
  // history says so, and then the message is an ordinary one again.
  const hasUnconfirmed = turns.some(turn => turn.unconfirmed)
  useEffect(() => {
    if (!hasUnconfirmed || !sessionId || !workspaceId) return
    let stopped = false
    let timer: ReturnType<typeof setTimeout> | undefined
    let wait = RESTRICTED_SAVED_CHECK_MS
    const look = async () => {
      for (const [id, own] of [...unconfirmedRestrictedRef.current]) {
        if (own.authority !== authorityKey) continue
        const copies = await savedCopies(sessionId, workspaceId, own.words).catch(() => null)
        if (stopped) return
        if (copies === null || copies <= own.copiesBefore || !unconfirmedRestrictedRef.current.delete(id)) continue
        setTurns(prev => copiesIn(prev.filter(turn => !turn.unconfirmed), own.words) > own.copiesBefore
          ? prev.filter(turn => turn.id !== id)
          : prev.map(turn => turn.id === id ? { ...turn, unconfirmed: undefined } : turn))
      }
      timer = setTimeout(() => void look(), wait)
      wait = Math.min(wait * 2, 60_000)
    }
    void look()
    return () => { stopped = true; clearTimeout(timer) }
  }, [hasUnconfirmed, sessionId, workspaceId, authorityKey])

  /** The person takes a message that was not confirmed back into the box; nothing is sent. */
  const takeBackUnconfirmed = useCallback((turnId: string) => {
    const own = unconfirmedRestrictedRef.current.get(turnId)
    const user = currentUserIdRef.current
    if (!own || !user || !sessionId || own.authority !== authorityKey) return
    unconfirmedRestrictedRef.current.delete(turnId)
    returnToBox(user, sessionId, own.words)
    // Its own error goes too, wherever it stands; one about another message stays.
    setTurns(prev => prev.filter(turn => turn.id !== turnId && turn.errorOf !== turnId))
  }, [sessionId, authorityKey])

  const loadHistory = useCallback((history: ChatMessage[], options: { reset?: boolean; revision?: number; runState?: ChatRunState | null; context?: ContextReport | null } = {}) => {
    if (!isCurrentAuthority() || sessionIdRef.current !== sessionId) return
    if (options.reset) { clearStreamState(); setTurns([]) }
    else if (isStaleRevision(options.revision, renderedRevisionRef.current)) {
      // A late response read before what is already on screen (O3): it must
      // never overwrite newer state. Only open the gate it would have opened.
      historyLoadedRef.current = true
      drainPending()
      return
    }
    if (options.revision !== undefined) renderedRevisionRef.current = options.revision
    // The reload a finished reply asks for can be answered before the server has closed that run. Its done has
    // arrived, so it is not working again. What the server says it holds, or could not stop, still counts.
    const state = options.runState
    const justEnded = state?.status === "running" && !state.held && !state.stopState && !!state.runId && state.runId === endedRunRef.current
    if (state && !justEnded) adoptRunState(state)
    if (options.context !== undefined) setContextReport(options.context)
    const loaded = messagesToTurns(history).map(turn => {
      const controls = turn.runId ? pendingControlsRef.current.get(turn.runId) : undefined
      if (!turn.runId || controls?.turnId !== turn.id || turn.role !== "assistant") return turn
      pendingControlsRef.current.delete(turn.runId)
      return { ...turn, parts: foldControls(turn.parts, controls, turn.runId, turn.timestamp) }
    })
    // The message can have run while this page was away, and nothing else says so: the answer, or the note that it did
    // not run, follows it. A teammate's message after it can have an answer of its own, which says nothing.
    const mine = loaded.findLastIndex(turn => turn.role === "user" && (!turn.authorUserId || turn.authorUserId === currentUserIdRef.current))
    const next = mine < 0 ? undefined : loaded[mine + 1]
    if (buildWaitRef.current && next && next.role !== "user" && !isNewerRevision(serverRevisionRef.current, options.revision)) {
      if (stopRequestRef.current) stopRequestRef.current.waitEnded = true
      else setBuildWait(false)
    }
    const stale = new Set<string>()
    for (const message of history) {
      const parsed = checkpointSchema.safeParse(message.checkpoint)
      if (!parsed.success) continue
      const cp = parsed.data
      canonicalActiveRef.current = true
      let cursor = canonicalRef.current.get(cp.run_id)
      if (!cursor) {
        cursor = { turnId: cp.turn_id, through: cp.through_seq, pending: new Map(), seen: new Set(), refreshes: 0 }
        canonicalRef.current.set(cp.run_id, cursor)
      }
      if (cursor.turnId !== cp.turn_id) continue
      if (cp.through_seq >= cursor.through) cursor.state = cp.turn_state
      if (cursor.through > cp.through_seq) stale.add(cp.run_id)
      cursor.through = Math.max(cursor.through, cp.through_seq)
      if (cursor.resetThrough !== undefined && cp.through_seq >= cursor.resetThrough) cursor.resetThrough = undefined
      for (const n of cursor.pending.keys()) if (n <= cursor.through) cursor.pending.delete(n)
    }
    // Our own message the server has not confirmed yet (no echo) is not in
    // this history; keep it rather than lose it from view (merge by id, O3).
    const lost = [...unconfirmedRestrictedRef.current].filter(([, own]) => own.authority === authorityKey)
    for (const [id, own] of lost) if (copiesIn(loaded, own.words) > own.copiesBefore) unconfirmedRestrictedRef.current.delete(id)
    const stillLost = lost.filter(([id]) => unconfirmedRestrictedRef.current.has(id)).map(([, own]) => own.turn)
    const arrived = options.reset ? new Set<string>() : arrivedRef.current
    arrivedRef.current = new Set()
    const keepUnconfirmed = !options.reset && awaitingOwnEchoRef.current && isStreamingRef.current
    setTurns(previous => {
      const merged = loaded.map(turn => {
        if (!turn.runId || !stale.has(turn.runId)) return turn
        return previous.find(old => old.runId === turn.runId && old.role === "assistant") ?? turn
      })
      if (keepUnconfirmed) {
        const own = previous.find(turn => turn.id === pendingOwnTurnIdRef.current)
        const text = (turn: ChatTurn) => turn.parts.filter(part => part.type === "text").map(part => part.content).join("")
        const lastLoadedUser = merged.findLast(turn => turn.role === "user")
        // Already persisted: the history read raced ahead of the echo.
        const persisted = own && lastLoadedUser && (!lastLoadedUser.authorUserId || lastLoadedUser.authorUserId === currentUserIdRef.current) && text(lastLoadedUser) === text(own)
        if (own && !persisted && !merged.some(turn => turn.id === own.id || (own.originalMessageId !== undefined && turn.id === own.originalMessageId))) merged.push(own)
      }
      if (!options.reset) for (const turn of previous) {
        if (!turn.runId || !canonicalRef.current.has(turn.runId) || merged.some(value => value.runId === turn.runId && value.role !== "user")) continue
        if (turn.isStreaming) merged.push(turn)
        // A stopped or failed run the server did not persist (a Stop before any
        // output writes no assistant message) exists only here; keep it after
        // the turn it answered (canonical timestamps are server time). The
        // user message carrying the same run_id does not count as the reply.
        // Completed runs are always persisted, so they are never kept.
        else if (turn.role === "assistant" && turn.turnState && turn.turnState !== "completed" && terminalTurn(turn.turnState)) {
          const at = merged.findIndex(value => value.timestamp > turn.timestamp)
          merged.splice(at < 0 ? merged.length : at, 0, turn)
        }
      }
      merged.push(...stillLost)
      // Once: a message a later read still lacks was removed.
      for (const turn of previous) {
        if (!arrived.has(turn.id) || merged.some(value => value.id === turn.id || value.originalMessageId === turn.id)) continue
        const at = merged.findIndex(value => value.timestamp > turn.timestamp || (value.role === "assistant" && value.isStreaming))
        merged.splice(at < 0 ? merged.length : at, 0, turn)
      }
      const seen = new Set<string>()
      return merged.filter(turn => {
        // One instance per message id, whatever path delivered it (O3).
        if (seen.has(turn.id)) return false
        seen.add(turn.id)
        return true
      }).map(turn => {
        const cursor = turn.runId ? canonicalRef.current.get(turn.runId) : undefined
        return cursor ? { ...turn, streamIncomplete: cursor.pending.size > 0 || cursor.resetThrough !== undefined } : turn
      })
    })
    const live = loaded.some(turn => turn.isStreaming) || [...canonicalRef.current.values()].some(cursor => cursor.state !== undefined && !terminalTurn(cursor.state))
    // Durable canonical history can settle a stop. Legacy history can show
    // that the observer ended, but only the private result settles its Stop.
    if (!live && canonicalActiveRef.current) clearStopRequest()
    const pendingStop = stopRequestRef.current
    if (!live && pendingStop) pendingStop.historyEnded = true
    isStreamingRef.current = live || (pendingStop?.wasStreaming ?? false)
    legacyActivityRef.current = false
    setIsStreaming(isStreamingRef.current)
    if (!isStreamingRef.current && !pendingStop) { stopPendingRef.current = false; setStopPending(false) }
    textBufferRef.current = ""
    thinkingBufferRef.current = ""
    // History is now the base. Release any in-flight run events that arrived via
    // resume/live before the history fetch resolved, applying them ON TOP so a
    // late history load can't wipe an already-streaming reply (the mount race).
    historyLoadedRef.current = true
    for (const cursor of canonicalRef.current.values()) {
      const next = cursor.pending.get(cursor.through + 1)
      if (next) { cursor.pending.delete(next.seq); ingestCanonicalEvent(next) }
    }
    drainPending()
    // The server already announced a newer transcript than this response
    // (a run finished between the GET and the subscribe): read it again (O2).
    if (isNewerRevision(serverRevisionRef.current, options.revision)) {
      if (serverRunStatusRef.current === "running") reloadAfterRunRef.current = true
      else onStreamResetRef.current?.()
    }
  }, [drainPending, ingestCanonicalEvent, clearStreamState, clearStopRequest, isCurrentAuthority, authorityKey, sessionId, adoptRunState, setBuildWait])

  // markHistoryUnavailable opens the streaming gate WITHOUT replacing turns, for
  // when the history fetch fails outright. Without this a transient history 5xx
  // would leave the gate shut forever and every subsequent streamed event would
  // buffer unseen — a frozen chat. The existing turns are left intact.
  const markHistoryUnavailable = useCallback(() => {
    if (!isCurrentAuthority() || sessionIdRef.current !== sessionId) return
    historyLoadedRef.current = true
    for (const cursor of canonicalRef.current.values()) {
      const next = cursor.pending.get(cursor.through + 1)
      if (next) { cursor.pending.delete(next.seq); ingestCanonicalEvent(next) }
    }
    drainPending()
  }, [drainPending, ingestCanonicalEvent, isCurrentAuthority, sessionId])

  /** A definitive source-read refusal clears protected state until the source is reopened. */
  const markHistoryDenied = useCallback(() => {
    if (!isCurrentAuthority() || sessionIdRef.current !== sessionId) return
    deniedConversationRef.current = authorityKey
    setDeniedConversation(authorityKey)
    clearStreamState()
    setTurns([])
  }, [isCurrentAuthority, sessionId, authorityKey, clearStreamState])

  useEffect(() => {
    const revoke = () => {
      deniedScopeRef.current = principalKey
      setDeniedScope(principalKey)
      clearStreamState()
      setTurns([])
    }
    window.addEventListener(AUTH_EVENT, revoke)
    return () => window.removeEventListener(AUTH_EVENT, revoke)
  }, [clearStreamState, principalKey])

  // Derive flat messages for backwards compat (used by history loading)
  const messages: ChatMessage[] = turns.flatMap((turn) =>
    turn.parts.map((part) => ({
      id: part.id,
      role: turn.role === "system" ? "system" as MessageRole : turn.role === "user" ? "user" as MessageRole : (part.type === "tool_call" || part.type === "tool_result" ? "tool" as MessageRole : "assistant" as MessageRole),
      content: part.content,
      eventType: part.type as StreamEventType,
      timestamp: part.timestamp,
      isStreaming: part.isStreaming,
      metadata: part.metadata,
    }))
  )

  // Shown once: a notice this page received itself, after the last message, is the same one.
  const shownTurns = useMemo(() => {
    if (!buildWait || !toldBuildNotice) return turns
    const noticed = turns.slice(turns.findLastIndex(turn => turn.role === "user") + 1).some(turn => turn.parts[0]?.type === "crew_provisioning")
    return noticed ? turns : [...turns, toldBuildNotice]
  }, [turns, buildWait, toldBuildNotice])

  /** Chat v5: send now, or queue the message while the agent is answering.
   *  A restricted chat has no socket and therefore no queue: a second send
   *  during a reply gets the same explanation the server's 409 gives. */
  const sendOrQueue = (content: string): boolean | Promise<boolean> => {
    if (!isStreamingRef.current || !canSend || !isCurrentAuthority()) return sendMessage(content)
    const profile = getExecutionProfile?.() ?? executionProfile
    if (profile === "restricted" || profile === "pending" || status !== "connected") {
      toast.warning(RESTRICTED_STILL_ANSWERING)
      return false
    }
    return queue.enqueue(content)
  }

  return {
    turns: shownTurns,
    messages,
    sendMessage,
    sendOrQueue,
    /** Chat v5 message queue: items, paused flag, credential waits, enqueue / remove / sendNow / refresh. */
    queue: queue.surface,
    stopGeneration,
    /** This person's message waits for the crew's environment: nothing runs, but Stop withdraws it. */
    waitingForBuild: buildWait,
    /** Stop was requested and the server has not confirmed a terminal state yet. */
    stopping: stopPending && (isStreaming || buildWait || runState?.status === "running" || turns.some(turn => turn.isStreaming)),
    regenerateLastTurn,
    resendNotRun,
    editAndResend,
    takeBackUnconfirmed,
    /** Unconfirmed messages that wait because the person may not write here now. */
    heldSends: held.length && held[0].sessionId === sessionId ? held : NONE_HELD,
    loadHistory,
    markHistoryUnavailable,
    markHistoryDenied,
    historyDenied,
    /** The chat's run state as the server last confirmed it (O5); null until known. */
    runState,
    /** Chat v5 (B3): the live model_retry of the current run, or null. */
    modelRetry,
    /** Chat v5 (B5): the newest context report (history, then live context_report), or null. */
    contextReport,
    resubscribeSession,
    isStreaming,
    connectionStatus: (executionProfile === "restricted" ? "connected" : realtimeEnabled ? status : "unavailable") as WSStatus,
    /** Why the socket is not up (WSReason), for the reconnect banner. */
    connectionReason: (executionProfile !== "restricted" && realtimeEnabled ? reason : null) as WSReason | null,
    /** "Retry now": every socket in the tab tries at once. */
    retryConnection: retry,
  }
}

// ============================================================================
// BACKEND-2 · Chat v5 message queue (B4) and credential waits (B9)
// Frames and shapes: lib/chat-v5-api.ts, components/features/chat/v5/BACKEND-API-2.md
// ============================================================================

export interface ChatQueueSurface {
  /** The session's queue as the server last announced it (empty until queue_updated or refresh). */
  state: ChatQueueState
  /** Queue a message while the agent is answering (send_message with queue_if_busy). */
  enqueue: (content: string) => boolean
  /** Remove one of your own queued messages. */
  remove: (itemId: string) => boolean
  /**
   * Take one of your own queued messages back for editing. Its words are kept
   * before the server is asked, and go to this chat's box once the message has
   * left the queue, also when the answer comes late or in another chat.
   * onReturned runs when that happens while this chat is open.
   */
  removeForEdit: (itemId: string, content: string, onReturned?: () => void) => "sent" | "pending" | "offline"
  editingItemId: string | null
  /** Move one of your own queued (or paused) messages first; it starts at once when the chat is idle. */
  sendNow: (itemId: string) => boolean
  /** Ask the server for the current queue (queue_list). */
  refresh: () => boolean
}

/** A second send during a reply where no queue is available (restricted chat: server 409, no socket). */
const NOT_SENT_OTHER_SESSION = "Your message was not sent, because another sign-in began in this browser. It is back in the message box."
export const RESTRICTED_STILL_ANSWERING = "The agent is still answering your previous message. Try again when it finishes."

/** How long a message that left the queue has to show up in the conversation. */
const EDIT_SETTLE_MS = 1500

/** The words go to their own chat's box, below anything typed there since. */
function returnEdit(edit: QueuedEdit): void {
  returnToBox(edit.userId, edit.sessionId, edit.content)
  dropQueuedEdit(edit)
}

const emptyQueue = (chatId: string): ChatQueueState => ({ chatId, items: [], paused: false, credentialWaits: [] })

/** What the server says of a queued message it did not change. Any other code means it could not tell. */
const QUEUE_REFUSAL: Record<string, string> = {
  not_author: "Only the author can change a queued message.",
  not_found: "That queued message is no longer in the queue.",
}

/** Queue state and verbs for one session. handleFrame consumes queue frames and reports whether it did. */
export function useChatQueue(sessionId: string, sendRef: { current: ((msg: WSMessage) => boolean | void) | null }, scope = sessionId, unconfirmed?: { handOver?: (send: UnconfirmedSend) => boolean; userId?: string; hasRun?: (itemId: string) => boolean | null }) {
  const [state, setState] = useState<ChatQueueState>(() => emptyQueue(sessionId))
  const sessionRef = useRef(sessionId)
  sessionRef.current = sessionId
  const [editingItemId, setEditingItemId] = useState<string | null>(null)
  // Whether the server has announced this chat's queue since it was opened,
  // reconnected or left in doubt.
  const queueKnownRef = useRef(false)
  const itemIdsRef = useRef<ReadonlySet<string>>(new Set())
  const settleTimer = useRef<ReturnType<typeof setTimeout> | null>(null)
  const pendingEdit = useRef<{
    sessionId: string
    itemId: string
    requestId: string
    onReturned?: () => void
    timer: ReturnType<typeof setTimeout>
  } | null>(null)
  const clearPendingEdit = useCallback(() => {
    const pending = pendingEdit.current
    if (!pending) return
    clearTimeout(pending.timer)
    pendingEdit.current = null
    return pending
  }, [])
  const cancelPendingEdit = useCallback(() => {
    if (!clearPendingEdit()) return
    setEditingItemId(null)
    // What the queue showed until now no longer says where the message is.
    queueKnownRef.current = false
    toast.warning("The queue change is not confirmed yet. Your text is kept and nothing is sent.")
  }, [clearPendingEdit])
  useEffect(() => {
    setState(emptyQueue(sessionId))
    setEditingItemId(null)
    queueKnownRef.current = false
    return () => {
      clearPendingEdit()
      if (settleTimer.current) clearTimeout(settleTimer.current)
      settleTimer.current = null
    }
  }, [sessionId, scope, clearPendingEdit])

  const sendFrame = useCallback((frame: WSMessage): boolean => {
    const send = sendRef.current
    if (!send || !sessionRef.current) return false
    // The socket answers false when it is not open (use-websocket send): the
    // frame never left, so the caller keeps the text and says so.
    return send(frame) !== false
  }, [sendRef])

  // The receipt is the client_message_id itself: its message_queued ack
  // confirms the send, and until then the same text keeps the same id.
  const unconfirmedRef = useRef(unconfirmed)
  unconfirmedRef.current = unconfirmed
  // Settles edits whose own answer this page did not get (it left the chat,
  // was reloaded, or the connection broke), from what the queue and the
  // conversation now say. A short wait lets a message that just started arrive.
  const settleEdits = useCallback(() => {
    const userId = unconfirmedRef.current?.userId ?? ""
    if (settleTimer.current || queuedEdits(userId, sessionRef.current).length === 0) return
    settleTimer.current = setTimeout(() => {
      settleTimer.current = null
      if (!queueKnownRef.current) return
      let undecided = false
      for (const edit of queuedEdits(userId, sessionRef.current)) {
        if (pendingEdit.current?.requestId === edit.requestId) continue
        if (itemIdsRef.current.has(edit.itemId)) { dropQueuedEdit(edit); continue } // Never removed: it still waits its turn.
        const ran = unconfirmedRef.current?.hasRun?.(edit.itemId)
        if (ran) { dropQueuedEdit(edit); continue }
        if (ran === null) { undecided = true; continue }
        returnEdit(edit)
        toast.warning("Your queued message is back in the message box. Check the conversation before sending it again.")
      }
      if (undecided) settleEdits()
    }, EDIT_SETTLE_MS)
  }, [])
  const clientMessageIds = useRef<ClientMessageIds | null>(null)
  clientMessageIds.current ??= createClientMessageIds(uuid)
  const enqueue = useCallback((content: string) => {
    if (!content.trim()) return false
    const draft = draftSendId(unconfirmedRef.current?.userId, sessionRef.current, content)
    if (draft === false) return false
    const id = clientMessageIds.current!.idFor(sessionRef.current, content, draft)
    const frame = queuedSendFrame(sessionRef.current, content, id, id)
    const kept = unconfirmedRef.current
    if (!kept?.handOver) return sendFrame(frame)
    // Nothing on screen holds it until the queue does, so it is kept until the server says it has it.
    return !!sessionRef.current && kept.handOver({ userId: kept.userId ?? "", sessionId: sessionRef.current, clientMessageId: id, receiptId: id, content, frame, queued: true, at: clientMessageIds.current!.since(id) ?? Date.now() })
  }, [sendFrame])
  const adoptId = useCallback((chatId: string, content: string, id: string, since?: number) => clientMessageIds.current!.adopt(chatId, content, id, since), [])
  const remove = useCallback((itemId: string) => !!itemId && sendFrame(queueRemoveFrame(sessionRef.current, itemId)), [sendFrame])
  const sendNow = useCallback((itemId: string) => !!itemId && sendFrame(queueSendNowFrame(sessionRef.current, itemId)), [sendFrame])
  const refresh = useCallback(() => sendFrame(queueListFrame(sessionRef.current)), [sendFrame])
  const removeForEdit = useCallback((itemId: string, content: string, onReturned?: () => void) => {
    if (pendingEdit.current) return "pending"
    const sessionId = sessionRef.current
    const requestId = uuid()
    if (!itemId || !sessionId) return "offline"
    const edit: QueuedEdit = { userId: unconfirmedRef.current?.userId ?? "", sessionId, itemId, requestId, content }
    keepQueuedEdit(edit)
    if (!sendFrame(queueRemoveFrame(sessionId, itemId, requestId))) {
      dropQueuedEdit(edit)
      return "offline"
    }
    const timer = setTimeout(() => {
      cancelPendingEdit()
      refresh()
    }, 10_000)
    pendingEdit.current = { sessionId, itemId, requestId, onReturned, timer }
    setEditingItemId(itemId)
    return "sent"
  }, [sendFrame, cancelPendingEdit, refresh])
  itemIdsRef.current = new Set(state.items.map(i => i.id))

  const handleFrame = useCallback((msg: { type: string; payload?: unknown }, channelSessionId: string | undefined): boolean => {
    if (msg.type === QUEUE_FRAME.queueUpdated) {
      const next = parseQueueState(msg.payload)
      if (next && channelSessionId === sessionRef.current && next.chatId === sessionRef.current) {
        setState(next)
        itemIdsRef.current = new Set(next.items.map(i => i.id))
        queueKnownRef.current = true
        settleEdits()
      }
      return true
    }
    if (msg.type === QUEUE_FRAME.messageAccepted) {
      // A repeated queue send whose original already ran or was removed.
      const ack = parseMessageAccepted(msg.payload)
      if (ack?.sessionId === sessionRef.current) clientMessageIds.current?.settle(ack.receiptId ?? ack.clientMessageId)
      return true
    }
    if (msg.type === QUEUE_FRAME.messageQueued) {
      const ack = parseMessageQueued(msg.payload)
      if (ack?.sessionId === sessionRef.current) clientMessageIds.current?.settle(ack.receiptId)
      // The broadcast queue_updated carries the item itself; ask for the
      // queue only when that broadcast has not arrived.
      if (ack?.sessionId === sessionRef.current && !itemIdsRef.current.has(ack.itemId)) refresh()
      return true
    }
    if (msg.type === QUEUE_FRAME.actionResult) {
      const result = parseQueueActionResult(msg.payload)
      // The answer to an edit counts in whatever chat the person is by now.
      const edit = result?.action === QUEUE_FRAME.remove && result.requestId && channelSessionId === result.sessionId
        ? queuedEdits(unconfirmedRef.current?.userId ?? "", result.sessionId).find(e => e.itemId === result.itemId && e.requestId === result.requestId) : undefined
      if (edit && result?.ok) returnEdit(edit)
      // Never this person's to take back. Any other refusal leaves it in doubt: a message no longer
      // in the queue may be running, or an earlier Edit whose answer was lost may have removed it.
      else if (edit && result?.error === "not_author") dropQueuedEdit(edit)
      if (!result || result.sessionId !== sessionRef.current || channelSessionId !== sessionRef.current) return true
      const pending = pendingEdit.current
      if (pending && result.sessionId === pending.sessionId && result.action === QUEUE_FRAME.remove &&
          result.itemId === pending.itemId && result.requestId === pending.requestId) {
        clearPendingEdit()
        setEditingItemId(null)
        if (result.ok) pending.onReturned?.()
      }
      if (!result.ok) {
        queueKnownRef.current = false
        toast.warning(QUEUE_REFUSAL[result.error ?? ""] ?? "The queue could not be read, so nothing was changed. Your message may still be waiting.")
        refresh()
      }
      return true
    }
    return false
  }, [clearPendingEdit, refresh, settleEdits])

  // It is in the chat now: its place in the queue goes with it.
  const itemStarted = useCallback((itemId: string) => setState(prev => prev.items.some(item => item.id === itemId) ? { ...prev, items: prev.items.filter(item => item.id !== itemId) } : prev), [])

  const surface: ChatQueueSurface = useMemo(() => ({ state, enqueue, remove, removeForEdit, editingItemId, sendNow, refresh }), [state, enqueue, remove, removeForEdit, editingItemId, sendNow, refresh])
  return { surface, enqueue, handleFrame, itemStarted, cancelPendingEdit, adoptId }
}
