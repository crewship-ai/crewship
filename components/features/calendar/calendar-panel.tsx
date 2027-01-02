"use client"

import { Bot, Building2, CalendarClock, CalendarDays, History, Repeat, User, Users, Workflow } from "lucide-react"
import { PanelLevelHeader, PanelShortList } from "@/components/layout/panel-level"
import { PanelSpaces } from "@/components/layout/panel-spaces"
import {
  SidebarActiveChip,
  SidebarActiveChips,
  SidebarFilterButton,
  SidebarRow,
  SidebarSearch,
  SidebarSection,
  SidebarToolbar,
} from "@/components/layout/sidebar-kit"
import { SidebarFacetBlock, SidebarInlineFacet, useSidebarFacets } from "@/components/layout/sidebar-facets"
import { CalendarSavedViews } from "./calendar-saved-views"
import {
  AGENT_FACETS,
  CALENDAR_KINDS,
  CALENDAR_SCOPE_LABELS,
  dayLabel,
  STATUS_FACETS,
  calendarCounts,
  type CalendarFilters,
  type AgentFacet,
  type CalendarItem,
  type CalendarKind,
  type CalendarScope,
  type StatusFacet,
} from "@/lib/calendar/model"

export interface CalendarCrew {
  id: string
  name: string
}

const KIND_ICON: Record<CalendarKind, typeof User> = { planned: Repeat, pending: CalendarClock, run: History }

/**
 * The Calendar's secondary panel (CAL-PANEL, Harbor 4): the panel filters the
 * calendar on the right and never repeats it. Need you soon (a short list:
 * a pick opens the date in place) under the Mine / Workspace card, saved views,
 * Kinds, Routines, Crews and Agents; search over the loaded range and the
 * Status / Agent facets behind Filter. Icons are neutral (rule 5). Every count ignores
 * its own facet, so picking one never zeroes the others; active filters show
 * as removable chips under the toolbar. Filter opens the facets inside the
 * panel, under the toolbar (kit facet block, PNL-02), not in a popover; the
 * Type facet waits for the aggregated dates (CAL-08) and stays hidden.
 */
export function CalendarPanel({
  items,
  filters,
  crews,
  onChange,
  onPicked,
  workspaceId,
  onApplyView,
  soon = [],
  onPickItem,
}: {
  items: CalendarItem[]
  filters: CalendarFilters
  crews: CalendarCrew[]
  onChange: (patch: Partial<CalendarFilters>) => void
  /** Called after a pick that changes what the page shows (closes the phone sheet). */
  onPicked?: () => void
  /** With these, the panel lists the workspace's saved calendar views. */
  workspaceId?: string
  onApplyView?: (filters: CalendarFilters) => void
  /** What needs a person soon (waiting, failed today): a short list on top. */
  soon?: CalendarItem[]
  onPickItem?: (id: string) => void
}) {
  const counts = calendarCounts(items, filters)
  const facets = useSidebarFacets()
  const toggleStatus = (id: StatusFacet) =>
    onChange({ statuses: filters.statuses.includes(id) ? filters.statuses.filter((s) => s !== id) : [...filters.statuses, id] })
  const toggleAgentFacet = (id: AgentFacet) =>
    onChange({ agentFacets: filters.agentFacets.includes(id) ? filters.agentFacets.filter((s) => s !== id) : [...filters.agentFacets, id] })
  const activeFacets = filters.statuses.length + filters.agentFacets.length
  // Mine / Workspace is the scope only while no crew, agent or routine is picked.
  const scope: CalendarScope | null = !filters.crewId && !filters.agentId && !filters.routine ? filters.scope : null
  /** Crew, agent and routine are places: picking one leaves the others. */
  const place = (patch: Partial<CalendarFilters>) => {
    onChange({ crewId: null, agentId: null, routine: null, ...patch })
    onPicked?.()
  }
  return (
    <>
      <PanelLevelHeader icon={CalendarDays} title="Calendar" />
      <SidebarToolbar>
        <div className="min-w-0 flex-1" data-calendar-search>
          <SidebarSearch value={filters.query} onValueChange={(query) => onChange({ query })} placeholder="Search dates, routines…" />
        </div>
        <SidebarFilterButton activeCount={activeFacets} {...facets.triggerProps} />
      </SidebarToolbar>
      <SidebarActiveChips>
        {/* Crew, agent, routine and kind are rows of the panel and steps of the path: no chip repeats them. */}
        {/* While the block is open its Status header names the choice. */}
        {!facets.open && STATUS_FACETS.filter((f) => filters.statuses.includes(f.id)).map((f) => (
          <SidebarActiveChip key={f.id} label={f.label} onRemove={() => toggleStatus(f.id)}>
            {f.label}
          </SidebarActiveChip>
        ))}
        {!facets.open && AGENT_FACETS.filter((f) => filters.agentFacets.includes(f.id)).map((f) => (
          <SidebarActiveChip key={f.id} label={f.label} onRemove={() => toggleAgentFacet(f.id)}>
            {f.label}
          </SidebarActiveChip>
        ))}
      </SidebarActiveChips>
      <SidebarFacetBlock {...facets.blockProps} label="Filter calendar" activeCount={activeFacets} onClear={() => onChange({ statuses: [], agentFacets: [] })}>
        <SidebarInlineFacet
          label="Status"
          values={STATUS_FACETS.map((f) => ({ value: f.id, label: f.label, count: counts.statuses[f.id] }))}
          selected={filters.statuses}
          onToggle={(id) => toggleStatus(id as StatusFacet)}
          onClear={() => onChange({ statuses: [] })}
        />
        <SidebarInlineFacet
          label="Agent"
          values={AGENT_FACETS.map((f) => ({ value: f.id, label: f.label, count: counts.agentFacets[f.id] }))}
          selected={filters.agentFacets}
          onToggle={(id) => toggleAgentFacet(id as AgentFacet)}
          onClear={() => onChange({ agentFacets: [] })}
        />
      </SidebarFacetBlock>
      {/* The section's top choice sits in one card (Harbor 4, as Artifacts). The
          page binds 1 / 2 to Mine / Workspace itself. */}
      <PanelSpaces<CalendarScope>
        label="Calendar"
        keys="page"
        value={scope}
        onChange={(next) => {
          onChange({ scope: next, crewId: null, agentId: null, routine: null })
          onPicked?.()
        }}
        items={[
          { key: "mine", label: CALENDAR_SCOPE_LABELS.mine, icon: User, count: counts.mine },
          { key: "workspace", label: CALENDAR_SCOPE_LABELS.workspace, icon: Building2, count: counts.workspace },
        ]}
      />
      {soon.length > 0 && (
        <PanelShortList label="Need you soon" count={soon.length}>
          {soon.map((i) => (
            <SidebarRow
              key={i.id}
              as="div"
              onSelect={() => {
                onPickItem?.(i.id)
                onPicked?.()
              }}
            >
              <span aria-hidden className={i.status === "bad" ? "size-2 shrink-0 rounded-full bg-destructive" : "size-2 shrink-0 rounded-full bg-warn"} />
              <span className="sr-only">{i.status === "bad" ? "Could not finish: " : "Waiting for someone: "}</span>
              <span className="min-w-0 flex-1 truncate">{i.title}</span>
              <span className="shrink-0 text-micro tabular-nums text-muted-foreground-soft">{dayLabel(i.day)} {i.time}</span>
            </SidebarRow>
          ))}
        </PanelShortList>
      )}
      {workspaceId && onApplyView && (
        <CalendarSavedViews
          workspaceId={workspaceId}
          filters={filters}
          onApply={(f) => {
            onApplyView(f)
            onPicked?.()
          }}
        />
      )}
      <SidebarSection label="Kinds">
        {CALENDAR_KINDS.map((k) => {
          const Icon = KIND_ICON[k.id]
          return (
            <SidebarRow
              key={k.id}
              as="div"
              selected={filters.kind === k.id}
              onSelect={() => {
                onChange({ kind: filters.kind === k.id ? null : k.id })
                onPicked?.()
              }}
            >
              <Icon className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
              <span className="min-w-0 flex-1 truncate">{k.label}</span>
              <span className="text-micro tabular-nums text-muted-foreground-soft">{counts.kinds[k.id]}</span>
            </SidebarRow>
          )
        })}
      </SidebarSection>
      {counts.routines.length > 0 && (
        <SidebarSection label="Routines" count={counts.routines.length}>
          {counts.routines.map((r) => (
            <SidebarRow
              key={r.slug}
              as="div"
              data-calendar-routine={r.slug}
              data-calendar-routine-name={r.title}
              selected={filters.routine === r.slug}
              onSelect={() => place({ routine: filters.routine === r.slug ? null : r.slug })}
            >
              <Workflow className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
              <span className="min-w-0 flex-1 truncate">{r.title}</span>
              <span className="text-micro tabular-nums text-muted-foreground-soft">{r.count}</span>
            </SidebarRow>
          ))}
        </SidebarSection>
      )}
      {crews.length > 0 && (
        <SidebarSection label="Crews" count={crews.length}>
          {crews.map((c) => (
            <SidebarRow
              key={c.id}
              as="div"
              selected={filters.crewId === c.id}
              onSelect={() => place({ crewId: filters.crewId === c.id ? null : c.id })}
            >
              <Users className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
              <span className="min-w-0 flex-1 truncate">{c.name}</span>
              <span className="text-micro tabular-nums text-muted-foreground-soft">{counts.crews.get(c.id) ?? 0}</span>
            </SidebarRow>
          ))}
        </SidebarSection>
      )}
      {counts.agents.size > 0 && (
        <SidebarSection label="Agents" count={counts.agents.size}>
          {[...counts.agents.values()].map(({ agent, count }) => (
            <SidebarRow
              key={agent.id}
              as="div"
              selected={filters.agentId === agent.id}
              onSelect={() => place({ agentId: filters.agentId === agent.id ? null : agent.id })}
            >
              <Bot className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
              <span className="min-w-0 flex-1 truncate">{agent.name}</span>
              <span className="text-micro tabular-nums text-muted-foreground-soft">{count}</span>
            </SidebarRow>
          ))}
        </SidebarSection>
      )}
      <p className="px-3.5 pb-3 pt-4 text-label text-muted-foreground-soft">
        The calendar has no dates of its own. Each one lives on its routine, and you see only what you can open.
      </p>
    </>
  )
}
