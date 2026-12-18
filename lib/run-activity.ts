// Humanize raw journal entries into a readable per-run activity timeline.
//
// The journal (internal/journal) already records everything an agent does
// during a run — exec.command, file.written, network.egress, llm.call,
// run.started/completed/failed — all sharing one trace_id. This module turns
// those raw, machine-shaped entries into one-line "what the agent did" rows
// for the RunActivityTimeline rail. Pure + framework-free so it unit-tests
// without React.
//
// Keep the entry-type coverage mirrored with lib/types/journal.ts. New types
// fall back to their `summary` text; explicit noise types are dropped.

import { iconForEntryType } from "@/lib/journal-icons"
import { formatDurationPrecise } from "@/lib/time"
import type { JournalEntry } from "@/lib/types/journal"
import { Clock, type LucideIcon } from "lucide-react"

/** Visual tone for a row; the timeline maps these to icon/accent colours. */
export type RunActivityTone = "default" | "active" | "success" | "warn" | "error"

export interface RunActivityRow {
  id: string
  ts: string
  icon: LucideIcon
  tone: RunActivityTone
  /** Primary one-liner, e.g. "Wrote file" or "Fetched news.ycombinator.com". */
  title: string
  /** Optional second line with the concrete target (path, command, url). */
  detail?: string
  /** Optional right-aligned metadata, e.g. "412 B" or "exit 0 · 1.2s". */
  meta?: string
  /**
   * Marks a row the run is currently PARKED on, waiting for a human decision
   * (an approval `wait` step). The rail renders these with an amber pulse so
   * the "this is blocked on you" step stands out from completed/active rows.
   * Synthesised from the live waitpoint, not the journal — see
   * {@link awaitingApprovalRow}.
   */
  awaiting?: boolean
}

// Entry types that are pure machine noise for a human-facing run timeline:
// output chunks, per-tick metrics, cache hits, presence pings. These get
// dropped (humanizeEntry returns null) so the rail stays the highlights reel.
const NOISE_TYPES = new Set<string>([
  "exec.output_chunk",
  "container.metrics",
  "container.snapshot",
  "llm.cache_hit",
  "agent.status_change",
  // Pipeline noise: step.started duplicates the eventual step.completed row,
  // and dry_run has its own dedicated report surface.
  "pipeline.step.started",
  "pipeline.dry_run",
  // Per-step container-acquire timing — a sub-second diagnostic for the
  // prewarm metric, not a human-timeline highlight. It stays visible in
  // `routine logs --full`; the rail keeps it out.
  "pipeline.step.container_ready",
])

// ---- small payload accessors (payload is free-form JSON) -------------------

function str(p: Record<string, unknown> | undefined, ...keys: string[]): string | undefined {
  if (!p) return undefined
  for (const k of keys) {
    const v = p[k]
    if (typeof v === "string" && v.length > 0) return v
  }
  return undefined
}

/**
 * Join an argv array payload field into one display line. Non-string elements
 * are dropped rather than coerced, so a malformed payload cannot render
 * "[object Object]" into a command line.
 */
function argvString(p: Record<string, unknown> | undefined, key: string): string | undefined {
  const v = p?.[key]
  if (!Array.isArray(v)) return undefined
  const parts = v.filter((e): e is string => typeof e === "string")
  return parts.length > 0 ? parts.join(" ") : undefined
}

function num(p: Record<string, unknown> | undefined, ...keys: string[]): number | undefined {
  if (!p) return undefined
  for (const k of keys) {
    const v = p[k]
    if (typeof v === "number" && Number.isFinite(v)) return v
  }
  return undefined
}

// ---- formatting helpers (exported for direct unit coverage) ----------------

/** Human byte size: "412 B", "2.0 KB", "5.0 MB". Null for junk input. */
export function formatBytes(n: number | undefined): string | null {
  if (n === undefined || !Number.isFinite(n) || n < 0) return null
  if (n < 1024) return `${Math.round(n)} B`
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`
  return `${(n / (1024 * 1024)).toFixed(1)} MB`
}

/** Format a USD cost without lying about zero: "$0.0021". */
function formatCost(usd: number | undefined): string | null {
  if (usd === undefined || !Number.isFinite(usd) || usd < 0) return null
  return `$${usd.toFixed(4)}`
}

/** Join non-empty parts with the middle-dot separator the UI uses elsewhere. */
function joinMeta(...parts: (string | null | undefined)[]): string | undefined {
  const kept = parts.filter((p): p is string => !!p)
  return kept.length ? kept.join(" · ") : undefined
}

/** Strip scheme/path from a URL or host so the title stays short. */
function hostOnly(raw: string | undefined): string | undefined {
  if (!raw) return undefined
  return raw.replace(/^https?:\/\//, "").replace(/\/.*$/, "")
}

// ---- the mapping -----------------------------------------------------------

/**
 * Convert one journal entry into a readable timeline row, or null when the
 * entry is noise / not worth surfacing in a human run feed.
 */
// renderStepSkipped / renderStepRetrying centralise the two non-terminal
// step outcomes so the dedicated entry types (pipeline.step.skipped /
// .retrying) and the pre-dedicated-type rows (completed/failed carrying a
// `kind` marker) render identically. Old rows never rendered as skip/retry
// before — nothing read the marker — so honouring it here is a strict
// improvement, not just back-compat.
type RowBase = Pick<RunActivityRow, "id" | "ts" | "icon">

function renderStepSkipped(base: RowBase, p: JournalEntry["payload"]): RunActivityRow {
  const step = str(p, "step_id")
  return {
    ...base,
    tone: "default",
    title: step ? `Step ${step} skipped` : "Step skipped",
    detail: str(p, "condition"),
  }
}

function renderStepRetrying(base: RowBase, p: JournalEntry["payload"]): RunActivityRow {
  const step = str(p, "step_id")
  const attempt = num(p, "attempt")
  const max = num(p, "max")
  return {
    ...base,
    tone: "warn",
    title: step ? `Step ${step} retrying` : "Step retrying",
    detail: str(p, "error_message_preview", "error_message"),
    meta: joinMeta(attempt !== undefined && max !== undefined ? `attempt ${attempt}/${max}` : null),
  }
}

export function humanizeEntry(e: JournalEntry): RunActivityRow | null {
  if (NOISE_TYPES.has(e.entry_type)) return null

  const p = e.payload
  const icon = iconForEntryType(e.entry_type)
  const base = { id: e.id, ts: e.ts, icon }

  switch (e.entry_type) {
    case "run.started":
    case "assignment.running":
      return { ...base, tone: "active", title: "Run started", detail: actorLabel(e) }

    case "run.completed":
    case "assignment.completed": {
      const meta = joinMeta(
        formatCost(num(p, "cost_usd", "cost")),
        stepLabel(num(p, "steps", "step_count")),
        formatDurationPrecise(num(p, "duration_ms")),
      )
      return { ...base, tone: "success", title: "Completed", meta }
    }

    case "run.failed":
    case "assignment.failed":
      return {
        ...base,
        tone: "error",
        title: "Failed",
        detail: str(p, "error", "message") ?? (e.summary || undefined),
        meta: joinMeta(formatDurationPrecise(num(p, "duration_ms"))),
      }

    case "assignment.refused":
      return {
        ...base,
        tone: "warn",
        title: "Assignment refused",
        detail: e.summary || "The server denied the assignment.",
      }

    case "run.recovered_stop":
      return {
        ...base,
        tone: "warn",
        title: "Stopped during recovery. The start was not recorded.",
      }

    case "run.cancelled":
    case "assignment.cancelled":
      return { ...base, tone: "warn", title: "Cancelled", detail: e.summary || undefined }

    case "assignment.hard_stopped":
      // Not a run transition by itself — the run's own terminal write
      // (assignment.cancelled) still fires separately. This just records
      // what the Tier 2 signal did.
      return {
        ...base,
        tone: "warn",
        title: "Hard stop signalled",
        detail: str(p, "result") ?? (e.summary || undefined),
      }

    case "run.timeout":
      return { ...base, tone: "error", title: "Timed out", detail: e.summary || undefined }

    case "network.egress": {
      const host = hostOnly(str(p, "host", "url"))
      const method = str(p, "method")
      const status = num(p, "status_code")
      const errTone = status !== undefined && status >= 400
      return {
        ...base,
        tone: errTone ? "error" : "default",
        title: host ? `Fetched ${host}` : "Network request",
        meta: joinMeta(method, status !== undefined ? String(status) : null),
      }
    }

    case "exec.command": {
      // Two shapes reach this entry type: the pipeline script audit writes a
      // joined `command` string, the orchestrator writes `cmd` as the argv
      // array (internal/orchestrator/journal_exec_command.go — the payload
      // travels as a list so a redaction applied to a join would never reach
      // what is rendered). str() ignores a non-string, so the array form used
      // to leave the rail's detail line empty.
      const cmd = str(p, "command", "cmd") ?? argvString(p, "cmd")
      const exit = num(p, "exit_code")
      const failed = exit !== undefined && exit !== 0
      return {
        ...base,
        tone: failed ? "error" : "default",
        title: "Ran command",
        detail: cmd,
        meta: joinMeta(
          exit !== undefined ? `exit ${exit}` : null,
          formatDurationPrecise(num(p, "duration_ms")),
        ),
      }
    }

    case "craft.agent_tool": {
      const call = { ...base, detail: str(p, "tool"), meta: str(p, "app") }
      switch (str(p, "status")) {
        case "read":
          return { ...call, tone: "default", title: "Read Craft document" }
        case "saved":
          return { ...call, tone: "success", title: "Saved Craft document" }
        case "unchanged":
          return { ...call, tone: "default", title: "Craft document unchanged" }
        case "proposed":
          return { ...call, tone: "default", title: "Proposed Craft changes" }
        case "needs_confirmation":
          return { ...call, tone: "warn", title: "Requested confirmation for Craft changes" }
        case "refused":
          return { ...call, tone: "warn", title: "Craft tool call refused" }
        default:
          return { ...call, tone: "default", title: "Craft tool call" }
      }
    }

    case "file.written": {
      const op = str(p, "op")
      const deleted = op === "deleted" || op === "removed"
      return {
        ...base,
        tone: "default",
        title: deleted ? "Deleted file" : "Wrote file",
        detail: str(p, "path"),
        meta: deleted ? undefined : formatBytes(num(p, "size")) ?? undefined,
      }
    }

    case "network.port_opened": {
      const port = num(p, "port")
      return { ...base, tone: "default", title: port ? `Opened port ${port}` : "Opened port" }
    }

    case "llm.call": {
      const model = str(p, "model")
      const inTok = num(p, "input_tokens", "prompt_tokens")
      const outTok = num(p, "output_tokens", "completion_tokens")
      const tokens = inTok !== undefined || outTok !== undefined
        ? `${(inTok ?? 0) + (outTok ?? 0)} tok`
        : null
      return {
        ...base,
        tone: "default",
        title: "Model call",
        detail: model,
        meta: joinMeta(tokens, formatCost(num(p, "cost_usd", "cost"))),
      }
    }

    // ---- Pipeline (routine) runs. These group by payload.run_id, not
    // trace_id, but the rows render identically. ----
    case "pipeline.run.started":
      return {
        ...base,
        tone: "active",
        title: "Routine started",
        meta: joinMeta(stepLabel(num(p, "step_count"))),
      }

    case "pipeline.run.completed":
      return {
        ...base,
        tone: "success",
        title: "Completed",
        meta: joinMeta(
          formatCost(num(p, "total_cost_usd", "cost_usd")),
          formatDurationPrecise(num(p, "total_duration_ms", "duration_ms")),
        ),
      }

    case "pipeline.run.failed":
      return {
        ...base,
        tone: "error",
        title: "Failed",
        detail: str(p, "error_message", "error") ?? (e.summary || undefined),
        meta: joinMeta(stepAt(str(p, "failed_at_step"))),
      }

    case "pipeline.step.completed": {
      // Pre-dedicated-type skipped rows arrived as completed+kind=skipped.
      if (str(p, "kind") === "skipped") return renderStepSkipped(base, p)
      const step = str(p, "step_id")
      return {
        ...base,
        tone: "default",
        title: step ? `Step ${step}` : "Step done",
        detail: str(p, "output_preview"),
        meta: joinMeta(formatCost(num(p, "cost_usd")), formatDurationPrecise(num(p, "duration_ms"))),
      }
    }

    case "pipeline.step.skipped":
      return renderStepSkipped(base, p)

    case "pipeline.step.failed": {
      // Pre-dedicated-type retry breadcrumbs arrived as failed+kind=retry.
      if (str(p, "kind") === "retry") return renderStepRetrying(base, p)
      const step = str(p, "step_id")
      return {
        ...base,
        tone: "error",
        title: step ? `Step ${step} failed` : "Step failed",
        detail: str(p, "error_message_preview", "error_message"),
        meta: joinMeta(str(p, "error_class")),
      }
    }

    case "pipeline.step.retrying":
      return renderStepRetrying(base, p)

    case "summary.generated": {
      const outcome = str(p, "outcome")
      return {
        ...base,
        tone: toneForOutcome(outcome),
        title: str(p, "verdict") ?? e.summary,
        detail: str(p, "summary"),
      }
    }

    // Outbound notifications. The target (slack / discord / the channel type)
    // is the useful bit at a glance — "Notified" alone doesn't tell you where
    // it went, which is the whole reason these rows exist.
    case "notification.delivered": {
      const target = str(p, "target", "channel_type")
      return {
        ...base,
        tone: "success",
        title: target ? `Notified via ${target}` : "Notification sent",
        meta: joinMeta(str(p, "category")),
      }
    }

    case "notification.failed": {
      const target = str(p, "target", "channel_type")
      return {
        ...base,
        tone: "error",
        title: target ? `Notification to ${target} failed` : "Notification failed",
        detail: str(p, "detail"),
        meta: joinMeta(str(p, "category")),
      }
    }

    case "notification.dropped": {
      const target = str(p, "target", "channel_type")
      return {
        ...base,
        tone: "warn",
        title: target ? `Notification to ${target} dropped` : "Notification dropped",
        detail: str(p, "detail"),
        meta: joinMeta(str(p, "category")),
      }
    }

    case "mission.created":
      return { ...base, tone: "default", title: "Issue created", detail: str(p, "details") ?? undefined }

    case "mission.assigned":
      return { ...base, tone: "default", title: "Issue assigned", detail: str(p, "details") ?? undefined }

    case "keeper.request":
      return { ...base, tone: "warn", title: "Requested credential", detail: e.summary || undefined }

    case "keeper.decision": {
      const decision = (str(p, "decision") ?? "").toLowerCase()
      const denied = decision === "deny" || decision === "denied"
      return {
        ...base,
        tone: denied ? "error" : "success",
        title: denied ? "Credential denied" : "Credential granted",
        detail: e.summary || undefined,
      }
    }

    default: {
      // Known-but-unmapped (memory.updated, peer.conversation, …): show the
      // backend's human summary if it wrote one. No summary → not worth a row.
      const summary = e.summary?.trim()
      if (!summary) return null
      return {
        ...base,
        tone: severityTone(e.severity),
        title: summary,
      }
    }
  }
}

// Entry types that OPEN a run vs. close it (terminal). Covers both agent
// runs (run.*/assignment.*) and pipeline runs (pipeline.run.*).
const RUN_OPEN_TYPES = new Set<string>(["run.started", "assignment.running", "pipeline.run.started"])
const RUN_TERMINAL_TYPES = new Set<string>([
  "run.completed",
  "run.failed",
  "run.cancelled",
  "run.recovered_stop",
  "run.timeout",
  "assignment.completed",
  "assignment.failed",
  "assignment.cancelled",
  "pipeline.run.completed",
  "pipeline.run.failed",
])

/** A run is "in flight" when it has opened but not reached a terminal entry. */
export function isRunInFlight(entryTypes: string[]): boolean {
  let opened = false
  let terminal = false
  for (const t of entryTypes) {
    if (RUN_OPEN_TYPES.has(t)) opened = true
    if (RUN_TERMINAL_TYPES.has(t)) terminal = true
  }
  return opened && !terminal
}

/** Map a run's journal entries to readable rows, oldest first, noise removed. */
export function humanizeRun(entries: JournalEntry[]): RunActivityRow[] {
  const startedTraces = new Set(entries.filter((e) => e.entry_type === "run.started" && e.trace_id).map((e) => e.trace_id))
  return entries
    .filter((e) => !(e.entry_type === "assignment.running" && e.trace_id && startedTraces.has(e.trace_id)))
    .map(humanizeEntry)
    .filter((r): r is RunActivityRow => r !== null)
    .sort((a, b) => {
      // Sort by parsed time so mixed RFC3339 shapes (…09Z vs …09.5Z) don't
      // scramble order within the same second. Fall back to string compare
      // only when a timestamp is unparseable.
      const ta = Date.parse(a.ts)
      const tb = Date.parse(b.ts)
      if (Number.isFinite(ta) && Number.isFinite(tb) && ta !== tb) return ta - tb
      return a.ts < b.ts ? -1 : a.ts > b.ts ? 1 : 0
    })
}

// ---- outcome verdict (#1403) ------------------------------------------------

/** Closed set the backend's runverdict package emits — see internal/runverdict/verdict.go. */
export type RunVerdictOutcome = "goal_met" | "partial" | "failed" | "needs_human"

function isRunVerdictOutcome(v: string | undefined): v is RunVerdictOutcome {
  return v === "goal_met" || v === "partial" || v === "failed" || v === "needs_human"
}

function toneForOutcome(v: string | undefined): RunActivityTone {
  switch (v) {
    case "goal_met":
      return "success"
    case "partial":
    case "needs_human":
      return "warn"
    case "failed":
      return "error"
    default:
      return "default"
  }
}

export interface RunVerdict {
  id: string
  ts: string
  outcome: RunVerdictOutcome
  /** One-liner, e.g. "Tests pass and the fix landed." */
  verdict: string
  /** 2-3 sentence recap; optional — the LLM may omit it on a terse run. */
  summary?: string
}

/**
 * Minimal shape extractVerdict actually reads — a structural subset of
 * JournalEntry, so callers that don't have a full JournalEntry on hand
 * (e.g. routine-runs-tab.tsx's GroupedRun entries, which omit `id` and
 * type `payload` as `unknown`) can adapt their own shape with a one-line
 * map instead of round-tripping through the zod schema. JournalEntry
 * itself satisfies this structurally, so existing JournalEntry[] callers
 * are unaffected.
 */
export interface VerdictSourceEntry {
  id: string
  ts: string
  entry_type: string
  summary: string
  payload?: Record<string, unknown>
}

/**
 * Pull the run's outcome verdict (if any) out of a raw entry list — NOT out
 * of `humanizeRun`'s output, since a verdict must be pinned as the run's
 * first, always-visible row regardless of its actual timestamp (it's
 * generated AFTER the run finishes, so by wall-clock it would otherwise sort
 * last). Returns null when no `summary.generated` entry exists yet, or its
 * payload doesn't match the expected shape (still-rolling-out backend,
 * malformed payload, etc.) — callers should treat that identically to "no
 * verdict" rather than erroring.
 */
export function extractVerdict(entries: VerdictSourceEntry[]): RunVerdict | null {
  const entry = entries.find((e) => e.entry_type === "summary.generated")
  if (!entry) return null
  const p = entry.payload
  const outcome = str(p, "outcome")
  if (!isRunVerdictOutcome(outcome)) return null
  const verdict = str(p, "verdict") ?? entry.summary
  if (!verdict) return null
  return { id: entry.id, ts: entry.ts, outcome, verdict, summary: str(p, "summary") }
}

// ---- awaiting-approval injection -------------------------------------------

/**
 * Build the synthetic "awaiting human approval" row for a routine run parked
 * at a `wait`/approval step. The journal records no completed/failed entry
 * while the run is parked, so the timeline would otherwise just stop after the
 * last finished step with no indication that the run is blocked on the viewer.
 * We pin this row from the live waitpoint instead.
 */
export function awaitingApprovalRow(opts: {
  stepId?: string
  ts: string
  id?: string
}): RunActivityRow {
  return {
    id: opts.id ?? `awaiting:${opts.stepId ?? "approval"}`,
    ts: opts.ts,
    icon: Clock,
    tone: "warn",
    awaiting: true,
    title: opts.stepId
      ? `Step ${opts.stepId} — awaiting your decision`
      : "Awaiting your decision",
  }
}

/**
 * Append the awaiting-approval row to an already-humanized run and re-sort by
 * timestamp so it lands in chronological position (after the last completed
 * step). Idempotent on row id, so a re-render with the same waitpoint doesn't
 * duplicate it. Returns the original rows unchanged when `opts` is null.
 */
export function withAwaitingApproval(
  rows: RunActivityRow[],
  opts: { stepId?: string; ts: string; id?: string } | null | undefined,
): RunActivityRow[] {
  if (!opts) return rows
  const row = awaitingApprovalRow(opts)
  if (rows.some((r) => r.id === row.id)) return rows
  return [...rows, row].sort((a, b) => {
    const ta = Date.parse(a.ts)
    const tb = Date.parse(b.ts)
    if (Number.isFinite(ta) && Number.isFinite(tb) && ta !== tb) return ta - tb
    return a.ts < b.ts ? -1 : a.ts > b.ts ? 1 : 0
  })
}

// ---- tiny helpers ----------------------------------------------------------

function actorLabel(e: JournalEntry): string | undefined {
  return str(e.payload, "triggered_by", "actor_name") ?? undefined
}

function stepLabel(n: number | undefined): string | null {
  if (n === undefined || n < 0) return null
  return `${n} step${n === 1 ? "" : "s"}`
}

function stepAt(stepId: string | undefined): string | null {
  return stepId ? `at ${stepId}` : null
}

function severityTone(sev: unknown): RunActivityTone {
  switch (sev) {
    case "error":
      return "error"
    case "warn":
      return "warn"
    default:
      return "default"
  }
}
