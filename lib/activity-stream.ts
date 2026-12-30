// Pure helpers behind /activity — the merged activity stream.
//
// The journal already IS the merged feed: `/api/v1/journal` carries runs,
// issues, approvals, keeper decisions, cost and memory as one typed,
// cursor-paginated, full-text-searchable table, and every row already holds
// crew_id / agent_id / mission_id / trace_id. Nothing here fetches; this
// module only classifies and shapes what comes back, so it stays testable
// without a DOM or a server.
//
// Colour NEVER appears as a literal. Each source names a token from
// globals.css and the component resolves it — the palette is owned there,
// and a hex here would fork it silently.

import type { JournalEntry } from "@/lib/types/journal"

/* ------------------------------------------------------------------ *
 *  Sources — the facet a person actually thinks in
 * ------------------------------------------------------------------ */

export type ActivitySource =
  | "run"
  | "routine"
  | "issue"
  | "human"
  | "security"
  | "cost"
  | "memory"
  | "comms"
  | "system"

export interface ActivitySourceMeta {
  key: ActivitySource
  label: string
  /** Short line for the filter tooltip — what lands in this bucket. */
  hint: string
  /** globals.css custom property. Never a literal colour. */
  token: string
  /** Entry types this source owns. Sent verbatim as `entry_type=` filter. */
  types: string[]
}

// `human` is deliberately split out of `security`: an approval REQUEST is
// something waiting on a person, a decision is a record of what happened.
// Folding them together is what makes an inbox feel like a log.
export const ACTIVITY_SOURCES: ActivitySourceMeta[] = [
  {
    key: "run",
    label: "Runs",
    hint: "Agent executions and the commands they ran",
    token: "--info",
    types: [
      "run.started",
      "run.completed",
      "run.failed",
      "run.cancelled",
      "run.recovered_stop",
      "run.timeout",
      "exec.command",
      "exec.output_chunk",
      "run.agent_span",
      "agent.error",
      // Provenance of the CLI session the run happened inside. It belongs
      // beside the run it describes, not under System: "this run started
      // without crewship-memory" is a fact about that run.
      "run.session_init",
      "run.mcp_environment",
      // Dispatch decisions from the durable work ledger. They belong beside
      // the run they produced: "why did this start 40s late" and "who lost
      // the lease" are questions about that run, not about the system.
      "work.accepted",
      "work.claimed",
      "work.needs_reconciliation",
      "work.lease_lost",
    ],
  },
  {
    key: "routine",
    label: "Routines",
    hint: "Scheduled and triggered routine runs, step by step",
    token: "--notice",
    types: [
      "pipeline.published",
      "pipeline.run.started",
      "pipeline.run.completed",
      "pipeline.run.failed",
      "pipeline.dry_run",
      "pipeline.runs_swept",
      "pipeline.step.started",
      "pipeline.step.completed",
      "pipeline.step.failed",
      "pipeline.step.skipped",
      "pipeline.step.retrying",
      "pipeline.step.container_ready",
      "pipeline.step.agent_wait",
      "pipeline.step.validation_failed",
      "pipeline.schedule.circuit_breaker_tripped",
      "pipeline.schedule.missed_occurrences",
      "pipeline.webhook.fire_failed",
      // An automation exists to fire a routine, so a person asking "why
      // did my routine not run" looks here — not under System.
      "automation.throttled",
      "automation.depth_exceeded",
      "automation.enqueue_failed",
    ],
  },
  {
    key: "issue",
    label: "Issues",
    hint: "Board activity — status, comments, mentions, assignments",
    token: "--purple",
    types: [
      "mission.created",
      "mission.assigned",
      "mission.status_change",
      "mission.comment",
      "agent.mentioned",
      "assignment.created",
      "assignment.running",
      "assignment.completed",
      "assignment.failed",
      "assignment.refused",
      "assignment.cancelled",
      "assignment.hard_stopped",
      "crew.action",
      "task.delegated",
    ],
  },
  {
    key: "human",
    label: "Waiting on you",
    hint: "Approvals, escalations and keeper requests that block work",
    token: "--warn",
    types: ["approval.requested", "peer.escalation", "keeper.request"],
  },
  {
    key: "security",
    label: "Security",
    hint: "Decisions and guardrail blocks — the record, not the ask",
    token: "--destructive",
    types: [
      "keeper.decision",
      "guardrail.input_blocked",
      "guardrail.output_blocked",
      "approval.granted",
      "approval.denied",
      "approval.timeout",
      "approval.cancelled",
      // Backend-hidden privacy evidence, never a new human request.
      "approval.source_retired",
      "escalation.source_classified",
      // A trust grant is a standing decision — "approve this gate for me from
      // now on" — so it belongs with the one-off approvals rather than in a
      // group of its own. Reading them together is the point: a filter that
      // showed the decisions but not the standing permission behind them would
      // hide why later runs stopped asking.
      "approval.trust_granted",
      "approval.trust_revoked",
      // Keeper's rolling-reward window: the rule that retuned itself, and
      // the operator who wiped the evidence it tuned against.
      "keeper.rule_auto_tuned",
      "approval.auto_tuning_reset",
      "credential.revealed",
      "credential.lease_issued",
      "credential.reveal_policy_changed",
      "credential.sensitivity_lowered",
      "credential.auto_assign_empty",
      "credential.auto_assign_failed",
      "audit.entity_created",
      "audit.entity_updated",
      "audit.entity_deleted",
      "audit.entity_restored",
      "invitation.created",
      "invitation.reissued",
      "invitation.revoked",
      "invitation.accepted",
    "member.access_changed",
    "member.owner_created",
    "member.capabilities_changed",
    "member.added",
    "crew.member_changed",
    "member.role_changed",
    "member.removed",
    "workspace.deleted",
    ],
  },
  {
    key: "cost",
    label: "Cost",
    hint: "Model calls, spend and budget thresholds",
    token: "--gold",
    types: ["llm.call", "llm.cache_hit", "cost.incurred", "budget.exceeded", "budget.warning"],
  },
  {
    key: "memory",
    label: "Memory & skills",
    hint: "Writes, consolidation, summaries and skill lifecycle",
    token: "--success",
    types: [
      "memory.updated",
      "memory.consolidated",
      "summary.generated",
      "memory.searched",
      "memory.config_updated",
      "memory.consolidation_proposed",
      "memory.versions_swept",
      "memory.write_rejected",
      "memory.write_verifier_blocked",
      "memory.skill_proposed",
      "memory.skill_approved",
      "memory.skill_rejected",
      "memory.priority_changed",
      "skill.invoked",
      "skill.assigned",
      "skill.unassigned",
      "skill.imported",
      "skill.deleted",
      "skill.locked",
      "skill.unlocked",
      "skill.write_blocked",
      "skill.archived",
      "skill.restored",
    ],
  },
  {
    key: "comms",
    label: "Messages",
    hint: "Peer conversation, broadcasts and outbound notifications",
    token: "--notice",
    types: [
      "peer.conversation",
      "message.broadcast",
      "notification.delivered",
      "notification.failed",
      "notification.dropped",
      "chat.user_message",
      "chat.agent_response",
      "conversation.compacted",
    ],
  },
  {
    key: "system",
    label: "System",
    hint: "Container, network, checkpoints, hooks, eval and migrations",
    token: "--muted-foreground",
    types: [
      "network.port_opened",
      "network.port_closed",
      "network.egress",
      "file.written",
      "container.metrics",
      "container.snapshot",
      "agent.status_change",
      "checkpoint.created",
      "checkpoint.restored",
      "fork.created",
      "backup.chain_resigned",
      "hook.fired",
      "hook.blocked",
      "hook.dispatch_error",
      "eval.run_started",
      "eval.metric",
      "eval.regression_detected",
      "system.compaction",
      "system.migration",
      "system.hook_toggled",
      "system.consolidation_triggered",
      "system.consolidation_completed",
      "provisioning.queued",
      "provisioning.building",
      "provisioning.step",
      "provisioning.complete",
      "provisioning.failed",
      "provisioning.build_failed",
      "sidecar.stale",
      "sidecar.recreated",
      "image.stale",
      // Pages (docs/specs/pages.md §5, §7.1b) — no dedicated facet yet, so
      // they land here explicitly rather than through the unclaimed
      // fallback the backend-parity ratchet test forbids.
      "page.produce_denied",
      "page.panel.updated",
      "page.grant_added",
      "page.grant_removed",
      "page.folder_changed",
      "page.folder_membership_changed",
      "page.folder_acl_changed",
      "page.folder_agent_access_changed",
      "page.panel.stale",
      "page.panel.recovered",
      "page.wake.fired",
      "page.action.dispatched",
      "page.spec.changed",
      // The ways a page leaves the product: a public link, a view against
      // one, and a webhook credential that writes a panel from outside.
      "artifact.mooring_created",
      "artifact.mooring_committed",
      "artifact.sheet_read",
      "craft.agent_tool",
      "artifact.mooring_mandate_admitted",
      "artifact.mooring_mandate_revoked",
      "artifact.project_shared",
      "artifact.client_access_changed",
      "artifact.content_access_changed",
      "artifact.library_published",
      "artifact.library_pinned",
      "artifact.run_capability_withheld",
      "artifact.run_capability_lost",
      "craft.native_preview_shared",
      "artifact.orphaned_workbook_deleted",
      "artifact.private_output_published",
      "artifact.returned_to_private",
      "page.published",
      "page.link_revoked",
      "page.public_view",
      "page.webhook_issued",
      "page.webhook_revoked",
      "page.rule_held",
      "page.rule_approved",
      "page.agent_call_refused",
      "page.owner_transferred",
      // Workspace plumbing with no facet of its own.
      "onboarding.proposal_applied",
      "agent.caller_unproven",
      "policy.changed",
      "queue.sweeper_pumped",
    ],
  },
]

const SOURCE_BY_TYPE: ReadonlyMap<string, ActivitySource> = new Map(
  ACTIVITY_SOURCES.flatMap((s) => s.types.map((t) => [t, s.key] as const)),
)

/** Which facet an entry type belongs to. Unknown types stay visible under System. */
export function activitySource(entryType: string): ActivitySource {
  return SOURCE_BY_TYPE.get(entryType) ?? "system"
}

export function sourceEntryTypes(key: ActivitySource): string[] {
  return ACTIVITY_SOURCES.find((s) => s.key === key)?.types ?? []
}

export function sourceMeta(key: ActivitySource): ActivitySourceMeta {
  // The map is exhaustive over the union, so the fallback is unreachable —
  // it exists so callers never have to handle undefined.
  return ACTIVITY_SOURCES.find((s) => s.key === key) ?? ACTIVITY_SOURCES[ACTIVITY_SOURCES.length - 1]
}

/* ------------------------------------------------------------------ *
 *  Time buckets
 * ------------------------------------------------------------------ */

export type TimeBucket = "now" | "hour" | "today" | "yesterday" | "earlier"

export const TIME_BUCKET_ORDER: TimeBucket[] = ["now", "hour", "today", "yesterday", "earlier"]

export const TIME_BUCKET_LABEL: Record<TimeBucket, string> = {
  now: "Right now",
  hour: "Past hour",
  today: "Earlier today",
  yesterday: "Yesterday",
  earlier: "Earlier",
}

const MINUTE = 60_000
const HOUR = 60 * MINUTE

function localDayIndex(d: Date): number {
  // Days since epoch in the VIEWER's timezone. Calendar arithmetic, not
  // millisecond arithmetic: "yesterday" is a date boundary, and a UTC diff
  // would call 23:50 and 00:10 a day apart only sometimes.
  return Math.floor((d.getTime() - d.getTimezoneOffset() * MINUTE) / 86_400_000)
}

export function timeBucket(ts: string, now: Date = new Date()): TimeBucket {
  const t = new Date(ts)
  if (Number.isNaN(t.getTime())) return "earlier"

  const age = now.getTime() - t.getTime()
  // Negative age is clock skew between an agent container and the host, not
  // a future event — it belongs at the top of the feed, not silently at the
  // bottom.
  if (age <= MINUTE) return "now"
  if (age <= HOUR) return "hour"

  const dayDelta = localDayIndex(now) - localDayIndex(t)
  if (dayDelta <= 0) return "today"
  if (dayDelta === 1) return "yesterday"
  return "earlier"
}

export interface ActivityGroup {
  bucket: TimeBucket
  label: string
  entries: JournalEntry[]
}

/** Groups a newest-first feed into time buckets, dropping the empty ones. */
export function groupIntoBuckets(entries: JournalEntry[], now: Date = new Date()): ActivityGroup[] {
  const byBucket = new Map<TimeBucket, JournalEntry[]>()
  for (const e of entries) {
    const b = timeBucket(e.ts, now)
    const list = byBucket.get(b)
    if (list) list.push(e)
    else byBucket.set(b, [e])
  }
  return TIME_BUCKET_ORDER.filter((b) => byBucket.has(b)).map((bucket) => ({
    bucket,
    label: TIME_BUCKET_LABEL[bucket],
    entries: byBucket.get(bucket) ?? [],
  }))
}

/* ------------------------------------------------------------------ *
 *  Correlation spine
 * ------------------------------------------------------------------ */

export type SpineKind = "issue" | "routine" | "run" | "step"

export interface SpineLink {
  kind: SpineKind
  /** What the row shows. */
  label: string
  /** What a click filters on. */
  id: string
}

/** Labels the caller has already resolved, keyed by id. */
export interface SpineLabels {
  issues?: Record<string, string>
  routines?: Record<string, string>
}

function readString(entry: JournalEntry, key: string): string | undefined {
  // payload first, refs second — a handler that sets both means the payload
  // is the specific one. Anything non-string is dropped rather than coerced;
  // String({}) renders "[object Object]" into the UI.
  const fromPayload = entry.payload?.[key]
  if (typeof fromPayload === "string" && fromPayload !== "") return fromPayload
  const fromRefs = entry.refs?.[key]
  if (typeof fromRefs === "string" && fromRefs !== "") return fromRefs
  return undefined
}

/** Compact stand-in for an id we have no name for yet. */
export function shortId(id: string): string {
  return `#${id.slice(-5)}`
}

/**
 * The chain an entry sits in: issue › routine › run › step.
 *
 * This is the whole point of the surface — every row is a place to go up or
 * down the chain, not just a sentence about something that happened. Links
 * are emitted only for ids the entry actually carries, so a row never shows
 * a dead breadcrumb.
 */
export function buildSpine(entry: JournalEntry, labels: SpineLabels = {}): SpineLink[] {
  const out: SpineLink[] = []

  if (entry.mission_id) {
    out.push({
      kind: "issue",
      label: labels.issues?.[entry.mission_id] ?? shortId(entry.mission_id),
      id: entry.mission_id,
    })
  }

  const routine = readString(entry, "pipeline_slug") ?? readString(entry, "routine_slug")
  if (routine) {
    out.push({ kind: "routine", label: labels.routines?.[routine] ?? routine, id: routine })
  }

  const runID = readString(entry, "run_id")
  if (runID) out.push({ kind: "run", label: shortId(runID), id: runID })

  const step = readString(entry, "step_id") ?? readString(entry, "step")
  if (step) out.push({ kind: "step", label: step, id: step })

  return out
}

/* ------------------------------------------------------------------ *
 *  Presentation primitives
 * ------------------------------------------------------------------ */

export type SeverityTone = "default" | "blue" | "warn" | "destructive"

/** Backend severity → the shared DetailTone vocabulary in components/ui/detail. */
export function severityTone(severity: string): SeverityTone {
  switch (severity) {
    case "error":
      return "destructive"
    case "warn":
      return "warn"
    case "notice":
      return "blue"
    default:
      return "default"
  }
}

/**
 * Duration for a right-aligned tabular column: always short, never wraps,
 * and an em dash when there is nothing to show — a blank cell reads as a
 * rendering bug.
 */
export function formatDurationMs(ms: number | undefined | null): string {
  if (ms == null || !Number.isFinite(ms) || ms < 0) return "—"
  if (ms < 1_000) return `${Math.round(ms)}ms`
  if (ms < 60_000) return `${(ms / 1_000).toFixed(1)}s`
  if (ms < 3_600_000) {
    const m = Math.floor(ms / 60_000)
    const s = Math.floor((ms % 60_000) / 1_000)
    return `${m}m ${String(s).padStart(2, "0")}s`
  }
  const h = Math.floor(ms / 3_600_000)
  const m = Math.floor((ms % 3_600_000) / 60_000)
  return `${h}h ${String(m).padStart(2, "0")}m`
}

/** Duration carried on an entry, wherever the emitting handler put it. */
export function entryDurationMs(entry: JournalEntry): number | undefined {
  for (const key of ["duration_ms", "elapsed_ms", "took_ms"]) {
    const v = entry.payload?.[key] ?? entry.refs?.[key]
    if (typeof v === "number" && Number.isFinite(v)) return v
  }
  return undefined
}

/** Cost carried on an entry — cost rows are why the spend column exists. */
export function entryCostUSD(entry: JournalEntry): number | undefined {
  const v = entry.payload?.["cost_usd"] ?? entry.refs?.["cost_usd"]
  return typeof v === "number" && Number.isFinite(v) ? v : undefined
}

/* ------------------------------------------------------------------ *
 *  Overview shaping
 *
 *  The Activity page answers "what is happening and where do I look",
 *  which is a different question from the journal's "what exactly was
 *  written". These helpers shape the same rows into the handful of
 *  numbers and series the overview cards read.
 * ------------------------------------------------------------------ */

export type ActivityScope = "active" | "waiting" | "failed" | "done" | "stopped"

export interface ActivityScopeMeta {
  key: ActivityScope
  label: string
  token: string
}

export const ACTIVITY_SCOPES: ActivityScopeMeta[] = [
  { key: "active", label: "Running now", token: "--info" },
  { key: "waiting", label: "Waiting on you", token: "--warn" },
  { key: "failed", label: "Failed", token: "--destructive" },
  { key: "done", label: "Completed", token: "--success" },
  { key: "stopped", label: "Stopped", token: "--muted-foreground" },
]

/** Entry types that mean an agent is mid-flight. */
export const ACTIVE_ENTRY_TYPES = ["run.started", "assignment.running"]

const ACTIVE_SET = new Set(ACTIVE_ENTRY_TYPES)

/**
 * Entry types that mean somebody stopped the work (#2981). Not "done" — it did
 * not finish — and not a failure: nothing broke. The run's own terminal write
 * always emits `run.cancelled`, so the feed has one row to show per stop.
 */
export const STOPPED_ENTRY_TYPES = ["run.cancelled", "assignment.cancelled"]

const STOPPED_SET = new Set(STOPPED_ENTRY_TYPES)

/* ------------------------------------------------------------------ *
 *  Asks — what is still waiting on a person, as opposed to what once was
 *
 *  The journal is an EVENT LOG. An `approval.requested` row stays in it
 *  after the approval was granted, and `peer.escalation` is emitted for
 *  BOTH the ask (escalation_handler.go:287, `state: "pending"`) and every
 *  way it can end — `resolved` (escalation_handler.go:658,
 *  escalation_autoresolve.go:179), `expired` (escalation_lifecycle.go:359)
 *  and `cancelled` (:633). So "is this row of a human-source type" answers
 *  "was somebody asked", never "is somebody still being asked" — and on
 *  an instance that works, most asks have been answered.
 *
 *  This vocabulary lives here rather than in activity-overview because
 *  `scopeOf` is the shared classifier the rail, the feed and the scope
 *  facets all read; the overview re-exports it so nothing joins twice
 *  with two sets of rules.
 * ------------------------------------------------------------------ */

export type AskKind = "approval" | "escalation" | "keeper"

export interface AskRef {
  kind: AskKind
  id: string
}

function idFrom(entry: JournalEntry, ...keys: string[]): string | undefined {
  for (const k of keys) {
    const v = entry.refs?.[k] ?? entry.payload?.[k]
    if (typeof v === "string" && v !== "") return v
  }
  return undefined
}

/**
 * Every `payload.state` an escalation is DEAD in — four states across the
 * five Go emit sites that write one:
 *
 *   pending    escalation_handler.go:287    — the ask itself
 *   resolved   escalation_handler.go:658    — a person answered
 *              escalation_autoresolve.go:179 — the system answered
 *   expired    escalation_lifecycle.go:359  — the deadline answered
 *   cancelled  escalation_lifecycle.go:633  — an operator withdrew it
 *
 * Listed explicitly rather than as `state !== "pending"` so that a future
 * non-terminal state (say `escalated_further`) does not silently retire a
 * question nobody has answered. A backend-parity test discovers every
 * internal/api file that emits `journal.EntryPeerEscalation` — it does not
 * take the list above on trust — and fails when a state appears there that
 * this set has never heard of.
 */
export const ESCALATION_TERMINAL_STATES: readonly string[] = ["resolved", "expired", "cancelled"]

const ESCALATION_TERMINAL_SET = new Set(ESCALATION_TERMINAL_STATES)

/**
 * True once an escalation row carries a terminal state.
 *
 * Recognising only `resolved` was a double miss (#2036): an expired or
 * cancelled row registered as a fresh ask through `askRef` AND failed to
 * close its own `pending` row through `answerRef`, so one dead escalation
 * left two permanent "Waiting on you" entries.
 */
function escalationIsTerminal(entry: JournalEntry): boolean {
  const state = entry.payload?.["state"]
  return typeof state === "string" && ESCALATION_TERMINAL_SET.has(state)
}

/**
 * The ask an entry IS, or null.
 *
 * Three things block a person, and each names its id on both the ask and the
 * answer, so the two can be joined:
 *
 *   approval.requested   refs.approval_id        (harbormaster/store_mutate.go:83)
 *   keeper.request       refs.keeper_request_id  (api/keeper_request.go:235)
 *   peer.escalation      refs.escalation_id      (api/escalation_handler.go:289)
 */
export function askRef(entry: JournalEntry): AskRef | null {
  switch (entry.entry_type) {
    case "approval.requested":
      return { kind: "approval", id: idFrom(entry, "approval_id") ?? "" }
    case "keeper.request":
      return { kind: "keeper", id: idFrom(entry, "keeper_request_id", "request_id") ?? "" }
    case "peer.escalation":
      if (escalationIsTerminal(entry)) return null
      return { kind: "escalation", id: idFrom(entry, "escalation_id") ?? "" }
    default:
      return null
  }
}

/**
 * The ask an entry CLOSES, or null.
 *
 * Approvals and keeper requests are closed by a different entry_type;
 * escalations are closed by their own type carrying a terminal state —
 * whether a person did it (escalation_handler.go:658), the system did
 * (escalation_autoresolve.go:179), the deadline did
 * (escalation_lifecycle.go:359) or an operator withdrew it (:633).
 */
export function answerRef(entry: JournalEntry): AskRef | null {
  switch (entry.entry_type) {
    case "approval.granted":
    case "approval.denied":
    case "approval.cancelled":
    case "approval.timeout":
      return { kind: "approval", id: idFrom(entry, "approval_id") ?? "" }
    case "keeper.decision":
      return { kind: "keeper", id: idFrom(entry, "keeper_request_id", "request_id") ?? "" }
    case "peer.escalation":
      if (!escalationIsTerminal(entry)) return null
      return { kind: "escalation", id: idFrom(entry, "escalation_id") ?? "" }
    default:
      return null
  }
}

/**
 * The entry types that CLOSE an ask and are not already ask-shaped.
 *
 * `peer.escalation` is deliberately absent: it is both the ask and its own
 * answer, so it already arrives with `sourceEntryTypes("human")`. Every
 * other type here is filed under a different facet (Security), which is
 * exactly why a query for the human facet alone cannot see it.
 */
export const ANSWER_ENTRY_TYPES: readonly string[] = [
  "approval.granted",
  "approval.denied",
  "approval.cancelled",
  "approval.timeout",
  "keeper.decision",
]

/**
 * The `entry_type` filter the WAITING scope must send to the server.
 *
 * Asking for `sourceEntryTypes("human")` alone starved the join (#2036):
 * the answers live under the Security facet, so they were excluded
 * server-side while `entriesInScope` needed them in the window to retire a
 * row. The result was the card-vs-list contradiction #1876 set out to
 * remove, one click from the card — "Waiting on you 1" opening a list of
 * five, four of them granted an hour ago.
 *
 * Fetch both halves and let `entriesInScope` narrow: the answer rows never
 * reach the feed, because `scopeOf` files them under `done`.
 */
export function waitingEntryTypes(): string[] {
  return [...new Set([...sourceEntryTypes("human"), ...ANSWER_ENTRY_TYPES])]
}

/**
 * `kind:id` of every ask this window can PROVE was answered.
 *
 * Kind travels with the id so an approval decision cannot close a keeper
 * request that happens to share an id string. Built once per window and
 * handed to `scopeOf`, which is per-entry and cannot see its neighbours.
 */
export function answeredAsks(entries: JournalEntry[]): ReadonlySet<string> {
  const answered = new Set<string>()
  for (const e of entries) {
    const a = answerRef(e)
    if (a && a.id !== "") answered.add(`${a.kind}:${a.id}`)
  }
  return answered
}

/**
 * Which of the four operational buckets a row belongs to.
 *
 * Severity wins over type: a `run.failed` must never also read as active,
 * and a guardrail block is something that broke even though it is not a
 * run. The buckets are mutually exclusive so the sidebar counts add up to
 * the total — counts that overlap are counts nobody trusts twice.
 *
 * `waiting` is the bucket that cannot be decided from the entry_type alone
 * (#1876). A row of a human-source type is only waiting on somebody while
 * its ask is still OPEN:
 *
 *   - a terminal `peer.escalation` — resolved, expired or cancelled — says
 *     so on its own face, so it needs no window at all: it is the answer,
 *     not a second ask;
 *   - an `approval.requested` or `keeper.request` is closed by a DIFFERENT
 *     entry type, so proving it answered needs the rest of the window.
 *     Pass `answered` from `answeredAsks` — `scopeCounts` and
 *     `entriesInScope` do it for you.
 *
 * Without `answered` the classification is still never WRONG, only
 * conservative: an ask whose answer is out of view stays in `waiting`,
 * which over-reports by one row rather than hiding something a person is
 * blocking on. The same rule covers an ask carrying no id — unjoinable is
 * not the same as answered.
 */
export function scopeOf(entry: JournalEntry, answered?: ReadonlySet<string>): ActivityScope {
  if (entry.severity === "error") return "failed"
  if (ACTIVE_SET.has(entry.entry_type)) return "active"
  if (STOPPED_SET.has(entry.entry_type)) return "stopped"
  if (activitySource(entry.entry_type) === "human") {
    const ask = askRef(entry)
    // Not an ask at all — a resolution, which is a record of what happened.
    if (!ask) return "done"
    if (ask.id === "") return "waiting"
    return answered?.has(`${ask.kind}:${ask.id}`) ? "done" : "waiting"
  }
  return "done"
}

/**
 * The four bucket counts over one window, joined once.
 *
 * This is what a journal-row status control should count: calling `scopeOf`
 * per row without a window is what let the rail read "Waiting 4" beside a
 * card reading 0 — two answers to one question on one screen.
 *
 * NOTE (#2036): no production caller today. The rail's segments count
 * CHAINS, via `chainScopeCounts` (activity-sidebar.tsx) over the chain index,
 * which is fetched independently of the scope facet and so can answer for
 * buckets the journal query did not fetch. Kept because it is the one place
 * the four-bucket invariant is stated over journal rows, and because
 * `entriesInScope` and the Overview card are the same join by construction.
 */
export function scopeCounts(entries: JournalEntry[]): Record<ActivityScope, number> {
  const answered = answeredAsks(entries)
  const counts: Record<ActivityScope, number> = { active: 0, waiting: 0, failed: 0, done: 0, stopped: 0 }
  for (const e of entries) counts[scopeOf(e, answered)] += 1
  return counts
}

/** The rows of one bucket, in feed order, joined against the whole window. */
export function entriesInScope(entries: JournalEntry[], scope: ActivityScope): JournalEntry[] {
  const answered = answeredAsks(entries)
  return entries.filter((e) => scopeOf(e, answered) === scope)
}

/**
 * Every row's bucket in one pass, keyed by entry id.
 *
 * For a list that renders rows one at a time: the row cannot see the window
 * its dot is supposed to agree with, so the list resolves the scopes once
 * and hands each row its own.
 */
export function scopeByEntry(entries: JournalEntry[]): Map<string, ActivityScope> {
  const answered = answeredAsks(entries)
  return new Map(entries.map((e) => [e.id, scopeOf(e, answered)]))
}

export interface SourceMixDatum {
  key: ActivitySource
  label: string
  count: number
  token: string
}

/** Per-source totals in a fixed order, with empty sources omitted. */
export function sourceMix(entries: JournalEntry[]): SourceMixDatum[] {
  const counts = new Map<ActivitySource, number>()
  for (const e of entries) {
    const s = activitySource(e.entry_type)
    counts.set(s, (counts.get(s) ?? 0) + 1)
  }
  return ACTIVITY_SOURCES.filter((s) => (counts.get(s.key) ?? 0) > 0).map((s) => ({
    key: s.key,
    label: s.label,
    count: counts.get(s.key) ?? 0,
    token: s.token,
  }))
}

export interface DayBucket {
  /** Local ISO date, yyyy-mm-dd. */
  date: string
  /** Short weekday for the axis. */
  label: string
  total: number
  errors: number
}

/**
 * One bucket per local day for the last `days` days, oldest first.
 *
 * Days with nothing in them are kept: a bar chart that silently skips
 * quiet days compresses time and makes a gap look like activity.
 */
export function dailyCounts(entries: JournalEntry[], days = 7, now: Date = new Date()): DayBucket[] {
  const todayIdx = localDayIndex(now)
  const firstIdx = todayIdx - (days - 1)

  const out: DayBucket[] = []
  for (let i = 0; i < days; i++) {
    const d = new Date(now.getTime() - (days - 1 - i) * 86_400_000)
    out.push({
      date: `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")}`,
      label: d.toLocaleDateString(undefined, { weekday: "short" }),
      total: 0,
      errors: 0,
    })
  }

  for (const e of entries) {
    const t = new Date(e.ts)
    if (Number.isNaN(t.getTime())) continue
    const slot = localDayIndex(t) - firstIdx
    // Outside the window is dropped, never clamped onto the edge bucket —
    // a clamp turns "older than this chart" into a spike on day one.
    if (slot < 0 || slot >= days) continue
    out[slot].total += 1
    if (e.severity === "error") out[slot].errors += 1
  }

  return out
}

/**
 * Telemetry that is emitted continuously and drowns everything else.
 *
 * A seeded dev instance writes container.metrics per crew per minute, so
 * the eight most recent journal rows are eight CPU/RAM samples — a feed
 * that is technically live and tells you nothing. The backend already
 * anticipates this: the journal CLI documents `--exclude-type` as
 * "useful for hiding container.metrics noise".
 *
 * Excluded by DEFAULT and put back by a toggle, never dropped silently
 * from a filtered query the user built themselves. Nothing a person is
 * waiting on and no failure is in here — tests pin both.
 */
export const NOISE_ENTRY_TYPES: string[] = [
  // Measured on a seeded dev instance, one hour, 500 rows sampled:
  //   208 container.metrics · 134 file.written · 51 network.egress
  //    24 network.port_opened · 15 agent.status_change
  // 86% of the feed. Every one of these is a by-product of an agent doing
  // something, not the something itself.
  "container.metrics",
  "container.snapshot",
  "file.written",
  "network.egress",
  "network.port_opened",
  "network.port_closed",
  "exec.output_chunk",
  "agent.status_change",
  "llm.cache_hit",
  // Step-level routine chatter: valuable inside one run's graph, ruinous
  // in a workspace-wide feed where five routines fire at once.
  "pipeline.step.started",
  "pipeline.step.container_ready",
  "provisioning.step",
  "memory.searched",
]

/**
 * The run a journal entry belongs to, or null.
 *
 * `trace_id` is NOT simply "the run id" — it is overloaded across three
 * namespaces (missions.trace_id is a per-issue "issue-<cuid>", journal
 * trace_id is an agent run id, and message_feedback/eval_runs hold OTel
 * 32-hex ids). Routine runs put their id in `payload.run_id` instead, which
 * the backend exposes as the generated column `journal_entries.run_id`.
 *
 * internal/api/pipeline_runs.go:452 says it plainly and matches BOTH:
 *   "Pipeline runs tag their journal entries with the run id in the payload
 *    (payload.run_id) — NOT the trace_id column … Agent-driven runs use
 *    trace_id instead. Match either so the console works for both."
 *
 * Reading only trace_id is why the execution graph came up empty for
 * routine runs — the exact case the graph exists for.
 */
export function runIdOf(entry: JournalEntry): string | null {
  if (typeof entry.trace_id === "string" && entry.trace_id !== "") return entry.trace_id
  const fromPayload = entry.payload?.["run_id"]
  if (typeof fromPayload === "string" && fromPayload !== "") return fromPayload
  const fromRefs = entry.refs?.["run_id"]
  if (typeof fromRefs === "string" && fromRefs !== "") return fromRefs
  return null
}

/**
 * The subset of a focus this narrowing needs. Deliberately structural rather
 * than an import of the sidebar's EntityFocus: this module is pure and must
 * not depend on a component, and the label is presentation.
 */
export interface FocusRef {
  kind: "issue" | "routine" | "crew"
  id: string
}

/**
 * Narrows a loaded window to the focused entity, for the ROUTINE case only.
 *
 * Issue and crew focus are expressible server-side and are already applied by
 * the query; a routine's slug lives inside the journal payload, which is not
 * indexed, so it can only be narrowed here — over whatever window was loaded.
 *
 * Extracted because two places need the SAME answer and were computing
 * different ones. The overview cards were built from the focused set while the
 * rail's status counts were built from the whole window, so a screen focused on
 * one routine read "FAILED 0 — nothing broke" beside a rail reading "Failed 9".
 * One screen, two answers to "did anything break", and the reassuring one was
 * the wrong one.
 *
 * The rail's counts are a filter CONTROL — each answers "how many would I get
 * if I also clicked this" — which is only true when counted over the same focus
 * the cards use.
 *
 * Both spellings are matched. Producers disagree (`pipeline_slug` from the
 * executor, `routine_slug` from the newer surfaces) and both reach the journal,
 * so matching one silently drops half a routine's events from its own count.
 */
export function narrowToFocus(entries: JournalEntry[], focus: FocusRef | null): JournalEntry[] {
  if (!focus || focus.kind !== "routine") return entries
  return entries.filter((e) => {
    const bag = { ...(e.payload ?? {}), ...(e.refs ?? {}) }
    return bag["pipeline_slug"] === focus.id || bag["routine_slug"] === focus.id
  })
}

/**
 * Wall-clock span of a chain: first entry to last, in milliseconds.
 *
 * Not the sum of per-entry durations, which is what "Chain duration" used to
 * show. That sum reads 0 for an agentless routine whose steps report no
 * duration — rendering as a dash beside "4 events", which tells a reader
 * nothing — and it double-counts a step's time inside the run that contains
 * it. Neither is what the word duration promises.
 *
 * Null, not zero, for fewer than two datable entries. One event has no span,
 * and 0ms would assert "it was instant" where the truth is "there is nothing
 * to measure between".
 *
 * Unparseable timestamps are skipped rather than poisoning the result with
 * NaN: a chain with one bad row should still report the span of the good ones.
 */
export function chainElapsedMs(chain: JournalEntry[]): number | null {
  const times: number[] = []
  for (const e of chain) {
    const t = Date.parse(e.ts ?? "")
    if (Number.isFinite(t)) times.push(t)
  }
  if (times.length < 2) return null
  return Math.max(...times) - Math.min(...times)
}

/**
 * Which entities the rail lists, and in what order.
 *
 * Two different questions, decided by whether a focus is active:
 *
 *   unfocused — "where is the activity". Only entities with events, busiest
 *     first. A rail listing 38 routines of which 3 are live is a rail you
 *     scroll past.
 *
 *   focused — "where else can I go". The WHOLE inventory, because an issue
 *     focus narrows the fetch server-side: the window then holds only that
 *     issue's events, every other issue and routine counts zero, and the
 *     busiest-first filter removes them all. The rail collapses to a single
 *     row and there is no way to click to a different issue — the list stops
 *     being navigation and becomes a label for the current filter.
 *
 * Order is the same rule in both cases, so the quiet ones simply stop
 * vanishing rather than being reshuffled into an unfamiliar order.
 */
export function railInventory<T>(
  items: T[],
  counts: Record<string, number>,
  key: (item: T) => string,
  focused: boolean,
): T[] {
  const byActivity = (a: T, b: T) => (counts[key(b)] ?? 0) - (counts[key(a)] ?? 0)
  if (focused) return [...items].sort(byActivity)
  return items.filter((i) => (counts[key(i)] ?? 0) > 0).sort(byActivity)
}
