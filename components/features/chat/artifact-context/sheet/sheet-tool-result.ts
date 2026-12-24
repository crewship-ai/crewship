/**
 * Reads the agent's Sheet change out of a chat tool part. The result only says
 * WHICH Sheet changed (page id or slug); the card loads its name, kind and the
 * reader's right from the server, so nothing in the tool text is ever shown as
 * a claim about the Sheet.
 */

import { STORAGE_HEADROOM_MESSAGE } from "@/lib/api-error"
import { sheetFidelityDetails, type SheetFidelityDetail } from "@/lib/mooring/sheet-fidelity"
import { matchesNativeAgentCommit, parseAgentVersionFields, type AgentVersionEvent } from "@/lib/mooring/native-agent-version"

export interface SheetApplyActivity {
  state: "running" | "done" | "failed"
  slug?: string
  pageId?: string
  /** The version the agent saved and what it needs to show it live (absent when the result carries none). */
  saved?: Omit<AgentVersionEvent, "pageId">
  /** Why the server refused, from its closed list; never the engine's own text. */
  reason?: SheetRefusalReason
  refusalDetails?: SheetFidelityDetail[]
  /** The cells whose values the person kept, with what the agent wanted there when its request says so. */
  kept?: SheetKeptCell[]
  /** How many cells that is in all; kept names the first of them. */
  keptCells?: number
  auditId?: string
  /** The agent's operation, to undo it. */
  operationId?: string
  /** What the server says about undoing this change: true offers Undo, false is explained on the card; absent, nothing. */
  undoable?: boolean
  /** The version the change was made on. */
  baseVersion?: string
  /** What changed, as the server counted it from the operations it ran. */
  summary?: SheetChangeSummary
}
export interface SheetKeptCell { cell: string; wanted?: string }
export interface SheetChangeSummary { cellsChanged: number; sheets: string[]; ranges: string[]; truncated: boolean }
const MAX_SUMMARY_ITEMS = 20
const names = (value: unknown): value is string[] => Array.isArray(value) && value.length <= MAX_SUMMARY_ITEMS && value.every(v => typeof v === "string" && v.length > 0 && v.length <= 300)
function summaryOf(value: unknown): SheetChangeSummary | undefined {
  if (!value || typeof value !== "object" || Array.isArray(value)) return undefined
  const raw = value as Record<string, unknown>
  // Empty lists may come as null (Go nil slices).
  const s: Record<string, unknown> = { ...raw, sheets: raw.sheets === null ? [] : raw.sheets, ranges: raw.ranges === null ? [] : raw.ranges }
  if (!Number.isSafeInteger(s.cells_changed) || (s.cells_changed as number) < 0 || !names(s.sheets) || !names(s.ranges) || (s.truncated !== undefined && typeof s.truncated !== "boolean")) return undefined
  return { cellsChanged: s.cells_changed as number, sheets: [...s.sheets], ranges: [...s.ranges], truncated: s.truncated === true }
}
const versionText = (value: unknown): string | undefined => typeof value === "number" && Number.isSafeInteger(value) && value > 0 ? String(value) : typeof value === "string" && /^[1-9][0-9]{0,18}$/.test(value) ? value : undefined

/** The server's closed list of reasons for refusing a Sheet tool call. */
export const SHEET_REFUSAL_TEXT = {
  feature_off: "Letting an agent change Sheets is not turned on in this workspace.",
  agent_policy: "This agent's crew is not allowed to change artifacts in this workspace.",
  not_attached: "No Sheet of yours is attached to this message.",
  credential_expired: "The sign-in that authorized this run expired. Send a new message to let the agent try again.",
  holder_human: "Someone is editing this Sheet now.",
  proposal_required: "The agent may only propose changes to this Sheet, not make them.",
  cells_changed: "You changed these cells after the agent read them. Your values were kept and the agent's whole change was refused, including cells you did not change.",
  stale: "The Sheet changed meanwhile; the agent has to read it again.",
  too_large: "The request was too large for one change.",
  storage_headroom: STORAGE_HEADROOM_MESSAGE,
  formula_not_allowed: "Formulas are not allowed in this request.",
  invalid_request: "The agent's request was not valid.",
  engine_failed: "The Sheet engine did not finish the change.",
  fidelity_loss: "Saving would change parts of the original workbook.",
  busy: "The Sheet engine is busy with other Sheets; nothing was changed. Try again shortly.",
  replace_not_contiguous: "The cells to replace are not one block; nothing was changed. The agent can replace each block separately.",
} as const

export type SheetRefusalReason = keyof typeof SHEET_REFUSAL_TEXT

// The agent gets past these itself: it reads again, waits or sends the change another way.
const REPAIRED: ReadonlySet<SheetRefusalReason | undefined> = new Set<SheetRefusalReason>([
  "formula_not_allowed", "invalid_request", "stale", "too_large", "busy", "replace_not_contiguous", "holder_human", "engine_failed"])

/**
 * One change, one card: a refused attempt followed by a saved one in the same turn stays only a step of the
 * turn's activity. A refusal does not name its Sheet, so with saves to several Sheets it keeps its card. So does
 * one with no save after it, and one about the person's own values, rights or file.
 */
export function isRepairedSheetAttempt(activities: ReadonlyArray<SheetApplyActivity | null>, index: number): boolean {
  const activity = activities[index]
  if (activity?.state !== "failed" || !REPAIRED.has(activity.reason)) return false
  const saved = (list: typeof activities) => list.flatMap(item => item?.state === "done" ? [item.pageId ?? item.slug] : [])
  return saved(activities.slice(index + 1)).length > 0 && new Set(saved(activities)).size === 1
}

export const isSheetRefusalReason = (value: unknown): value is SheetRefusalReason =>
  typeof value === "string" && Object.hasOwn(SHEET_REFUSAL_TEXT, value)

// Bare name, or behind an MCP server: `mcp__<server>__x` from Claude, `<server>.x` from Codex.
const TOOL = /^(?:mcp__[A-Za-z0-9_.-]*[A-Za-z0-9.-]__|[A-Za-z0-9_-]+\.)?craft_sheet_apply$/

export function isSheetApplyToolName(name: string | undefined | null): boolean {
  return typeof name === "string" && TOOL.test(name)
}

export function isGridCraftWriteToolName(name: string): boolean {
  return /^(?:mcp__gridcraft__|gridcraft\.)(?:write_range|set_cell|clear_range|replace_in_range)$/.test(name)
}

const object = (value: unknown): value is Record<string, unknown> => Boolean(value) && typeof value === "object" && !Array.isArray(value)
// A page id or slug as the server issues them: no path separators or spaces.
const ref = (value: unknown): value is string => typeof value === "string" && /^[A-Za-z0-9_.@-]{1,128}$/.test(value)

function json(value: string): unknown {
  try { return JSON.parse(value) } catch { return undefined }
}

/** Unwraps `[{type:"text",text}]` and `{content:[…]}` down to the JSON the tool returned. */
function unwrap(raw: unknown, allowErrors = true): unknown {
  let current = raw
  for (let depth = 0; depth < 3; depth++) {
    if (Array.isArray(current) && object(current[0]) && typeof current[0].text === "string") { current = json(current[0].text); continue }
    if (object(current) && current.isError === true && !allowErrors) return undefined
    if (object(current) && Array.isArray(current.content)) { current = current.content; continue }
    if (typeof current === "string") { current = json(current); continue }
    break
  }
  return current
}

const CELL = /^\$?([A-Z]{1,3})\$?([1-9][0-9]{0,6})$/
const column = (letters: string) => [...letters].reduce((n, letter) => n * 26 + letter.charCodeAt(0) - 64, 0)
/** Splits "'L'!B2:C4", with the sheet from beside it when the address has none. */
function areaOf(address: unknown, beside?: unknown) {
  if (typeof address !== "string") return undefined
  const cut = address.lastIndexOf("!"), named = cut < 0 ? beside : address.slice(0, cut).replace(/^'(.*)'$/, "$1").replace(/''/g, "'")
  const [from, to = from] = address.slice(cut + 1).split(":").map(part => CELL.exec(part))
  if (typeof named !== "string" || !from || !to) return undefined
  return { sheet: named.toLowerCase(), left: column(from[1]), top: Number(from[2]), right: column(to[1]), bottom: Number(to[2]) }
}
const shownInput = (value: unknown): string | undefined => value === null || value === "" ? "(empty)"
  : typeof value === "string" ? (value.length > 80 ? `${value.slice(0, 80)}…` : value)
  : typeof value === "number" || typeof value === "boolean" ? String(value) : undefined

/** What the agent's own request would have written into one cell. It never says what the person has there. */
function wantedIn(cell: string, input: unknown): string | undefined {
  const at = areaOf(cell), request = typeof input === "string" ? json(input) : input
  if (!at || !object(request)) return undefined
  const commands = typeof request.commands === "string" ? json(request.commands) : request.commands
  let wanted: string | undefined
  for (const entry of Array.isArray(commands) ? commands : []) {
    if (!object(entry) || !object(entry.params)) continue
    const { command, params } = entry, area = areaOf(params.cell ?? params.range, params.sheet)
    if (!area || area.sheet !== at.sheet || at.left < area.left || at.top < area.top) continue
    const row = at.top - area.top, col = at.left - area.left, inside = at.left <= area.right && at.top <= area.bottom
    if (command === "cell.set" && inside) wanted = shownInput(params.input)
    else if (command === "range.clear" && inside) wanted = "(empty)"
    else if (command === "range.replace" && inside && typeof params.find === "string" && typeof params.replace === "string") wanted = `“${shownInput(params.find)}” replaced with “${shownInput(params.replace)}”`
    // One cell with a block of values is its top left corner.
    else if (command === "range.setValues" && Array.isArray(params.values)) {
      const values: unknown = params.values[row]
      if (Array.isArray(values) && col < values.length) wanted = shownInput(values[col])
    }
  }
  return wanted
}

/**
 * The Sheet step of one tool call: running without a result, failed on an
 * error result, done only when the result names a Sheet (page_id or slug).
 */
export function sheetApplyActivity(result: { content: string; isError?: boolean } | null, input?: unknown): SheetApplyActivity {
  if (!result) return { state: "running" }
  if (result.isError) {
    // An error says why through the server's closed list; anything else is not shown.
    const body = unwrap(json(result.content))
    if (!object(body) || !isSheetRefusalReason(body.reason)) return { state: "failed" }
    if (body.reason === "fidelity_loss") {
      return {
        state: "failed", reason: body.reason, refusalDetails: sheetFidelityDetails(body.parts),
        ...(ref(body.audit_id) ? { auditId: body.audit_id } : {}),
      }
    }
    if (body.reason === "cells_changed" && names(body.ranges)) {
      const total = typeof body.cells === "number" && Number.isSafeInteger(body.cells) ? Math.max(body.cells, body.ranges.length) : body.ranges.length
      return { state: "failed", reason: body.reason, keptCells: total, kept: body.ranges.map(cell => { const wanted = wantedIn(cell, input); return { cell, ...(wanted === undefined ? {} : { wanted }) } }) }
    }
    return { state: "failed", reason: body.reason }
  }
  const body = unwrap(json(result.content))
  return object(body) ? sheetResultActivity(body) : { state: "failed" }
}

function sheetResultActivity(body: Record<string, unknown>): SheetApplyActivity {
  const slug = ref(body.slug) ? body.slug : undefined
  const pageId = ref(body.page_id) ? body.page_id : undefined
  if (!slug && !pageId) return { state: "failed" }
  const operationId = typeof body.operation_id === "string" && /^[A-Za-z0-9_.:-]{1,128}$/.test(body.operation_id) ? body.operation_id : undefined
  const baseVersion = versionText(body.base_version), summary = summaryOf(body.summary)
  return { state: "done", slug, pageId, saved: parseAgentVersionFields(body), ...(operationId ? { operationId } : {}), ...(operationId && typeof body.undoable === "boolean" ? { undoable: body.undoable } : {}), ...(baseVersion ? { baseVersion } : {}), ...(summary ? { summary } : {}) }
}


/** A native write card needs a committed change or a recognized storage refusal. */
export function gridCraftWriteActivity(result: { content: string; isError?: boolean } | null): SheetApplyActivity | null {
  if (!result) return null
  const raw = json(result.content)
  if (result.isError || (object(raw) && raw.isError === true)) {
    const activity = sheetApplyActivity({ content: result.content, isError: true })
    return activity.reason === "storage_headroom" ? activity : null
  }
  const body = unwrap(raw, false)
  if (!object(body)) return null
  const activity = sheetResultActivity(body)
  const { pageId, saved, operationId, summary } = activity
  if (!pageId || !operationId || !summary || !matchesNativeAgentCommit(body.receipt, "gridcraft", pageId, saved)) return null
  return activity
}
