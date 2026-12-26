"use client"

import { useMemo, useState } from "react"
import { Folder, FolderPlus, Hand, Layers, List, Play, PenLine, Users, Workflow } from "lucide-react"
import { cn } from "@/lib/utils"
import type { LucideIcon } from "lucide-react"

import {
  SidebarActiveChip,
  SidebarActiveChips,
  SidebarFilterButton,
  SidebarRow,
  SidebarSearch,
  SidebarSection,
  SidebarToolbar,
  SidebarViewButton,
} from "@/components/layout/sidebar-kit"
import { SidebarFacetBlock, SidebarInlineFacet, useSidebarFacets } from "@/components/layout/sidebar-facets"
import { PanelLevelHeader, PanelLevelHeaderWithToggle } from "@/components/layout/panel-level"
import { PanelSpaces } from "@/components/layout/panel-spaces"
import { CONCEPT_ICON } from "@/lib/concept-icons"
import type { StatusTone } from "@/lib/format-status"
import {
  matchesRoutineFilters,
  routineFilterInput,
  type RoutineFilterState,
  type RoutineLifecycleFilter,
  type RoutineStatusFilter,
} from "@/lib/routine-filters"
import type { Pipeline } from "@/hooks/use-pipelines"
import { isAwaitingApproval, useActiveRoutineRuns } from "@/hooks/use-active-routine-runs"
import {
  EMPTY_PANEL_INDEX,
  ROUTINE_TRIGGER_KINDS,
  folderDepth,
  folderPath,
  type RoutineTriggerKind,
  type PanelFolder,
  type RoutinePanelIndex,
} from "@/lib/routine-panel-index"
import type { RoutineFolderPatch } from "@/hooks/use-routine-folders"
import { RoutineFolderDialog } from "./routine-folder-dialog"
import { RoutineFolderMenu } from "./routine-folder-menu"
import type { PeekRun } from "./routine-run-peek"
import { runBarTone, type RoutineTab } from "@/lib/routine-page"
import { shortRunId } from "./routines-quiet-list"

// The Routines secondary panel (Harbor 4, prototype v93 routines.js, rev.
// 81–82c). The panel filters the list on the right; it never repeats it:
// All routines / Needs you / Running now / Drafts are views of the one quiet
// list, Records › All runs, then Folders (or the crews, before the first
// folder) narrow the list. Search and the facets (Status, Last run, Trigger,
// Crew) stay here. An open routine turns the panel into its tabs; an open run
// into "‹ <routine>" and the routine's runs by day. Icons are neutral.

export type RoutinesView = "overview" | "needs" | "live" | "runs" | "drafts"

export const ROUTINE_VIEWS: { id: RoutinesView; label: string; icon: LucideIcon }[] = [
  { id: "overview", label: "All routines", icon: Layers },
  { id: "needs", label: "Needs you", icon: Hand },
  { id: "live", label: "Running now", icon: Play },
  { id: "drafts", label: "Drafts", icon: PenLine },
  { id: "runs", label: "All runs", icon: List },
]

export interface PanelCrew {
  id: string
  name: string
}

interface RoutinesExplorerProps {
  routines: Pipeline[]
  search: string
  onSearchChange: (value: string) => void
  filters: RoutineFilterState
  onChange: (next: RoutineFilterState) => void
  /** The list view on screen; null while a routine or a run is open. */
  view: RoutinesView | null
  onViewChange: (view: RoutinesView) => void
  /** Counts beside the views; a null count is not shown. */
  counts: { needs: number | null; live: number | null; drafts: number | null; runs?: number | null }
  crews: ReadonlyMap<string, PanelCrew>
  /** Triggers, next start and spend per routine; empty until loaded. */
  index?: RoutinePanelIndex
  /** The folder (or, without folders, the crew) the list is narrowed to. */
  place?: RoutinePlace | null
  onPlace?: (place: RoutinePlace | null) => void
  /** While a run is open the panel lists the runs of its routine (v82). */
  runsOf?: {
    routineName: string
    runs: PeekRun[]
    current: string
    onOpen: (runId: string) => void
    onBack: () => void
  }
  /** While a routine is open the panel is its tabs (v81). */
  routinePage?: {
    name: string
    tabs: { id: RoutineTab; label: string; count?: number }[]
    tab: RoutineTab
    onTab: (tab: RoutineTab) => void
    onBack: () => void
  }
  /** Routine folders. `onCreate` is absent when the role cannot create. */
  folders?: {
    list: PanelFolder[]
    /** Present while the folders could not be read; reads them again. */
    onRetry?: () => void
    /** A parent makes it a subfolder; resolves to a refusal message or null. */
    onCreate?: (name: string, parentId?: string | null) => Promise<string | { id: string } | null>
    /** File routines in a folder, or out of any with null; resolves to a refusal message or null. */
    onMove?: (slugs: string[], folderId: string | null) => Promise<string | null>
    /** Rename, icon and colour, move a folder. With onCreate and onDelete it draws the folder's menu. */
    onUpdate?: (id: string, patch: RoutineFolderPatch) => Promise<string | null>
    onDelete?: (id: string) => Promise<string | null>
  }
  /** Slugs found by the text of their steps (GET /pipelines?q=), added to the name match. */
  stepMatches?: ReadonlySet<string> | null
}

export interface RoutinePlace {
  kind: "folder" | "crew"
  id: string
}

/** The one pill a row carries: a live run first, then the routine's own
 *  state, then how its last run ended. Nothing when all is well. */
export function routineRowState(
  routine: Pipeline,
  live?: { status: string } | null,
): { tone: StatusTone; label: string; live?: boolean } | null {
  if (live) return isAwaitingApproval(live.status) ? { tone: "warn", label: "Waiting", live: true } : { tone: "blue", label: "Running", live: true }
  if (routine.status === "proposed") return { tone: "purple", label: "Proposed" }
  if (routine.status === "disabled") return { tone: "muted", label: "Off" }
  if (routine.last_invocation_status?.toLowerCase() === "failed" || routine.last_run_outcome === "FAILED") return { tone: "danger", label: "Failed" }
  return null
}

const LIFECYCLE: { id: Exclude<RoutineLifecycleFilter, "all">; label: string }[] = [
  { id: "active", label: "Active" },
  { id: "draft", label: "Has draft changes" },
  { id: "proposed", label: "Proposed" },
  { id: "disabled", label: "Turned off" },
]
const LAST_RUN: { id: Exclude<RoutineStatusFilter, "all">; label: string }[] = [
  { id: "completed", label: "Completed" },
  { id: "awaiting", label: "Waiting for a person" },
  { id: "failed", label: "Could not finish" },
  { id: "running", label: "Running" },
  { id: "never", label: "Never run" },
]

export function RoutinesExplorer({
  routines,
  search,
  onSearchChange,
  filters,
  onChange,
  view,
  onViewChange,
  counts,
  crews,
  index = EMPTY_PANEL_INDEX,
  folders,
  stepMatches,
  place,
  onPlace,
  runsOf,
  routinePage,
}: RoutinesExplorerProps) {
  if (runsOf) return <RoutineRunsPanel {...runsOf} />
  if (routinePage) return <RoutineTabsPanel {...routinePage} />
  return (
    <RoutinesList
      {...{ routines, search, onSearchChange, filters, onChange, view, onViewChange, counts, crews, index, folders, stepMatches, place, onPlace }}
    />
  )
}

/** The open routine's level: "‹ Routines" + its name, then its tabs (v81: the panel is the tabs). */
function RoutineTabsPanel({ name, tabs, tab, onTab, onBack }: NonNullable<RoutinesExplorerProps["routinePage"]>) {
  return (
    <div className="flex h-full flex-col">
      <PanelLevelHeaderWithToggle parent="Routines" onBack={onBack} icon={Workflow} title={name} />
      <div className="min-h-0 flex-1 overflow-y-auto py-1">
        <div role="group" aria-label="Routine" className="flex flex-col">
          {tabs.map((t) => (
            <SidebarRow key={t.id} as="div" aria-current={tab === t.id ? "page" : undefined} selected={tab === t.id} onSelect={() => onTab(t.id)}>
              <span className="min-w-0 flex-1 truncate">{t.label}</span>
              {t.count != null && <span className="text-micro tabular-nums text-muted-foreground-soft">{t.count}</span>}
            </SidebarRow>
          ))}
        </div>
      </div>
    </div>
  )
}

type RunDay = "Today" | "This week" | "Earlier"
const RUN_DOT: Record<string, string> = {
  bad: "bg-destructive",
  warn: "bg-warn",
  info: "bg-primary",
  ok: "bg-success",
  mut: "bg-muted-foreground/50",
}

/** A run's level (v82): "‹ <routine>" + Runs, then the routine's runs by day. A row opens that run. */
function RoutineRunsPanel({ routineName, runs, current, onOpen, onBack }: NonNullable<RoutinesExplorerProps["runsOf"]>) {
  const now = new Date()
  const startOfDay = new Date(now.getFullYear(), now.getMonth(), now.getDate()).getTime()
  const day = (r: PeekRun): RunDay => {
    const t = Date.parse(r.started_at)
    return t >= startOfDay ? "Today" : t >= startOfDay - 6 * 86_400_000 ? "This week" : "Earlier"
  }
  return (
    <div className="flex h-full flex-col">
      <PanelLevelHeaderWithToggle parent={routineName} onBack={onBack} icon={List} title="Runs" count={runs.length} />
      <div className="min-h-0 flex-1 overflow-y-auto pb-1">
        {(["Today", "This week", "Earlier"] as const).map((g) => {
          const list = runs.filter((r) => day(r) === g)
          if (!list.length) return null
          return (
            <SidebarSection key={g} label={g} count={list.length}>
              <div role="group" aria-label={g}>
                {list.map((r) => {
                  const t = runBarTone(r)
                  const at = new Date(r.started_at)
                  return (
                    <button
                      key={r.id}
                      type="button"
                      aria-current={r.id === current ? "page" : undefined}
                      aria-label={`Run ${shortRunId(r.id)} · ${t.label}`}
                      onClick={() => onOpen(r.id)}
                      className={cn(
                        "mx-1.5 flex w-[calc(100%-0.75rem)] items-center gap-2 rounded-md px-2 py-1.5 text-left transition-colors hover:bg-foreground/[0.04] coarse:min-h-[44px]",
                        r.id === current && "bg-foreground/[0.06]",
                      )}
                    >
                      <i aria-hidden className={cn("h-2 w-2 shrink-0 rounded-full", RUN_DOT[t.tone])} />
                      <span className="min-w-0 flex-1 truncate text-label text-foreground/85">
                        #{shortRunId(r.id)} · {t.label}
                      </span>
                      <span className="shrink-0 font-mono text-micro tabular-nums text-muted-foreground">
                        {g === "Today" ? at.toLocaleTimeString("en-GB", { hour: "2-digit", minute: "2-digit" }) : at.toLocaleDateString("en-GB", { day: "numeric", month: "short" })}
                      </span>
                    </button>
                  )
                })}
              </div>
            </SidebarSection>
          )
        })}
        {runs.length === 0 && <p className="px-4 py-6 text-center text-xs text-muted-foreground-soft">No runs yet.</p>}
      </div>
    </div>
  )
}

function RoutinesList({
  routines,
  search,
  onSearchChange,
  filters,
  onChange,
  view,
  onViewChange,
  counts,
  crews,
  index = EMPTY_PANEL_INDEX,
  folders,
  stepMatches,
  place,
  onPlace,
}: Omit<RoutinesExplorerProps, "runsOf" | "routinePage">) {
  const [newFolderOpen, setNewFolderOpen] = useState(false)
  const { bySlug: liveBySlug } = useActiveRoutineRuns()
  const folderById = useMemo(() => new Map<string, PanelFolder>((folders?.list ?? []).map((f) => [f.id, f])), [folders?.list])
  const folderMenu = folders?.onCreate && folders.onUpdate && folders.onDelete
    ? { onCreate: folders.onCreate, onUpdate: folders.onUpdate, onDelete: folders.onDelete }
    : null
  const input = (p: Pipeline) => routineFilterInput(p, index.triggers.get(p.slug))

  // Facet counts are taken over the whole list, so picking one value does
  // not zero every other.
  const facetCounts = useMemo(() => {
    const none = { ...filters, status: "all" as const, lifecycle: "all" as const, crewId: null, trigger: null }
    const count = (patch: Partial<RoutineFilterState>) =>
      routines.filter((p) => matchesRoutineFilters(input(p), { ...none, ...patch }, liveBySlug, search, stepMatches)).length
    return {
      lifecycle: Object.fromEntries(LIFECYCLE.map((o) => [o.id, count({ lifecycle: o.id })])),
      lastRun: Object.fromEntries(LAST_RUN.map((o) => [o.id, count({ status: o.id })])),
      trigger: Object.fromEntries(ROUTINE_TRIGGER_KINDS.map((o) => [o.id, count({ trigger: o.id })])),
      crew: Object.fromEntries([...crews.keys()].map((id) => [id, count({ crewId: id })])),
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [routines, filters, liveBySlug, search, stepMatches, crews, index])

  const displayed = useMemo(
    () => routines.filter((p) => matchesRoutineFilters(input(p), filters, liveBySlug, search, stepMatches)),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [routines, filters, liveBySlug, search, stepMatches, index],
  )

  const active = {
    lifecycle: filters.lifecycle && filters.lifecycle !== "all" ? filters.lifecycle : null,
    status: filters.status !== "all" ? filters.status : null,
    trigger: filters.trigger ?? null,
    crewId: filters.crewId ?? null,
  }
  const triggerLabel = (id: string) => ROUTINE_TRIGGER_KINDS.find((k) => k.id === id)?.label ?? id
  const activeCount =
    (active.lifecycle ? 1 : 0) + (active.status ? 1 : 0) + (active.trigger ? 1 : 0) + (active.crewId ? 1 : 0) + (filters.showTestRoutines ? 1 : 0) + (filters.showEphemeral ? 1 : 0)
  const clear = () => onChange({ ...filters, status: "all", lifecycle: "all", crewId: null, trigger: null, showTestRoutines: false, showEphemeral: false })
  const facets = useSidebarFacets()
  const viewCount = (id: RoutinesView) =>
    id === "overview" ? displayed.length : id === "needs" ? counts.needs : id === "live" ? counts.live : id === "drafts" ? counts.drafts : counts.runs ?? null
  // Folders filter the list on the right (v82). A workspace without folders
  // gets its crews in the same place, so the list can still be narrowed.
  const placeRows: { kind: "folder" | "crew"; id: string; label: string; depth: number; count: number }[] =
    folderById.size > 0
      ? [...folderById.values()]
          .sort((a, b) => folderPath(folderById, a.id).localeCompare(folderPath(folderById, b.id)))
          .map((f) => ({ kind: "folder" as const, id: f.id, label: f.name, depth: Math.min(folderDepth(folderById, f.id) - 1, 2), count: displayed.filter((p) => p.folder_id === f.id).length }))
      : [...crews.values()]
          .map((c) => ({ kind: "crew" as const, id: c.id, label: c.name, depth: 0, count: displayed.filter((p) => p.author_crew_id === c.id).length }))
          .filter((c) => c.count > 0)
          .sort((a, b) => a.label.localeCompare(b.label))
  const views = ROUTINE_VIEWS.filter((v) => v.id !== "runs")
  const runsView = ROUTINE_VIEWS.find((v) => v.id === "runs")!

  return (
    <div className="flex h-full flex-col">
      {/* The section's root names itself, as every section does (round 83, variant A). */}
      <PanelLevelHeader icon={CONCEPT_ICON.routines} title="Routines" />
      <SidebarToolbar>
        {/* data-routines-search keeps the `/` shortcut (routines-layout). */}
        <div data-routines-search className="min-w-0 flex-1">
          <SidebarSearch value={search} onValueChange={onSearchChange} placeholder="Search routines, agents…" />
        </div>
        <SidebarFilterButton activeCount={activeCount} {...facets.triggerProps}>
          Filter
        </SidebarFilterButton>
        {folders?.onCreate && (
          <SidebarViewButton aria-label="New folder" title="New folder" onClick={() => setNewFolderOpen(true)}>
            <FolderPlus className="h-3.5 w-3.5" />
          </SidebarViewButton>
        )}
      </SidebarToolbar>

      {!facets.open && (
      <SidebarActiveChips>
        {active.lifecycle && (
          <SidebarActiveChip label={LIFECYCLE.find((o) => o.id === active.lifecycle)!.label} onRemove={() => onChange({ ...filters, lifecycle: "all" })}>
            {LIFECYCLE.find((o) => o.id === active.lifecycle)!.label}
          </SidebarActiveChip>
        )}
        {active.status && (
          <SidebarActiveChip label={LAST_RUN.find((o) => o.id === active.status)!.label} onRemove={() => onChange({ ...filters, status: "all" })}>
            {LAST_RUN.find((o) => o.id === active.status)!.label}
          </SidebarActiveChip>
        )}
        {active.trigger && (
          <SidebarActiveChip label={triggerLabel(active.trigger)} onRemove={() => onChange({ ...filters, trigger: null })}>
            {triggerLabel(active.trigger)}
          </SidebarActiveChip>
        )}
        {active.crewId && crews.get(active.crewId) && (
          <SidebarActiveChip label={crews.get(active.crewId)!.name} onRemove={() => onChange({ ...filters, crewId: null })}>
            {crews.get(active.crewId)!.name}
          </SidebarActiveChip>
        )}
      </SidebarActiveChips>
      )}

      {/* RT-01 (kit COM-01): the facets open inside the panel, under the
          toolbar — never a floating popover — at most six values each. */}
      <SidebarFacetBlock {...facets.blockProps} label="Filter routines" activeCount={activeCount} onClear={clear}>
        <SidebarInlineFacet
          label="Status"
          defaultOpen
          values={LIFECYCLE.map((o) => ({ value: o.id, label: o.label, count: facetCounts.lifecycle[o.id] }))}
          selected={active.lifecycle}
          onToggle={(v) => onChange({ ...filters, lifecycle: active.lifecycle === v ? "all" : (v as RoutineLifecycleFilter) })}
          onClear={() => onChange({ ...filters, lifecycle: "all" })}
        />
        <SidebarInlineFacet
          label="Last run"
          defaultOpen
          values={LAST_RUN.map((o) => ({ value: o.id, label: o.label, count: facetCounts.lastRun[o.id] }))}
          selected={active.status}
          onToggle={(v) => onChange({ ...filters, status: active.status === v ? "all" : (v as RoutineStatusFilter) })}
          onClear={() => onChange({ ...filters, status: "all" })}
        />
        <SidebarInlineFacet
          label="Trigger"
          defaultOpen
          values={ROUTINE_TRIGGER_KINDS.map((o) => ({ value: o.id, label: o.label, count: facetCounts.trigger[o.id] }))}
          selected={active.trigger}
          onToggle={(v) => onChange({ ...filters, trigger: active.trigger === v ? null : (v as RoutineTriggerKind) })}
          onClear={() => onChange({ ...filters, trigger: null })}
        />
        {crews.size > 0 && (
          <SidebarInlineFacet
            label="Crew"
            defaultOpen
            values={[...crews.values()]
              .sort((a, b) => a.name.localeCompare(b.name))
              .map((c) => ({ value: c.id, label: c.name, count: facetCounts.crew[c.id] }))}
            selected={active.crewId}
            onToggle={(v) => onChange({ ...filters, crewId: active.crewId === v ? null : v })}
            onClear={() => onChange({ ...filters, crewId: null })}
          />
        )}
        <SidebarInlineFacet
          label="Visibility"
          values={[
            { value: "test", label: "Show test recipes" },
            { value: "ephemeral", label: "Show one-off routines" },
          ]}
          selected={[...(filters.showTestRoutines ? ["test"] : []), ...(filters.showEphemeral ? ["ephemeral"] : [])]}
          onToggle={(v) => onChange(v === "test" ? { ...filters, showTestRoutines: !filters.showTestRoutines } : { ...filters, showEphemeral: !filters.showEphemeral })}
          onClear={() => onChange({ ...filters, showTestRoutines: false, showEphemeral: false })}
        />
      </SidebarFacetBlock>

      <div className="min-h-0 flex-1 overflow-y-auto pb-1">
        {/* The section's top choice sits in one card (Harbor 4, as Artifacts). */}
        <PanelSpaces<RoutinesView>
          label="Routines"
          value={!place && view !== "runs" ? view : null}
          onChange={onViewChange}
          items={views.map((v) => {
            const n = viewCount(v.id)
            return { key: v.id, label: v.label, icon: v.icon, count: n != null && n > 0 ? n : null }
          })}
        />

        <SidebarSection label="Records">
          <SidebarRow as="div" selected={view === "runs"} aria-current={view === "runs" ? "page" : undefined} onSelect={() => onViewChange("runs")}>
            <runsView.icon className="h-3.5 w-3.5 shrink-0 text-muted-foreground" aria-hidden />
            <span className="min-w-0 flex-1 truncate">{runsView.label}</span>
            {counts.runs != null && counts.runs > 0 && <span className="text-micro tabular-nums text-muted-foreground-soft">{counts.runs}</span>}
          </SidebarRow>
        </SidebarSection>

        {folders?.onRetry && (
          <p role="alert" className="px-4 py-2 text-xs text-destructive">
            Folders could not be loaded. <button type="button" className="underline" onClick={folders.onRetry}>Retry</button>
          </p>
        )}

        {placeRows.length > 0 && (
          <SidebarSection label={placeRows[0].kind === "folder" ? "Folders" : "Crews"} count={placeRows.length}>
            <div role="group" aria-label={placeRows[0].kind === "folder" ? "Folders" : "Crews"}>
              {placeRows.map((r) => {
                const on = place?.kind === r.kind && place.id === r.id
                const folder = r.kind === "folder" ? folderById.get(r.id) : undefined
                return (
                  <SidebarRow
                    key={`${r.kind}-${r.id}`}
                    as="div"
                    selected={on}
                    aria-current={on ? "page" : undefined}
                    onSelect={() => onPlace?.(on ? null : { kind: r.kind, id: r.id })}
                    className={cn("group/section", r.depth === 1 && "ml-5", r.depth === 2 && "ml-8")}
                  >
                    {r.kind === "folder" ? (
                      <Folder className="h-3.5 w-3.5 shrink-0 text-muted-foreground" aria-hidden />
                    ) : (
                      <Users className="h-3.5 w-3.5 shrink-0 text-muted-foreground" aria-hidden />
                    )}
                    <span className="min-w-0 flex-1 truncate">{r.label}</span>
                    <span className="text-micro tabular-nums text-muted-foreground-soft">{r.count}</span>
                    {folder && folderMenu && (
                      <span onClick={(e) => e.stopPropagation()} onKeyDown={(e) => e.stopPropagation()}>
                        <RoutineFolderMenu folder={folder} folders={folderById} {...folderMenu} />
                      </span>
                    )}
                  </SidebarRow>
                )
              })}
            </div>
          </SidebarSection>
        )}

        {displayed.length === 0 && routines.length > 0 && (
          <p className="px-4 py-6 text-center text-xs text-muted-foreground-soft">Nothing matches these filters.</p>
        )}
      </div>
      {folders?.onCreate && <RoutineFolderDialog open={newFolderOpen} onOpenChange={setNewFolderOpen} onCreate={(name, madeId) => (madeId && folders.onUpdate ? folders.onUpdate(madeId, { name }) : folders.onCreate!(name))} />}
    </div>
  )
}
