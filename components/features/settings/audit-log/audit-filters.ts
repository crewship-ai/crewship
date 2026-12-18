/**
 * Audit log filters — pure, framework-free.
 *
 * One place decides what a filter means on the wire (auditQueryParams), how it
 * is written in the URL (filtersToSearch / filtersFromSearch) and how it reads
 * back to a person (activeFilterChips). The toolbar and the table only call
 * these; nothing else builds an /api/v1/audit query.
 *
 * Server facts this encodes (internal/api/audit.go):
 *   - the workspace trail filters on the server by search (action, entity type,
 *     person's name/email), user_id, entity_type, entity_id, action (exact),
 *     date_from, date_to;
 *   - the crews / credentials / keeper trails filter by date only;
 *   - created_at is compared as text, so date_to is exclusive-by-day unless the
 *     end is sent as the start of the following day.
 *
 * The time range is Activity's (lib/activity-feed): the same presets, the same
 * picker, plus 90 days and all time, so every log reads time the same way.
 */

import { LEDGER_RANGE_PRESETS, rangeBounds as feedBounds, type TimeRange } from "@/lib/activity-feed"

export const AUDIT_SOURCES = [
  { value: "workspace", label: "All changes", hint: "Settings, people, crews, agents and runs" },
  { value: "crews", label: "Between crews", hint: "Work handed over, messages and shared files" },
  { value: "credentials", label: "Secret use", hint: "Which secret was used, revealed or replaced" },
  { value: "keeper", label: "Keeper decisions", hint: "What the gatekeeper allowed, denied or escalated" },
] as const
export type AuditSource = (typeof AUDIT_SOURCES)[number]["value"]

// The entity types the server writes for the workspace trail. Keep in step
// with the write sites, or a category starts returning an empty list.
export const AUDIT_CATEGORIES = [
  { label: "Everything", value: "all" },
  // Agent runs are most of a busy workspace's log; the writer spells the type
  // in lower case.
  { label: "Runs", value: "agent_run" },
  { label: "Agents", value: "AGENT" },
  { label: "Crews", value: "CREW" },
  { label: "Crew links", value: "CREW_LINK" },
  { label: "Credentials", value: "CREDENTIAL" },
  { label: "People", value: "WorkspaceMember" },
  { label: "Workspace settings", value: "WORKSPACE" },
] as const

/** How a run ended — sent as the exact action agent.run.<value>. */
export const AUDIT_RESULTS = [
  { value: "completed", label: "Completed", tone: "success" },
  { value: "failed", label: "Failed", tone: "danger" },
  { value: "cancelled", label: "Cancelled", tone: "muted" },
] as const
export type AuditResult = (typeof AUDIT_RESULTS)[number]["value"]

export type AuditRange = (typeof LEDGER_RANGE_PRESETS)[number]["key"] | "custom"
export const AUDIT_RANGES: readonly { value: Exclude<AuditRange, "custom">; label: string }[] = LEDGER_RANGE_PRESETS.map((p) => ({ value: p.key, label: p.label }))

export interface AuditFilters {
  source: AuditSource
  /** entity_type, or "all". Workspace trail only. */
  category: string
  range: AuditRange
  /** Custom range: two ISO instants from the picker, or (older links) two
   *  YYYY-MM-DD UTC days, inclusive on both ends. */
  from: string
  to: string
  /** Server-side search. Workspace trail only. */
  q: string
  /** Person (user id). Workspace trail only. */
  userId: string
  /** How a run ended, or "". Workspace trail only. */
  result: AuditResult | ""
  /** One thing (an entity id): "Everything about <entity>". Workspace trail only. */
  entityId: string
  /** A slice of the range picked on the chart, as two ISO instants (from
   *  inclusive, to exclusive) — the Crew Journal's bucket selection. It
   *  narrows the range without changing it; "" when none is picked. */
  sliceFrom: string
  sliceTo: string
}

export const DEFAULT_AUDIT_FILTERS: AuditFilters = {
  source: "workspace",
  category: "all",
  range: "7d",
  from: "",
  to: "",
  q: "",
  userId: "",
  result: "",
  entityId: "",
  sliceFrom: "",
  sliceTo: "",
}

/** Which filters a trail honours on the server. */
export function sourceSupports(source: AuditSource): { search: boolean; person: boolean; category: boolean; result: boolean; entity: boolean } {
  const all = source === "workspace"
  return { search: all, person: all, category: all, result: all, entity: all }
}

/** The action a result filter stands for. */
export const resultAction = (result: AuditResult) => `agent.run.${result}`

const DAY_MS = 86_400_000
const isDay = (v: string) => /^\d{4}-\d{2}-\d{2}$/.test(v) && !Number.isNaN(Date.parse(`${v}T00:00:00Z`))
const dayStart = (v: string) => new Date(`${v}T00:00:00Z`).toISOString()
const isInstant = (v: string) => /^\d{4}-\d{2}-\d{2}T/.test(v) && !Number.isNaN(Date.parse(v))

/** The instants to send as date_from / date_to. */
export function rangeBounds(filters: AuditFilters, now: Date): { from?: string; to?: string } {
  if (isInstant(filters.sliceFrom) && isInstant(filters.sliceTo)) return { from: filters.sliceFrom, to: filters.sliceTo }
  return windowBounds(filters, now)
}

/** A custom end as an instant: an ISO instant as is, a day from its start
 *  (`from`) or up to the start of the next one (`to`). */
function customAt(v: string, end: boolean): string | undefined {
  if (isInstant(v)) return new Date(v).toISOString()
  if (isDay(v)) return end ? new Date(Date.parse(dayStart(v)) + DAY_MS).toISOString() : dayStart(v)
  return undefined
}

/** The range the picker chose, ignoring a slice picked on the chart — what
 *  the chart itself spans. */
export function windowBounds(filters: AuditFilters, now: Date): { from?: string; to?: string } {
  if (filters.range === "custom") return { from: customAt(filters.from, false), to: customAt(filters.to, true) }
  if (filters.range === "all") return { from: undefined, to: undefined }
  const b = feedBounds({ key: filters.range }, now.getTime())
  return { from: new Date(b.since).toISOString(), to: b.until != null ? new Date(b.until).toISOString() : undefined }
}

/** The filters' range as the shared picker's value. */
export function toTimeRange(filters: AuditFilters, now: Date): TimeRange {
  if (filters.range !== "custom") return { key: filters.range }
  const w = windowBounds(filters, now)
  return { key: "custom", from: w.from ? Date.parse(w.from) : undefined, to: w.to ? Date.parse(w.to) : now.getTime() }
}

/** What picking a range in the shared picker changes; a new range drops a
 *  slice picked on the chart. */
export function fromTimeRange(r: TimeRange): Partial<AuditFilters> {
  const iso = (ms: number | undefined) => (ms == null ? "" : new Date(ms).toISOString())
  return r.key === "custom"
    ? { range: "custom", from: iso(r.from), to: iso(r.to), sliceFrom: "", sliceTo: "" }
    : { range: r.key, from: "", to: "", sliceFrom: "", sliceTo: "" }
}

/** The /api/v1/audit query for one page. The only place it is built. */
export function auditQueryParams(workspaceId: string, filters: AuditFilters, page: number, limit: number, now: Date): URLSearchParams {
  const params = new URLSearchParams({ workspace_id: workspaceId, page: String(page), limit: String(limit), source: filters.source })
  const supports = sourceSupports(filters.source)
  const q = filters.q.trim()
  if (supports.search && q) params.set("search", q)
  if (supports.person && filters.userId) params.set("user_id", filters.userId)
  if (supports.category && filters.category !== "all") params.set("entity_type", filters.category)
  if (supports.result && filters.result) params.set("action", resultAction(filters.result))
  if (supports.entity && filters.entityId) params.set("entity_id", filters.entityId)
  const { from, to } = rangeBounds(filters, now)
  if (from) params.set("date_from", from)
  if (to) params.set("date_to", to)
  return params
}

// ── URL ────────────────────────────────────────────────────────────────────

const URL_KEYS: Record<keyof AuditFilters, string> = {
  source: "audit_source",
  category: "audit_type",
  range: "audit_range",
  from: "audit_from",
  to: "audit_to",
  q: "audit_q",
  userId: "audit_user",
  result: "audit_result",
  entityId: "audit_entity",
  sliceFrom: "audit_at",
  sliceTo: "audit_until",
}

/** Merge the filters into an existing query string; defaults are omitted. */
export function filtersToSearch(filters: AuditFilters, current: string): string {
  const params = new URLSearchParams(current)
  for (const key of Object.keys(URL_KEYS) as (keyof AuditFilters)[]) {
    const value = filters[key]
    const custom = key === "from" || key === "to"
    if (value === DEFAULT_AUDIT_FILTERS[key] || (custom && filters.range !== "custom")) params.delete(URL_KEYS[key])
    else params.set(URL_KEYS[key], value)
  }
  const s = params.toString()
  return s ? `?${s}` : ""
}

/** Read filters back; anything unrecognised falls back to its default. */
export function filtersFromSearch(search: string): AuditFilters {
  const params = new URLSearchParams(search)
  const get = (k: keyof AuditFilters) => params.get(URL_KEYS[k]) ?? ""
  const source = AUDIT_SOURCES.some((s) => s.value === get("source")) ? (get("source") as AuditSource) : DEFAULT_AUDIT_FILTERS.source
  const range = get("range") === "custom" || AUDIT_RANGES.some((r) => r.value === get("range")) ? (get("range") as AuditRange) : DEFAULT_AUDIT_FILTERS.range
  const category = AUDIT_CATEGORIES.some((c) => c.value === get("category")) ? get("category") : DEFAULT_AUDIT_FILTERS.category
  return {
    source,
    category,
    range,
    from: range === "custom" && (isDay(get("from")) || isInstant(get("from"))) ? get("from") : "",
    to: range === "custom" && (isDay(get("to")) || isInstant(get("to"))) ? get("to") : "",
    q: get("q"),
    userId: get("userId"),
    result: AUDIT_RESULTS.some((x) => x.value === get("result")) ? (get("result") as AuditResult) : "",
    entityId: get("entityId"),
    sliceFrom: isInstant(get("sliceFrom")) && isInstant(get("sliceTo")) ? get("sliceFrom") : "",
    sliceTo: isInstant(get("sliceFrom")) && isInstant(get("sliceTo")) ? get("sliceTo") : "",
  }
}

// ── Reading the filters back to a person ───────────────────────────────────

const MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"]
/** "1 Sep 2026" — fixed format so the chip reads the same in every locale. */
export function formatDay(day: string): string {
  if (!isDay(day)) return ""
  const [y, m, d] = day.split("-").map(Number)
  return `${d} ${MONTHS[m - 1]} ${y}`
}

/** "1 Sep 2026" for a day; "1 Sep 2026 14:05" for an instant that is not a
 *  midnight (an end at the next midnight reads as the day before). */
function formatEnd(v: string, end: boolean): string {
  if (isDay(v)) return formatDay(v)
  if (!isInstant(v)) return ""
  const d = new Date(Date.parse(v) - (end ? 1 : 0))
  const p = (n: number) => String(n).padStart(2, "0")
  const day = `${d.getDate()} ${MONTHS[d.getMonth()]} ${d.getFullYear()}`
  const midnight = new Date(v).getHours() === 0 && new Date(v).getMinutes() === 0
  const endOfDay = end && d.getHours() === 23 && d.getMinutes() === 59
  return midnight || endOfDay ? day : `${day} ${p(d.getHours())}:${p(d.getMinutes())}`
}

export function rangeLabel(filters: AuditFilters): string {
  if (filters.range !== "custom") return AUDIT_RANGES.find((r) => r.value === filters.range)?.label ?? ""
  const from = formatEnd(filters.from, false)
  const to = formatEnd(filters.to, true)
  if (from && to) return from === to ? from : `${from} – ${to}`
  if (from) return `Since ${from}`
  if (to) return `Until ${to}`
  return "Custom range"
}

const SHORT_WORDS: Partial<Record<AuditRange, string>> = { today: "today", yday: "yesterday", week: "this week", all: "all time" }

/** v67's one-line range for a card header: "last 7 d", "today", "all time", or the custom days. */
export function shortRangeLabel(filters: AuditFilters): string {
  if (filters.range === "custom") return rangeLabel(filters)
  const word = SHORT_WORDS[filters.range]
  if (word) return word
  const preset = AUDIT_RANGES.find((r) => r.value === filters.range)
  const m = /^(\d+)([hd])$/.exec(filters.range)
  return preset && m ? `last ${m[1]} ${m[2]}` : (preset?.label ?? "").toLowerCase()
}

/** "14:05 – 16:40", or with the day when the slice crosses one. */
export function sliceLabel(from: string, to: string): string {
  const f = new Date(from), t = new Date(to)
  const clock = (d: Date) => d.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" })
  const day = (d: Date) => d.toLocaleDateString(undefined, { day: "numeric", month: "short" })
  return f.toDateString() === t.toDateString() ? `${day(f)} ${clock(f)} – ${clock(t)}` : `${day(f)} ${clock(f)} – ${day(t)} ${clock(t)}`
}

export interface FilterChip {
  key: "q" | "userId" | "category" | "result" | "entityId" | "range" | "slice"
  label: string
}

/** The non-default filters, in words, each clearable on its own. */
export function activeFilterChips(filters: AuditFilters, people: Record<string, string>, entityName?: string): FilterChip[] {
  const chips: FilterChip[] = []
  const supports = sourceSupports(filters.source)
  if (supports.search && filters.q.trim()) chips.push({ key: "q", label: `“${filters.q.trim()}”` })
  if (supports.person && filters.userId) chips.push({ key: "userId", label: `Who: ${people[filters.userId] ?? "Unknown"}` })
  if (supports.category && filters.category !== "all") {
    chips.push({ key: "category", label: AUDIT_CATEGORIES.find((c) => c.value === filters.category)?.label ?? filters.category })
  }
  if (supports.result && filters.result) {
    chips.push({ key: "result", label: `Runs: ${AUDIT_RESULTS.find((x) => x.value === filters.result)?.label.toLowerCase()}` })
  }
  if (supports.entity && filters.entityId) chips.push({ key: "entityId", label: `Everything about ${entityName || "this item"}` })
  if (filters.range !== DEFAULT_AUDIT_FILTERS.range) chips.push({ key: "range", label: rangeLabel(filters) })
  if (isInstant(filters.sliceFrom) && isInstant(filters.sliceTo)) chips.push({ key: "slice", label: sliceLabel(filters.sliceFrom, filters.sliceTo) })
  return chips
}
