"use client"

import { useCallback, useEffect, useMemo, useState } from "react"
import { CalendarDays, CalendarClock, ChevronLeft, ChevronRight, Download, Plus } from "lucide-react"
import { toast } from "@/lib/toast"
import { SubBar, SubBarIconButton } from "@/components/layout/sub-bar"
import { SecondaryPanel, useCloseSecondaryPanelSheet } from "@/components/layout/secondary-panel"
import { PageEmpty, PageError, PageLoading, PageNoResults } from "@/components/layout/page-state"
import { Button } from "@/components/ui/button"
import { ButtonGroup } from "@/components/ui/button-group"
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover"
import { useUrlSelection } from "@/hooks/use-issue-detail"
import { useIsMobile } from "@/hooks/use-mobile"
import { useUserPreference } from "@/hooks/use-user-preference"
import { useAbilities } from "@/hooks/use-abilities"
import { usePipelines } from "@/hooks/use-pipelines"
import { useSessionSafe } from "@/hooks/use-auth"
import { useCalendarEvents } from "@/hooks/use-calendar-events"
import { apiFetch } from "@/lib/api-fetch"
import { routinePermissions } from "@/lib/routine-governance"
import { routineTimeZone } from "@/lib/routine-time"
import { addDays, dateKey, parseCalendarDate } from "@/lib/routine-calendar"
import type { BreadcrumbItem } from "@/lib/store"
import {
  AGENT_FACETS,
  CALENDAR_KINDS,
  CALENDAR_PAGE_VIEWS,
  CALENDAR_SCOPE_LABELS,
  CALENDAR_VIEW_LABELS,
  STATUS_FACETS,
  filterItems,
  isCalendarKind,
  isCalendarPageView,
  movePage,
  needYouSoon,
  pageRange,
  rangeTitle,
  routineItems,
  type CalendarFilters,
  type CalendarPageView,
  type CalendarScope,
} from "@/lib/calendar/model"
import { CalendarPanel, type CalendarCrew } from "./calendar-panel"
import { CalendarAgenda, CalendarLanes, CalendarMonth, CalendarWeek, type CalendarDetail } from "./calendar-views"
import { CalendarItemDetail, useCalendarItemActions } from "./calendar-item-detail"
import { ScheduleStartDialog } from "./schedule-start-dialog"

/** The next full hour, for "Add a date" without a clicked slot. */
const nextHour = (now = new Date()) => new Date(now.getFullYear(), now.getMonth(), now.getDate(), now.getHours() + 1)

function useCrews(workspaceId: string): CalendarCrew[] {
  const [crews, setCrews] = useState<CalendarCrew[]>([])
  useEffect(() => {
    const controller = new AbortController()
    void (async () => {
      try {
        const res = await apiFetch(`/api/v1/crews?workspace_id=${encodeURIComponent(workspaceId)}`, { signal: controller.signal })
        if (!res.ok) return
        const rows = ((await res.json()) ?? []) as { id: string; name?: string; slug?: string }[]
        if (!controller.signal.aborted && Array.isArray(rows)) setCrews(rows.map((c) => ({ id: c.id, name: c.name || c.slug || c.id })))
      } catch {
        // The Crews section is an aid, not the page: without it the calendar still works.
      }
    })()
    return () => controller.abort()
  }, [workspaceId])
  return crews
}

/** The next 31 days as an iCalendar file (GET .../pipelines/calendar.ics), saved through a temporary link. */
async function downloadIcs(workspaceId: string) {
  const from = new Date(new Date().setHours(0, 0, 0, 0))
  const to = addDays(from, 31)
  const qs = new URLSearchParams({ from: from.toISOString(), to: to.toISOString() })
  try {
    const res = await apiFetch(`/api/v1/workspaces/${encodeURIComponent(workspaceId)}/pipelines/calendar.ics?${qs}`)
    if (!res.ok) throw new Error(`calendar.ics ${res.status}`)
    const url = URL.createObjectURL(await res.blob())
    const a = document.createElement("a")
    a.href = url
    a.download = "crewship-calendar.ics"
    document.body.appendChild(a)
    a.click()
    a.remove()
    setTimeout(() => URL.revokeObjectURL(url), 0)
    toast.success("crewship-calendar.ics downloaded")
  } catch {
    toast.error("The calendar could not be exported", { description: "Nothing was changed. Try again, or run crewship routine calendar --ics." })
  }
}

/**
 * Several address params written for one click (a place replaces another, a saved view sets four)
 * make one history entry: Back undoes the click, not each param.
 */
export function oneHistoryStep(write: (opts: { replace: true }) => void) {
  if (typeof window === "undefined") return write({ replace: true })
  const before = window.location.pathname + window.location.search
  write({ replace: true })
  const after = window.location.pathname + window.location.search
  if (after === before) return
  window.history.replaceState(null, "", before)
  window.history.pushState(null, "", after)
}

/**
 * /calendar (Harbor 2, F-01). A view, not a store: every date belongs to an
 * object that already exists and changes there. The URL holds what a reload
 * keeps — the view and the day; Mine / Workspace is remembered per person.
 */
export function CalendarPage({ workspaceId }: { workspaceId: string }) {
  const isMobile = useIsMobile()
  const closePanelSheet = useCloseSecondaryPanelSheet()
  const [viewParam, setViewParam] = useUrlSelection("view")
  const [dateParam, setDateParam] = useUrlSelection("date")
  const view: CalendarPageView = isCalendarPageView(viewParam) ? viewParam : isMobile ? "agenda" : "week"
  const anchor = parseCalendarDate(dateParam) ?? addDays(new Date(), 0)
  const { from, to } = pageRange(anchor, view)

  const [pref, setPref] = useUserPreference<{ scope?: CalendarScope }>("calendar.view", { scope: "mine" })
  const scope: CalendarScope = pref?.scope === "workspace" ? "workspace" : "mine"
  // Harbor 4: crew, agent, routine and kind are places, so they live in the
  // address — every crumb is a link, Back walks them, and the top bar's
  // Calendar link (a bare /calendar) is the first list again.
  const [crewParam, setCrewParam] = useUrlSelection("crew")
  const [agentParam, setAgentParam] = useUrlSelection("agent")
  const [routineParam, setRoutineParam] = useUrlSelection("routine")
  const [kindParam, setKindParam] = useUrlSelection("kind")
  const kind = isCalendarKind(kindParam) ? kindParam : null
  const [local, setLocal] = useState<Pick<CalendarFilters, "statuses" | "agentFacets" | "query">>({ statuses: [], agentFacets: [], query: "" })
  const filters: CalendarFilters = useMemo(
    () => ({ ...local, scope, crewId: crewParam, agentId: agentParam, routine: routineParam, kind }),
    [local, scope, crewParam, agentParam, routineParam, kind],
  )
  const onChange = useCallback(
    (patch: Partial<CalendarFilters>) => {
      const { scope: nextScope, crewId, agentId, routine, kind: nextKind, ...rest } = patch
      if (nextScope) setPref({ ...pref, scope: nextScope })
      oneHistoryStep((o) => {
        if (crewId !== undefined) setCrewParam(crewId, o)
        if (agentId !== undefined) setAgentParam(agentId, o)
        if (routine !== undefined) setRoutineParam(routine, o)
        if (nextKind !== undefined) setKindParam(nextKind, o)
      })
      if (Object.keys(rest).length) setLocal((l) => ({ ...l, ...rest }))
    },
    [pref, setPref, setCrewParam, setAgentParam, setRoutineParam, setKindParam],
  )
  const applyView = useCallback(
    (f: CalendarFilters) => {
      setPref({ ...pref, scope: f.scope })
      oneHistoryStep((o) => {
        setCrewParam(f.crewId, o)
        setAgentParam(f.agentId, o)
        setRoutineParam(f.routine ?? null, o)
        setKindParam(f.kind ?? null, o)
      })
      setLocal({ statuses: f.statuses, agentFacets: f.agentFacets, query: f.query })
    },
    [pref, setPref, setCrewParam, setAgentParam, setRoutineParam, setKindParam],
  )
  const clearFilters = () => {
    onChange({ crewId: null, agentId: null, routine: null, kind: null })
    setLocal({ statuses: [], agentFacets: [], query: "" })
  }

  const { pipelines, error: routinesError } = usePipelines(workspaceId)
  const calendar = useCalendarEvents(workspaceId, from, to)
  const crews = useCrews(workspaceId)
  const meId = useSessionSafe().data?.user.id ?? null
  const { role, capabilities } = useAbilities()
  const perms = routinePermissions(role, capabilities)

  const items = useMemo(() => routineItems(calendar.events, pipelines, meId), [calendar.events, pipelines, meId])
  const visible = useMemo(() => filterItems(items, filters), [items, filters])
  const soon = needYouSoon(visible)
  const [selectedId, setSelectedId] = useState<string | null>(null)
  const [planAt, setPlanAt] = useState<Date | null>(null)

  const crewName = filters.crewId ? crews.find((c) => c.id === filters.crewId)?.name ?? "Crew" : null
  const agentName = filters.agentId ? items.flatMap((i) => i.agents).find((a) => a.id === filters.agentId)?.name ?? "Agent" : null
  const routineName = filters.routine ? (pipelines.find((r) => r.slug === filters.routine)?.name || filters.routine) : null
  const kindLabel = kind ? CALENDAR_KINDS.find((k) => k.id === kind)?.label ?? null : null

  // Calendar › Mine (› Ops crew | Scout | Weekly scan) (› Runs): every step but the last a link.
  const hrefWith = (keep: Record<string, string | null>) => {
    const q = new URLSearchParams()
    if (viewParam) q.set("view", viewParam)
    if (dateParam) q.set("date", dateParam)
    for (const [k, v] of Object.entries(keep)) if (v) q.set(k, v)
    const qs = q.toString()
    return qs ? `/calendar?${qs}` : "/calendar"
  }
  const placeLabel = crewName ? `${crewName} crew` : agentName ?? routineName
  const path: BreadcrumbItem[] = [{ label: CALENDAR_SCOPE_LABELS[scope], href: hrefWith({}) }]
  if (placeLabel) path.push({ label: placeLabel, href: hrefWith({ crew: filters.crewId, agent: filters.agentId, routine: filters.routine ?? null }) })
  if (kindLabel) path.push({ label: kindLabel })
  path[path.length - 1] = { label: path[path.length - 1].label }

  const setView = (v: CalendarPageView) => {
    // A new view starts with nothing open: a popover must not pop up on its own.
    setSelectedId(null)
    setViewParam(v, { replace: true })
  }
  const goTo = (d: Date) => setDateParam(dateKey(d), { replace: true })
  const openDay = (key: string) => {
    setDateParam(key, { replace: true })
    setViewParam("agenda", { replace: true })
  }
  const plan = perms.run ? (at: Date) => setPlanAt(at.getTime() > Date.now() ? at : nextHour()) : undefined

  // 1 / 2 switch Mine / Workspace; / focuses the panel's search.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const t = e.target as HTMLElement | null
      if (t && (t.tagName === "INPUT" || t.tagName === "TEXTAREA" || t.tagName === "SELECT" || t.isContentEditable)) return
      if (e.metaKey || e.ctrlKey || e.altKey || document.querySelector("[role=dialog]:not([data-slot=popover-content])")) return
      if (e.key === "1") onChange({ scope: "mine", crewId: null, agentId: null, routine: null })
      else if (e.key === "2") onChange({ scope: "workspace", crewId: null, agentId: null, routine: null })
      else if ((e.key === "j" || e.key === "k") && visible.length) {
        // J / K walk the visible dates; the picked one opens in place.
        const idx = visible.findIndex((i) => i.id === selectedId)
        const next = idx < 0 ? (e.key === "j" ? 0 : visible.length - 1) : (idx + (e.key === "j" ? 1 : -1) + visible.length) % visible.length
        setSelectedId(visible[next].id)
      }
      else if (e.key === "/") {
        const el = document.querySelector<HTMLInputElement>("[data-calendar-search] input")
        if (el) {
          e.preventDefault()
          el.focus()
        }
      }
    }
    window.addEventListener("keydown", onKey)
    return () => window.removeEventListener("keydown", onKey)
  }, [onChange, visible, selectedId])

  const addDate = (
    <Popover>
      <PopoverTrigger asChild>
        {isMobile ? (
          <SubBarIconButton icon={Plus} aria-label="Add a date" />
        ) : (
          <Button size="sm" variant="outline">
            <Plus className="size-3.5" aria-hidden />
            Add a date
          </Button>
        )}
      </PopoverTrigger>
      <PopoverContent align="end" className="w-72 p-1.5">
        <p className="px-2 pb-1 pt-1.5 text-micro font-semibold text-muted-foreground-soft">Add a date to…</p>
        <button
          type="button"
          disabled={!perms.run}
          onClick={() => setPlanAt(nextHour())}
          className="kit-tap flex w-full items-center gap-2.5 rounded-md px-2 py-1.5 text-left hover:bg-muted disabled:cursor-not-allowed disabled:opacity-60"
        >
          <span className="grid size-6 shrink-0 place-items-center rounded-md border border-border text-muted-foreground">
            <CalendarClock className="size-3.5" aria-hidden />
          </span>
          <span className="min-w-0">
            <b className="block text-body font-medium">A routine start</b>
            <small className="block text-label text-muted-foreground">{perms.run ? "One time or repeating" : "You cannot start routines in this workspace"}</small>
          </span>
        </button>
        <p className="px-2 pb-1 pt-2 text-label text-muted-foreground">The calendar has no events of its own. Each date lives on its routine.</p>
      </PopoverContent>
    </Popover>
  )

  const loading = calendar.loading && !calendar.events.length
  const noAnything = !loading && !calendar.error && items.length === 0
  const filteredAway = !loading && !calendar.error && items.length > 0 && visible.length === 0
  const filterWords = [
    CALENDAR_SCOPE_LABELS[scope],
    crewName,
    agentName,
    routineName,
    kindLabel,
    ...STATUS_FACETS.filter((f) => filters.statuses.includes(f.id)).map((f) => f.label),
    ...AGENT_FACETS.filter((f) => filters.agentFacets.includes(f.id)).map((f) => f.label),
    filters.query && `“${filters.query}”`,
  ]
    .filter(Boolean)
    .join(" · ")

  const actions = useCalendarItemActions({ workspaceId, routines: pipelines, onChanged: calendar.reload, onDone: () => setSelectedId(null) })
  const detail: CalendarDetail = (item) => (
    <CalendarItemDetail
      item={item}
      routines={pipelines}
      permissions={{ run: perms.run, author: perms.author }}
      heading={view !== "agenda"}
      onRunNow={(i) => void actions.runNow(i)}
      onCancelStart={actions.askCancel}
    />
  )

  let body: React.ReactNode
  if (calendar.error || routinesError) {
    body = (
      <PageError
        title="The calendar could not be loaded"
        description="Nothing was changed. The dates stay on their routines; try again in a moment."
        onRetry={calendar.reload}
      />
    )
  } else if (loading) {
    body = <PageLoading rows={6} onRetry={calendar.reload} />
  } else if (noAnything) {
    body = (
      <PageEmpty
        icon={CalendarDays}
        title="Nothing scheduled"
        description="Routine starts and runs in this range appear here."
        primary={perms.run ? { label: "Schedule a start", onClick: () => setPlanAt(nextHour()) } : undefined}
        cli="crewship routine calendar"
      />
    )
  } else if (filteredAway) {
    body = (
      <PageNoResults
        filters={filterWords}
        onClear={
          filters.crewId || filters.agentId || filters.routine || filters.kind || filters.statuses.length || filters.agentFacets.length || filters.query
            ? clearFilters
            : undefined
        }
        onWiden={scope === "mine" ? () => onChange({ scope: "workspace" }) : undefined}
        widenLabel="Show Workspace"
      />
    )
  } else if (view === "week") {
    body = <CalendarWeek items={visible} from={from} selectedId={selectedId} onPick={setSelectedId} detail={detail} onOpenDay={openDay} onPlan={plan} />
  } else if (view === "lanes") {
    body = <CalendarLanes items={visible} from={from} selectedId={selectedId} onPick={setSelectedId} detail={detail} />
  } else if (view === "month") {
    body = <CalendarMonth items={visible} anchor={anchor} selectedId={selectedId} onPick={setSelectedId} detail={detail} onOpenDay={openDay} />
  } else {
    body = <CalendarAgenda items={visible} scope={scope} selectedId={selectedId} onPick={setSelectedId} detail={detail} />
  }

  return (
    <div className="flex h-app-content flex-col bg-background">
      {/* Calendar › Mine › … in the top bar (rule 2); the content has no h1 repeating it (rule 1). */}
      <SubBar icon={CalendarDays} title="Calendar" heading={false} ariaLabel="Calendar" path={path} section={path[path.length - 1].label} actions={isMobile ? addDate : undefined} />
      <div className="relative flex flex-1 overflow-hidden">
        <SecondaryPanel id="calendar" label="Calendar views and filters">
          <CalendarPanel
            items={items}
            filters={filters}
            crews={crews}
            onChange={onChange}
            onPicked={closePanelSheet}
            workspaceId={workspaceId}
            onApplyView={applyView}
            soon={soon}
            onPickItem={setSelectedId}
          />
        </SecondaryPanel>
        <main className="min-w-0 flex-1 overflow-y-auto">
          <div className="mx-auto grid max-w-[1400px] grid-cols-[minmax(0,1fr)] gap-3 px-4 py-4 md:px-6 md:py-5">
            <div className="flex flex-wrap items-center gap-2.5">
              {/* On a phone the top bar's panel button opens views and filters; no second one here. */}
              <ButtonGroup aria-label="Calendar view">
                {CALENDAR_PAGE_VIEWS.map((v) => (
                  <Button key={v} size="sm" variant={v === view ? "secondary" : "outline"} aria-pressed={v === view} onClick={() => setView(v)}>
                    {CALENDAR_VIEW_LABELS[v]}
                  </Button>
                ))}
              </ButtonGroup>
              <span className="inline-flex items-center gap-0.5">
                <Button size="icon-sm" variant="ghost" aria-label="Previous" onClick={() => goTo(movePage(anchor, view, -1))}>
                  <ChevronLeft className="size-3.5" />
                </Button>
                <Button size="sm" variant="outline" onClick={() => goTo(new Date())}>
                  Today
                </Button>
                <Button size="icon-sm" variant="ghost" aria-label="Next" onClick={() => goTo(movePage(anchor, view, 1))}>
                  <ChevronRight className="size-3.5" />
                </Button>
              </span>
              <h2 className="text-default font-semibold" data-testid="calendar-range">
                {rangeTitle(anchor, view)}
              </h2>
              <span className="font-mono text-label text-muted-foreground">{routineTimeZone()}</span>
              <span className="text-label text-muted-foreground" data-testid="calendar-summary">
                {visible.length} {visible.length === 1 ? "date" : "dates"}
              </span>
              <span className="flex-1" />
              {!isMobile && (
                <Button size="icon-sm" variant="ghost" aria-label="Download .ics" onClick={() => void downloadIcs(workspaceId)} title="Download .ics · the next 31 days as an iCalendar file">
                  <Download className="size-3.5" aria-hidden />
                </Button>
              )}
              {!isMobile && addDate}
            </div>
            {calendar.truncated && (
              <p role="status" className="rounded-md border border-warn/30 bg-chip-warn-bg px-3 py-2 text-label text-chip-warn-fg">
                Some dates in this range are left out because there are too many. Pick a shorter view or narrow the filters.
              </p>
            )}
            {body}
          </div>
        </main>
      </div>
      {actions.dialogs}
      {planAt && (
        <ScheduleStartDialog
          workspaceId={workspaceId}
          routines={pipelines}
          date={planAt}
          canRepeat={perms.createSchedule}
          onClose={() => setPlanAt(null)}
          onScheduled={() => {
            setPlanAt(null)
            calendar.reload()
          }}
        />
      )}
    </div>
  )
}
