"use client"

import { useCallback, useEffect, useId, useMemo, useRef, useState } from "react"
import { isCostShown } from "@/lib/cost-visibility"
import { motion, AnimatePresence } from "motion/react"
import { Workflow, Plus, Upload, List, HelpCircle } from "lucide-react"
import { SubBar, SubBarPrimary, SubBarSecondary } from "@/components/layout/sub-bar"
import type { PageSaveGuardRef } from "@/components/ui/page-save-bar"
import { guardNavigation } from "@/hooks/use-navigation-guard"
import { Button } from "@/components/ui/button"
import { useAppStore } from "@/lib/store"
import { apiFetch } from "@/lib/api-fetch"
import { useAbilities } from "@/hooks/use-abilities"
import { useIsMobile } from "@/hooks/use-mobile"
import { canApproveRoutine, canKillRoutine, roleAtLeast } from "@/lib/routine-governance"
import { bulkRunNow, bulkSummary, bulkTurnOff } from "@/lib/routine-bulk"
import { toast } from "@/lib/toast"
import { useRoutinePurposes } from "@/hooks/use-routine-purposes"
import { usePipelines } from "@/hooks/use-pipelines"
import { useUrlSelection } from "@/hooks/use-issue-detail"
import { useActiveRoutineRuns, isAwaitingApproval } from "@/hooks/use-active-routine-runs"
import { SecondaryPanel, useCloseSecondaryPanelSheet } from "@/components/layout/secondary-panel"
import { listRoutineDrafts, type RoutineDraftListEntry } from "@/lib/routine-drafts"
import { RoutinesExplorer, ROUTINE_VIEWS, type PanelCrew, type RoutinePlace, type RoutinesView } from "./routines-explorer"
import { isRoutineTestFixture, matchesRoutineFilters, routineFilterInput, type RoutineFilterState as RoutineFilters } from "@/lib/routine-filters"
import { RoutineRunDetail } from "./routine-run-detail"
import { withActiveRuns } from "./routines-workspace"
import { RoutineDraftsQuietList, RoutineRunsQuietList, RoutinesQuietList, routineNeed, shortRunId } from "./routines-quiet-list"
import { RoutinesDetailPanel } from "./routines-detail-panel"
import { RoutineNewWizard } from "./routine-new-wizard"
import { RoutinesIntro } from "./routines-intro"
import { usePipelineRunRecords } from "@/hooks/use-pipeline-run-records"
import { ImportRoutineDialog } from "./routine-import-dialog"
import { useUserPreference } from "@/hooks/use-user-preference"
import { usePipelineRuns } from "@/hooks/use-pipeline-runs"
import { useBudgetSummary } from "@/hooks/use-routine-budget"
import { outcomeKpis, type DashboardRun } from "./routines-dashboard"
import { useRoutinePanelIndex } from "@/hooks/use-routine-panel-index"
import { useRoutineStepSearch } from "@/hooks/use-routine-step-search"
import { useRoutineFolders } from "@/hooks/use-routine-folders"
import { approvedText } from "@/lib/approval-outcome"
import { useWorkspaceWaitpoints } from "@/hooks/use-workspace-waitpoints"
import { DETAIL_DEPTH_PREF, TAB_LABEL, parseTab, visibleTabs, type DetailDepth } from "@/lib/routine-page"
import type { BreadcrumbItem } from "@/lib/store"

// Keep the shared panel mounted across the views, a routine and a run. The
// URL identifies the view (?view=needs|live|runs|drafts), the routine
// (?slug=) and the run (?run=); filters belong to the panel and survive
// navigation inside this area.

interface RoutinesLayoutProps {
  workspaceId: string
}

/** `?routine=` is the older spelling two callers still emit. */
const ROUTINE_SLUG_OPTIONS = { aliases: ["routine"] as const }

/** Creating or importing a routine is POST /pipelines/save|drafts|import,
 *  all roleCreate on the server: Manager and above. */
export const CREATE_ROUTINE_REASON = "Creating routines needs Manager or above. Ask a crew lead in Chat."

const EMPTY_FILTERS: RoutineFilters = {
  status: "all",
  invocations: "all",
  authorAgentId: null,
  showEphemeral: false,
  lifecycle: "all",
  crewId: null,
}

/** Whether any panel filter narrows the list, compared by value (a fresh object equal to the empty one is not a filter). */
function routineFiltersActive(f: RoutineFilters): boolean {
  return Boolean(
    f.status !== "all" ||
      (f.lifecycle ?? "all") !== "all" ||
      f.crewId ||
      f.trigger ||
      f.invocations !== "all" ||
      f.authorAgentId ||
      f.showEphemeral ||
      f.showTestRoutines,
  )
}

const LIST_VIEWS = new Set<RoutinesView>(["needs", "live", "runs", "drafts"])

/** "How routines work" with the week's real figures (ODCH-RT-08). Mounted only
 *  while the intro is open, so the run feed is not read for it otherwise. */
function IntroPane({ workspaceId, onNew, onOverview }: { workspaceId: string; onNew?: () => void; onOverview: () => void }) {
  const { runs } = usePipelineRuns(workspaceId, "all", 200)
  const { summary } = useBudgetSummary(workspaceId)
  const proof = useMemo(() => {
    const k = outcomeKpis(runs as DashboardRun[])
    return {
      runs: k.total,
      finishedPct: k.successPct,
      // Below ADMIN the summary has no amount (#3590): no figure, not $0.
      spendUsd: summary && isCostShown(summary.total_spent_usd) ? summary.total_spent_usd : null,
      month: summary?.month ? new Date(`${summary.month}-01T12:00:00Z`).toLocaleString("en-GB", { month: "long" }) : "this month",
    }
  }, [runs, summary])
  return <RoutinesIntro onNew={onNew} proof={proof} onOverview={onOverview} />
}

function useWorkspaceCrews(workspaceId: string): ReadonlyMap<string, PanelCrew> {
  const [crews, setCrews] = useState<PanelCrew[]>([])
  useEffect(() => {
    const controller = new AbortController()
    apiFetch(`/api/v1/crews?workspace_id=${encodeURIComponent(workspaceId)}`, { signal: controller.signal })
      .then((r) => (r.ok ? r.json() : []))
      // The crews route answers a bare array or, paginated, { data }.
      .then((body: PanelCrew[] | { data?: PanelCrew[] }) => {
        if (controller.signal.aborted) return
        setCrews(Array.isArray(body) ? body : Array.isArray(body?.data) ? body.data : [])
      })
      .catch(() => {})
    return () => controller.abort()
  }, [workspaceId])
  return useMemo(() => new Map(crews.map((c) => [c.id, { id: c.id, name: c.name }])), [crews])
}

export function RoutinesLayout({ workspaceId }: RoutinesLayoutProps) {
  const { pipelines: loadedPipelines, loading, error, refresh } = usePipelines(workspaceId)
  const pipelines = useRoutinePurposes(workspaceId, loadedPipelines)
  const { role } = useAbilities()
  const canCreate = roleAtLeast(role, "MANAGER")
  const isMobile = useIsMobile()
  const crews = useWorkspaceCrews(workspaceId)
  const [lastCrew] = useUserPreference<string | null>("routines.lastCrew", null)
  const { runs: activeRuns } = useActiveRoutineRuns()
  const reasonId = useId()
  // The panel is the shared SecondaryPanel: a column on desktop, a bottom
  // sheet on a phone. Picking something in it closes the sheet.
  const closePanelSheet = useCloseSecondaryPanelSheet()
  const openPanelSheet = useAppStore((s) => s.setSecondaryPanelOpen)
  const [search, setSearch] = useState("")
  const [filters, setFilters] = useState<RoutineFilters>(EMPTY_FILTERS)
  const visiblePipelines = useMemo(
    () => (filters.showTestRoutines ? pipelines : pipelines.filter((p) => !isRoutineTestFixture(p.slug))),
    [pipelines, filters.showTestRoutines],
  )
  const panelIndex = useRoutinePanelIndex(workspaceId, pipelines)
  const stepMatches = useRoutineStepSearch(workspaceId, search)
  const nameOf = (slug: string) => pipelines.find((p) => p.slug === slug)?.name || slug
  // Select several (PNL-03), in the list on the right since Harbor 4: Turn off
  // (Owner/Admin, one disable per routine) and Run now (routines that need no answer).
  const bulk = {
    canTurnOff: canKillRoutine(role),
    onTurnOff: async (slugs: string[]) => {
      const result = await bulkTurnOff(workspaceId, slugs, apiFetch)
      if (result.failed.length)
        toast.error(`Turned off ${result.done.length} of ${slugs.length}`, {
          description: result.failed.map((f) => `${nameOf(f.slug)}: ${f.reason}`).join(" · "),
        })
      else toast.success(`Turned off ${result.done.length} ${result.done.length === 1 ? "routine" : "routines"}`)
      changed()
    },
    onRunNow: async (slugs: string[]) => {
      const result = await bulkRunNow(workspaceId, slugs, apiFetch)
      const details = [
        ...result.skipped.map((x) => `${nameOf(x.slug)}: ${x.reason}`),
        ...result.failed.map((f) => `${nameOf(f.slug)}: ${f.reason}`),
      ].join(" · ")
      ;(result.failed.length || result.skipped.length ? toast.warning : toast.success)(bulkSummary(result), details ? { description: details } : undefined)
      changed()
    },
  }
  // The selected routine lives in the URL: /routines?slug=<slug> (every
  // routine link in the app points here; ?routine= is read as an alias).
  const [selectedRun, setSelectedRun] = useUrlSelection("run")
  const [selectedSlug, setSelectedSlug] = useUrlSelection("slug", ROUTINE_SLUG_OPTIONS)
  // `?view=` is the routine page's own view while a routine is open
  // (`?view=edit` opens the editor) and the list view otherwise. It never
  // carries over from one to the other: leaving or switching routines
  // clears it, or the next routine would open in the editor uninvited.
  const [viewParam, setViewParam] = useUrlSelection("view")
  // The routine page's tab (and a version opened in it) belong to the routine
  // that is open; leaving or switching routines clears them.
  const [, setTabParam] = useUrlSelection("tab")
  const [, setVersionParam] = useUrlSelection("version")
  // `?view=intro` is "How routines work": a page of its own, not one of the five panel views.
  const showIntro = !selectedSlug && !selectedRun && viewParam === "intro"
  const listView: RoutinesView = !selectedSlug && !selectedRun && LIST_VIEWS.has(viewParam as RoutinesView) ? (viewParam as RoutinesView) : "overview"
  const panelView: RoutinesView | null = selectedSlug || selectedRun || showIntro ? null : listView
  const clearRoutineView = () => {
    setViewParam(null, { replace: true })
    setTabParam(null, { replace: true })
    setVersionParam(null, { replace: true })
  }
  const saveGuardRef: PageSaveGuardRef = useRef(null)
  // A failed refresh cancels the pending departure, even when the write
  // itself left no edits. A later Back is a new decision.
  const backAttempt = useRef(0)
  const leaveRoutine = () => {
    clearRoutineView()
    setSelectedRun(null, { replace: true })
    setSelectedSlug(null)
  }
  // While a run is open the panel lists its routine's runs (v82): "‹ <routine>"
  // goes back to the routine, a row opens that run.
  const { records: runRecords } = usePipelineRunRecords(selectedRun && selectedSlug ? workspaceId : null, selectedRun ? selectedSlug : null)
  // The folder (or crew) the list is narrowed to: ?folder= / ?crew=.
  const [folderParam, setFolderParam] = useUrlSelection("folder")
  const [crewParam, setCrewParam] = useUrlSelection("crew")
  const place = useMemo<RoutinePlace | null>(
    () => (folderParam ? { kind: "folder", id: folderParam } : crewParam ? { kind: "crew", id: crewParam } : null),
    [folderParam, crewParam],
  )
  const [tabParam] = useUrlSelection("tab")
  // Owned here, for the panel's sections and the page's switch alike: with a
  // copy each, Full detail did not add Versions to the panel until a reload.
  const [depthPref, setDepthPref] = useUserPreference<DetailDepth>(DETAIL_DEPTH_PREF, "simple")
  const [importDialogOpen, setImportDialogOpen] = useState(false)
  const [createDialogOpen, setCreateDialogOpen] = useState(false)
  const [drafts, setDrafts] = useState<RoutineDraftListEntry[] | null>(null)
  const loadDrafts = useCallback(() => {
    listRoutineDrafts(workspaceId).then(setDrafts).catch(() => setDrafts((d) => d ?? []))
  }, [workspaceId])
  useEffect(() => loadDrafts(), [loadDrafts])
  const changed = useCallback(() => {
    refresh()
    loadDrafts()
  }, [refresh, loadDrafts])
  // Folders (ODCH-RT-01): Manager and above create and move; everyone sees them.
  const routineFolders = useRoutineFolders(workspaceId, changed)
  const folderProps = {
    list: routineFolders.folders,
    onRetry: routineFolders.error ? () => void routineFolders.refresh() : undefined,
    onCreate: canCreate ? routineFolders.create : undefined,
    onMove: canCreate ? routineFolders.move : undefined,
    onUpdate: canCreate ? routineFolders.update : undefined,
    onDelete: canCreate ? routineFolders.remove : undefined,
  }

  // The lead's "Open the draft" link: /routines?draft=<slug>&draft_id=…
  // (&workspace=…). The routine page itself shows the draft, so the link
  // opens that page and the draft params are cleared from the address.
  const [linkedDraft, setLinkedDraft] = useUrlSelection("draft")
  const [linkedDraftId, setLinkedDraftId] = useUrlSelection("draft_id")
  const [linkedWorkspace, setLinkedWorkspace] = useUrlSelection("workspace")
  useEffect(() => {
    if (!linkedDraft) return
    const slug = linkedDraft
    setLinkedDraft(null, { replace: true })
    setLinkedDraftId(null, { replace: true })
    setLinkedWorkspace(null, { replace: true })
    setSelectedRun(null, { replace: true })
    clearRoutineView()
    setSelectedSlug(slug, { replace: true })
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [linkedDraft, linkedDraftId, linkedWorkspace])

  // Each of these closes the open routine, and its unsaved edits with it.
  const showView = (view: RoutinesView, nextPlace: RoutinePlace | null = null) => guardNavigation(() => {
    // A new folder or crew is a step Back returns from: one history entry for the whole change
    // (the current address is kept as the entry to return to, the writes below then replace).
    const placeChanged = (nextPlace?.kind ?? null) !== (place?.kind ?? null) || (nextPlace?.id ?? null) !== (place?.id ?? null)
    if (placeChanged && typeof window !== "undefined") window.history.pushState(null, "", window.location.pathname + window.location.search)
    setSelectedRun(null, { replace: true })
    setSelectedSlug(null, { replace: true })
    setTabParam(null, { replace: true })
    setVersionParam(null, { replace: true })
    setFolderParam(nextPlace?.kind === "folder" ? nextPlace.id : null, { replace: true })
    setCrewParam(nextPlace?.kind === "crew" ? nextPlace.id : null, { replace: true })
    setViewParam(view === "overview" ? null : view, placeChanged ? { replace: true } : undefined)
    closePanelSheet()
  })
  const openRoutine = (slug: string, tab?: "steps") => guardNavigation(() => {
    setSelectedRun(null, { replace: true })
    clearRoutineView()
    setSelectedSlug(slug)
    if (tab) setTabParam(tab, { replace: true })
    closePanelSheet()
  })

  const openRun = (slug: string, runId: string) => {
    clearRoutineView()
    setSelectedSlug(slug, { replace: true })
    setSelectedRun(runId)
  }

  // Keyboard (mirrors /issues): `/` focuses the panel's search, `Esc`
  // clears every filter, `c` opens New routine (Manager and above), 1–5
  // switch the views. Skipped while typing.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const target = e.target as HTMLElement | null
      const isInputContext = target && (target.tagName === "INPUT" || target.tagName === "TEXTAREA" || target.tagName === "SELECT" || target.isContentEditable)
      if (isInputContext || e.metaKey || e.ctrlKey || e.altKey) return
      // A dialog owns the keyboard while it is open.
      if (document.querySelector('[role="dialog"][data-state="open"], [role="alertdialog"][data-state="open"]')) return
      if (e.key === "/") {
        const el = document.querySelector<HTMLInputElement>("[data-routines-search] input")
        if (el) {
          e.preventDefault()
          el.focus()
          el.select()
        }
        return
      }
      if (e.key === "Escape") {
        const filtered = search || routineFiltersActive(filters)
        if (filtered) {
          e.preventDefault()
          setSearch("")
          setFilters(EMPTY_FILTERS)
        }
        return
      }
      if (e.key === "c") {
        if (!canCreate) return
        e.preventDefault()
        setCreateDialogOpen(true)
        return
      }
      const n = Number(e.key)
      if (Number.isInteger(n) && n >= 1 && n <= ROUTINE_VIEWS.length) {
        e.preventDefault()
        showView(ROUTINE_VIEWS[n - 1].id)
      }
    }
    window.addEventListener("keydown", onKey)
    return () => window.removeEventListener("keydown", onKey)
  })

  // Looked up from the loaded list so the breadcrumb can name the routine
  // without a second fetch; the detail fetches the full definition itself.
  const selectedRoutine = selectedSlug ? pipelines.find((p) => p.slug === selectedSlug) : null
  const crewName = selectedRoutine?.author_crew_id ? crews.get(selectedRoutine.author_crew_id)?.name : undefined
  const liveCount = activeRuns.filter((r) => !isAwaitingApproval(r.status)).length

  // The data of the one quiet list (v81): the newest runs for each row's
  // strip and last runs, a decision to approve in the row, this month's spend.
  const { runs: recordedRuns, loading: runsLoading, error: runsError, refresh: refreshRuns } = usePipelineRuns(workspaceId, "all", 200)
  const listRuns = useMemo(() => withActiveRuns(recordedRuns, activeRuns), [recordedRuns, activeRuns])
  const { decide } = useWorkspaceWaitpoints(workspaceId)
  const { summary: spendSummary } = useBudgetSummary(workspaceId)
  const { bySlug: liveBySlug } = useActiveRoutineRuns()
  const folderName = (id?: string) => (id ? routineFolders.folders.find((f) => f.id === id)?.name : undefined)
  const crewNameOf = (id?: string) => (id ? crews.get(id)?.name : undefined)
  const placeName = place ? (place.kind === "folder" ? folderName(place.id) : crewNameOf(place.id)) ?? "…" : null
  const listed = useMemo(
    () =>
      visiblePipelines.filter(
        (p) =>
          matchesRoutineFilters(routineFilterInput(p, panelIndex.triggers.get(p.slug)), filters, liveBySlug, search, stepMatches) &&
          (!place || (place.kind === "folder" ? p.folder_id === place.id : p.author_crew_id === place.id)),
      ),
    [visiblePipelines, filters, liveBySlug, search, stepMatches, panelIndex, place],
  )
  // The Needs you badge counts the routines the Needs you list shows (the same rows, the same filters).
  const needsCount = useMemo(() => listed.filter((p) => routineNeed(p, activeRuns)).length, [listed, activeRuns])
  const runNow = async (slug: string) => {
    const result = await bulkRunNow(workspaceId, [slug], apiFetch)
    if (result.started.length) {
      toast.success(`${nameOf(slug)} started`)
      refresh()
    } else if (result.skipped.length) {
      toast.message(`${nameOf(slug)} needs an answer before it runs`, { description: result.skipped[0].reason })
      openRoutine(slug)
    } else toast.error(`Could not start ${nameOf(slug)}`, { description: result.failed[0]?.reason })
  }

  // The path (Harbor 4 rule 2): Routines › folder › routine › Run #id, or
  // Routines › view. Every crumb but the last is a working link.
  const routinePlace: RoutinePlace | null = selectedRoutine?.folder_id
    ? { kind: "folder", id: selectedRoutine.folder_id }
    : selectedRoutine?.author_crew_id && !routineFolders.folders.length
      ? { kind: "crew", id: selectedRoutine.author_crew_id }
      : null
  const routinePlaceName = routinePlace ? (routinePlace.kind === "folder" ? folderName(routinePlace.id) : crewNameOf(routinePlace.id)) : undefined
  const path: BreadcrumbItem[] = selectedSlug
    ? [
        ...(routinePlace && routinePlaceName ? [{ label: routinePlaceName, onClick: () => showView("overview", routinePlace) }] : []),
        { label: selectedRoutine?.name || selectedSlug, onClick: selectedRun ? () => openRoutine(selectedSlug) : undefined },
        ...(selectedRun ? [{ label: `Run #${shortRunId(selectedRun)}` }] : []),
      ]
    : showIntro
      ? [{ label: "How routines work" }]
      : listView === "overview"
        ? [{ label: placeName ?? "All routines" }]
        : [{ label: ROUTINE_VIEWS.find((v) => v.id === listView)!.label }]
  const section = path.map((c) => c.label).join(" › ")
  const routineTab = parseTab(tabParam)

  const createActions = (
    <>
      {!canCreate && (
        <span id={reasonId} className="sr-only">
          {CREATE_ROUTINE_REASON}
        </span>
      )}
      {/* v67: a ghost "How routines work" beside Import and New routine. */}
      <SubBarSecondary icon={HelpCircle} className="max-sm:hidden" aria-pressed={showIntro} onClick={() => setViewParam(showIntro ? null : "intro")}>
        How routines work
      </SubBarSecondary>
      <span title={canCreate ? undefined : CREATE_ROUTINE_REASON} className="max-sm:hidden">
        <SubBarSecondary
          icon={Upload}
          onClick={() => setImportDialogOpen(true)}
          disabled={!canCreate}
          aria-describedby={canCreate ? undefined : reasonId}
          title={canCreate ? "Import a routine bundle from JSON" : undefined}
        >
          Import
        </SubBarSecondary>
      </span>
      <span title={canCreate ? undefined : CREATE_ROUTINE_REASON}>
        <SubBarPrimary
          icon={Plus}
          onClick={() => setCreateDialogOpen(true)}
          disabled={!canCreate}
          aria-describedby={canCreate ? undefined : reasonId}
          title={canCreate ? "New routine (C)" : undefined}
        >
          New routine
          {/* v67: the C chip. Decorative: the button's name stays "New routine". */}
          <kbd aria-hidden className="ml-1.5 hidden rounded border border-current px-1 font-sans text-micro leading-[1.3] opacity-70 sm:inline coarse:hidden">C</kbd>
        </SubBarPrimary>
      </span>
    </>
  )

  return (
    <div className="flex h-app-content flex-col bg-background">
      {/* Routines › {view} / Routines › {crew} › {routine}. The area's own
          breadcrumb links back to the overview, so the content needs no
          "Back to routines" bar. New routine and Import belong to the list;
          a routine page carries its own actions. */}
      <SubBar
        icon={Workflow}
        title="Routines"
        section={section}
        ariaLabel="Routines"
        path={path}
        actions={!selectedSlug && !selectedRun ? createActions : undefined}
      />

      <div className="relative flex flex-1 overflow-hidden">
        <SecondaryPanel id="routines" label="Routine list">
          <RoutinesExplorer
            routines={visiblePipelines}
            search={search}
            onSearchChange={setSearch}
            filters={filters}
            onChange={setFilters}
            view={panelView}
            onViewChange={showView}
            counts={{ needs: needsCount, live: liveCount, drafts: drafts?.length ?? null, runs: recordedRuns.length || null }}
            place={place}
            onPlace={(next) => showView("overview", next)}
            crews={crews}
            index={panelIndex}
            folders={folderProps}
            stepMatches={stepMatches}
            runsOf={
              selectedRun && selectedSlug
                ? {
                    routineName: selectedRoutine?.name || selectedSlug,
                    runs: runRecords,
                    current: selectedRun,
                    onOpen: (id) => {
                      setSelectedRun(id)
                      closePanelSheet()
                    },
                    onBack: () => setSelectedRun(null),
                  }
                : undefined
            }
            routinePage={
              selectedSlug && !selectedRun
                ? {
                    name: selectedRoutine?.name || selectedSlug,
                    tab: routineTab,
                    tabs: visibleTabs(depthPref === "full" ? "full" : "simple", routineTab).map((t) => ({ id: t, label: TAB_LABEL[t] })),
                    onTab: (t) => {
                      setTabParam(t === "overview" ? null : t)
                      closePanelSheet()
                    },
                    onBack: () => {
                      const attempt = ++backAttempt.current
                      if (!saveGuardRef.current) return leaveRoutine()
                      saveGuardRef.current(() => {
                        if (attempt === backAttempt.current) leaveRoutine()
                      })
                    },
                  }
                : undefined
            }
          />
        </SecondaryPanel>

        <div className="flex min-w-0 flex-1 flex-col overflow-hidden bg-background">
          {/* On a phone the panel is a sheet; this chip is the way to it. */}
          {isMobile && (
            <div className="flex shrink-0 items-center gap-2 border-b border-hairline px-3 py-1.5">
              <Button type="button" variant="outline" size="sm" onClick={() => openPanelSheet(true)} className="h-8 gap-1.5 text-xs coarse:h-[44px]">
                <List className="h-3.5 w-3.5" />
                {crewName && selectedSlug ? crewName : "All routines"}
              </Button>
            </div>
          )}
          <div className="relative min-h-0 flex-1">
            <AnimatePresence mode="wait">
              {selectedRun ? (
                <div key={selectedRun} className="absolute inset-0 overflow-auto">
                  <RoutineRunDetail
                    key={selectedRun}
                    workspaceId={workspaceId}
                    runId={selectedRun}
                    actionsInBar
                    onClose={() => setSelectedRun(null)}
                    onOpenRun={(runId) => setSelectedRun(runId)}
                  />
                </div>
              ) : selectedSlug ? (
                <motion.div
                  key={`detail-${selectedSlug}`}
                  initial={{ opacity: 0, x: 12 }}
                  animate={{ opacity: 1, x: 0 }}
                  exit={{ opacity: 0, x: -12 }}
                  transition={{ duration: 0.18, ease: "easeOut" }}
                  className="absolute inset-0 flex flex-col overflow-hidden"
                >
                  <div className="flex-1 overflow-hidden">
                    <RoutinesDetailPanel
                      key={workspaceId}
                      saveGuardRef={saveGuardRef}
                      onRefreshFailed={() => { backAttempt.current++ }}
                      workspaceId={workspaceId}
                      slug={selectedSlug}
                      onClose={leaveRoutine}
                      onChanged={changed}
                      onRunStarted={(runId) => guardNavigation(() => setSelectedRun(runId))}
                      depth={{ value: depthPref, onChange: setDepthPref }}
                      crewName={crewName}
                      routines={pipelines}
                      actionsInBar
                      onOpenRoutine={(slug) => guardNavigation(() => {
                        clearRoutineView()
                        setSelectedSlug(slug)
                      })}
                    />
                  </div>
                </motion.div>
              ) : showIntro ? (
                <motion.div key="intro" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} transition={{ duration: 0.15 }} className="absolute inset-0 overflow-auto">
                  <IntroPane workspaceId={workspaceId} onNew={canCreate ? () => setCreateDialogOpen(true) : undefined} onOverview={() => setViewParam(null)} />
                </motion.div>
              ) : (
                <motion.div key={`view-${listView}`} initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} transition={{ duration: 0.15 }} className="absolute inset-0 overflow-auto">
                  <section aria-label={section} className="p-4 md:p-6">
                    {listView === "runs" ? (
                      <RoutineRunsQuietList
                        runs={place || search || routineFiltersActive(filters) ? listRuns.filter((r) => listed.some((p) => p.slug === r.pipeline_slug)) : listRuns}
                        loading={runsLoading}
                        error={runsError}
                        onRetry={() => void refreshRuns()}
                        label="All runs"
                        limit={50}
                        onOpenRun={openRun}
                      />
                    ) : listView === "drafts" ? (
                      <RoutineDraftsQuietList drafts={drafts} routines={pipelines} onOpenRoutine={openRoutine} />
                    ) : (
                      <RoutinesQuietList
                        // A new view or place starts with no row open and nothing selected.
                        key={`${listView}:${place?.kind ?? ""}:${place?.id ?? ""}`}
                        routines={listed}
                        filter={listView}
                        runs={listRuns}
                        active={activeRuns}
                        // Later reads keep the rows as they are: the feed is read every few seconds while a run is active.
                        runsLoading={runsLoading && recordedRuns.length === 0}
                        runsFailed={!!runsError}
                        index={panelIndex}
                        crewName={crewNameOf}
                        folderName={folderName}
                        spend={spendSummary ? { spent: spendSummary.total_spent_usd, budget: spendSummary.total_budget_usd, month: spendSummary.month } : null}
                        loading={loading}
                        error={error}
                        onRetry={refresh}
                        onNew={canCreate ? () => setCreateDialogOpen(true) : undefined}
                        onOpenRoutine={openRoutine}
                        onOpenRun={openRun}
                        onRunNow={roleAtLeast(role, "MEMBER") ? (slug) => void runNow(slug) : undefined}
                        bulk={roleAtLeast(role, "MEMBER") ? bulk : undefined}
                        folders={{ list: routineFolders.folders, failed: !!routineFolders.error, onMove: canCreate ? routineFolders.move : undefined }}
                        onApprove={
                          canApproveRoutine(role)
                            ? async (runId) => {
                                const ok = await decide(runId, true)
                                if (ok) toast.success(approvedText(ok))
                                else toast.error("The decision was not accepted", { description: "It may have been answered already. Open the run to see." })
                                return !!ok
                              }
                            : undefined
                        }
                      />
                    )}
                  </section>
                </motion.div>
              )}
            </AnimatePresence>
          </div>
        </div>
      </div>

      {importDialogOpen && canCreate && (
        <ImportRoutineDialog
          workspaceId={workspaceId}
          crews={[...crews.values()]}
          defaultCrewId={lastCrew && crews.has(lastCrew) ? lastCrew : null}
          onClose={() => setImportDialogOpen(false)}
          onSaved={changed}
          onImported={(slug) => {
            setImportDialogOpen(false)
            setSelectedRun(null, { replace: true })
            clearRoutineView()
            setSelectedSlug(slug)
          }}
        />
      )}

      {/* New routine — the five-step wizard. Saving turns it on (or sends it
          for a Manager review); Save as draft keeps it unpublished. */}
      {canCreate && (
        <RoutineNewWizard
          workspaceId={workspaceId}
          open={createDialogOpen}
          onOpenChange={setCreateDialogOpen}
          routines={pipelines}
          onCreated={changed}
          onImport={() => setImportDialogOpen(true)}
          onOpenRoutine={(slug) => {
            setSelectedRun(null, { replace: true })
            clearRoutineView()
            setSelectedSlug(slug)
          }}
        />
      )}
    </div>
  )
}
