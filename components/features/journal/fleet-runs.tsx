"use client"

// Fleet runs (Harbor 4, activity.js fleetRuns + frPanel): every run of every
// agent and routine for whoever looks after the fleet, OWNER / ADMIN only.
//
//   Running now  — the live runs as small cards (one click opens the row)
//   Numbers      — runs, succeeded, could not finish, took (median) for the window
//   Breakdown    — by trigger / top crews / by model, neutral bars
//   Runs         — quiet rows, the detail under the row, "Technical log of this run"
//
// The panel (FleetRunsPanel) holds the filters: status and trigger, the same
// `run_status` / `run_trigger` URL keys the Journal's Runs tab wrote. The data
// is the one the old RunsView read (/api/v1/runs, /api/v1/runs/insights); the
// hook is shared by the panel and the page so both count the same thing.

import { toast } from "@/lib/toast"
import { writeClipboard } from "@/lib/clipboard"
import { useCallback, useEffect, useRef, useState } from "react"
import Link from "next/link"
import { Activity, ChevronLeft, ChevronRight, Play, ScrollText, Link2 } from "lucide-react"

import { Button } from "@/components/ui/button"
import { AgentAvatar } from "@/components/ui/agent-avatar"
import { PageEmpty, PageError, PageLoading, PageNoResults } from "@/components/layout/page-state"
import { QuietList, QuietRow, useQuietOpen, type QuietTone } from "@/components/layout/quiet-row"
import { SidebarRow, SidebarSection } from "@/components/layout/sidebar-kit"
import { useRealtimeEvent } from "@/hooks/use-realtime"
import { apiFetch } from "@/lib/api-fetch"
import { entityHref } from "@/lib/entity-links"
import { RUN_WINDOWS, WINDOW_LABEL, barPercent, maxTotal, shortModel, successRate, type RunInsights, type RunWindow } from "@/lib/runs-insights"
import { formatDurationBetween, formatDurationMillis, formatRelativeShort } from "@/lib/time"
import { cn } from "@/lib/utils"
import { fullLink } from "@/lib/public-address"

/** A run recovered without a known end is recorded as ending at its start. */
function took(run: { started_at: string | null; finished_at: string | null }): string {
  if (!run.started_at || run.finished_at === run.started_at) return "—"
  return formatDurationBetween(run.started_at, run.finished_at)
}

export interface FleetRun {
  id: string
  agent_id: string
  status: string
  trigger_type: string
  kind?: string
  started_at: string | null
  finished_at: string | null
  error_message: string | null
  exit_code: number | null
  created_at: string
  model?: string
  agent_name?: string
  agent_slug?: string
  crew_name?: string
  crew_slug?: string
  mission_id?: string
  mission_identifier?: string
}

interface RunsResponse {
  data: FleetRun[]
  stats: { running: number; today: number; failed: number }
  pagination: { page: number; limit: number; total: number; total_pages: number }
}

export const FLEET_PAGE_SIZE = 25
const LIVE_LIMIT = 25

/** The run statuses the list filters by, in the words Activity uses. */
export const FLEET_STATUS: { id: string; label: string }[] = [
  { id: "RUNNING", label: "Running" },
  { id: "FAILED", label: "Could not finish" },
  { id: "TIMEOUT", label: "Timed out" },
  { id: "COMPLETED", label: "Completed" },
  { id: "CANCELLED", label: "Cancelled" },
]

/** Trigger keys the server stores, as the product names them elsewhere (CRON is "Schedule"). */
export const FLEET_TRIGGER: { id: string; label: string }[] = [
  { id: "CRON", label: "Schedule" },
  { id: "WEBHOOK", label: "Webhook" },
  { id: "USER", label: "User" },
  { id: "AGENT", label: "Agent" },
  { id: "SYSTEM", label: "System" },
]

export function triggerLabel(key: string, kind?: string): string {
  if (!key) return kind === "pipeline" ? "Routine" : "Other"
  if (key === "SCHEDULE") return "Schedule"
  if (key === "unknown") return "Other"
  return FLEET_TRIGGER.find((t) => t.id === key)?.label ?? key.charAt(0) + key.slice(1).toLowerCase()
}

export function runTone(status: string): QuietTone {
  const s = status.toUpperCase()
  if (s === "RUNNING") return "running"
  if (s === "FAILED" || s === "TIMEOUT") return "bad"
  if (s === "COMPLETED") return "good"
  return "neutral"
}

export function statusWord(status: string): string {
  return FLEET_STATUS.find((x) => x.id === status.toUpperCase())?.label ?? status.charAt(0) + status.slice(1).toLowerCase()
}

/** Who ran it: the agent, or "Routine run" for a routine (it has no agent). */
export function runName(run: FleetRun): string {
  return run.agent_name || (run.kind === "pipeline" ? "Routine run" : "Run")
}

export interface FleetRunsData {
  runs: FleetRun[]
  total: number
  totalPages: number
  insights: RunInsights | null
  live: FleetRun[]
  loading: boolean
  error: string | null
  refresh: () => void
}

/** The runs page, the window's numbers and the live runs; refreshed on run events. */
export function useFleetRuns({
  workspaceId,
  enabled,
  window,
  status,
  trigger,
  page,
}: {
  workspaceId: string | null
  enabled: boolean
  window: RunWindow
  status: string
  trigger: string
  page: number
}): FleetRunsData {
  const [data, setData] = useState<RunsResponse | null>(null)
  const [insights, setInsights] = useState<RunInsights | null>(null)
  const [live, setLive] = useState<FleetRun[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const reqs = useRef<{ list?: AbortController; ins?: AbortController; live?: AbortController }>({})

  const fetchList = useCallback(async (silent = false) => {
    if (!workspaceId || !enabled) return
    reqs.current.list?.abort()
    const ac = new AbortController()
    reqs.current.list = ac
    if (!silent) setLoading(true)
    try {
      const p = new URLSearchParams({ workspace_id: workspaceId, page: String(page), limit: String(FLEET_PAGE_SIZE) })
      if (status !== "all") p.set("status", status)
      if (trigger !== "all") p.set("trigger", trigger)
      const res = await apiFetch(`/api/v1/runs?${p}`, { signal: ac.signal })
      if (ac.signal.aborted) return
      if (!res.ok) {
        setError("The runs could not be loaded.")
        return
      }
      setData((await res.json()) as RunsResponse)
      setError(null)
    } catch {
      if (!ac.signal.aborted) setError("The runs could not be loaded.")
    } finally {
      if (!ac.signal.aborted) setLoading(false)
    }
  }, [workspaceId, enabled, page, status, trigger])

  const fetchInsights = useCallback(async () => {
    if (!workspaceId || !enabled) return
    reqs.current.ins?.abort()
    const ac = new AbortController()
    reqs.current.ins = ac
    try {
      const res = await apiFetch(`/api/v1/runs/insights?${new URLSearchParams({ workspace_id: workspaceId, window })}`, { signal: ac.signal })
      if (res.ok && !ac.signal.aborted) setInsights((await res.json()) as RunInsights)
    } catch {
      /* the numbers are a summary; the list still answers */
    }
  }, [workspaceId, enabled, window])

  const fetchLive = useCallback(async () => {
    if (!workspaceId || !enabled) return
    reqs.current.live?.abort()
    const ac = new AbortController()
    reqs.current.live = ac
    try {
      const p = new URLSearchParams({ workspace_id: workspaceId, status: "RUNNING", limit: String(LIVE_LIMIT) })
      const res = await apiFetch(`/api/v1/runs?${p}`, { signal: ac.signal })
      if (res.ok && !ac.signal.aborted) setLive(((await res.json()) as RunsResponse).data ?? [])
    } catch {
      /* non-critical */
    }
  }, [workspaceId, enabled])

  useEffect(() => {
    void fetchList()
    const r = reqs.current
    return () => r.list?.abort()
  }, [fetchList])
  useEffect(() => {
    void fetchInsights()
    const r = reqs.current
    return () => r.ins?.abort()
  }, [fetchInsights])
  useEffect(() => {
    void fetchLive()
    const r = reqs.current
    return () => r.live?.abort()
  }, [fetchLive])

  const refresh = useCallback(() => {
    void fetchList(true)
    void fetchInsights()
    void fetchLive()
  }, [fetchList, fetchInsights, fetchLive])
  useRealtimeEvent("run.started", refresh)
  useRealtimeEvent("run.completed", refresh)
  useRealtimeEvent("run.failed", refresh)
  useRealtimeEvent("pipeline.run.started", refresh)
  useRealtimeEvent("pipeline.run.completed", refresh)
  useRealtimeEvent("pipeline.run.failed", refresh)

  return {
    runs: data?.data ?? [],
    total: data?.pagination.total ?? 0,
    totalPages: data?.pagination.total_pages ?? 1,
    insights,
    live,
    loading,
    error,
    refresh,
  }
}

/** The Fleet runs level of the Activity panel: Status and Trigger narrow the list on the right. */
export function FleetRunsPanel({
  insights,
  status,
  onStatus,
  trigger,
  onTrigger,
}: {
  insights: RunInsights | null
  status: string
  onStatus: (s: string) => void
  trigger: string
  onTrigger: (t: string) => void
}) {
  const t = insights?.totals
  const count: Record<string, number | undefined> = {
    RUNNING: t?.running,
    FAILED: t?.failed,
    COMPLETED: t?.succeeded,
  }
  const triggerCount = (id: string) => insights?.by_trigger.find((c) => c.key === id || (id === "CRON" && c.key === "SCHEDULE"))?.total
  return (
    <>
      <SidebarSection label="Status">
        <ul aria-label="Status">
          <SidebarRow selected={status === "all"} onSelect={() => onStatus("all")}>
            <Activity className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
            <span className="min-w-0 flex-1 truncate">All runs</span>
          </SidebarRow>
          {FLEET_STATUS.map((s) => (
            <SidebarRow key={s.id} selected={status === s.id} onSelect={() => onStatus(status === s.id ? "all" : s.id)}>
              <Activity className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
              <span className="min-w-0 flex-1 truncate">{s.label}</span>
              {count[s.id] != null && <span className="text-micro tabular-nums text-muted-foreground">{count[s.id]}</span>}
            </SidebarRow>
          ))}
        </ul>
      </SidebarSection>
      <SidebarSection label="Trigger">
        <ul aria-label="Trigger">
          {FLEET_TRIGGER.map((x) => {
            const n = triggerCount(x.id)
            return (
              <SidebarRow key={x.id} selected={trigger === x.id} onSelect={() => onTrigger(trigger === x.id ? "all" : x.id)}>
                <Play className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
                <span className="min-w-0 flex-1 truncate">{x.label}</span>
                {n != null && <span className="text-micro tabular-nums text-muted-foreground">{n}</span>}
              </SidebarRow>
            )
          })}
        </ul>
      </SidebarSection>
    </>
  )
}

/** "Last 24 hours · 7 days · 30 days": the window the numbers count. */
export function FleetWindow({ value, onChange }: { value: RunWindow; onChange: (w: RunWindow) => void }) {
  return (
    <div role="group" aria-label="Window" className="inline-flex overflow-hidden rounded-md border border-border bg-card">
      {RUN_WINDOWS.map((w) => (
        <button
          key={w}
          type="button"
          aria-pressed={value === w}
          onClick={() => onChange(w)}
          className={cn(
            "kit-tap h-[var(--control-sm)] border-r border-border px-2.5 text-label last:border-r-0",
            value === w ? "bg-accent font-medium text-foreground" : "text-muted-foreground hover:text-foreground",
          )}
        >
          {w === "24h" ? "24 hours" : w === "7d" ? "7 days" : "30 days"}
        </button>
      ))}
    </div>
  )
}

function Bars({ title, rows }: { title: string; rows: { label: string; n: number }[] }) {
  const max = maxTotal(rows.map((r) => ({ total: r.n })))
  return (
    <section aria-label={title} className="grid content-start gap-1.5 rounded-lg border border-border bg-card px-3.5 py-2.5">
      <span className="text-label text-muted-foreground">{title}</span>
      {rows.length === 0 ? (
        <span className="text-label text-muted-foreground-soft">No runs in this window</span>
      ) : (
        rows.map((r) => (
          <div key={r.label} className="grid grid-cols-[minmax(0,8rem)_minmax(0,1fr)_2.5rem] items-center gap-2 text-label">
            <span className="truncate">{r.label}</span>
            <span className="h-1.5 rounded-full bg-muted">
              <span className="block h-full rounded-full bg-primary/55" style={{ width: `${barPercent(r.n, max)}%` }} />
            </span>
            <span className="text-right font-mono tabular-nums text-muted-foreground">{r.n}</span>
          </div>
        ))
      )}
    </section>
  )
}

function LiveDuration({ since }: { since: string }) {
  const [, tick] = useState(0)
  useEffect(() => {
    const id = setInterval(() => tick((n) => n + 1), 1000)
    return () => clearInterval(id)
  }, [])
  return <>{formatDurationBetween(since, null)}</>
}

export function FleetRuns({
  data,
  window,
  page,
  onPageChange,
  filtered,
  onClearFilters,
  onTechnicalLog,
  onOpenRun,
}: {
  data: FleetRunsData
  window: RunWindow
  page: number
  onPageChange: (p: number) => void
  /** A status or trigger is set in the panel. */
  filtered: boolean
  onClearFilters: () => void
  /** Open the technical log narrowed to one run. */
  onTechnicalLog: (runId: string) => void
  /** Open one run's own page: a live card whose run this page does not list. */
  onOpenRun?: (runId: string) => void
}) {
  const { runs, total, totalPages, insights, live, loading, error } = data
  const { openId, toggle, setOpenId } = useQuietOpen()
  const t = insights?.totals
  const rate = t ? successRate(t.succeeded, t.failed) : null
  const from = runs.length > 0 ? (page - 1) * FLEET_PAGE_SIZE + 1 : 0
  const to = Math.min(page * FLEET_PAGE_SIZE, total)

  const openLive = (id: string) => {
    // A run a filter or another page hides has no row here to open: go to the run itself.
    if (!runs.some((r) => r.id === id)) {
      if (onOpenRun) onOpenRun(id)
      else onTechnicalLog(id)
      return
    }
    setOpenId(id)
    requestAnimationFrame(() => document.getElementById(`fleet-run-${id}`)?.scrollIntoView({ block: "nearest" }))
  }

  return (
    <div className="mx-auto grid w-full max-w-[1200px] gap-3 p-3 md:p-4" data-testid="fleet-runs">
      {live.length > 0 && (
        <section aria-label="Running now" className="grid gap-2 rounded-lg border border-border bg-card px-3 py-2.5">
          <div className="flex items-center gap-1.5 text-label">
            <span aria-hidden className="size-2 rounded-full bg-primary agent-active-dot motion-reduce:[animation:none]" />
            <b className="font-semibold text-foreground">Running now</b>
            <span className="text-muted-foreground">{live.length} across the fleet</span>
          </div>
          <div className="flex flex-wrap gap-2">
            {live.map((r) => (
              <button
                key={r.id}
                type="button"
                onClick={() => openLive(r.id)}
                className="kit-tap flex min-w-0 max-w-full items-center gap-2 rounded-md border border-border bg-background px-2.5 py-1.5 text-left hover:bg-accent sm:min-w-[15rem]"
              >
                <AgentAvatar seed={r.agent_id || r.id} alt="" className="size-[22px] shrink-0 rounded-full" />
                <span className="grid min-w-0">
                  <b className="truncate text-body font-medium">{runName(r)}</b>
                  <small className="truncate text-label text-muted-foreground">
                    {triggerLabel(r.trigger_type, r.kind)} · {r.started_at ? <LiveDuration since={r.started_at} /> : "starting"}
                  </small>
                </span>
              </button>
            ))}
          </div>
        </section>
      )}

      <section aria-label="Numbers" className="grid grid-cols-2 overflow-hidden rounded-lg border border-border bg-card md:grid-cols-4" data-testid="fleet-kpis">
        {[
          // A capped aggregate is a floor: "at least" this many.
          { k: "Runs", v: t ? `${insights?.truncated ? "≥ " : ""}${t.total.toLocaleString()}` : "—", s: WINDOW_LABEL[window] },
          { k: "Succeeded", v: rate == null ? "—" : `${rate} %`, s: t ? `${t.succeeded} of ${t.succeeded + t.failed}` : "" },
          { k: "Could not finish", v: t ? String(t.failed) : "—", s: t && t.failed > 0 ? <span className="text-destructive">needs a look</span> : "" },
          {
            k: "Took · median",
            v: insights && insights.duration.p50_ms > 0 ? formatDurationMillis(insights.duration.p50_ms) : "—",
            s: insights && insights.duration.p95_ms > 0 ? `slowest 5 %: ${formatDurationMillis(insights.duration.p95_ms)}` : "",
          },
        ].map((x, i) => (
          <div key={x.k} className={cn("grid gap-0.5 px-3.5 py-2.5", i > 0 && "md:border-l border-border", i % 2 === 1 && "max-md:border-l", i > 1 && "max-md:border-t")}>
            <small className="text-label text-muted-foreground">{x.k}</small>
            <b className="text-lg font-semibold tabular-nums">{x.v}</b>
            <span className="text-label text-muted-foreground">{x.s}</span>
          </div>
        ))}
      </section>
      {insights?.truncated && (
        <p className="px-1 text-label text-muted-foreground" data-testid="fleet-capped">
          The numbers cover the most recent runs in this window; there were more than the count can hold.
        </p>
      )}
      {t && t.total === 0 && t.running === 0 && runs.length > 0 && (
        <p className="px-1 text-label text-muted-foreground">The numbers count agent runs; routine runs show in the list only.</p>
      )}

      <div className="grid gap-3 md:grid-cols-3">
        <Bars title="By trigger" rows={(insights?.by_trigger ?? []).map((c) => ({ label: triggerLabel(c.key), n: c.total }))} />
        <Bars title="Top crews" rows={(insights?.by_crew ?? []).slice(0, 5).map((c) => ({ label: c.name, n: c.total }))} />
        <Bars title="By model" rows={(insights?.by_model ?? []).map((c) => ({ label: shortModel(c.key), n: c.total }))} />
      </div>

      {error ? (
        <PageError title="Could not load runs" description={error} onRetry={data.refresh} />
      ) : loading && runs.length === 0 ? (
        <PageLoading rows={6} />
      ) : runs.length === 0 ? (
        filtered ? (
          <PageNoResults onClear={onClearFilters} />
        ) : (
          <PageEmpty icon={Activity} title="No runs yet" description="Every run of every agent and routine in the workspace shows up here." />
        )
      ) : (
        <>
          <QuietList label="Runs" className="[&_[data-slot=quiet-row]]:scroll-mt-4">
            {runs.map((r) => (
              <div key={r.id} id={`fleet-run-${r.id}`}>
                <QuietRow
                  id={r.id}
                  tone={runTone(r.status)}
                  title={runName(r)}
                  reason={
                    <>
                      {r.status === "FAILED" || r.status === "TIMEOUT" ? <span className="text-destructive">{statusWord(r.status).toLowerCase()} · </span> : null}
                      {triggerLabel(r.trigger_type, r.kind)}
                      {r.model ? ` · ${shortModel(r.model)}` : ""}
                      {r.mission_identifier ? ` · ${r.mission_identifier}` : ""}
                    </>
                  }
                  aside={<span className="font-mono text-label tabular-nums text-muted-foreground">{took(r)}</span>}
                  who={r.crew_name}
                  time={formatRelativeShort(r.started_at ?? r.created_at)}
                  open={openId === r.id}
                  onToggle={() => toggle(r.id)}
                >
                  <FleetRunDetail run={r} onTechnicalLog={onTechnicalLog} />
                </QuietRow>
              </div>
            ))}
          </QuietList>
          <div className="flex flex-wrap items-center gap-2 px-1 text-label text-muted-foreground">
            <span className="tabular-nums">
              {from}–{to} of {total.toLocaleString()}
            </span>
            <span className="flex-1" />
            <Button size="sm" variant="outline" disabled={page <= 1} onClick={() => onPageChange(page - 1)} aria-label="Previous page">
              <ChevronLeft className="size-3.5" aria-hidden />
            </Button>
            <Button size="sm" variant="outline" disabled={page >= totalPages} onClick={() => onPageChange(page + 1)} aria-label="Next page">
              <ChevronRight className="size-3.5" aria-hidden />
            </Button>
          </div>
        </>
      )}
      <p className="px-1 text-label text-muted-foreground-soft">Every run of every agent and routine in the workspace. Owner and Admin only.</p>
    </div>
  )
}

function FleetRunDetail({ run, onTechnicalLog }: { run: FleetRun; onTechnicalLog: (runId: string) => void }) {
  const [copied, setCopied] = useState(false)
  const facts: [string, React.ReactNode][] = [
    ["Status", statusWord(run.status)],
    ["Trigger", triggerLabel(run.trigger_type, run.kind)],
    [
      "Agent",
      run.agent_name ? (
        <Link href={run.agent_slug ? `/crews?agent=${encodeURIComponent(run.agent_slug)}` : "/crews"} className="text-primary-hover hover:underline">
          {run.agent_name}
        </Link>
      ) : (
        runName(run)
      ),
    ],
    ...(run.crew_name ? ([["Crew", run.crew_name]] as [string, React.ReactNode][]) : []),
    ...(run.model ? ([["Model", <span key="m" className="font-mono">{run.model}</span>]] as [string, React.ReactNode][]) : []),
    ["Started", run.started_at ? new Date(run.started_at).toLocaleString("en-GB") : "Not started"],
    ["Took", took(run)],
    ...(run.mission_identifier
      ? ([["Issue", <Link key="i" href={entityHref({ kind: "issue", identifier: run.mission_identifier })} className="text-primary-hover hover:underline">{run.mission_identifier}</Link>]] as [string, React.ReactNode][])
      : []),
    ["Run", <span key="r" className="font-mono">{run.id}</span>],
  ]
  return (
    <div className="grid gap-2.5" data-testid="fleet-run-detail">
      {run.error_message && <p className="text-body text-destructive">{run.error_message}</p>}
      <dl className="grid grid-cols-[6rem_minmax(0,1fr)] gap-x-3 gap-y-1 text-label">
        {facts.map(([k, v]) => (
          <div key={k} className="contents">
            <dt className="text-muted-foreground">{k}</dt>
            <dd className="min-w-0 truncate">{v}</dd>
          </div>
        ))}
      </dl>
      <div className="flex flex-wrap items-center gap-2">
        <Button size="sm" variant="outline" onClick={() => onTechnicalLog(run.id)}>
          <ScrollText className="size-3.5" aria-hidden />
          Technical log of this run
        </Button>
        {run.kind !== "pipeline" && (
          <Button size="sm" variant="ghost" asChild>
            <Link href={`/activity?run=${encodeURIComponent(run.id)}`}>
              <Play className="size-3.5" aria-hidden />
              Open run
            </Link>
          </Button>
        )}
        <span className="flex-1" />
        <Button
          size="sm"
          variant="ghost"
          onClick={() => {
            void writeClipboard(fullLink(`/activity?section=log&trace_id=${encodeURIComponent(run.id)}`)).then(() => setCopied(true), () => toast.error("Couldn’t copy"))
          }}
        >
          <Link2 className="size-3.5" aria-hidden />
          {copied ? "Copied" : "Copy link"}
        </Button>
      </div>
    </div>
  )
}
