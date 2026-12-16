"use client"

import * as React from "react"
import { useCallback, useEffect, useMemo, useState } from "react"
import { Bot, Brain, Clock, FileText, FolderOpen, Gauge, Hand, KeyRound, LayoutDashboard, LayoutGrid, Moon, Play, Plus, SearchX, Server, Settings, Users } from "lucide-react"
import type { LucideIcon } from "lucide-react"

import { usePagedList } from "@/hooks/use-paged-list"
import { AgentAvatar } from "@/components/ui/agent-avatar"
import { InlineEmpty } from "@/components/ui/inline-empty"
import { StatusPill } from "@/components/ui/status-pill"
import { SidebarRow, SidebarSearch, SidebarSection, SidebarToolbar } from "@/components/layout/sidebar-kit"
import { PanelLevelHeader } from "@/components/layout/panel-level"
import { SecondaryPanelContext } from "@/components/layout/secondary-panel"
import { cn } from "@/lib/utils"

import { CrSegment, LeadMark, LeadStar } from "./cr-card"
import { CrewTile } from "./crew-tile"
import type { ProvisioningState } from "./explorer-groups"
import {
  CREW_VIEWS,
  DEFAULT_PANEL_STATE,
  buildPanel,
  orderAgents,
  panelStateFromParams,
  panelStateToParams,
  tempHireLabel,
  type CrewGrouping,
  type CrewList,
  type CrewView,
  type PanelAgent,
  type PanelCrew,
  type PanelState,
} from "./crews-panel-model"
import { AGENT_TABS, CREW_TABS, agentTabFromParam, crewTabFromParam } from "./crews-tabs"

export interface CrewsPanelCrew extends PanelCrew {
  description?: string | null
}

export interface CrewsPanelAgent extends PanelAgent {
  avatar_seed?: string | null
  avatar_style?: string | null
  avatar_url?: string | null
  crew?: { avatar_style?: string | null } | null
}

export interface CrewsPanelProps {
  workspaceId?: string
  /** The list's view, grouping and Crews | Agents switch (lifted: the content list reads them too). */
  state: PanelState
  onStateChange: (next: PanelState) => void
  search: string
  onSearchChange: (q: string) => void
  /** Raw ?tab= of the open crew or agent; its row is the selected one in the level. */
  tab?: string | null
  onTabChange?: (tab: string) => void
  /** "‹" of a level: from a crew to the list, from an agent to its crew. */
  onBack?: () => void
  /** The agent level's Files row opens the dock on Files. */
  onOpenFiles?: () => void
  crews: CrewsPanelCrew[]
  agents: CrewsPanelAgent[]
  /** The crew whose agents are listed under it: the open crew, or the open agent's crew. */
  openCrewId: string | null
  selectedCrewId: string | null
  selectedAgentId: string | null
  onCrewSelect: (slug: string) => void
  onAgentSelect: (agent: { slug: string; crewSlug: string | null }) => void
  onNewCrew?: () => void
  /** Crews past the loaded page. */
  hasMore?: boolean
  loadingMore?: boolean
  onLoadMore?: () => void
  crewsTotal?: number | null
  provisioningByCrew?: ReadonlyMap<string, ProvisioningState>
  gapsByCrew?: ReadonlyMap<string, number>
}

const CREW_TAB_ICON: Record<string, LucideIcon> = {
  overview: LayoutDashboard, team: Users, tools: KeyRound, env: Server, memory: Brain, settings: Settings,
}
const AGENT_TAB_ICON: Record<string, LucideIcon> = {
  overview: LayoutDashboard, persona: FileText, model: Gauge, tools: KeyRound, memory: Brain, settings: Settings,
}

const VIEW_ICON: Record<CrewView, LucideIcon> = {
  all: LayoutGrid,
  needs: Hand,
  working: Play,
  idle: Moon,
  temp: Clock,
}

/** ?status= and ?group= next to ?crew= and ?agent=, written with replaceState. */
export function usePanelUrlState(): [PanelState, (next: PanelState) => void] {
  const read = () =>
    typeof window === "undefined" ? DEFAULT_PANEL_STATE : panelStateFromParams(new URLSearchParams(window.location.search))
  const [state, setState] = useState<PanelState>(read)
  useEffect(() => {
    const onPop = () => setState(read())
    window.addEventListener("popstate", onPop)
    return () => window.removeEventListener("popstate", onPop)
  }, [])
  const write = useCallback((next: PanelState) => {
    setState(next)
    const params = new URLSearchParams(window.location.search)
    for (const [k, v] of Object.entries(panelStateToParams(next))) {
      if (v == null) params.delete(k)
      else params.set(k, v)
    }
    const qs = params.toString()
    const url = qs ? `${window.location.pathname}?${qs}` : window.location.pathname
    if (window.location.pathname + window.location.search !== url) window.history.replaceState(null, "", url)
  }, [])
  return [state, write]
}

/** A level's header that also holds the panel's collapse button (no empty toolbar row above it). */
function LevelHeader(props: React.ComponentProps<typeof PanelLevelHeader>) {
  const panel = React.useContext(SecondaryPanelContext)
  const claim = panel?.claim
  React.useLayoutEffect(() => (claim ? claim() : undefined), [claim])
  return <PanelLevelHeader {...props} actions={<>{props.actions}{panel?.toggle}</>} />
}

function typing(t: EventTarget | null): boolean {
  const el = t as HTMLElement | null
  return !!el && (el.tagName === "INPUT" || el.tagName === "TEXTAREA" || el.tagName === "SELECT" || el.isContentEditable)
}

/** The label a view has over the list it filters ("All crews" / "All agents"). */
export function viewLabel(view: CrewView, list: CrewList): string {
  if (view === "all") return list === "agents" ? "All agents" : "All crews"
  return CREW_VIEWS.find((v) => v.id === view)?.label ?? "All crews"
}

/**
 * The /crews secondary panel (Harbor 4): a stack of levels (rule 3).
 *
 * - Root "Crews": search, the Crews | Agents switch (v93's default "Crews
 *   panel" variant 0), the Views with counts and the grouping. It FILTERS the
 *   list on the right and never repeats it (rule 1).
 * - A crew: "‹ Crews" + the crew's tile and name; its sections (Overview,
 *   Team, Tools and access, Environment, Memory, Settings) and its agents,
 *   lead first.
 * - An agent: "‹ <crew>" + its avatar and name; its sections and Files.
 */
export function CrewsPanel({
  workspaceId,
  crews,
  agents,
  openCrewId,
  selectedCrewId,
  selectedAgentId,
  onCrewSelect,
  onAgentSelect,
  onNewCrew,
  hasMore = false,
  loadingMore = false,
  onLoadMore,
  crewsTotal = null,
  provisioningByCrew,
  gapsByCrew,
  state,
  onStateChange,
  search,
  onSearchChange,
  tab = null,
  onTabChange,
  onBack,
  onOpenFiles,
}: CrewsPanelProps) {
  const setState = onStateChange
  const [query, setQuery] = useState("")
  useEffect(() => { const t = setTimeout(() => setQuery(search.trim()), 200); return () => clearTimeout(t) }, [search])

  const selectedAgent = selectedAgentId ? agents.find((a) => a.id === selectedAgentId) ?? null : null
  const levelCrew = openCrewId ? crews.find((c) => c.id === openCrewId) ?? null : null
  const level: "root" | "crew" | "agent" = selectedAgentId ? "agent" : selectedCrewId ? "crew" : "root"

  // Past the loaded page the server searches; a found row may not be loaded.
  const remote = Boolean(level === "root" && workspaceId && hasMore && search.trim())
  const searchQuery = remote && query ? `workspace_id=${encodeURIComponent(workspaceId ?? "")}&q=${encodeURIComponent(query)}` : null
  const foundAgents = usePagedList<CrewsPanelAgent>({ url: searchQuery ? `/api/v1/agents?${searchQuery}` : null })
  const foundCrews = usePagedList<CrewsPanelCrew>({ url: searchQuery ? `/api/v1/crews?${searchQuery}` : null })

  const [now, setNow] = useState(() => Date.now())
  useEffect(() => { const t = setInterval(() => setNow(Date.now()), 60_000); return () => clearInterval(t) }, [])

  const model = useMemo(
    () => buildPanel({ crews, agents, provisioningByCrew, gapsByCrew, state, search }),
    [crews, agents, provisioningByCrew, gapsByCrew, state, search],
  )

  // `/` jumps to the search; 1–5 pick a view (PNL-02) on the root level.
  useEffect(() => {
    if (level !== "root") return
    const onKey = (e: KeyboardEvent) => {
      if (e.metaKey || e.ctrlKey || e.altKey || typing(e.target)) return
      if (e.key === "/") {
        const el = document.querySelector<HTMLInputElement>("[data-crews-search] input")
        if (el) { e.preventDefault(); el.focus(); el.select() }
        return
      }
      const i = Number(e.key)
      if (Number.isInteger(i) && i >= 1 && i <= CREW_VIEWS.length && !document.querySelector("[role=dialog]")) {
        setState({ ...state, view: CREW_VIEWS[i - 1].id })
      }
    }
    document.addEventListener("keydown", onKey)
    return () => document.removeEventListener("keydown", onKey)
  }, [state, setState, level])

  const crewSlugById = useMemo(() => new Map(crews.map((c) => [c.id, c.slug])), [crews])

  const agentRow = (a: CrewsPanelAgent, opts: { onPick?: () => void } = {}) => {
    const temp = tempHireLabel(a, now)
    const lead = a.agent_role === "LEAD"
    const ghost = Boolean(a.expired_at)
    return (
      <SidebarRow
        key={a.id}
        as="div"
        selected={selectedAgentId === a.id}
        aria-label={a.name}
        onSelect={opts.onPick ?? (() => onAgentSelect({ slug: a.slug, crewSlug: a.crew_id ? crewSlugById.get(a.crew_id) ?? null : null }))}
        className={cn("min-h-[30px]", ghost && "opacity-60")}
      >
        <span className="relative shrink-0">
          <AgentAvatar
            seed={a.avatar_seed || a.name}
            style={a.avatar_style || a.crew?.avatar_style}
            avatarUrl={a.avatar_url}
            className="size-[18px] rounded-md"
          />
          {lead && <LeadStar className="-right-1 -top-1 size-2.5" />}
        </span>
        <span className="min-w-0 flex-1 truncate">{a.name}</span>
        {lead ? (
          <LeadMark />
        ) : temp ? (
          <StatusPill className="font-sans" tone={temp.tone === "warn" ? "warn" : "muted"} label={temp.label} icon={<Clock className="h-3 w-3" aria-hidden />} />
        ) : a.status === "RUNNING" ? (
          <span aria-label="Working" className="size-1.5 shrink-0 animate-pulse rounded-full bg-primary" />
        ) : null}
      </SidebarRow>
    )
  }

  const sectionRow = (id: string, label: string, Icon: LucideIcon, selected: boolean, onSelect: () => void, count?: number) => (
    <SidebarRow key={id} as="div" selected={selected} data-testid={`crews-level-${id}`} className="min-h-[30px]" onSelect={onSelect}>
      <Icon className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
      <span className="min-w-0 flex-1 truncate">{label}</span>
      {count != null && <span className="text-micro tabular-nums text-muted-foreground-soft">{count}</span>}
    </SidebarRow>
  )

  if (level === "crew" && levelCrew) {
    const crewTab = crewTabFromParam(tab)
    const own = model.sections.flatMap((s) => s.rows).find((r) => r.crew.id === levelCrew.id)?.agents
      ?? agents.filter((a) => a.crew_id === levelCrew.id)
    const live = own.filter((a) => !a.expired_at)
    return (
      <div className="flex h-full min-h-0 flex-col overflow-hidden" data-crews-level="crew">
        <LevelHeader
          parent="Crews"
          onBack={onBack}
          leading={<CrewTile icon={levelCrew.icon} color={levelCrew.color} size={20} />}
          title={levelCrew.name}
        />
        <div className="flex-1 overflow-y-auto pb-2">
          <div role="group" aria-label={`${levelCrew.name} sections`} className="py-1.5">
            {CREW_TABS.map((t) => sectionRow(t.id, t.label, CREW_TAB_ICON[t.id] ?? LayoutGrid, crewTab === t.id, () => onTabChange?.(t.id), t.id === "team" ? live.length : undefined))}
          </div>
          <SidebarSection label="Agents" count={live.length}>
            {orderAgents(own).map((a) => agentRow(a))}
            {own.length === 0 && <p className="px-3.5 py-1 text-label text-muted-foreground">No agents yet.</p>}
          </SidebarSection>
        </div>
      </div>
    )
  }

  if (level === "agent" && selectedAgent) {
    const agentTab = agentTabFromParam(tab)
    const parent = selectedAgent.crew_id ? crews.find((c) => c.id === selectedAgent.crew_id) ?? null : null
    return (
      <div className="flex h-full min-h-0 flex-col overflow-hidden" data-crews-level="agent">
        <LevelHeader
          parent={parent?.name ?? "Crews"}
          onBack={onBack}
          leading={
            <span className="relative shrink-0">
              <AgentAvatar seed={selectedAgent.avatar_seed || selectedAgent.name} style={selectedAgent.avatar_style || selectedAgent.crew?.avatar_style} avatarUrl={selectedAgent.avatar_url} className="size-5 rounded-md" />
              {selectedAgent.agent_role === "LEAD" && <LeadStar className="-right-1 -top-1 size-2.5" />}
            </span>
          }
          title={selectedAgent.name}
        />
        <div className="flex-1 overflow-y-auto pb-2">
          <div role="group" aria-label={`${selectedAgent.name} sections`} className="py-1.5">
            {AGENT_TABS.map((t, i) => (
              <span key={t.id} className="contents">
                {sectionRow(t.id, t.label, AGENT_TAB_ICON[t.id] ?? LayoutGrid, agentTab === t.id, () => onTabChange?.(t.id))}
                {i === 0 && selectedAgent.crew_id && onOpenFiles && sectionRow("files", "Files", FolderOpen, false, onOpenFiles)}
              </span>
            ))}
          </div>
        </div>
      </div>
    )
  }

  const clear = () => { onSearchChange(""); setState({ ...state, view: "all" }) }
  const counts = state.list === "agents" ? model.agentCounts : model.counts

  return (
    <div className="flex h-full min-h-0 flex-col overflow-hidden" data-crews-level="root">
      <PanelLevelHeader
        icon={Users}
        title="Crews"
        actions={onNewCrew ? (
          <button
            type="button"
            onClick={onNewCrew}
            aria-label="New crew"
            title="New crew"
            className="kit-tap grid size-7 place-items-center rounded-md text-muted-foreground hover:bg-foreground/[0.06] hover:text-foreground"
          >
            <Plus className="size-4" aria-hidden />
          </button>
        ) : undefined}
      />
      <SidebarToolbar>
        <div data-crews-search className="min-w-0 flex-1">
          <SidebarSearch value={search} onValueChange={onSearchChange} placeholder="Search crews and agents…" />
        </div>
      </SidebarToolbar>

      <div className="flex-1 overflow-y-auto pb-2">
        {remote ? (
          <div className="py-1">
            {foundAgents.error || foundCrews.error ? (
              <p role="alert" className="px-3 type-nav">Search could not be loaded. <button type="button" onClick={() => { void foundAgents.refresh(); void foundCrews.refresh() }} className="text-primary">Retry</button></p>
            ) : query !== search.trim() || foundAgents.loading || foundCrews.loading ? (
              <p role="status" className="px-3 type-nav text-muted-foreground">Searching…</p>
            ) : (
              <>
                {foundCrews.items.length > 0 && (
                  <SidebarSection label="Crews" count={foundCrews.total ?? foundCrews.items.length}>
                    {foundCrews.items.map((c) => (
                      <SidebarRow key={c.id} as="div" aria-label={c.name} onSelect={() => onCrewSelect(c.slug)}>
                        <CrewTile icon={c.icon} color={c.color} size={20} />
                        <span className="min-w-0 flex-1 truncate font-medium">{c.name}</span>
                      </SidebarRow>
                    ))}
                  </SidebarSection>
                )}
                {foundAgents.items.length > 0 && (
                  <SidebarSection label="Agents" count={foundAgents.total ?? foundAgents.items.length}>
                    {foundAgents.items.map((a) => agentRow(a, { onPick: () => onAgentSelect({ slug: a.slug, crewSlug: null }) }))}
                  </SidebarSection>
                )}
                {!foundAgents.items.length && !foundCrews.items.length && (
                  <InlineEmpty icon={SearchX} className="mx-2 my-2" text="No crews or agents match" action={<button type="button" className="text-primary-hover hover:underline" onClick={clear}>Clear</button>} />
                )}
              </>
            )}
          </div>
        ) : (
          <>
            <div className="flex items-center gap-1.5 px-3 pb-1 pt-2">
              <CrSegment<CrewList>
                label="Show"
                value={state.list}
                onChange={(list) => setState({ ...state, list })}
                options={[{ id: "crews", label: "Crews" }, { id: "agents", label: "Agents" }]}
              />
              <span className="flex-1" />
              <CrSegment<CrewGrouping>
                label="Group"
                value={state.group}
                onChange={(group) => setState({ ...state, group })}
                options={[{ id: "status", label: "Status" }, { id: "name", label: "A–Z" }]}
              />
            </div>
            <SidebarSection label="Views">
              {CREW_VIEWS.map((v, i) => {
                const Icon = v.id === "all" && state.list === "agents" ? Bot : VIEW_ICON[v.id]
                return (
                  <SidebarRow
                    key={v.id}
                    as="div"
                    selected={state.view === v.id}
                    data-testid={`crews-view-${v.id}`}
                    aria-keyshortcuts={String(i + 1)}
                    className="min-h-[30px]"
                    onSelect={() => setState({ ...state, view: v.id })}
                  >
                    <Icon className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
                    <span className="min-w-0 flex-1 truncate">{viewLabel(v.id, state.list)}</span>
                    <span className="text-micro tabular-nums text-muted-foreground-soft">{counts[v.id]}</span>
                  </SidebarRow>
                )
              })}
            </SidebarSection>

            {hasMore && onLoadMore && (
              <button
                type="button"
                onClick={onLoadMore}
                disabled={loadingMore}
                className="kit-tap mx-2 my-2 flex w-[calc(100%-1rem)] items-center justify-between rounded-md border border-dashed border-border px-2.5 py-1.5 text-left type-nav-sub text-muted-foreground hover:bg-foreground/[0.03] disabled:opacity-60"
              >
                <span>
                  {crewsTotal != null && crewsTotal > crews.length
                    ? `${crewsTotal - crews.length} more ${crewsTotal - crews.length === 1 ? "crew" : "crews"} not loaded`
                    : "More agents not loaded"}
                </span>
                <span className="text-primary-hover">{loadingMore ? "Loading…" : "Load more"}</span>
              </button>
            )}
          </>
        )}
      </div>
    </div>
  )
}
