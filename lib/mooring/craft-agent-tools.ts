// The editor side of the Craft agent tools contract (docs/specs/craft-native.md,
// Go: internal/craftagent). After an agent saved a version through craft_call,
// the open editor of that document receives one CraftAgentVersionEvent: from
// the craft_call tool result the chat card shows, and from the document's
// event stream as "agent_version". The event never carries document bytes;
// the editor reads the version through its own authorised client.

import { publishAgentVersion } from "./native-agent-version"

export type CraftAgentHandoffMode = "adopt_bytes" | "replay" | "lease_handoff" | "reload"

export interface CraftAgentChange {
  kind: string
  target?: string
  count?: number
}

export interface CraftAgentVersionEvent {
  type: "craft.agent_version"
  app: string
  pageId: string
  version: string
  baseVersion: string
  contentHash?: string
  mode: CraftAgentHandoffMode
  tool: string
  requestId?: string
  changes: CraftAgentChange[]
  /** Editor commands, for mode "replay" only. */
  commands?: unknown[]
  agentId: string
  runId: string
  /** Set when the version undid an agent version. */
  undo?: { undoesVersion: number; restoresVersion: number }
}

/**
 * What the open editor answers to an event, so the chat card can tell the person.
 * adopted: the editor now shows the version, unsaved work kept on top.
 * deferred: the person is mid-edit; the version is taken once they save (lease apps: the lease was handed over).
 * reload_required: the editor could not merge and asks the person to reload; nothing was lost.
 * ignored: the editor already showed it or a newer one.
 */
export type CraftAgentAdoptOutcome = "adopted" | "deferred" | "reload_required" | "ignored"

/** One editor's side of the contract. Each Craft app implements it in its editor host. */
export interface CraftAgentEditorTarget {
  app: string
  pageId: string
  /** The modes this editor can do; anything else falls back to reload. */
  modes: readonly CraftAgentHandoffMode[]
  take(event: CraftAgentVersionEvent, signal: AbortSignal): Promise<CraftAgentAdoptOutcome>
}

const MODES: readonly CraftAgentHandoffMode[] = ["adopt_bytes", "replay", "lease_handoff", "reload"]
const VERSION = /^[1-9][0-9]{0,18}$/
const ID = /^[A-Za-z0-9._:@-]{1,128}$/

const str = (v: unknown, max = 256): v is string => typeof v === "string" && v.length > 0 && v.length <= max

/** Parses the wire event (snake_case, from Go HandoffEvent) strictly; anything malformed is undefined. */
export function parseCraftAgentVersionEvent(raw: unknown): CraftAgentVersionEvent | undefined {
  if (!raw || typeof raw !== "object") return undefined
  const r = raw as Record<string, unknown>
  if (r.type !== "craft.agent_version" || !str(r.app, 32) || !str(r.page_id, 128) || !ID.test(r.page_id as string)) return undefined
  if (!str(r.version, 20) || !VERSION.test(r.version as string) || !str(r.base_version, 20) || !VERSION.test(r.base_version as string)) return undefined
  if (BigInt(r.version as string) <= BigInt(r.base_version as string)) return undefined
  if (!MODES.includes(r.mode as CraftAgentHandoffMode) || !str(r.tool, 64) || !str(r.agent_id, 128) || !str(r.run_id, 128)) return undefined
  // Go omits an empty change list.
  const rawChanges = r.changes === undefined || r.changes === null ? [] : r.changes
  if (!Array.isArray(rawChanges) || rawChanges.length > 200) return undefined
  const changes: CraftAgentChange[] = []
  for (const c of rawChanges) {
    if (!c || typeof c !== "object" || !str((c as Record<string, unknown>).kind, 32)) return undefined
    const { kind, target, count } = c as Record<string, unknown>
    changes.push({ kind: kind as string, ...(str(target, 4096) ? { target } : {}), ...(typeof count === "number" && Number.isSafeInteger(count) && count >= 0 ? { count } : {}) })
  }
  const event: CraftAgentVersionEvent = {
    type: "craft.agent_version", app: r.app as string, pageId: r.page_id as string, version: r.version as string, baseVersion: r.base_version as string,
    mode: r.mode as CraftAgentHandoffMode, tool: r.tool as string, changes, agentId: r.agent_id as string, runId: r.run_id as string,
  }
  if (str(r.content_hash, 80)) event.contentHash = r.content_hash
  if (str(r.request_id, 128)) event.requestId = r.request_id
  if (event.mode === "replay" && Array.isArray(r.commands)) event.commands = r.commands
  const undo = r.undo as Record<string, unknown> | undefined
  if (undo && typeof undo === "object") {
    if (!Number.isSafeInteger(undo.undoes_version) || !Number.isSafeInteger(undo.restores_version)) return undefined
    event.undo = { undoesVersion: undo.undoes_version as number, restoresVersion: undo.restores_version as number }
  }
  return event
}

const failed = (r: Record<string, unknown>) => r.isError === true || r.is_error === true

/** The editor block of a craft_call result ({status:"saved", editor:{…}}), or undefined. */
export function craftAgentEventFromToolResult(result: unknown): CraftAgentVersionEvent | undefined {
  if (!result || typeof result !== "object") return undefined
  const r = result as Record<string, unknown>
  if (r.status !== "saved" || failed(r)) return undefined
  return parseCraftAgentVersionEvent(r.editor)
}

/** The mode an editor actually performs: a mode it cannot do falls back to reload. */
export function effectiveHandoffMode(event: CraftAgentVersionEvent, target: Pick<CraftAgentEditorTarget, "modes">): CraftAgentHandoffMode {
  return target.modes.includes(event.mode) ? event.mode : "reload"
}

// ---------------------------------------------------------------------------
// The document's event stream (GET …/craft/events). The server sends
//   event: agent_version            data: HandoffEvent (above)
//   event: agent_waiting_for_lease  data: CraftAgentLeaseWanted (below)
// after it repeated the stream's own read authority. native-document-client
// hands both to routeCraftAgentStreamEvent; editors subscribe below.

export const CRAFT_AGENT_STREAM_EVENTS = ["agent_version", "agent_waiting_for_lease"] as const
export type CraftAgentStreamEvent = (typeof CRAFT_AGENT_STREAM_EVENTS)[number]

/** An agent waits for the lease this editor holds (the clean-editor rule, KONTRAKT 7a). */
export interface CraftAgentLeaseWanted {
  type: "craft.agent_waiting_for_lease"
  pageId: string
  agentId: string
  agentName: string
  runId: string
  /** The lease generation the request is for: one this editor no longer holds is stale. */
  generation: string
  /** When the agent stops waiting (ms since epoch); take any prompt down after it. */
  until: number
}

export function parseCraftAgentLeaseWanted(raw: unknown): CraftAgentLeaseWanted | undefined {
  if (!raw || typeof raw !== "object") return undefined
  const r = raw as Record<string, unknown>
  if (r.type !== "craft.agent_waiting_for_lease" || !str(r.page_id, 128) || !ID.test(r.page_id as string) || !str(r.agent_id, 128) || !str(r.run_id, 128)) return undefined
  if (!str(r.generation, 20) || !VERSION.test(r.generation as string) || !str(r.until, 40)) return undefined
  const until = Date.parse(r.until as string)
  if (!Number.isFinite(until)) return undefined
  const name = str(r.agent_name, 200) ? (r.agent_name as string) : "Agent"
  return { type: "craft.agent_waiting_for_lease", pageId: r.page_id as string, agentId: r.agent_id as string, agentName: name, runId: r.run_id as string, generation: r.generation as string, until }
}

type Bus<T> = Map<string, Set<(event: T) => void>>
const versionBus: Bus<CraftAgentVersionEvent> = new Map()
const leaseBus: Bus<CraftAgentLeaseWanted> = new Map()
function on<T>(bus: Bus<T>, pageId: string, listener: (event: T) => void): () => void {
  let set = bus.get(pageId)
  if (!set) bus.set(pageId, set = new Set())
  set.add(listener)
  return () => { set!.delete(listener); if (set!.size === 0) bus.delete(pageId) }
}
function emit<T>(bus: Bus<T>, pageId: string, event: T): void {
  for (const listener of [...(bus.get(pageId) ?? [])]) listener(event)
}

/** An agent saved a version of pageId (stream or chat card). Nothing is buffered: an editor that opens later reads the head. */
export function subscribeCraftAgentVersions(pageId: string, listener: (event: CraftAgentVersionEvent) => void): () => void {
  return on(versionBus, pageId, listener)
}

/** An agent waits for the lease of pageId that this tab's editor holds. */
export function subscribeCraftAgentLeaseWanted(pageId: string, listener: (event: CraftAgentLeaseWanted) => void): () => void {
  return on(leaseBus, pageId, listener)
}

/**
 * Publishes a version event from any source (the stream, the chat card's craft_call result). The open
 * native editor host gets it on its agent-version bus with the event attached, and hands it to the
 * open app's CraftAgentEditorTarget; an app without one keeps the existing path.
 */
export function publishCraftAgentVersion(event: CraftAgentVersionEvent): void {
  emit(versionBus, event.pageId, event)
  publishAgentVersion({ pageId: event.pageId, version: event.version, baseVersion: event.baseVersion, ...(event.contentHash ? { contentHash: event.contentHash } : {}), craft: event })
}

/**
 * What a craft_call step saved, in any shape a tool result arrives in: undefined unless the result says saved and
 * neither it nor any envelope around it is marked as an error. The one place that decides a step was done.
 */
export function craftAgentSavedOf(content: unknown): { event?: CraftAgentVersionEvent } | undefined {
  const outcome = craftAgentOutcomeOf(content, true)
  if (outcome?.status !== "saved") return undefined
  const event = craftAgentEventFromToolResult(outcome)
  return event ? { event } : {}
}

/**
 * Routes one stream event. Returns true when it was a Craft agent event (valid
 * or not: a malformed one is dropped, never shown). The stream is per page:
 * an event naming another page is dropped too.
 */
export function routeCraftAgentStreamEvent(pageId: string, event: string, data: unknown): boolean {
  if (event === "agent_version") {
    const parsed = parseCraftAgentVersionEvent(data)
    if (parsed && parsed.pageId === pageId) publishCraftAgentVersion(parsed)
    return true
  }
  if (event === "agent_waiting_for_lease") {
    const parsed = parseCraftAgentLeaseWanted(data)
    if (parsed && parsed.pageId === pageId) emit(leaseBus, pageId, parsed)
    return true
  }
  return false
}

/**
 * The clean-editor rule. An idle editor with nothing unsaved releases the
 * lease at once ("release") and, after AGENT_LEASE_HOLD_OFF_MS or the agent's
 * version (whichever comes first), may take it again; an editor with unsaved
 * work or a save in flight asks the person ("ask": "<agent> wants to edit ·
 * Save and hand over / Keep editing"). "Save and hand over" = save, then
 * release. "Keep editing" = do nothing: the agent's call ends holder_human
 * at `until`. A request past `until` or for another generation is "stale".
 */
export type CraftAgentLeaseAnswer = "release" | "ask" | "stale"
export const AGENT_LEASE_HOLD_OFF_MS = 20_000

/** Why the editor keeps the lease an agent waits for; the server only logs it. */
export type CraftAgentLeaseKept = "unsaved" | "saving" | "keep_editing" | "save_first"

export function decideCraftAgentLeaseWanted(request: CraftAgentLeaseWanted, editor: { generation?: string; dirty: boolean; saving?: boolean; now?: number }): CraftAgentLeaseAnswer {
  const now = editor.now ?? Date.now()
  if (now >= request.until || (editor.generation !== undefined && editor.generation !== request.generation)) return "stale"
  return editor.dirty || editor.saving ? "ask" : "release"
}

// ---------------------------------------------------------------------------
// Confirmation of writes that change original content (KONTRAKT 7b).

export interface CraftAgentConfirmation {
  id: string
  summary: string
  tool: string
  pageId: string
  baseVersion: number
  /** ms since epoch */
  expiresAt: number
}
export type CraftAgentConfirmationState = "pending" | "confirmed" | "declined" | "used" | "expired"

const CONFIRMATION_ID = /^[A-Za-z0-9_]{8,64}$/

export function parseCraftAgentConfirmation(raw: unknown): CraftAgentConfirmation | undefined {
  if (!raw || typeof raw !== "object") return undefined
  const r = raw as Record<string, unknown>
  if (!str(r.id, 64) || !CONFIRMATION_ID.test(r.id as string) || !str(r.summary, 500) || !str(r.tool, 64) || !str(r.page_id, 128) || !ID.test(r.page_id as string)) return undefined
  if (!Number.isSafeInteger(r.base_version) || (r.base_version as number) < 1 || !str(r.expires_at, 40)) return undefined
  const expiresAt = Date.parse(r.expires_at as string)
  if (!Number.isFinite(expiresAt)) return undefined
  return { id: r.id as string, summary: r.summary as string, tool: r.tool as string, pageId: r.page_id as string, baseVersion: r.base_version as number, expiresAt }
}

/**
 * The outcome object of a craft_call tool result: the JSON text itself, or an MCP content envelope around it.
 * `succeeded`: only one that no layer marks as an error.
 */
export function craftAgentOutcomeOf(content: unknown, succeeded = false): Record<string, unknown> | undefined {
  let v: unknown = content
  for (let i = 0; i < 3 && typeof v === "string"; i++) {
    try { v = JSON.parse(v) } catch { return undefined }
  }
  // Some runtimes keep only the envelope's blocks.
  if (Array.isArray(v)) v = { content: v }
  if (!v || typeof v !== "object") return undefined
  const r = v as Record<string, unknown>
  if (succeeded && failed(r)) return undefined
  if (typeof r.status === "string") return r
  if (Array.isArray(r.content)) {
    const text = (r.content as unknown[]).find((c): c is { type: string; text: string } => !!c && typeof c === "object" && (c as Record<string, unknown>).type === "text" && typeof (c as Record<string, unknown>).text === "string")
    return text && !(succeeded && failed(text)) ? craftAgentOutcomeOf(text.text, succeeded) : undefined
  }
  return undefined
}

/** The question in a craft_call result answered needs_confirmation, or undefined. */
export function craftAgentConfirmationFromToolResult(content: unknown): CraftAgentConfirmation | undefined {
  const outcome = craftAgentOutcomeOf(content)
  if (!outcome || outcome.status !== "needs_confirmation") return undefined
  return parseCraftAgentConfirmation(outcome.confirmation)
}

export function craftAgentConfirmationPath(args: { workspaceId: string; agentId: string; chatId: string; id: string }): string {
  return `/api/v1/agents/${encodeURIComponent(args.agentId)}/chats/${encodeURIComponent(args.chatId)}/craft-confirmations/${encodeURIComponent(args.id)}?workspace_id=${encodeURIComponent(args.workspaceId)}`
}

export function parseCraftAgentConfirmationState(raw: unknown): CraftAgentConfirmationState | undefined {
  if (!raw || typeof raw !== "object") return undefined
  const state = (raw as Record<string, unknown>).state
  return state === "pending" || state === "confirmed" || state === "declined" || state === "used" || state === "expired" ? state : undefined
}
