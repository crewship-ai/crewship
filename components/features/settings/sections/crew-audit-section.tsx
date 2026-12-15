"use client"

import { createContext, useCallback, useContext, useEffect, useRef, useState, type ReactNode } from "react"
import { Shield, ChevronRight, ChevronLeft, RefreshCw, Download, Cpu, KeyRound } from "lucide-react"
import { QuietRow } from "@/components/layout/quiet-row"
import { Skeleton } from "@/components/ui/skeleton"
import { Button } from "@/components/ui/button"
import type { StatusTone } from "@/lib/format-status"
import { cn } from "@/lib/utils"
import { apiFetch } from "@/lib/api-fetch"
import { UserAvatar, personLabel } from "@/components/ui/user-avatar"
import { SettingsCard, SettingsEmpty } from "../shared"
import {
  activeFilterChips,
  auditQueryParams,
  type AuditFilters,
} from "../audit-log/audit-filters"
import { useAuditFilters } from "../audit-log/use-audit-filters"

interface AuditLog {
  id: string
  action: string
  entity_type: string
  entity_id: string | null
  /** The name of the thing this row touched, resolved server-side. Null when
   *  the target has no name to give (a backup path, a hard-deleted row). */
  entity_name: string | null
  metadata: Record<string, unknown> | null
  ip_address: string | null
  user_agent: string | null
  user: { id: string; email: string; full_name: string | null } | null
  created_at: string
}

interface AuditPagination { page: number; limit: number; total: number; total_pages: number }

const PAGE_SIZE = 50

/** Normalize API response — handles both nested and flat user/metadata shapes */
function normalizeLog(raw: Record<string, unknown>): AuditLog {
  let user: AuditLog["user"] = null
  if (raw.user && typeof raw.user === "object") {
    const u = raw.user as Record<string, unknown>
    user = { id: String(u.id ?? ""), email: String(u.email ?? ""), full_name: (u.full_name as string | null) ?? null }
  } else if (raw.user_email) {
    // The flat shape names the person beside the row's user_id.
    user = { id: String(raw.user_id ?? ""), email: String(raw.user_email), full_name: (raw.user_name as string | null) ?? null }
  }

  let metadata: Record<string, unknown> | null = null
  if (typeof raw.metadata === "string") {
    try { metadata = JSON.parse(raw.metadata) } catch { metadata = null }
  } else if (raw.metadata && typeof raw.metadata === "object") {
    metadata = raw.metadata as Record<string, unknown>
  }

  return {
    id: String(raw.id ?? ""),
    action: String(raw.action ?? ""),
    entity_type: String(raw.entity_type ?? ""),
    entity_id: (raw.entity_id as string | null) ?? null,
    entity_name: (raw.entity_name as string | null) ?? null,
    metadata,
    ip_address: (raw.ip_address as string | null) ?? null,
    user_agent: (raw.user_agent as string | null) ?? null,
    user,
    created_at: String(raw.created_at ?? ""),
  }
}


// ── Reading a row ────────────────────────────────────────────────────────

/**
 * Actions that change who can reach what.
 *
 * Not a severity score — a row is either about access or it is not. An agent
 * being created and the privileged-credentials boundary being switched off
 * are both "an update" to a flat renderer, and only one of them is worth
 * waking someone up for.
 */
const SECURITY_ACTIONS = [
  "credential.",
  "member.role",
  "workspace.update",
  "admin.reencrypt",
  "backup.download",
  "crew_link.",
  "agent.hire",
  "keeper.",
]

function isSecurityRelevant(log: AuditLog): boolean {
  const a = log.action.toLowerCase()
  if (a === "deny" || a === "escalate") return true
  return SECURITY_ACTIONS.some((prefix) => a.startsWith(prefix))
}

/** Past-tense verb for the sentence, from the action's last segment. */
function actionVerb(action: string): string {
  const tail = action.includes(".") ? action.slice(action.lastIndexOf(".") + 1) : action
  const map: Record<string, string> = {
    create: "created", update: "updated", delete: "deleted",
    role_change: "changed the role of", reencrypt: "re-encrypted",
    download: "downloaded", rotate: "rotated", revealed: "revealed",
    hired: "hired", rehired: "re-hired",
  }
  return map[tail] ?? tail.replace(/_/g, " ")
}

/** The kind of thing, in the words a person would use. */
function entityNoun(entityType: string): string {
  const map: Record<string, string> = {
    AGENT: "agent", CREW: "crew", CREW_LINK: "crew link", CREDENTIAL: "credential",
    WORKSPACEMEMBER: "member", WORKSPACE: "workspace", BACKUP: "backup",
    CONNECTOR: "connector", AGENT_RUN: "run", KEEPER_REQUEST: "keeper request",
  }
  return map[entityType.toUpperCase()] ?? entityType.toLowerCase().replace(/_/g, " ")
}

/** What the row points at: its name, or the id when there is no name. */
function entityLabel(log: AuditLog): string {
  if (log.entity_name && log.entity_name.trim() !== "") return log.entity_name
  return log.entity_id ?? ""
}

/**
 * A run of adjacent events that are the same event repeated.
 *
 * A reseed writes fifty-six agent deletions in two seconds; rendering
 * fifty-six identical lines buries the one line that mattered that day. Only
 * ADJACENT rows fold, and only when the actor, the verb and the kind all
 * match — a fold that reordered or merged across actors would be inventing a
 * story the log does not tell.
 */
interface AuditGroup {
  key: string
  logs: AuditLog[]
}

function foldRuns(logs: AuditLog[]): AuditGroup[] {
  const out: AuditGroup[] = []
  for (const log of logs) {
    const sig = `${log.action}|${log.entity_type}|${log.user?.email ?? ""}`
    const last = out[out.length - 1]
    if (last && last.key === sig) last.logs.push(log)
    else out.push({ key: sig, logs: [log] })
  }
  return out
}

/** Day buckets, newest first, in the order the server already returned. */
function byDay(logs: AuditLog[]): { day: string; logs: AuditLog[] }[] {
  const out: { day: string; logs: AuditLog[] }[] = []
  for (const log of logs) {
    const day = (log.created_at || "").slice(0, 10)
    const last = out[out.length - 1]
    if (last && last.day === day) last.logs.push(log)
    else out.push({ day, logs: [log] })
  }
  return out
}

function dayHeading(day: string): string {
  if (!day) return "Undated"
  const today = new Date().toISOString().slice(0, 10)
  const yesterday = new Date(Date.now() - 86_400_000).toISOString().slice(0, 10)
  if (day === today) return "Today"
  if (day === yesterday) return "Yesterday"
  return new Date(day + "T00:00:00Z").toLocaleDateString(undefined, {
    weekday: "short", day: "numeric", month: "long",
  })
}

interface CrewAuditSectionProps {
  workspaceId: string
  /** Controlled filters, when a parent owns them (the Audit log page's side
   *  panel picks the record, the time range and the facets). Omitted → the
   *  URL-backed hook. */
  filters?: AuditFilters
  onFiltersChange?: (next: Partial<AuditFilters>) => void
  /** The Events card's title: the record's name ("All changes"). */
  title?: string
  /** The range, in words, after the event count ("last 7 d"). */
  rangeText?: string
  /** The page's histogram, drawn inside the card between the header and the table. */
  chart?: ReactNode
  /** Profile photos by user id: the audit API names a person but sends no
   *  photo, and the page already holds the roster. */
  avatars?: Record<string, string | null | undefined>
  /** "Everything about <entity>" in an event's detail: the page narrows to it. */
  onEntity?: (entityId: string, label: string) => void
  /** Harbor 4 v76: the record's integrity check, in the summary line. */
  summary?: ReactNode
}

/** The rows read the photos from here rather than through every prop list. */
const AuditAvatars = createContext<Record<string, string | null | undefined>>({})
/** What "Everything about <entity>" does; absent, the link is not offered. */
const AuditEntityAction = createContext<((entityId: string, label: string) => void) | null>(null)

export function CrewAuditSection({ workspaceId, filters: controlled, onFiltersChange, title = "All changes", rangeText, chart, avatars = EMPTY_AVATARS, onEntity, summary }: CrewAuditSectionProps) {
  // Harbor 4 v76: repeats are always grouped and access changes always wear
  // the key; the two display switches are gone.
  const groupRepeats = true
  const highlightAccess = true
  const [logs, setLogs] = useState<AuditLog[]>([])
  const [loading, setLoading] = useState(true)
  const [refreshing, setRefreshing] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [expandedId, setExpandedId] = useState<string | null>(null)
  const [ownFilters, setOwnFilters] = useAuditFilters()
  const filters = controlled ?? ownFilters
  const setFilters = onFiltersChange ?? setOwnFilters
  // The page belongs to the filters it was turned on: when they change — here
  // or in the Audit log page's side panel, which sets them directly — the
  // list starts again at page one, in the same render (no stray fetch of
  // page N under the new filters).
  const filterKey = JSON.stringify(filters)
  const [paging, setPaging] = useState({ key: filterKey, page: 1 })
  const page = paging.key === filterKey ? paging.page : 1
  const setPage = useCallback((next: number | ((p: number) => number)) =>
    setPaging((cur) => {
      const from = cur.key === filterKey ? cur.page : 1
      return { key: filterKey, page: typeof next === "function" ? next(from) : next }
    }), [filterKey])
  const [expandedFor, setExpandedFor] = useState(`${filterKey}#1`)
  if (expandedFor !== `${filterKey}#${page}`) {
    // A row open on another page or under other filters is not on screen.
    setExpandedFor(`${filterKey}#${page}`)
    if (expandedId !== null) setExpandedId(null)
  }
  const [pagination, setPagination] = useState<AuditPagination | null>(null)
  const [exporting, setExporting] = useState(false)
  const abortRef = useRef<AbortController | null>(null)

  // Cap on rows an export may walk across pages. The audit table can
  // grow large in long-lived workspaces; an unbounded fetch loop would
  // pin the main thread and stall every other settings interaction
  // while it walks pagination. 10k is enough for >6 months of typical
  // CRUD activity and small enough to stay snappy.
  const EXPORT_MAX_ROWS = 10_000

  const fetchLogs = useCallback(async (opts?: { silent?: boolean }) => {
    // Abort any in-flight request
    abortRef.current?.abort()
    const controller = new AbortController()
    abortRef.current = controller

    const silent = opts?.silent ?? false
    if (silent) setRefreshing(true)
    else setLoading(true)
    setError(null)
    try {
      // auditQueryParams is the one place the query is built: it drops the
      // filters a trail does not honour, so a filter never claims to narrow a
      // list the server returned unfiltered.
      const params = auditQueryParams(workspaceId, filters, page, PAGE_SIZE, new Date())
      const res = await apiFetch(`/api/v1/audit?${params}`, { signal: controller.signal })
      if (!res.ok) {
        setError(`Failed to load audit logs (${res.status})`)
        return
      }
      const raw = await res.json()
      const data = Array.isArray(raw.data) ? raw.data.map(normalizeLog) : []
      setLogs(data)
      setPagination(raw.pagination ?? null)
    } catch (err) {
      if (err instanceof DOMException && err.name === "AbortError") return
      setError("Failed to load audit logs")
    } finally {
      setLoading(false)
      setRefreshing(false)
    }
  }, [workspaceId, filters, page])

  // Cancellable export — for 10k-row exports the page-walk can run
  // for many seconds; users need a way to bail without abandoning
  // the route. The controller is stashed on a ref so the Cancel
  // button can call .abort() and the catch block can distinguish
  // a user cancellation (DOMException 'AbortError') from a real
  // network failure.
  const exportAbortRef = useRef<AbortController | null>(null)

  const handleCancelExport = useCallback(() => {
    exportAbortRef.current?.abort()
  }, [])

  const handleExport = useCallback(async () => {
    const total = pagination?.total ?? 0
    if (!workspaceId || total === 0) return
    const controller = new AbortController()
    exportAbortRef.current = controller
    setExporting(true)
    try {
      const all: AuditLog[] = []
      const totalToFetch = Math.min(total, EXPORT_MAX_ROWS)
      const pageCount = Math.ceil(totalToFetch / PAGE_SIZE)
      // One "now" for the whole walk, so a relative range does not slide
      // between the first page and the last.
      const now = new Date()
      for (let p = 1; p <= pageCount; p++) {
        // Same query as the table: the export is exactly what is on screen.
        const params = auditQueryParams(workspaceId, filters, p, PAGE_SIZE, now)
        const res = await apiFetch(`/api/v1/audit?${params}`, { signal: controller.signal })
        if (!res.ok) {
          setError("Export failed — partial results discarded")
          return
        }
        const raw = await res.json()
        const data = Array.isArray(raw.data) ? raw.data.map(normalizeLog) : []
        all.push(...data)
        if (all.length >= EXPORT_MAX_ROWS) break
      }
      if (all.length === 0) return
      const rows = all.map((log) => ({
        timestamp: log.created_at,
        action: log.action,
        entity_type: log.entity_type,
        entity_id: log.entity_id,
        entity_name: log.entity_name ?? "",
        user: personLabel(log.user?.full_name, log.user?.email ?? ""),
        ip_address: log.ip_address ?? "",
        user_agent: log.user_agent ?? "",
        metadata: log.metadata && Object.keys(log.metadata).length > 0 ? JSON.stringify(log.metadata) : "",
      }))
      // Neutralise spreadsheet-formula prefixes (=, +, -, @) so an
      // attacker-controlled entity_id or user field can't exfiltrate
      // data when the CSV is opened in Excel/Numbers/Sheets.
      const toCsvCell = (value: unknown): string => {
        const raw = String(value ?? "")
        const safe = /^[\t\r\n ]*[=+\-@]/.test(raw) ? `'${raw}` : raw
        return `"${safe.replace(/"/g, '""')}"`
      }
      const header = Object.keys(rows[0] ?? {}).join(",")
      const csv = [
        header,
        ...rows.map((r) => Object.values(r).map(toCsvCell).join(",")),
      ].join("\n")
      const blob = new Blob([csv], { type: "text/csv" })
      const url = URL.createObjectURL(blob)
      const a = document.createElement("a")
      a.href = url
      // Name the trail: four sources land in the same downloads folder,
      // and "audit-log-<date>" for all of them is not a filename.
      a.download = `audit-log-${filters.source}-${new Date().toISOString().slice(0, 10)}.csv`
      a.click()
      URL.revokeObjectURL(url)
      if (total > EXPORT_MAX_ROWS) {
        setError(
          `Export capped at ${EXPORT_MAX_ROWS.toLocaleString()} rows (total matches: ${total.toLocaleString()}). Narrow the time range or filters for a complete export.`,
        )
      }
    } catch (err) {
      // User-cancelled exports aren't failures — clear the loading
      // state quietly without surfacing a scary message.
      if (err instanceof DOMException && err.name === "AbortError") return
      setError("Export failed")
    } finally {
      exportAbortRef.current = null
      setExporting(false)
    }
  }, [workspaceId, pagination, filters])

  useEffect(() => { fetchLogs() }, [fetchLogs])

  const total = pagination?.total ?? 0
  const totalPages = pagination?.total_pages ?? 1
  const rangeStart = (page - 1) * PAGE_SIZE + 1
  const rangeEnd = Math.min(page * PAGE_SIZE, total)
  const filtered = activeFilterChips(filters, {}).length > 0

  const accessCount = logs.filter(isSecurityRelevant).length

  return (
    <AuditAvatars.Provider value={avatars}>
    <AuditEntityAction.Provider value={onEntity ?? null}>
    <SettingsCard title={title} hideHeader>
      {/* The summary line (Harbor 4 v76): how many events over what, how many
          change who can reach what, the integrity check, refresh and export. */}
      <div data-slot="audit-events-head" className="flex flex-wrap items-center gap-x-3 gap-y-2 border-b border-border px-4 py-2.5">
        <h3 className="sr-only">{title}</h3>
        <span data-testid="audit-count" className="text-label text-muted-foreground">
          <b className="font-semibold text-foreground">{loading && !pagination ? "Loading…" : `${total.toLocaleString("en-US")} ${total === 1 ? "event" : "events"}`}</b>
          {rangeText ? ` · ${rangeText}` : ""}
          {accessCount > 0 && ` · ${accessCount} on this page change who can reach what`}
        </span>
        {summary}
        <span className="flex-1" />
        <Button
          variant="ghost"
          size="icon-sm"
          onClick={() => fetchLogs({ silent: true })}
          disabled={loading || refreshing}
          aria-label="Refresh audit log"
          title="Refresh"
          className="coarse:h-[44px] coarse:w-[44px]"
        >
          <RefreshCw className={cn("h-3.5 w-3.5", refreshing && "animate-spin")} />
        </Button>
        <Button
          variant="outline"
          size="sm"
          className="px-2.5 text-xs coarse:min-h-[44px]"
          onClick={handleExport}
          disabled={(pagination?.total ?? 0) === 0 || exporting || loading}
          aria-label="Export audit log to CSV"
        >
          <Download className={cn("h-3 w-3 mr-1.5", exporting && "animate-pulse")} />
          {exporting ? "Exporting…" : "Export CSV"}
        </Button>
        {exporting && (
          <Button
            variant="ghost"
            size="sm"
            className="px-2.5 text-xs text-muted-foreground hover:text-foreground coarse:min-h-[44px]"
            onClick={handleCancelExport}
            aria-label="Cancel export"
          >
            Cancel
          </Button>
        )}
      </div>

      {chart}

      {/* Error with stale data */}
      {error && logs.length > 0 && (
        <div role="alert" className="text-label text-destructive px-4 py-2 border-b border-border/40 bg-destructive/5">
          {error}
        </div>
      )}

      {/* Content */}
      {loading ? (
        Array.from({ length: 5 }).map((_, i) => (
          <div key={i} className={cn("px-4 py-2.5", i < 4 && "border-b border-border/40")}>
            <Skeleton className="h-3.5 w-full" />
          </div>
        ))
      ) : error && logs.length === 0 ? (
        // Only take over the pane when there is nothing to take over FROM.
        // A failed background refresh used to replace a perfectly good table
        // with a full-page error — and print the same message twice, once
        // here and once in the stale-data banner above, which promises the
        // opposite ("your rows are still here, they're just old").
        <div className="p-6 text-center">
          <p role="alert" className="text-xs text-destructive mb-3">{error}</p>
          <Button variant="outline" size="sm" className="px-2.5 text-xs coarse:min-h-[44px]" onClick={() => fetchLogs()}>
            Retry
          </Button>
        </div>
      ) : logs.length === 0 ? (
        <SettingsEmpty>
          <div className="flex flex-col items-center gap-3 py-6">
            <div className="icon-tile flex h-10 w-10 items-center justify-center rounded-lg">
              <Shield className="h-4 w-4" />
            </div>
            <div>
              <div className="text-sm font-medium text-foreground/80">
                {filtered ? "No events match these filters" : "No activity yet"}
              </div>
              <div className="text-label text-muted-foreground mt-0.5 max-w-xs">
                {filtered ? "Widen the time range or clear a filter." : "All state-changing actions will be logged here."}
              </div>
            </div>
          </div>
        </SettingsEmpty>
      ) : (
        <>
          {byDay(logs).map((bucket) => (
            <div key={bucket.day}>
              {/* A day is the unit people actually search in ("what happened
                  on the 27th"), and it is free to compute — the server
                  already returns newest-first. */}
              <h3 className="sticky top-0 z-10 border-b border-border bg-card/95 px-3 pb-1 pt-2.5 text-label font-medium text-muted-foreground backdrop-blur">
                {dayHeading(bucket.day)}
                <span className="ml-1.5 font-normal tabular-nums text-muted-foreground-soft">
                  · {bucket.logs.length}
                </span>
              </h3>
              {(groupRepeats ? foldRuns(bucket.logs) : bucket.logs.map((log) => ({ key: log.id, logs: [log] }))).map((group) =>
                group.logs.length > 1 ? (
                  <FoldedRun key={group.logs[0].id} group={group} highlightAccess={highlightAccess} />
                ) : (
                  <AuditRow
                    key={group.logs[0].id}
                    log={group.logs[0]}
                    highlightAccess={highlightAccess}
                    expanded={expandedId === group.logs[0].id}
                    onToggle={() =>
                      setExpandedId(expandedId === group.logs[0].id ? null : group.logs[0].id)
                    }
                  />
                ),
              )}
            </div>
          ))}

          {/* Pagination */}
          {total > 0 && (
            <div className="flex items-center justify-between gap-2 flex-wrap px-4 py-2.5 border-t border-border/40">
              <span className="text-micro text-muted-foreground tabular-nums">
                {rangeStart}–{rangeEnd} of {total.toLocaleString()} events
              </span>
              <div className="flex items-center gap-1.5">
                <Button
                  variant="outline"
                  size="sm"
                  className="px-2 text-xs coarse:min-h-[44px]"
                  disabled={page <= 1}
                  onClick={() => setPage((p) => Math.max(1, p - 1))}
                >
                  <ChevronLeft className="h-3 w-3 mr-1" />
                  Previous
                </Button>
                <Button
                  variant="outline"
                  size="sm"
                  className="px-2 text-xs coarse:min-h-[44px]"
                  disabled={page >= totalPages}
                  onClick={() => setPage((p) => p + 1)}
                >
                  Next
                  <ChevronRight className="h-3 w-3 ml-1" />
                </Button>
              </div>
            </div>
          )}
        </>
      )}
    </SettingsCard>
    </AuditEntityAction.Provider>
    </AuditAvatars.Provider>
  )
}

/** The verb's tone: what was made, changed, removed or broke. */
function verbTone(action: string): StatusTone {
  const tail = (action.includes(".") ? action.slice(action.lastIndexOf(".") + 1) : action).toLowerCase()
  if (/^(create|created|hired|rehired|add|added|invite|invited)$/.test(tail)) return "success"
  if (/^(delete|deleted|remove|removed|revoke|revoked|failed|deny)$/.test(tail)) return "danger"
  if (/^(revealed|download|reencrypt|escalate|rotate)$/.test(tail)) return "warn"
  if (/^(update|updated|role_change|patch|rename)$/.test(tail)) return "blue"
  return "muted"
}

/** An id-shaped name (run_…, msg_…, cuids) is shortened; the full value is on hover and in the details. */
function shortIdLabel(label: string): string {
  if (label.length > 28 && /^[a-z]+_[0-9a-z_]+$/i.test(label)) return `${label.slice(0, 14)}…${label.slice(-6)}`
  return label
}

const EMPTY_AVATARS: Record<string, string | null | undefined> = {}

function Actor({ user }: { user: AuditLog["user"] }) {
  const avatars = useContext(AuditAvatars)
  const label = personLabel(user?.full_name, user?.email ?? "")
  if (!label) {
    return (
      <span className="flex min-w-0 items-center gap-2 text-xs text-muted-foreground">
        <span className="grid h-5 w-5 shrink-0 place-items-center rounded-full bg-accent"><Cpu className="h-3 w-3" aria-hidden /></span>
        System
      </span>
    )
  }
  return (
    <span className="flex min-w-0 items-center gap-2 text-xs">
      <UserAvatar name={user?.full_name} email={user?.email ?? ""} src={user ? avatars[user.id] ?? null : null} className="h-5 w-5 shrink-0" textClassName="text-micro" />
      <span className="truncate text-foreground">{label}</span>
    </span>
  )
}

/**
 * One event, as a sentence: who, then what they did to which thing.
 *
 * The old row was "who · [verb] · TYPE · id-prefix", which never said WHICH
 * thing — you could not tell "created agent Riley" from "created agent Sam"
 * without going and looking the id up somewhere else.
 */
function AuditRow({
  log, expanded, onToggle, highlightAccess = true,
}: { log: AuditLog; expanded: boolean; onToggle: () => void; highlightAccess?: boolean }) {
  const label = entityLabel(log)
  const onEntity = useContext(AuditEntityAction)
  const security = highlightAccess && isSecurityRelevant(log)
  // Harbor 4 v76: the Audit log wears Activity's quiet row — dot · what ·
  // kind and action · who · time — and the detail opens under it.
  return (
    <div data-audit-weight={security ? "security" : "routine"} className="border-b border-border/60">
      <QuietRow
        id={`audit-${log.id}`}
        tone={verbTone(log.action) === "danger" ? "bad" : "neutral"}
        title={
          <span className="inline-flex min-w-0 items-center gap-1.5" title={label}>
            <span className="truncate">{shortIdLabel(label)}</span>
            {security && (
              <span title="Changes who can reach what" className="inline-flex">
                <KeyRound className="size-3 shrink-0 text-muted-foreground" aria-hidden />
                <span className="sr-only">Access</span>
              </span>
            )}
          </span>
        }
        reason={`${entityNoun(log.entity_type)} · ${actionVerb(log.action)}`}
        who={<Actor user={log.user} />}
        time={<span className="font-mono">{formatTimeOfDay(log.created_at)}</span>}
        open={expanded}
        onToggle={onToggle}
      >
        <div id={`audit-detail-${log.id}`} className="grid gap-2.5 pt-1">
          <dl className="grid max-w-3xl grid-cols-[minmax(84px,auto)_minmax(0,1fr)] gap-x-4 gap-y-1 text-label">
            <dt className="text-muted-foreground">Action</dt>
            <dd className="font-mono text-foreground/80">{log.action}</dd>
            <dt className="text-muted-foreground">Entity</dt>
            <dd className="truncate font-mono text-foreground/80" title={log.entity_id ?? ""}>{log.entity_type} · {log.entity_id ?? "—"}</dd>
            <dt className="text-muted-foreground">IP address</dt>
            <dd className="font-mono text-foreground/80">{log.ip_address ?? "—"}</dd>
            <dt className="text-muted-foreground">User agent</dt>
            <dd className="truncate font-mono text-foreground/80" title={log.user_agent ?? ""}>{log.user_agent ?? "—"}</dd>
          </dl>
          {log.metadata && Object.keys(log.metadata).length > 0 && (
            <pre className="max-h-32 max-w-3xl overflow-auto rounded border border-border/60 bg-muted/40 p-2 font-mono text-micro text-muted-foreground">
              {JSON.stringify(log.metadata, null, 2)}
            </pre>
          )}
          <div className="flex flex-wrap items-center gap-3 text-micro text-muted-foreground">
            {log.entity_id && onEntity && (
              <button
                type="button"
                onClick={() => onEntity(log.entity_id!, label)}
                className="max-w-full truncate text-label font-medium text-primary underline-offset-2 hover:underline coarse:min-h-[44px]"
              >
                Everything about {shortIdLabel(label)}
              </button>
            )}
            <span className="flex-1" />
            <span className="inline-flex items-center gap-1.5">
              <Shield className="h-3 w-3" aria-hidden />
              This record is immutable.
            </span>
          </div>
        </div>
      </QuietRow>
    </div>
  )
}

/**
 * A burst of the same event, folded to one line until asked to unfold.
 *
 * A reseed writes fifty-six agent deletions in two seconds. Rendered flat,
 * they bury whatever else happened that day under identical text; folded,
 * the day reads as "one thing happened fifty-six times" — which is what it
 * was — and the individual rows are one click away.
 */
function FoldedRun({ group, highlightAccess = true }: { group: AuditGroup; highlightAccess?: boolean }) {
  const [open, setOpen] = useState(false)
  const [expandedId, setExpandedId] = useState<string | null>(null)
  const first = group.logs[0]
  const security = highlightAccess && isSecurityRelevant(first)
  return (
    <div data-audit-weight={security ? "security" : "routine"} className="border-b border-border/60">
      <QuietRow
        id={`audit-run-${first.id}`}
        title={
          <span className="inline-flex min-w-0 items-center gap-1.5">
            <span className="truncate">{entityNoun(first.entity_type)}{group.logs.length === 1 ? "" : "s"}</span>
            <span className="font-mono text-micro font-normal text-muted-foreground">×{group.logs.length}</span>
            {security && <KeyRound className="size-3 shrink-0 text-muted-foreground" aria-label="Access" />}
          </span>
        }
        reason={`${group.logs.length} × ${actionVerb(first.action)}`}
        who={<Actor user={first.user} />}
        time={<span className="font-mono">{formatTimeOfDay(first.created_at)}</span>}
        open={open}
        onToggle={() => setOpen((v) => !v)}
      >
        <div className="-ml-3 border-l border-border">
          {group.logs.map((log) => (
            <AuditRow
              key={log.id}
              log={log}
              highlightAccess={highlightAccess}
              expanded={expandedId === log.id}
              onToggle={() => setExpandedId(expandedId === log.id ? null : log.id)}
            />
          ))}
        </div>
      </QuietRow>
    </div>
  )
}

/** Time of day only — the date is already on the group heading above. */
function formatTimeOfDay(iso: string): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return "--:--"
  // The wireframe's 24-hour clock ("09:16"); the app has no per-workspace time format.
  return d.toLocaleTimeString("en-GB", { hour: "2-digit", minute: "2-digit", hour12: false })
}
