"use client"

// The technical log in a Discover style (Harbor 4, tlvar.js): the time strip,
// one search line, the rows (time · severity · agent · entry type · summary ·
// run) and the raw entry UNDER the row with its actions. The panel beside it
// (TechnicalLogPanel) holds the filters: severity, agent, type, run.
//
// The data and every filter are JournalLedger's (the URL contract of the old
// /journal Timeline); this file only draws them.

import { toast } from "@/lib/toast"
import { writeClipboard } from "@/lib/clipboard"
import { useCallback, useEffect, useId, useMemo, useRef, useState } from "react"
import Link from "next/link"
import { ChevronLeft, ChevronRight, Copy, Download, Filter, Pause, Play, ScrollText, Search, Users, X } from "lucide-react"

import { Button } from "@/components/ui/button"
import { AgentAvatar } from "@/components/ui/agent-avatar"
import { EventHistogram } from "@/components/layout/event-histogram"
import { PageError, PageLoading, PageNoResults } from "@/components/layout/page-state"
import { SidebarRow, SidebarSection } from "@/components/layout/sidebar-kit"
import { EgressAllowlistAction } from "@/components/features/logs/egress-allowlist-action"
import { ChatJumpLink } from "@/components/features/logs/chat-jump-link"
import type { ScopeOption, SeverityFilter } from "@/components/features/logs/logs-toolbar"
import { buildMatcher, parseStructuredQuery } from "@/lib/log-search"
import { severityOf } from "@/lib/journal-style"
import type { JournalEntry } from "@/lib/types/journal"
import { cn } from "@/lib/utils"

/** Rows drawn before "Show more" (the buffer holds up to 5,000). */
const PAGE = 100

const SEVERITIES: { id: SeverityFilter; label: string; short: string }[] = [
  { id: "all", label: "All", short: "All" },
  { id: "notice", label: "Notice and up", short: "Notice+" },
  { id: "warn", label: "Warnings and errors", short: "Warn+" },
  { id: "error", label: "Errors", short: "Errors" },
]

/** The severity mark: a thin bar, the row's one colour besides an error's text. */
const SEV_BAR: Record<string, string> = {
  info: "bg-border",
  notice: "bg-primary/60",
  warn: "bg-warn",
  error: "bg-destructive",
}

export function clockMs(iso: string): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  const p = (n: number, w = 2) => String(n).padStart(w, "0")
  return `${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}.${p(d.getMilliseconds(), 3)}`
}

/** A run id short enough for a row ("#a1b2c"). */
export function shortRun(id: string): string {
  return `#${id.slice(-5)}`
}

/** The few values the panel offers, most frequent first. */
export function topValues(entries: JournalEntry[], key: (e: JournalEntry) => string | undefined, n: number): [string, number][] {
  const m = new Map<string, number>()
  for (const e of entries) {
    const k = key(e)
    if (k) m.set(k, (m.get(k) ?? 0) + 1)
  }
  return [...m.entries()].sort((a, b) => b[1] - a[1]).slice(0, n)
}

/** The entry type a `type:` token in the search names, if any. */
export function typeFilterOf(q: string): string | null {
  return parseStructuredQuery(q).serverParams.entry_type ?? null
}

/** The search with the `type:` token replaced (or removed with null). */
export function withTypeFilter(q: string, type: string | null): string {
  const rest = q.split(/\s+/).filter((t) => t && !/^type:/i.test(t))
  return [...(type ? [`type:${type}`] : []), ...rest].join(" ")
}

/** The Technical log level of the Activity panel. */
export function TechnicalLogPanel({
  entries,
  agents,
  severity,
  onSeverity,
  agentId,
  onAgent,
  crews = [],
  crewId = "",
  onCrew,
  traceId,
  onTrace,
  query,
  onQuery,
  savedViews,
}: {
  entries: JournalEntry[]
  agents: ScopeOption[]
  severity: SeverityFilter
  onSeverity: (s: SeverityFilter) => void
  agentId: string
  onAgent: (id: string) => void
  /** Crews narrow the log (and the resources strip) to one crew's containers. */
  crews?: ScopeOption[]
  crewId?: string
  onCrew?: (id: string) => void
  traceId: string
  onTrace: (id: string) => void
  query: string
  onQuery: (q: string) => void
  savedViews?: React.ReactNode
}) {
  const agentName = (id: string) => agents.find((a) => a.id === id)?.name ?? `Agent ${id.slice(-5)}`
  const topAgents = useMemo(() => {
    const top = topValues(entries, (e) => e.agent_id, 5)
    // A selected agent stays in the list when the window holds none of its entries.
    if (agentId && !top.some(([k]) => k === agentId)) top.unshift([agentId, 0])
    return top
  }, [entries, agentId])
  const type = typeFilterOf(query)
  const topTypes = useMemo(() => {
    const top = topValues(entries, (e) => e.entry_type, 6)
    if (type && !top.some(([k]) => k === type)) top.unshift([type, 0])
    return top
  }, [entries, type])
  const topRuns = useMemo(() => {
    const top = topValues(entries, (e) => e.trace_id, 5)
    if (traceId && !top.some(([k]) => k === traceId)) top.unshift([traceId, 0])
    return top
  }, [entries, traceId])
  const avatar = (id: string) => {
    const a = agents.find((x) => x.id === id)
    return <AgentAvatar seed={a?.avatarSeed ?? a?.name ?? id} style={a?.avatarStyle ?? undefined} alt="" className="size-4 shrink-0 rounded-full" />
  }
  return (
    <>
      <SidebarSection label="Severity">
        <ul aria-label="Severity">
          {SEVERITIES.map((s) => (
            <SidebarRow key={s.id} selected={severity === s.id} onSelect={() => onSeverity(s.id)}>
              <Filter className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
              <span className="min-w-0 flex-1 truncate">{s.label}</span>
            </SidebarRow>
          ))}
        </ul>
      </SidebarSection>
      {topAgents.length > 0 && (
        <SidebarSection label="Agent">
          <ul aria-label="Agent">
            {topAgents.map(([id, n]) => (
              <SidebarRow key={id} selected={agentId === id} onSelect={() => onAgent(agentId === id ? "" : id)}>
                {avatar(id)}
                <span className="min-w-0 flex-1 truncate">{agentName(id)}</span>
                <span className="text-micro tabular-nums text-muted-foreground">{n}</span>
              </SidebarRow>
            ))}
          </ul>
        </SidebarSection>
      )}
      {crews.length > 1 && onCrew && (
        <SidebarSection label="Crew">
          <ul aria-label="Crew">
            {crews.map((c) => (
              <SidebarRow key={c.id} selected={crewId === c.id} onSelect={() => onCrew(crewId === c.id ? "" : c.id)}>
                <Users className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
                <span className="min-w-0 flex-1 truncate">{c.name}</span>
              </SidebarRow>
            ))}
          </ul>
        </SidebarSection>
      )}
      {topTypes.length > 0 && (
        <SidebarSection label="Type">
          <ul aria-label="Type">
            {topTypes.map(([t, n]) => (
              <SidebarRow key={t} selected={type === t} onSelect={() => onQuery(withTypeFilter(query, type === t ? null : t))}>
                <ScrollText className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
                <span className="min-w-0 flex-1 truncate font-mono text-label">{t}</span>
                <span className="text-micro tabular-nums text-muted-foreground">{n}</span>
              </SidebarRow>
            ))}
          </ul>
        </SidebarSection>
      )}
      {topRuns.length > 0 && (
        <SidebarSection label="Run">
          <ul aria-label="Run">
            {topRuns.map(([id, n]) => (
              <SidebarRow key={id} selected={traceId === id} onSelect={() => onTrace(traceId === id ? "" : id)}>
                <Play className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
                <span className="min-w-0 flex-1 truncate">Run <span className="font-mono">{shortRun(id)}</span></span>
                <span className="text-micro tabular-nums text-muted-foreground">{n}</span>
              </SidebarRow>
            ))}
          </ul>
        </SidebarSection>
      )}
      {savedViews && (
        <SidebarSection label="Saved views">
          <div className="px-1">{savedViews}</div>
        </SidebarSection>
      )}
    </>
  )
}

export interface TechnicalLogProps {
  entries: JournalEntry[]
  loading: boolean
  error: string | null
  agents: ScopeOption[]
  /** The window the strip spans. */
  window: { fromMs: number; toMs: number }
  endsToday: boolean
  /** A slice picked on the strip narrows the time range. */
  onZoom: (range: { fromMs: number; toMs: number }) => void
  /** "‹ Back to last 24 hours" after a zoom; null when there is nothing to go back to. */
  zoomBack: { label: string; onClick: () => void } | null
  severity: SeverityFilter
  onSeverity: (s: SeverityFilter) => void
  query: string
  onQuery: (q: string) => void
  traceId: string
  onTrace: (id: string) => void
  agentId: string
  onAgent: (id: string) => void
  missionId: string
  onClearMission: () => void
  /** Event groups hidden by a link or a saved view (`?mute=`); each is a
   *  removable chip, so a hidden group can always be shown again. */
  hiddenGroups?: readonly string[]
  onShowGroup?: (group: string) => void
  live: boolean
  onLive: (on: boolean) => void
  /** container.metrics hidden from the list (they draw the resources strip). */
  metricsHidden: boolean
  onMetricsHidden: (hidden: boolean) => void
  onClearAll: () => void
  /** More pages exist on the server beyond what the buffer holds. */
  cappedAt?: number
  /** The resources strip, drawn between the time strip and the list. */
  resources?: React.ReactNode
}

export function TechnicalLog(p: TechnicalLogProps) {
  // The search field: the draft follows the keyboard, the URL gets it after a pause.
  const [draft, setDraft] = useState(p.query)
  // What this field last sent to the URL. The URL catching up with it must not overwrite letters typed since;
  // only a change from elsewhere (a chip, Back, a link) replaces the draft.
  const committed = useRef(p.query)
  useEffect(() => {
    if (p.query === committed.current) return
    committed.current = p.query
    setDraft(p.query)
  }, [p.query])
  const { onQuery, query } = p
  useEffect(() => {
    if (draft === query) return
    const id = setTimeout(() => {
      committed.current = draft
      onQuery(draft)
    }, 350)
    return () => clearTimeout(id)
  }, [draft, query, onQuery])

  // The server binds the structured tokens; the free text narrows the buffer here.
  const matcher = useMemo(() => buildMatcher(parseStructuredQuery(p.query).clientQuery), [p.query])
  const visible = useMemo(() => (matcher ? p.entries.filter(matcher) : p.entries), [p.entries, matcher])
  const times = useMemo(() => visible.map((e) => Date.parse(e.ts)), [visible])
  const errorTimes = useMemo(() => visible.filter((e) => e.severity === "error" || e.severity === "warn").map((e) => Date.parse(e.ts)), [visible])

  const [limit, setLimit] = useState(PAGE)
  const [openId, setOpenId] = useState<string | null>(null)
  // Opening a row holds the list still (new live entries would move it); closing it resumes Live if
  // opening paused it. Live stays a working switch while a row is open.
  const { onLive, live } = p
  const pausedByOpen = useRef(false)
  const toggleRow = useCallback(
    (id: string) => {
      const next = openId === id ? null : id
      if (next && !openId && live) {
        pausedByOpen.current = true
        onLive(false)
      } else if (!next && pausedByOpen.current) {
        pausedByOpen.current = false
        onLive(true)
      }
      setOpenId(next)
    },
    [openId, live, onLive],
  )
  const detailIdBase = useId()

  const type = typeFilterOf(p.query)
  const agentName = (id?: string) => (id ? p.agents.find((a) => a.id === id)?.name : undefined)
  const chips: { key: string; label: string; clear: () => void }[] = [
    ...(p.traceId ? [{ key: "run", label: `Run ${shortRun(p.traceId)}`, clear: () => p.onTrace("") }] : []),
    ...(p.agentId ? [{ key: "agent", label: agentName(p.agentId) ?? `Agent ${p.agentId.slice(-5)}`, clear: () => p.onAgent("") }] : []),
    ...(type ? [{ key: "type", label: type, clear: () => p.onQuery(withTypeFilter(p.query, null)) }] : []),
    ...(p.missionId ? [{ key: "issue", label: `Issue ${p.missionId.slice(-6)}`, clear: p.onClearMission }] : []),
    ...(p.hiddenGroups ?? []).map((g) => ({ key: `hidden-${g}`, label: `Hiding ${g}`, clear: () => p.onShowGroup?.(g) })),
  ]
  const filtered = chips.length > 0 || p.severity !== "all" || p.query.trim() !== ""

  const exportJson = () => {
    const blob = new Blob([JSON.stringify(visible, null, 2)], { type: "application/json" })
    const url = URL.createObjectURL(blob)
    const a = document.createElement("a")
    a.href = url
    a.download = "technical-log.json"
    a.click()
    URL.revokeObjectURL(url)
  }

  return (
    <div className="mx-auto grid w-full max-w-[1200px] gap-3 p-3 md:p-4" data-testid="technical-log">
      <section aria-label="Entries over time" className="rounded-lg border border-border bg-card px-3 pb-2 pt-2.5" data-testid="technical-log-histogram">
        <div className="mb-1.5 flex flex-wrap items-center gap-x-3 gap-y-1 text-label text-muted-foreground">
          <b className="font-semibold text-foreground tabular-nums" aria-live="polite">
            {visible.length.toLocaleString()} {visible.length === 1 ? "entry" : "entries"}
          </b>
          <span className="inline-flex items-center gap-1.5">
            <span aria-hidden className="size-2 rounded-xs bg-destructive" />
            Errors and warnings
          </span>
          <span className="flex-1" />
          {p.zoomBack ? (
            <button type="button" onClick={p.zoomBack.onClick} className="kit-tap inline-flex items-center gap-0.5 font-medium text-primary hover:underline">
              <ChevronLeft className="size-3" aria-hidden />
              Back to {p.zoomBack.label}
            </button>
          ) : null}
        </div>
        <EventHistogram
          times={times}
          marks={errorTimes}
          markLabel="errors and warnings"
          noun="entry"
          window={p.window}
          endsToday={p.endsToday}
          selected={null}
          framed={false}
          height={56}
          onSelect={(r) => {
            if (r) p.onZoom(r)
          }}
        />
      </section>

      {p.resources}

      <div className="flex flex-wrap items-center gap-2">
        <label className="flex h-[var(--control-sm)] min-w-0 flex-[1_1_18rem] items-center gap-1.5 rounded-md border border-border bg-card px-2 md:max-w-[28rem]">
          <Search className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
          <input
            type="search"
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter") {
                committed.current = draft
                onQuery(draft)
              }
            }}
            placeholder="Search · try agent:scout or type:network.egress"
            aria-label="Search entries"
            className="min-w-0 flex-1 bg-transparent text-body outline-none placeholder:text-muted-foreground-soft"
          />
        </label>
        <div role="group" aria-label="Severity" className="inline-flex overflow-hidden rounded-md border border-border bg-card max-sm:hidden">
          {SEVERITIES.map((s) => (
            <button
              key={s.id}
              type="button"
              aria-pressed={p.severity === s.id}
              onClick={() => p.onSeverity(s.id)}
              className={cn(
                "kit-tap h-[var(--control-sm)] border-r border-border px-2.5 text-label last:border-r-0",
                p.severity === s.id ? "bg-accent font-medium text-foreground" : "text-muted-foreground hover:text-foreground",
              )}
            >
              {s.short}
            </button>
          ))}
        </div>
        <span className="flex-1" />
        <Button
          size="sm"
          variant="ghost"
          aria-pressed={!p.metricsHidden}
          onClick={() => p.onMetricsHidden(!p.metricsHidden)}
          title="container.metrics draw the resources strip; they stay out of the list unless you show them"
        >
          {p.metricsHidden ? "Metrics hidden" : "Metrics shown"}
        </Button>
        <Button
          size="sm"
          variant="ghost"
          aria-pressed={p.live}
          onClick={() => p.onLive(!p.live)}
          title={p.live ? "New entries arrive as they happen. Opening a row pauses." : "Paused. New entries wait until you resume."}
        >
          {p.live ? <span aria-hidden className="size-2 rounded-full bg-success" /> : <Pause className="size-3.5" aria-hidden />}
          {p.live ? "Live" : "Paused"}
        </Button>
        <Button size="icon-sm" variant="ghost" aria-label="Export JSON" title="Export the visible entries as JSON" onClick={exportJson} disabled={visible.length === 0}>
          <Download className="size-4" aria-hidden />
        </Button>
      </div>

      {chips.length > 0 && (
        <div role="group" className="flex flex-wrap items-center gap-1.5" aria-label="Active filters" data-testid="technical-log-filters">
          {chips.map((c) => (
            <span key={c.key} className="inline-flex h-6 items-center gap-1 rounded-full border border-border bg-card pl-2.5 pr-1 text-label">
              <span className="max-w-[16rem] truncate">{c.label}</span>
              <button type="button" onClick={c.clear} aria-label={`Clear ${c.label}`} className="kit-tap grid size-4 place-items-center rounded-full text-muted-foreground hover:text-foreground">
                <X className="size-3" aria-hidden />
              </button>
            </span>
          ))}
        </div>
      )}

      {p.error ? (
        <PageError title="Could not load the technical log" description={p.error} />
      ) : p.loading && p.entries.length === 0 ? (
        <PageLoading rows={8} />
      ) : visible.length === 0 ? (
        <PageNoResults onClear={filtered ? p.onClearAll : undefined} />
      ) : (
        <div role="list" aria-label="Entries" data-slot="technical-log-list" className="overflow-hidden rounded-lg border border-border bg-card">
          {visible.slice(0, limit).map((e) => (
            <div key={e.id} role="listitem" className="border-b border-border last:border-b-0">
              <TechLogRow
                entry={e}
                agentName={agentName(e.agent_id)}
                agent={p.agents.find((a) => a.id === e.agent_id)}
                open={openId === e.id}
                onToggle={() => toggleRow(e.id)}
                detailId={`${detailIdBase}-${e.id}`}
              />
              {openId === e.id && (
                <TechLogDetail
                  id={`${detailIdBase}-${e.id}`}
                  entry={e}
                  agentName={agentName(e.agent_id)}
                  traceFocused={p.traceId !== "" && p.traceId === e.trace_id}
                  onTrace={p.onTrace}
                  onSameType={() => p.onQuery(withTypeFilter(p.query, e.entry_type))}
                />
              )}
            </div>
          ))}
        </div>
      )}
      {visible.length > 0 && (
        <div className="flex flex-wrap items-center gap-3 px-1">
          {visible.length > limit && (
            <Button size="sm" variant="outline" onClick={() => setLimit((n) => n + PAGE)}>
              Show {Math.min(PAGE, visible.length - limit)} more
            </Button>
          )}
          <p className="text-label text-muted-foreground">
            Showing {Math.min(limit, visible.length).toLocaleString()} of {visible.length.toLocaleString()}
            {p.cappedAt ? ` · the newest ${p.cappedAt.toLocaleString()} in the range; narrow the time to see older ones` : ""}
          </p>
        </div>
      )}
      <p className="px-1 text-label text-muted-foreground-soft">
        Raw events of agents and routines: commands, network calls, files, model calls, Keeper decisions. Owner and Admin only.
      </p>
    </div>
  )
}

function TechLogRow({
  entry,
  agentName,
  agent,
  open,
  onToggle,
  detailId,
}: {
  entry: JournalEntry
  agentName?: string
  agent?: ScopeOption
  open: boolean
  onToggle: () => void
  detailId: string
}) {
  const sev = severityOf(entry.severity as string)
  return (
    <button
      type="button"
      onClick={onToggle}
      aria-expanded={open}
      aria-controls={open ? detailId : undefined}
      data-slot="technical-log-row"
      className={cn(
        "kit-tap grid w-full min-w-0 grid-cols-[0.75rem_3px_5.75rem_minmax(0,1fr)_auto] items-center gap-2.5 px-3 py-1.5 text-left text-body transition-colors hover:bg-foreground/[0.03] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring md:grid-cols-[0.75rem_3px_5.75rem_1.125rem_11rem_minmax(0,1fr)_auto] coarse:min-h-[44px]",
        open && "bg-foreground/[0.03]",
      )}
    >
      <ChevronRight className={cn("size-3 text-muted-foreground transition-transform", open && "rotate-90")} aria-hidden />
      <span aria-hidden className={cn("h-5 w-[3px] rounded-full", SEV_BAR[sev])} />
      <span className="sr-only">{sev}: </span>
      <span className="font-mono text-label tabular-nums text-muted-foreground">{clockMs(entry.ts)}</span>
      <span className="hidden md:inline-flex" title={agentName}>
        {entry.agent_id ? (
          <AgentAvatar seed={agent?.avatarSeed ?? agentName ?? entry.agent_id} style={agent?.avatarStyle ?? undefined} alt={agentName ?? ""} className="size-[18px] rounded-full" />
        ) : null}
      </span>
      <span className="hidden truncate font-mono text-label text-muted-foreground md:inline" title={entry.entry_type}>
        {entry.entry_type}
      </span>
      <span className={cn("min-w-0 truncate", sev === "error" ? "text-destructive" : sev === "warn" ? "text-warn" : "text-foreground")}>{entry.summary}</span>
      <span className="font-mono text-label text-muted-foreground-soft">{entry.trace_id ? shortRun(entry.trace_id) : ""}</span>
    </button>
  )
}

function TechLogDetail({
  id,
  entry,
  agentName,
  traceFocused,
  onTrace,
  onSameType,
}: {
  entry: JournalEntry
  agentName?: string
  traceFocused: boolean
  onTrace: (id: string) => void
  onSameType: () => void
  id: string
}) {
  const [copied, setCopied] = useState(false)
  const json = useMemo(() => {
    try {
      return JSON.stringify(entry.payload ?? {}, null, 2)
    } catch {
      return String(entry.payload)
    }
  }, [entry.payload])
  const facts: [string, React.ReactNode][] = [
    ["Type", <span key="t" className="font-mono">{entry.entry_type}</span>],
    ["Severity", severityOf(entry.severity as string)],
    ...(entry.agent_id ? ([["Agent", agentName ?? entry.agent_id]] as [string, React.ReactNode][]) : []),
    ...(entry.trace_id ? ([["Run", <span key="r" className="font-mono">{entry.trace_id}</span>]] as [string, React.ReactNode][]) : []),
    ["At", <span key="a" className="font-mono">{new Date(entry.ts).toLocaleString("en-GB")}.{String(new Date(entry.ts).getMilliseconds()).padStart(3, "0")}</span>],
  ]
  return (
    <div id={id} role="region" aria-label={entry.summary} data-testid="technical-log-detail" className="grid gap-2.5 px-3 pb-3 pl-[1.85rem]">
      <dl className="grid grid-cols-[5.5rem_minmax(0,1fr)] gap-x-3 gap-y-1 text-label">
        {facts.map(([k, v]) => (
          <div key={k} className="contents">
            <dt className="text-muted-foreground">{k}</dt>
            <dd className="min-w-0 truncate">{v}</dd>
          </div>
        ))}
      </dl>
      {json !== "{}" && (
        <pre className="max-h-80 overflow-auto rounded-md border border-border bg-background p-2.5 font-mono text-label text-foreground/85">{json}</pre>
      )}
      <div className="flex flex-wrap items-center gap-2">
        {entry.trace_id && (
          <Button size="sm" variant="outline" onClick={() => onTrace(traceFocused ? "" : (entry.trace_id as string))}>
            <Filter className="size-3.5" aria-hidden />
            {traceFocused ? "Show all runs" : "Only this run"}
          </Button>
        )}
        <Button size="sm" variant="outline" onClick={onSameType}>
          <Search className="size-3.5" aria-hidden />
          Same entries
        </Button>
        <EgressAllowlistAction entry={entry} />
        <ChatJumpLink entry={entry} />
        {entry.trace_id && /^run\./.test(entry.entry_type) && (
          <Button size="sm" variant="ghost" asChild>
            <Link href={`/activity?run=${encodeURIComponent(entry.trace_id)}`}>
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
            void writeClipboard(JSON.stringify(entry, null, 2)).then(() => setCopied(true), () => toast.error("Couldn’t copy"))
          }}
        >
          <Copy className="size-3.5" aria-hidden />
          {copied ? "Copied" : "Copy JSON"}
        </Button>
      </div>
    </div>
  )
}
