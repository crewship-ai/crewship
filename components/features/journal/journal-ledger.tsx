"use client"

// The technical log and the fleet runs ledger — the Journal's Timeline and
// Runs tabs — drawn inside Activity for OWNER / ADMIN (F-02). The URL contract
// is the Journal's, unchanged (hooks/use-journal-url-state): every param an
// old /journal link carried means the same thing under /activity?section=log
// or ?section=runs, so lib/journal-redirect can hand them over verbatim.
//
// Who may see it is decided one level up, in ActivityWorkspace; this
// component is never mounted for anyone else.

import { useCallback, useEffect, useMemo, useRef, useState } from "react"
import { Activity, RadioTower, ScrollText } from "lucide-react"
import { useRouter } from "next/navigation"
import { StatusPill } from "@/components/ui/status-pill"
import { SubBar, SubBarBack } from "@/components/layout/sub-bar"
import { useWorkspace } from "@/hooks/use-workspace"
import { useBatchedPrepend, PREPEND_FLUSH_MS } from "@/hooks/use-batched-prepend"
import { useJournalList } from "@/hooks/use-journal-list"
import { useJournalStream } from "@/hooks/use-journal-stream"
import { useUserPreference } from "@/hooks/use-user-preference"
import { FleetRuns, FleetRunsPanel, FleetWindow, useFleetRuns } from "@/components/features/journal/fleet-runs"
import { TechnicalLog, TechnicalLogPanel } from "@/components/features/journal/technical-log"
import { SecondaryPanel, useCloseSecondaryPanelSheet } from "@/components/layout/secondary-panel"
import { PanelLevelHeaderWithToggle } from "@/components/layout/panel-level"
import { ActivityRange } from "@/components/features/activity-stream/activity-range"
import { useIsMobile } from "@/hooks/use-mobile"
import { rangeBounds, rangeLabel, type TimeRange as ActivityTimeRange } from "@/lib/activity-feed"
import { JournalSavedViews } from "@/components/features/journal/journal-saved-views"
import { ResourcesStrip } from "@/components/features/logs/resources-strip"
import type { CustomRange } from "@/components/features/logs/time-range-picker"
import type { JournalTimeRange } from "@/hooks/use-journal-url-state"
import { refreshRateMs, type RefreshRate } from "@/components/features/logs/refresh-rate-picker"
import type { ScopeOption, SeverityFilter } from "@/components/features/logs/logs-toolbar"
import { journalFiltersFromSearch, useJournalUrlState } from "@/hooks/use-journal-url-state"
import type { RunWindow } from "@/lib/runs-insights"
import { entryTypesForGroups } from "@/lib/journal-groups"
import { parseStructuredQuery } from "@/lib/log-search"
import { adminActivityUrl, type JournalView } from "@/lib/journal-redirect"
import { apiFetch } from "@/lib/api-fetch"
import type { JournalEntry } from "@/lib/types/journal"

/**
 * Cap on entries kept in memory. Generous enough to hold a full
 * Grafana-style "show me everything in the time range" window for
 * busy workspaces; small enough to keep the filter chain + virtuoso
 * + histogram + stats rail all responsive on a laptop.
 */
const JOURNAL_MAX_ENTRIES = 5000

export type JournalLedgerView = Exclude<JournalView, "spend">

/** The Journal's tab names, as Activity shows them. */
export const JOURNAL_LEDGER_LABEL: Record<JournalLedgerView, string> = {
  log: "Technical log",
  runs: "Fleet runs",
}

interface CrewSummary {
  id: string
  name: string
  icon?: string | null
  color?: string | null
  avatar_style?: string | null
}
interface AgentSummary {
  id: string
  name: string
  crew_id?: string | null
  avatar_seed?: string | null
  avatar_style?: string | null
  crew?: { avatar_style?: string | null } | null
}

export function JournalLedger({
  view,
  actions,
}: {
  view: JournalLedgerView
  /** Top-bar actions of the Activity page (the Activity / Spend segment). */
  actions?: React.ReactNode
}) {
  const { workspaceId, loading: wsLoading } = useWorkspace()
  const router = useRouter()

  // ── The URL IS the filter state ─────────────────────────────────────────
  //
  // Not a copy of it. Every value below is a pure read of `searchParams`, so
  // a same-pathname `router.push` — a run row opening its trace, an in-app
  // link into /journal?… while the page is already mounted — moves the whole
  // page instead of only the address bar. It also means there is no mirror
  // effect writing the URL back, and therefore no way for a render to
  // schedule a navigation: the state→URL→state loop that made the original
  // author freeze these values at mount cannot form. Writes happen in event
  // handlers only. See hooks/use-journal-url-state.ts.
  const { state: url, search: urlSearch, setParams } = useJournalUrlState()
  const { timeRange, customRange, crewId, agentId, traceId, missionId, severity, muted } = url

  const setCustomRange = useCallback(
    (next: CustomRange | null) => {
      if (!next) setParams({ from: null, to: null })
      else setParams({ time: "custom", from: String(next.fromMs), to: String(next.toMs) })
    },
    [setParams],
  )

  const setAgentId = useCallback(
    (id: string) => setParams({ agent_id: id || null }),
    [setParams],
  )
  const setTraceId = useCallback(
    (id: string) => setParams({ trace_id: id || null }),
    [setParams],
  )
  // One issue's timeline — the way in from the issue page ("Journal for
  // ENG-4"), and the way an expanded row jumps to everything about its issue.
  const setMissionId = useCallback(
    (id: string) => setParams({ mission_id: id || null }),
    [setParams],
  )
  // Severity + muted-groups are LIFTED out of LogsPanel so we can mirror
  // them as server-side filters. The previous client-only filtering
  // silently dropped matches when the 5,000-entry buffer cap kicked in
  // — muting "container" might leave zero events visible because the
  // server already returned the most recent 5k container.metrics rows.
  const setSeverity = useCallback(
    (next: SeverityFilter) => setParams({ severity: next === "all" ? null : next }),
    [setParams],
  )
  // Live-tail pause is a session control, not a view: it says "stop moving
  // while I read this", which is meaningless to whoever opens the link.
  const [live, setLive] = useState(true)
  // Auto-refresh cadence — defaults to "live" (SSE-driven, no polling)
  // so we don't load the backend with redundant requests when a
  // working stream is already pushing events. Pollers (5s/10s/…) are
  // additive on top of SSE for users who want a hard freshness floor.
  const [refreshRate] = useUserPreference<RefreshRate>(
    "journal.timeline.refreshRate",
    "live",
  )

  // Per-user list of entry types to hide from the Timeline. Defaults to
  // ["container.metrics"] — those are high-volume performance samples
  // already visualised in the resources strip; rendering them in the
  // event log buries everything else under stats noise. Users can flip
  // them back on via the toolbar chip; the choice is persisted server-
  // side via /api/v1/me/preferences so it survives reload + new device.
  const [excludedTypes, setExcludedTypes] = useUserPreference<string[]>(
    "journal.timeline.excludedTypes",
    ["container.metrics"],
  )

  const activeTab = view

  // Crew + agent options for the toolbar selects.
  const [crews, setCrews] = useState<ScopeOption[]>([])
  const [agents, setAgents] = useState<ScopeOption[]>([])

  useEffect(() => {
    if (!workspaceId) {
      setCrews([])
      return
    }
    let cancelled = false
    ;(async () => {
      try {
        const res = await apiFetch(`/api/v1/crews?workspace_id=${workspaceId}`)
        if (!res.ok) return
        const json = (await res.json()) as CrewSummary[]
        if (!cancelled && Array.isArray(json)) {
          setCrews(
            json.map((c) => ({
              id: c.id,
              name: c.name,
              icon: c.icon ?? null,
              color: c.color ?? null,
            })),
          )
        }
      } catch {
        /* leave empty on failure */
      }
    })()
    return () => { cancelled = true }
  }, [workspaceId])

  useEffect(() => {
    if (!workspaceId) {
      setAgents([])
      return
    }
    let cancelled = false
    const url = crewId
      ? `/api/v1/agents?workspace_id=${workspaceId}&crew_id=${crewId}`
      : `/api/v1/agents?workspace_id=${workspaceId}`
    ;(async () => {
      try {
        const res = await apiFetch(url)
        if (!res.ok) return
        const json = (await res.json()) as AgentSummary[]
        if (!cancelled && Array.isArray(json)) {
          setAgents(
            json.map((a) => ({
              id: a.id,
              name: a.name,
              avatarSeed: a.avatar_seed ?? null,
              avatarStyle: a.avatar_style ?? a.crew?.avatar_style ?? null,
            })),
          )
        }
      } catch {
        /* leave empty on failure */
      }
    })()
    return () => { cancelled = true }
  }, [workspaceId, crewId])

  // Crew change clears any agent selection that's no longer in scope — one
  // navigation, so Back does not step through a crew/agent pair that was
  // never on screen.
  const onCrewChange = useCallback(
    (id: string) => setParams({ crew_id: id || null, agent_id: null }),
    [setParams],
  )

  // ── Search box ──────────────────────────────────────────────────────────
  //
  // The field keeps its own draft (TechnicalLog) and commits after a pause;
  // the committed value lives in `?q=`.
  const commitSearch = useCallback(
    (next: string) => {
      // `replace`, not `push`: typing is continuous input, and one history
      // entry per 300 ms pause would bury the view the user came from.
      setParams({ q: next || null }, { replace: true })
    },
    [setParams],
  )
  const serverQuery = url.q

  // Structured-query split: tokens like `agent:viktor severity:error
  // type:exec.command` get peeled off the search box and routed to
  // server-side query params instead of being narrowed client-side over
  // the 5,000-row buffer. Free text + payload keys (`payload.foo:bar`)
  // stay in clientSearchQuery and feed LogsPanel's local matcher.
  const structured = useMemo(() => parseStructuredQuery(serverQuery), [serverQuery])

  const queryParams = useMemo<Record<string, string | undefined>>(() => {
    // One reading of the range for the server and the picker: a preset with no end stays open (live
    // entries keep arriving); only Yesterday and a custom window send an end.
    const b = rangeBounds(journalToActivityRange(timeRange, customRange, Date.now()), Date.now())
    const since = b.since > 0 ? new Date(b.since).toISOString() : undefined
    const until = b.until != null ? new Date(b.until).toISOString() : undefined
    // Server-side severity: skip when "all" so we don't bind a filter.
    const severityParam = severity === "all" ? undefined : severity
    // Server-side mute → exclude_entry_type. "other" can't be expanded
    // server-side (its membership is the complement of every known
    // type) so it remains client-only — entryTypesForGroups handles
    // that gracefully by returning [] for "other". User-pref
    // excludedTypes layers on top so the high-noise metric stream can
    // be hidden without muting the whole "container" group (which
    // would also drop snapshots + status changes).
    const groupExcludes = entryTypesForGroups(muted)
    const excludeTypes = Array.from(new Set([...groupExcludes, ...excludedTypes]))
    // structured.serverParams takes precedence over scope-level
    // filters when both are set so the user can use the search box to
    // pin one specific agent/crew/trace without first clearing the
    // toolbar selects. trace_id from URL still wins over an
    // unstructured token if both somehow coexist.
    return {
      crew_id: structured.serverParams.crew_id ?? (crewId || undefined),
      agent_id: structured.serverParams.agent_id ?? (agentId || undefined),
      trace_id: traceId || structured.serverParams.trace_id || undefined,
      mission_id: missionId || undefined,
      entry_type: structured.serverParams.entry_type,
      severity: structured.serverParams.severity ?? severityParam,
      actor_type: structured.serverParams.actor_type,
      priority: structured.serverParams.priority,
      exclude_entry_type: excludeTypes.length > 0 ? excludeTypes.join(",") : undefined,
      q: structured.clientQuery.trim() || undefined,
      since,
      until,
    }
  }, [timeRange, customRange, crewId, agentId, traceId, missionId, severity, muted, excludedTypes, structured])

  // Only the Timeline tab consumes the journal list + SSE stream.
  const timelineEnabled = !wsLoading && activeTab === "log"
  const { entries, nextCursor, loading, loadingMore, error, refresh, loadMore, prependLive } =
    useJournalList({
      workspaceId,
      params: queryParams,
      enabled: timelineEnabled,
      maxEntries: JOURNAL_MAX_ENTRIES,
    })

  const liveRef = useRef(live)
  useEffect(() => { liveRef.current = live }, [live])

  // SSE prepend batching — chatty workspaces can fire 50+ events/sec.
  // Without batching, each event triggers a state update + full filter
  // chain re-render (toolbar counts, histogram 60 buckets, virtuoso
  // viewport, stats rail). useBatchedPrepend buffers a flush window and
  // hands the group to prependLive as one array, so the buffer is scanned
  // once for the whole flush rather than once per event.
  // Keyed on the query the entries were fetched under AND on the pause
  // state, so a batch buffered under one filter cannot land in the list that
  // replaced it, and pausing the tail drops what is still in flight instead
  // of letting it arrive 250 ms later.
  const liveScopeKey = useMemo(
    () => `${live ? "live" : "paused"}|${timelineEnabled ? "on" : "off"}|${JSON.stringify(queryParams)}`,
    [live, timelineEnabled, queryParams],
  )
  const pushLive = useBatchedPrepend(prependLive, PREPEND_FLUSH_MS, liveScopeKey)
  const handleLive = useCallback(
    (entry: JournalEntry) => {
      if (!liveRef.current) return // live tail paused
      pushLive(entry)
    },
    [pushLive],
  )
  const {
    status: streamStatus,
    lastError: streamError,
    gapDetected: streamGap,
    reconnect: reconnectStream,
  } = useJournalStream({
    workspaceId,
    params: queryParams,
    enabled: timelineEnabled,
    onEntry: handleLive,
  })

  // Re-open the stream AND re-read the head: a fallback that could not walk
  // back far enough left a hole in the buffer, and reconnecting alone would
  // leave it there permanently.
  const handleReconnect = useCallback(() => {
    reconnectStream()
    void refresh()
  }, [reconnectStream, refresh])

  // Periodic auto-refresh — only when the user has explicitly opted
  // in via the picker. "live" / "off" → no timer.
  useEffect(() => {
    if (!timelineEnabled) return
    const ms = refreshRateMs(refreshRate)
    if (ms === null) return
    const id = setInterval(() => {
      if (!liveRef.current) return // paused live tail → don't auto-refresh either
      void refresh()
    }, ms)
    return () => clearInterval(id)
  }, [timelineEnabled, refreshRate, refresh])

  // Eager pagination — once the initial fetch lands, keep walking the
  // cursor until the backend reports no more pages OR we hit the
  // in-memory cap. This is the Elastic Discover / Grafana Logs
  // behaviour: the time-range select determines what the user sees,
  // not a scroll position. Scroll-triggered loadMore is intentionally
  // not wired so the list stays "what's in the window" and nothing
  // sneaks in mid-scroll.
  useEffect(() => {
    if (!timelineEnabled) return
    if (loading || loadingMore) return
    if (!nextCursor) return
    if (entries.length >= JOURNAL_MAX_ENTRIES) return
    void loadMore()
  }, [timelineEnabled, loading, loadingMore, nextCursor, entries.length, loadMore])

  // ── Runs tab ────────────────────────────────────────────────────────────
  // Window / status / trigger / page were component state, so "the CRON runs
  // that failed this week" could only be handed over as instructions. Each
  // filter change drops the page number in the SAME navigation — a page 3
  // carried across a filter change lands on an empty table, and resetting it
  // in a second write would make Back step through a view nobody saw.
  const setRunWindow = useCallback(
    // Clear the page for the same reason status and trigger do: a narrower
    // window can leave the reader on a page that no longer exists, and an
    // empty page 3 reads as "no runs" rather than as "you are past the end".
    (next: RunWindow) =>
      setParams({ run_window: next === "24h" ? null : next, run_page: null }),
    [setParams],
  )
  const setRunStatus = useCallback(
    (next: string) => setParams({ run_status: next === "all" ? null : next, run_page: null }),
    [setParams],
  )
  const setRunTrigger = useCallback(
    (next: string) => setParams({ run_trigger: next === "all" ? null : next, run_page: null }),
    [setParams],
  )
  const setRunPage = useCallback(
    (next: number) => setParams({ run_page: next <= 1 ? null : String(next) }),
    [setParams],
  )

  // ── Saved views ─────────────────────────────────────────────────────────
  // A saved view is exactly this page's URL params, so it stores them
  // verbatim and applying one replaces the whole set — a view that does not
  // name `severity` has to CLEAR it, not inherit whatever is on screen.
  // Views are stored in the Journal's vocabulary (`tab=runs`, not
  // `section=runs`) so the ones saved before F-02 — and the CLI's
  // `--filters '{"params":{"tab":"runs"}}'` — keep meaning the same thing.
  const savedViewFilters = useMemo(() => {
    const filters = journalFiltersFromSearch(urlSearch)
    delete filters.tab
    if (activeTab === "runs") filters.tab = "runs"
    return filters
  }, [urlSearch, activeTab])
  const applySavedView = useCallback(
    (params: Record<string, string>) => {
      const sp = new URLSearchParams(params)
      const tab = sp.get("tab")
      router.push(adminActivityUrl(sp, tab === "runs" ? "runs" : tab === "spend" ? "spend" : "log"), { scroll: false })
    },
    [router],
  )

  // ── Time: Activity's picker, mapped onto the Journal's `time` / `from` / `to` ──
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    const id = setInterval(() => setNow(Date.now()), 60_000)
    return () => clearInterval(id)
  }, [])
  const activityRange = useMemo(() => journalToActivityRange(timeRange, customRange, now), [timeRange, customRange, now])
  const pickRange = useCallback((r: ActivityTimeRange) => setParams(activityToJournalRange(r, Date.now())), [setParams])
  // A slice picked on the strip narrows the range; "‹ Back to …" restores the one before.
  const [zoomFrom, setZoomFrom] = useState<ActivityTimeRange | null>(null)
  const stripWindow = useMemo(() => {
    const b = rangeBounds(activityRange, now)
    // All time has no start: the strip begins at the oldest loaded entry.
    const oldest = entries.length > 0 ? Math.min(...entries.map((e) => Date.parse(e.ts)).filter(Number.isFinite)) : now - 7 * 86_400_000
    return { fromMs: b.since > 0 ? b.since : Math.min(oldest, now - 3_600_000), toMs: b.until ?? now }
  }, [activityRange, now, entries])

  // ── Fleet runs: one fetch for the panel and the page ──
  const fleet = useFleetRuns({
    workspaceId,
    enabled: !wsLoading && activeTab === "runs",
    window: url.runWindow,
    status: url.runStatus,
    trigger: url.runTrigger,
    page: url.runPage,
  })

  const isMobile = useIsMobile()
  const closeSheet = useCloseSecondaryPanelSheet()
  const label = JOURNAL_LEDGER_LABEL[activeTab]
  const metricsHidden = excludedTypes.includes("container.metrics")
  const savedViews = (
    <JournalSavedViews workspaceId={workspaceId} filters={savedViewFilters} onApply={applySavedView} />
  )

  return (
    <div className="flex min-h-0 flex-1 flex-col bg-background">
      {/* Harbor 4: the path is the heading (Activity › Technical log), each crumb a link; no tabs. */}
      <SubBar
        icon={Activity}
        title="Activity"
        section={label}
        path={[{ label }]}
        ariaLabel="Activity"
        // A phone names the ledger in the top bar with the way back ("‹ Technical log").
        leading={isMobile ? <SubBarBack label="Activity" onClick={() => router.push("/activity")} /> : undefined}
        meta={activeTab === "log" && (streamGap || !["connected", "connecting", "idle"].includes(streamStatus)) ? (
          <StreamStatus status={streamStatus} error={streamError} gapDetected={streamGap} onReconnect={handleReconnect} />
        ) : undefined}
        actions={
          <>
            {actions}
            {actions && <span aria-hidden className="mx-1 h-5 w-px bg-border" />}
            {activeTab === "log"
              ? !isMobile && <ActivityRange value={activityRange} onChange={(r) => { setZoomFrom(null); pickRange(r) }} now={now} extra={TECH_LOG_EXTRA_RANGES} />
              : !isMobile && <FleetWindow value={url.runWindow} onChange={setRunWindow} />}
          </>
        }
      />
      <div className="flex min-h-0 flex-1">
        <SecondaryPanel id="activity" label="Filters">
          <div className="flex min-h-0 flex-1 flex-col">
            <PanelLevelHeaderWithToggle
              parent="Activity"
              onBack={() => router.push("/activity")}
              icon={activeTab === "log" ? ScrollText : Activity}
              title={label}
              count="Admins"
            />
            <div className="min-h-0 flex-1 overflow-y-auto pb-3" data-testid="ledger-panel">
              {activeTab === "log" ? (
                <TechnicalLogPanel
                  entries={entries}
                  agents={agents}
                  severity={severity}
                  onSeverity={(s) => { setSeverity(s); closeSheet() }}
                  agentId={agentId}
                  onAgent={(id) => { setAgentId(id); closeSheet() }}
                  crews={crews}
                  crewId={crewId}
                  onCrew={(id) => { onCrewChange(id); closeSheet() }}
                  traceId={traceId}
                  onTrace={(id) => { setTraceId(id); closeSheet() }}
                  query={url.q}
                  onQuery={(q) => { commitSearch(q); closeSheet() }}
                  savedViews={savedViews}
                />
              ) : (
                <>
                  <FleetRunsPanel
                    insights={fleet.insights}
                    status={url.runStatus}
                    onStatus={(s) => { setRunStatus(s); closeSheet() }}
                    trigger={url.runTrigger}
                    onTrigger={(t) => { setRunTrigger(t); closeSheet() }}
                  />
                  <div className="px-1 pt-2">{savedViews}</div>
                </>
              )}
            </div>
          </div>
        </SecondaryPanel>
        <main className="min-h-0 min-w-0 flex-1 overflow-y-auto" aria-label={label}>
          {/* A phone opens the panel (the filters) from the top bar's panel button. */}
          {isMobile && (
            <div className="flex flex-wrap items-center gap-2 px-3 pt-3">
              {activeTab === "log" ? (
                <ActivityRange value={activityRange} onChange={(r) => { setZoomFrom(null); pickRange(r) }} now={now} compact extra={TECH_LOG_EXTRA_RANGES} />
              ) : (
                <FleetWindow value={url.runWindow} onChange={setRunWindow} />
              )}
            </div>
          )}
          {activeTab === "log" ? (
            <TechnicalLog
              entries={entries}
              loading={loading}
              error={error}
              agents={agents}
              window={stripWindow}
              endsToday={rangeBounds(activityRange, now).until == null}
              onZoom={(r) => {
                setZoomFrom((z) => z ?? activityRange)
                setCustomRange({ fromMs: Math.round(r.fromMs), toMs: Math.round(Math.min(r.toMs, Date.now())) })
              }}
              zoomBack={zoomFrom ? { label: rangeLabel(zoomFrom).toLowerCase(), onClick: () => { pickRange(zoomFrom); setZoomFrom(null) } } : null}
              severity={severity}
              onSeverity={setSeverity}
              query={url.q}
              onQuery={commitSearch}
              traceId={traceId}
              onTrace={setTraceId}
              agentId={agentId}
              onAgent={setAgentId}
              missionId={missionId}
              onClearMission={() => setMissionId("")}
              hiddenGroups={[...muted]}
              onShowGroup={(g) => {
                const rest = [...muted].filter((m) => m !== g)
                setParams({ mute: rest.length > 0 ? rest.join(",") : null })
              }}
              live={live}
              onLive={setLive}
              metricsHidden={metricsHidden}
              onMetricsHidden={(hide) =>
                setExcludedTypes(hide ? [...excludedTypes, "container.metrics"] : excludedTypes.filter((t) => t !== "container.metrics"))
              }
              onClearAll={() => setParams({ severity: null, q: null, trace_id: null, agent_id: null, crew_id: null, mission_id: null, mute: null })}
              cappedAt={entries.length >= JOURNAL_MAX_ENTRIES ? JOURNAL_MAX_ENTRIES : undefined}
              resources={<ResourcesStrip workspaceId={workspaceId} crewId={crewId} mode={crewId ? "single" : "aggregate"} />}
            />
          ) : (
            <FleetRuns
              data={fleet}
              window={url.runWindow}
              page={url.runPage}
              onPageChange={setRunPage}
              filtered={url.runStatus !== "all" || url.runTrigger !== "all"}
              onClearFilters={() => setParams({ run_status: null, run_trigger: null, run_page: null })}
              onTechnicalLog={(runId) => router.push(`/activity?section=log&trace_id=${encodeURIComponent(runId)}`)}
            />
          )}
        </main>
      </div>
    </div>
  )
}

/** The Technical log's presets beyond Activity's (it had them before the shared picker). */
export const TECH_LOG_EXTRA_RANGES = ["5m", "15m", "90d", "all"] as const

/** The Journal's time (`time` + `from`/`to`) as Activity's range, for the shared picker. */
export function journalToActivityRange(time: JournalTimeRange, custom: CustomRange | null | undefined, now: number): ActivityTimeRange {
  if (time === "custom") return custom ? { key: "custom", from: custom.fromMs, to: custom.toMs } : { key: "custom", from: now - 86_400_000, to: now }
  return { key: time }
}

/**
 * Activity's range as the Journal's URL patch. Every preset stays a preset, so it keeps its name
 * and an open-ended one (Today, This week, Last …) keeps following new entries; only a custom
 * window is written as from/to.
 */
export function activityToJournalRange(r: ActivityTimeRange, now: number): { time: string | null; from: string | null; to: string | null } {
  if (r.key === "24h") return { time: null, from: null, to: null }
  if (r.key !== "custom") return { time: r.key, from: null, to: null }
  const b = rangeBounds(r, now)
  return { time: "custom", from: String(Math.round(b.since)), to: String(Math.round(b.until ?? now)) }
}

/**
 * Connection state, and — when the feed is degraded — a way out of it.
 *
 * "Polling" used to be a dead end: the hook fell back on the first stream
 * error and never tried again, so the badge sat there for the rest of the
 * session with no explanation and nothing to click. It now reconnects on
 * its own; this surfaces the reason (`error`) and offers an immediate retry
 * that also re-reads the head, which is the only thing that can fill a gap
 * the fallback could not backfill.
 */
function StreamStatus({
  status,
  error,
  gapDetected = false,
  onReconnect,
}: {
  status: string
  error?: string | null
  gapDetected?: boolean
  onReconnect?: () => void
}) {
  // Live is said once, by the toolbar's Live button; only a degraded feed speaks here.
  if ((status === "connected" || status === "connecting" || status === "idle") && !gapDetected) return null

  // Degraded: polling, offline, or live-but-with-a-hole. All of these are
  // states the user can act on, so the pill sits inside a button.
  const label = gapDetected
    ? "Entries missing"
    : status === "polling"
      ? "Polling"
      : "Offline"
  const tone = gapDetected || status === "error" ? "danger" : "warn"
  const title = [
    error ?? (status === "polling" ? "Live stream unavailable — falling back to polling." : null),
    onReconnect ? "Click to reconnect and reload the window." : null,
  ]
    .filter(Boolean)
    .join(" ")

  const pill = <StatusPill tone={tone} icon={<RadioTower className="h-3 w-3" />} label={label} />
  if (!onReconnect) {
    return <span title={title}>{pill}</span>
  }
  return (
    <button
      type="button"
      onClick={onReconnect}
      title={title}
      aria-label={`${label} — reconnect`}
      className="rounded-full transition-opacity hover:opacity-80"
    >
      {pill}
    </button>
  )
}
