import type { InboxCounts, InboxItem } from "@/hooks/use-inbox"
import type { ApprovalRow } from "@/lib/types/approvals"
import type { NetworkRequest } from "@/components/features/crews/network-access-requests"
import type { Mission } from "@/lib/types/mission"

import { categoryOf, payloadString, since, subjectOf } from "../inbox/inbox-derive"
import type { InboxV2Entry } from "./inbox-v2-types"

/**
 * A source-less keeper advisory is kind=escalation for storage compatibility,
 * but there is no decision endpoint and nobody is blocked. Inbox 1.0 inferred
 * urgency from the kind and put these above real approvals. V2 asks the only
 * question that matters: is there a real source action behind this row?
 */
export function isActionableInboxItem(item: InboxItem): boolean {
  if (item.state === "resolved") return false
  if (item.kind === "waitpoint") return true
  if (item.kind === "escalation") {
    const proposalKind = payloadString(item, "kind")
    if (proposalKind === "skill_proposal" || proposalKind === "routine_proposal") return true
    if (payloadString(item, "escalation_type")) return true
    if (payloadString(item, "request_id") && item.payload?.request_type === "access") return true
    return false
  }
  if (item.blocking) return true
  if (item.kind === "memory_consolidation") return Boolean(payloadString(item, "proposal_id"))
  if (item.kind === "schedule_missed") return Boolean(payloadString(item, "schedule_id"))
  if (item.kind === "schedule_circuit_breaker_tripped") return Boolean(payloadString(item, "schedule_id"))
  return false
}

/**
 * The kinds that are actionable but block nobody.
 *
 * A missed occurrence and a tripped breaker both have a real source action
 * behind them — re-enable the schedule — so `isActionableInboxItem` says yes,
 * and for the explorer's Actionable facet that is the right answer. It is the
 * wrong answer for anything ranking by urgency: no run is parked on either
 * one, nothing times out, and there is no counterpart waiting for a reply.
 */
const NOTHING_IS_PARKED_ON = new Set([
  "schedule_missed", "schedule_circuit_breaker_tripped",
])

/**
 * Is a person the only thing standing between an agent and its next step?
 *
 * The stricter half of `isActionableInboxItem`, for surfaces that promise
 * "waiting on you" rather than "you could act on this" — the bell's decisions
 * bucket above all, where the count drives a badge and a warn tone. The two
 * questions are genuinely different and both worth asking; conflating them put
 * schedule advisories at the top of the bell under a heading that said an
 * answer was owed.
 */
export function isBlockingInboxItem(item: InboxItem): boolean {
  if (NOTHING_IS_PARKED_ON.has(item.kind)) return false
  return isActionableInboxItem(item)
}

export function inboxEntry(item: InboxItem): InboxV2Entry {
  const subject = subjectOf(item)
  const deadline = payloadString(item, "timeout_at")
  return {
    key: `inbox:${item.id}`,
    source: "inbox",
    title: item.title,
    summary: item.body_md ?? "",
    subject: subject.label,
    category: categoryOf(item),
    priority: item.priority,
    createdAt: item.resolved_at || item.created_at,
    deadlineAt: deadline || null,
    unread: item.state === "unread",
    actionable: isActionableInboxItem(item),
    historical: item.state === "resolved",
    outcome: item.resolved_action,
    inboxItem: item,
  }
}

export function approvalEntry(row: ApprovalRow): InboxV2Entry {
  const pending = row.status === "pending"
  const tool = typeof row.payload?.tool === "string" ? row.payload.tool : ""
  return {
    key: `approval:${row.id}`,
    source: "approval",
    title: approvalTitle(row),
    summary: row.reason,
    subject: row.requested_by || row.agent_id || "Agent",
    category: tool ? `approval · ${tool}` : `approval · ${row.kind}`,
    priority: row.kind === "destructive_op" ? "urgent" : "high",
    createdAt: row.decided_at || row.created_at,
    deadlineAt: row.timeout_at,
    unread: pending,
    actionable: pending,
    historical: !pending,
    outcome: pending ? null : row.status,
    approval: row,
  }
}

/**
 * A refused site an agent asked for. Waiting for approval is the action; once
 * approved it is an update until the runtime applies it, then a record.
 * The server lists only requests the reader may approve.
 */
export function networkEntry(request: NetworkRequest): InboxV2Entry {
  const pending = request.state === "pending_approval"
  const who = request.agent_name || request.crew_name
  return {
    key: `network:${request.id}`,
    source: "network",
    title: `${request.agent_name || request.crew_name} wants to reach ${request.host}`,
    summary: `${who} was refused ${request.host}:${request.port}${request.attempts > 1 ? ` · ${request.attempts} attempts` : ""}`,
    subject: who,
    category: "network · site access",
    priority: "high",
    createdAt: pending ? request.last_requested_at : request.approved_at || request.last_requested_at,
    unread: pending && request.can_approve,
    actionable: pending && request.can_approve,
    historical: request.state === "active",
    outcome: request.state === "active" ? "approved" : null,
    networkRequest: request,
  }
}

export function approvalTitle(row: ApprovalRow): string {
  const tool = typeof row.payload?.tool === "string" ? row.payload.tool : ""
  if (tool) return `Approve ${tool}`
  switch (row.kind) {
    case "destructive_op": return "Approve a destructive operation"
    case "cost_threshold": return "Approve additional spend"
    case "target_environment": return "Approve target environment"
    case "ephemeral_hire": return "Approve agent hire"
    case "autonomy_gate": return "Approve agent-created resource"
    default: return "Approval requested"
  }
}

export function missionEntries(missions: Mission[]): InboxV2Entry[] {
  const out: InboxV2Entry[] = []
  for (const mission of missions) {
    for (const task of mission.tasks ?? []) {
      const review = task.needs_review && task.status !== "COMPLETED" && task.status !== "SKIPPED"
      const exceptional = task.status === "FAILED" || task.status === "BLOCKED"
      if (!review && !exceptional) continue
      out.push({
        key: `mission:${mission.id}:${task.id}`,
        source: "mission",
        title: review ? `Review: ${task.title}` : `${task.status === "FAILED" ? "Task failed" : "Task blocked"}: ${task.title}`,
        summary: task.error_message || task.result_summary || mission.title,
        subject: task.agent_name || task.agent_slug || mission.lead_agent_name || "Mission",
        category: review ? "mission.review" : `mission.${task.status.toLowerCase()}`,
        priority: task.status === "FAILED" ? "high" : "medium",
        createdAt: task.updated_at || mission.updated_at,
        unread: true,
        actionable: review,
        historical: false,
        mission,
        task,
      })
    }
  }
  return out
}

/**
 * Approval-queue rows and inbox rows are two projections of ONE decision, and
 * the link between them is written in opposite directions depending on which
 * producer created it:
 *
 *   internal_autonomy_gate.go  → inbox payload carries `approval_id`
 *   agents_hire.go             → approval payload carries `inbox_item_id`
 *
 * V2 read only the first direction, so every gated ephemeral hire arrived in
 * Needs action twice — once as "Hire ephemeral agent: …" (the waitpoint) and
 * once as "Approve agent.hire" (the queue row), which do not even look
 * related. Verified against a live hire on dev2 before this was written.
 *
 * Returns the approval ids the merged feed must not render, given the inbox
 * rows it already has.
 */
export function suppressedApprovalIDs(items: InboxItem[], rows: ApprovalRow[]): Set<string> {
  const out = new Set<string>()
  const inboxIDs = new Set(items.map((item) => item.id))
  for (const item of items) {
    const linked = item.payload?.approval_id
    if (typeof linked === "string") out.add(linked)
  }
  for (const row of rows) {
    const linked = row.payload?.inbox_item_id
    if (typeof linked === "string" && inboxIDs.has(linked)) out.add(row.id)
  }
  return out
}

/**
 * Resolve the reading pane's selection. A `request:<id>` key comes from a
 * deep link (?item=), where the caller knows an id but not which source it
 * belongs to, so it matches any entry whose key ends in that id.
 *
 * There is deliberately no "fall back to the first row". The previous
 * `?? visible[0]` meant a link to a missing, foreign or still-loading item
 * silently armed a DIFFERENT decision: /inbox-v2?item=nope rendered a live
 * Approve button for whatever happened to sort first.
 */
export function selectEntry(entries: InboxV2Entry[], key: string | null): InboxV2Entry | null {
  if (!key) return null
  const exact = entries.find((entry) => entry.key === key)
  if (exact) return exact
  if (key.startsWith("request:")) {
    const id = key.slice("request:".length)
    return entries.find((entry) => entry.key === id || entry.key.endsWith(`:${id}`) || entry.groupedItems?.some((item) => item.id === id)) ?? null
  }
  return null
}

export function groupAdvisories(entries: InboxV2Entry[]): InboxV2Entry[] {
  const grouped = new Map<string, InboxV2Entry[]>()
  const rest: InboxV2Entry[] = []
  for (const entry of entries) {
    const item = entry.inboxItem
    if (
      item &&
      !entry.actionable &&
      item.kind === "escalation" &&
      !payloadString(item, "escalation_type") &&
      !payloadString(item, "kind")
    ) {
      const key = `${item.sender_name || "system"}:${item.title.split(":", 1)[0]}`
      const bucket = grouped.get(key) ?? []
      bucket.push(entry)
      grouped.set(key, bucket)
    } else {
      rest.push(entry)
    }
  }

  for (const [key, rows] of grouped) {
    if (rows.length === 1) {
      rest.push(rows[0])
      continue
    }
    const items = rows.flatMap((row) => row.inboxItem ? [row.inboxItem] : [])
    rest.push({
      ...rows[0],
      key: `group:${key}`,
      source: "group",
      title: rows[0].inboxItem?.sender_name === "Skill Curator"
        ? "Skill checks could not run"
        : rows[0].title.split(":", 1)[0],
      summary: `${rows.length} related updates grouped · no client action required`,
      category: "system.health",
      unread: rows.some((row) => row.unread),
      groupedItems: items,
    })
  }
  return rest
}

/**
 * The facet vocabulary.
 *
 * Every value here maps to a predicate over a REAL field. The three selects
 * this replaces did not: "type" filtered on which of the three fetches a row
 * arrived in (a client-only field, with an invented "grouped incidents"
 * member), "subject" was harvested from whatever rows happened to be loaded
 * and meant three different things at once (sender for inbox rows, a raw user
 * id for approvals, agent name for missions), and "priority" is only a real
 * column for inbox rows — for approvals and mission signals `approvalEntry`
 * and `missionEntries` synthesise it. A filter has to be answerable, so
 * neither subject nor priority is offered as one.
 */
export const INBOX_V2_TYPES = [
  // Keep this diagnostic facet aligned with internal/inbox.AllKinds.
  { key: "waitpoint", label: "Approval step" },
  { key: "escalation", label: "Agent request or notice" },
  { key: "failed_run", label: "Failed run" },
  { key: "message", label: "Message" },
  { key: "memory_consolidation", label: "Memory proposal" },
  { key: "schedule_missed", label: "Missed schedule" },
  { key: "schedule_circuit_breaker_tripped", label: "Paused schedule" },
  { key: "run_needs_human", label: "Run needs input" },
  { key: "webhook_fire_failed", label: "Webhook failure" },
  { key: "automation_enqueue_failed", label: "Automation failure" },
  // These two entries are synthesized from the other Inbox sources.
  { key: "approval", label: "Approval gate" },
  { key: "network", label: "Site access" },
  { key: "mission", label: "Issue task" },
] as const

export type InboxV2TypeKey = (typeof INBOX_V2_TYPES)[number]["key"]
export type InboxV2DeadlineKey = "hour" | "today" | "none" | "soon"

export interface InboxV2Filters {
  search: string
  type: InboxV2TypeKey | null
  /** One of the four attention classes the bell also filters by. */
  attention: InboxAttentionKey | null
  deadline: InboxV2DeadlineKey | null
  unreadOnly: boolean
  /** One crew, by id — a real field on every source (README §4: a filter has
   *  to be answerable). The triage's "By crew" sets it. */
  crew: string | null
  /** One agent, by id or slug — whichever the link or the facet named
   *  (`?agent_id=` from old /approvals links, `?agent=<slug>` from agent
   *  pages). Matched over the loaded feed: GET /api/v1/inbox has no agent
   *  filter yet (#3455). Resolved against the roster, so filterEntries
   *  ignores it; filterInboxEntries applies it. */
  agent: string | null
}

export const EMPTY_INBOX_V2_FILTERS: InboxV2Filters = {
  search: "",
  type: null,
  attention: null,
  deadline: null,
  unreadOnly: false,
  crew: null,
  agent: null,
}

/** The type facet a row answers to. A grouped advisory answers as its members. */
export function entryType(entry: InboxV2Entry): InboxV2TypeKey | null {
  if (entry.source === "approval") return "approval"
  if (entry.source === "network") return "network"
  if (entry.source === "mission") return "mission"
  const kind = entry.inboxItem?.kind ?? entry.groupedItems?.[0]?.kind
  if (!kind) return null
  return INBOX_V2_TYPES.some((t) => t.key === kind) ? (kind as InboxV2TypeKey) : null
}

/**
 * Deadline bucket, from the row's real `timeout_at` — payload.timeout_at for a
 * waitpoint, the column for an approval. A row whose deadline is further out
 * than today answers to neither bucket, which is the truthful answer; it is
 * not silently folded into "today".
 */
export function deadlineBucket(entry: InboxV2Entry, now = Date.now()): Exclude<InboxV2DeadlineKey, "soon"> | "later" {
  if (!entry.deadlineAt) return "none"
  const at = Date.parse(entry.deadlineAt)
  if (Number.isNaN(at)) return "none"
  if (at - now <= 3_600_000) return "hour"
  const endOfDay = new Date(now)
  endOfDay.setHours(23, 59, 59, 999)
  return at <= endOfDay.getTime() ? "today" : "later"
}

export function matchesSearch(entry: InboxV2Entry, search: string): boolean {
  const q = search.trim().toLowerCase()
  if (!q) return true
  return `${entry.title} ${entry.summary} ${entry.subject} ${entry.category}`.toLowerCase().includes(q)
}

/**
 * Facet counts.
 *
 * Counted over the whole feed, which is exact once inbox-v2 has loaded every
 * page (`useInbox(..., { loadAll: true })` shows page one at once and appends
 * the rest in the background, so these converge while `loadingMore` is true;
 * the API returns no per-facet totals to use instead). The day
 * the feed becomes lazily paginated these numbers stop being counts and
 * become "counts of what happens to be downloaded" — at which point they have
 * to come from the server as a GROUP BY, the way Routines gets its bucket
 * counts. Counting a page and presenting it as a total is the failure this
 * whole filter rework is fixing; do not reintroduce it here.
 */
export function facetCounts(entries: InboxV2Entry[], now = Date.now()) {
  const type = {} as Record<InboxV2TypeKey, number>
  for (const t of INBOX_V2_TYPES) type[t.key] = 0
  const deadline: Record<InboxV2DeadlineKey, number> = { hour: 0, today: 0, none: 0, soon: 0 }
  const attention: Record<InboxAttentionKey, number> = { decision: 0, input: 0, review: 0, repair: 0 }
  let unread = 0
  for (const entry of entries) {
    const t = entryType(entry)
    if (t) type[t] += 1
    const a = entryAttention(entry)
    if (a) attention[a] += 1
    const d = deadlineBucket(entry, now)
    if (d !== "later") deadline[d] += 1
    const dueAt = entry.deadlineAt ? Date.parse(entry.deadlineAt) : NaN
    if (Number.isFinite(dueAt) && dueAt >= now && dueAt - now <= 86_400_000) deadline.soon += 1
    if (entry.unread) unread += 1
  }
  return { type, deadline, attention, unread, total: entries.length }
}

export type FacetCounts = ReturnType<typeof facetCounts>

/**
 * Facet counts for one space from the server's own, plus the entries the
 * server cannot count.
 *
 * The inbox counts endpoint counts inbox rows over the whole space — not the
 * part that happens to be downloaded — so the type, attention, deadline and
 * unread facets stay exact however much history is loaded. Approval-queue rows
 * and issue tasks are merged in by the page, never stored as inbox rows; they
 * are small, fully loaded, and counted here (`rest`, the page's entries of
 * those sources). A server without the facet maps returns null from
 * `serverFacetCounts`: the caller keeps counting its loaded entries.
 */
export function serverFacetCounts(server: InboxCounts | null, space: keyof InboxCounts["spaces"], rest: FacetCounts): FacetCounts | null {
  if (!server?.by_attention || !server.by_deadline) return null
  const type = { ...rest.type }
  for (const t of INBOX_V2_TYPES) {
    const n = server.by_kind[t.key]?.[space] ?? 0
    type[t.key] = (type[t.key] ?? 0) + n
  }
  const attention = { ...rest.attention }
  for (const key of Object.keys(attention) as InboxAttentionKey[]) attention[key] += server.by_attention[key] ?? 0
  const deadline = { ...rest.deadline }
  for (const key of Object.keys(deadline) as InboxV2DeadlineKey[]) deadline[key] += server.by_deadline[key] ?? 0
  return {
    type,
    attention,
    deadline,
    unread: rest.unread + server.unread,
    total: rest.total + server.spaces[space],
  }
}

/**
 * Archiving is not deciding.
 *
 * History holds both — the PRD says so — but they are not the same thing, and
 * listing six archived curator advisories under a heading that reads "Decision
 * records" tells the reader six decisions were made. They were one click on
 * "Archive 6 updates". Splitting them keeps the receipt list honest and stops
 * the noise burying the decisions it sits next to.
 */
const NOT_A_DECISION = new Set([
  // cleared by a person, but not a decision on the request
  "archived", "dismissed",
  // settled by the system with nobody looking: the escalation expiry sweep
  // (escalation_lifecycle.go), the waitpoint timeout sweeps and
  // CancelWaitpointsForRun (pipeline/waitpoints.go), and the credential
  // name-match auto-resolve — which writes "approve" with resolved_by=system
  // and whose own comment calls it "a spurious approval in the audit trail".
  "expired", "timed_out", "cancelled",
  // The approvals queue spells its own sweep differently — harbormaster's
  // vocabulary is pending/approved/denied/timeout/cancelled, so "timeout"
  // here is not a duplicate of "timed_out" above. Both entry sources feed
  // this one set, and neither spelling is a decision.
  "timeout",
])

export function isArchivedNotDecided(entry: InboxV2Entry): boolean {
  if (entry.outcome && NOT_A_DECISION.has(entry.outcome)) return true
  // A decision has a decider. The auto-resolve paths leave the decider empty,
  // which is the only thing that separates "the system gave up on it" from
  // "somebody approved it" when the action string is the same word.
  //
  // Both fields, because the two entry sources are disjoint: inboxEntry sets
  // `inboxItem` and approvalEntry sets `approval`, never both. Reading only
  // the inbox one meant every decided approval had no decider to find and the
  // explorer filed the whole approval history under Archived — the exact
  // mislabelling the comment above this set is about, just from the other
  // source.
  const decided = entry.inboxItem?.resolved_by_user_id ?? entry.approval?.decided_by ?? (entry.networkRequest?.approved_at ? "approved" : undefined)
  return Boolean(entry.outcome) && !decided
}

export function filterEntries(
  entries: InboxV2Entry[],
  filters: InboxV2Filters,
  now = Date.now(),
): InboxV2Entry[] {
  return entries.filter((entry) => {
    if (filters.unreadOnly && !entry.unread) return false
    if (filters.type && entryType(entry) !== filters.type) return false
    if (filters.attention && entryAttention(entry) !== filters.attention) return false
    if (filters.deadline === "soon") {
      const dueAt = entry.deadlineAt ? Date.parse(entry.deadlineAt) : NaN
      if (!Number.isFinite(dueAt) || dueAt < now || dueAt - now > 86_400_000) return false
    } else if (filters.deadline && deadlineBucket(entry, now) !== filters.deadline) return false
    if (filters.crew && entryCrewId(entry) !== filters.crew) return false
    return matchesSearch(entry, filters.search)
  })
}

export function sortEntries(entries: InboxV2Entry[]): InboxV2Entry[] {
  return [...entries].sort((a, b) => {
    const aRank = actionRank(a)
    const bRank = actionRank(b)
    if (aRank !== bRank) return aRank - bRank
    if (a.actionable && b.actionable) {
      const ad = a.deadlineAt ? Date.parse(a.deadlineAt) : Number.POSITIVE_INFINITY
      const bd = b.deadlineAt ? Date.parse(b.deadlineAt) : Number.POSITIVE_INFINITY
      if (ad !== bd) return ad - bd
    }
    return Date.parse(b.createdAt) - Date.parse(a.createdAt)
  })
}

/** "12m ago" → "12m": a row has room for the figure, not the sentence. */
export function ageLabel(iso: string): string {
  return since(iso).replace(/ ago$/, "")
}

/**
 * The panel's View › Sort (Harbor 2). Urgency is the inbox's own order —
 * decisions with a deadline first, nearest first, undated after them, updates
 * last — so it is the default. Crew groups by the crew name the row shows
 * (the caller resolves it; rows without a crew sort last) and keeps urgency
 * inside a crew.
 */
export type InboxSort = "urgency" | "newest" | "crew"

export const INBOX_SORTS: { key: InboxSort; label: string }[] = [
  { key: "urgency", label: "Urgency (expires first)" },
  { key: "newest", label: "Newest" },
  { key: "crew", label: "Crew" },
]

export function sortInboxEntries(
  entries: InboxV2Entry[],
  sort: InboxSort,
  crewName: (entry: InboxV2Entry) => string = () => "",
): InboxV2Entry[] {
  if (sort === "newest") return [...entries].sort((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt))
  const urgent = sortEntries(entries)
  if (sort === "urgency") return urgent
  const rank = new Map(urgent.map((entry, index) => [entry.key, index]))
  return urgent.sort((a, b) => {
    const ac = crewName(a)
    const bc = crewName(b)
    if (ac !== bc) {
      if (!ac) return 1
      if (!bc) return -1
      return ac.localeCompare(bc)
    }
    return (rank.get(a.key) ?? 0) - (rank.get(b.key) ?? 0)
  })
}

/* --------------------------------------------------------------- attention */

/**
 * What a row asks of a person, in the four words the bell and the panel both
 * filter by. The server writes it (`attention_class`, §12) on the kinds that
 * adopted the contract; the rest are classed by their kind so the facet does
 * not silently drop them. A row that asks nothing (an update, a resolved
 * record) has no class.
 */
export type InboxAttentionKey = "decision" | "input" | "review" | "repair"

export const INBOX_ATTENTION: { key: InboxAttentionKey; label: string; hint: string; tone: EntryKindPill["tone"] }[] = [
  { key: "decision", label: "Decision", hint: "Approve or deny", tone: "warn" },
  { key: "input", label: "Input needed", hint: "Agents wait for an answer", tone: "blue" },
  { key: "review", label: "Review", hint: "Proposals and finished work", tone: "purple" },
  { key: "repair", label: "Repair", hint: "Something broke", tone: "danger" },
]

export function entryAttention(entry: InboxV2Entry): InboxAttentionKey | null {
  if (entry.historical) return null
  if (entry.source === "approval") return "decision"
  if (entry.source === "network") return entry.actionable ? "decision" : null
  if (entry.source === "mission") return entry.task?.needs_review ? "review" : "repair"
  const item = entry.inboxItem ?? entry.groupedItems?.[0]
  if (!item || item.state === "resolved") return null
  if (item.attention_class) return item.attention_class
  switch (item.kind) {
    case "waitpoint": return "decision"
    case "run_needs_human": return "input"
    case "memory_consolidation": return "review"
    case "failed_run":
    case "schedule_missed":
    case "schedule_circuit_breaker_tripped":
    case "webhook_fire_failed":
    case "automation_enqueue_failed":
      return "repair"
    case "escalation": {
      if (!isActionableInboxItem(item)) return null
      const sub = payloadString(item, "kind")
      if (sub === "skill_proposal" || sub === "routine_proposal") return "review"
      const type = payloadString(item, "escalation_type")
      if (type === "TEXT" || type === "CREDENTIAL") return "input"
      return "decision"
    }
  }
  return null
}

/** A schedule can be acted on, but it does not block a person or agent. */
export function needsHumanDecision(entry: InboxV2Entry): boolean {
  if (!entry.actionable) return false
  if (entry.source === "inbox") return Boolean(entry.inboxItem && isBlockingInboxItem(entry.inboxItem))
  return entry.source === "approval" || entry.source === "mission" || entry.source === "network"
}

function actionRank(entry: InboxV2Entry): number {
  if (!entry.actionable) return 3
  if (needsHumanDecision(entry) && entry.deadlineAt) return 0
  return needsHumanDecision(entry) ? 1 : 2
}

export function filterAndSortEntries(
  entries: InboxV2Entry[],
  filters: InboxV2Filters,
  now = Date.now(),
): InboxV2Entry[] {
  return sortEntries(filterEntries(entries, filters, now))
}

/* ------------------------------------------------------------- row anatomy */

/**
 * What a row IS, as a word and a tone (README §2: a pill is a dot and a word,
 * never a colour alone). The server's kind vocabulary is engine-shaped —
 * "waitpoint", "escalation" — and an escalation is three different asks
 * depending on its type; this is the client-facing name for each.
 */
export interface EntryKindPill {
  label: string
  tone: "success" | "blue" | "warn" | "danger" | "muted" | "purple"
}

export function entryKindPill(entry: InboxV2Entry): EntryKindPill {
  if (entry.source === "approval") {
    return entry.approval?.kind === "ephemeral_hire"
      ? { label: "Hire", tone: "blue" }
      : { label: "Approval", tone: "blue" }
  }
  if (entry.source === "mission") {
    return entry.task?.needs_review ? { label: "Review", tone: "warn" } : { label: "Task", tone: "danger" }
  }
  if (entry.source === "network") return { label: "Site access", tone: "warn" }
  if (entry.source === "group") return { label: "System", tone: "muted" }
  const item = entry.inboxItem
  if (!item) return { label: "Update", tone: "muted" }
  switch (item.kind) {
    case "waitpoint":
      return payloadString(item, "kind") === "hire" ? { label: "Hire", tone: "blue" } : { label: "Approval", tone: "blue" }
    case "escalation": {
      const sub = payloadString(item, "kind")
      if (sub === "skill_proposal") return { label: "Skill proposal", tone: "purple" }
      if (sub === "routine_proposal") return { label: "Routine proposal", tone: "purple" }
      if (item.payload?.request_type === "access") return { label: "Access request", tone: "warn" }
      switch (payloadString(item, "escalation_type")) {
        case "LINK": return { label: "Link", tone: "blue" }
        case "CREDENTIAL": return { label: "Credential", tone: "warn" }
        case "TEXT": return { label: "Question", tone: "warn" }
      }
      return { label: "Notice", tone: "muted" }
    }
    case "failed_run": return { label: "Failed run", tone: "danger" }
    case "schedule_missed": return { label: "Missed run", tone: "blue" }
    case "schedule_circuit_breaker_tripped": return { label: "Paused schedule", tone: "warn" }
    case "memory_consolidation": return { label: "Memory proposal", tone: "purple" }
    // B6's NEEDS_HUMAN card (#2349) and the a4 trigger-failure kinds were
    // written by the server long before the pill knew them, so they read as
    // a generic "Update" — the one word that says nothing about an ask.
    case "run_needs_human": return { label: "Needs a human", tone: "warn" }
    case "webhook_fire_failed": return { label: "Webhook failed", tone: "danger" }
    case "automation_enqueue_failed": return { label: "Automation failed", tone: "danger" }
    case "message":
      if (payloadString(item, "chat_url")) return { label: "Reply", tone: "blue" }
      if (payloadString(item, "issue_identifier")) return { label: "Issue", tone: "blue" }
      return { label: "Update", tone: "muted" }
  }
  return { label: "Update", tone: "muted" }
}

/**
 * The row's title, without the server's prefix.
 *
 * `escalation_handler.go` titles every escalation "Agent escalation: <reason>"
 * — a 130px prefix that says nothing the kind pill does not, and it is the
 * reason ("Need the Grafana …") that gets truncated off a 340px column. The
 * payload carries the reason whole; the prefix is stripped when it is there.
 */
const ESCALATION_TITLE_PREFIX = /^agent escalation:\s*/i

export function entryTitle(entry: InboxV2Entry): string {
  const item = entry.inboxItem
  if (item?.kind === "escalation") {
    const reason = payloadString(item, "reason")
    if (ESCALATION_TITLE_PREFIX.test(item.title)) return reason || item.title.replace(ESCALATION_TITLE_PREFIX, "")
  }
  return entry.title
}

/**
 * The verb on the row — what pressing it will let the person do (README §1:
 * every row that needs someone carries a verb, never a bare chevron).
 */
export function entryVerb(entry: InboxV2Entry): string {
  if (!entry.actionable) return entry.historical ? "Record" : "Open"
  if (entry.source === "approval") return "Approve"
  if (entry.source === "network") return "Allow"
  if (entry.source === "mission") return "Review"
  const item = entry.inboxItem
  if (!item) return "Open"
  switch (item.kind) {
    case "waitpoint": return "Approve"
    case "escalation": {
      const sub = payloadString(item, "kind")
      if (sub === "skill_proposal" || sub === "routine_proposal") return "Review"
      switch (payloadString(item, "escalation_type")) {
        case "LINK": return "Review"
        case "CREDENTIAL": return "Grant"
        default: return "Answer"
      }
    }
    case "failed_run": return "Retry"
    case "schedule_missed": return "Run now"
    case "schedule_circuit_breaker_tripped": return "Re-enable"
    case "memory_consolidation": return "Review"
  }
  return "Open"
}

/** The crew a row belongs to, by id, when any source names one. */
export function entryCrewId(entry: InboxV2Entry): string | null {
  if (entry.source === "approval") return entry.approval?.crew_id ?? null
  if (entry.source === "network") return entry.networkRequest?.crew_id ?? null
  if (entry.source === "mission") return entry.mission?.crew_id ?? null
  const item = entry.inboxItem ?? entry.groupedItems?.[0]
  if (!item) return null
  return payloadString(item, "invoking_crew_id") || payloadString(item, "crew_id") || null
}

/**
 * The agent behind a row, as the slug the roster is keyed by. Escalations
 * put the agent's SLUG in sender_name; hire waitpoints put the hired agent's
 * display name in payload.agent_name (which is not on the roster yet), so
 * both are offered and the caller resolves what it can.
 */
export function entryAgentRef(entry: InboxV2Entry): { slug: string | null; id: string | null; label: string } {
  if (entry.source === "approval") {
    // The queue names the agent by ID and `requested_by` is often a user id
    // or empty; the label falls back to "Agent" rather than to a cuid.
    const id = entry.approval?.agent_id ?? null
    const label = entry.approval?.requested_by && !looksLikeId(entry.approval.requested_by) ? entry.approval.requested_by : "Agent"
    return { slug: null, id, label }
  }
  if (entry.source === "network") return { slug: entry.networkRequest?.agent_slug || null, id: null, label: entry.subject }
  const item = entry.inboxItem
  if (!item) return { slug: null, id: null, label: entry.subject }
  const slug = payloadString(item, "agent_slug") || (item.sender_type === "agent" ? item.sender_name ?? null : null)
  return { slug: slug || null, id: payloadString(item, "agent_id") || null, label: entry.subject }
}

/** A cuid-shaped string is an identifier, never a name to print. */
export function looksLikeId(value: string): boolean {
  return /^(c[a-z0-9]{20,}|ap_[0-9a-f]{12,}|[0-9a-f-]{32,})$/i.test(value)
}

/**
 * A row's outcome as a status the shared pill knows. The two sources spell
 * the same decision differently (inbox `approve` / `reject`, queue
 * `approved` / `denied`, sweeps `expired` / `timeout` / `cancelled`), and the
 * explorer used to print whichever word it got.
 */
export function outcomeStatus(outcome: string | null | undefined): string | null {
  if (!outcome) return null
  switch (outcome.toLowerCase()) {
    case "approve": case "approved": return "APPROVED"
    case "reject": case "rejected": return "REJECTED"
    case "deny": case "denied": return "DENIED"
    case "cancel": case "cancelled": return "CANCELLED"
    case "expired": case "timeout": case "timed_out": return "EXPIRED"
    case "archived": return "ARCHIVED"
    case "dismissed": return "DISMISSED"
    case "retried": return "RETRIED"
    case "ran": return "RAN"
    case "reenabled": return "RE_ENABLED"
    case "resolved": return "RESOLVED"
    default: return outcome
  }
}

/** The end of the caller's local day, for the server's deadline buckets (it does not know our time zone). */
export function endOfLocalDay(now = new Date()): string {
  const end = new Date(now)
  end.setHours(23, 59, 59, 999)
  return end.toISOString()
}
