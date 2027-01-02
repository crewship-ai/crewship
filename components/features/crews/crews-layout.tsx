"use client"

import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react"
import type { PageSaveGuardRef } from "@/components/ui/page-save-bar"
import { guardNavigation } from "@/hooks/use-navigation-guard"
import { Users } from "lucide-react"

import { CrewsPanel, usePanelUrlState, viewLabel } from "@/components/features/crews/crews-panel"
import type { AgentRecord } from "./agent-canvas-tabs/types"
import type { CrewRecord } from "./crew-canvas-tabs/types"
import { AgentCanvas } from "@/components/features/crews/agent-canvas"
import { CrewCanvas } from "@/components/features/crews/crew-canvas"
import { BottomPanel, type BottomTab } from "@/components/features/crews/bottom-panel"
import { SecondaryPanel, useCloseSecondaryPanelSheet } from "@/components/layout/secondary-panel"
import { PageEmpty } from "@/components/layout/page-state"
import { useCrewsSelection } from "@/hooks/use-crews-selection"
import { useIsMobile } from "@/hooks/use-mobile"
import { useProvisioningStatus } from "@/hooks/use-provisioning-status"
import { useCredentialReadiness } from "@/hooks/use-credential-readiness"
import { useCrewCreationAccess } from "@/hooks/use-crew-creation-access"

import { CrewsCreateProvider, useCrewsCreate, type CrewsCreateApi } from "./crews-create"
import type { CrewStart } from "./create-crew/types"
import { CrewsRootBar } from "./crews-bar"
import { buildPanel } from "./crews-panel-model"
import { CrewsRootList } from "./crews-root-list"
import { agentTabFromParam, crewTabFromParam, opensFilesDock, tabParam } from "./crews-tabs"

interface CrewData {
  id: string
  name: string
  slug: string
  description: string | null
  color: string | null
  icon: string | null
  created_at: string
  _count: { agents: number; members: number }
}

interface AgentData {
  id: string
  name: string
  slug: string
  status: string
  description: string | null
  role_title: string | null
  agent_role: string
  llm_provider: string
  llm_model: string
  cli_adapter: string
  crew_id: string | null
  avatar_seed?: string | null
  avatar_style?: string | null
  avatar_url?: string | null
  crew?: { name: string; slug: string; color: string | null; avatar_style?: string | null } | null
  _count?: { skills: number; credentials: number; chats: number }
  last_active_at?: string | null
  ephemeral?: boolean
  expires_at?: string | null
  expired_at?: string | null
  parent_lead_id?: string | null
  hire_reason?: string | null
}

interface MissionData {
  id: string
  title: string
  status: string
  crew_id: string
  tasks?: { id: string; status: string }[]
  created_at: string
}

export interface CrewsLayoutProps {
  crews: CrewData[]
  agents: AgentData[]
  missions: MissionData[]
  workspaceId: string
  /** Both lists answered at least once; an empty workspace is then really empty. */
  loaded?: boolean
  crewsTotal?: number | null
  agentsTotal?: number | null
  hasMore?: boolean
  loadingMore?: boolean
  onLoadMore?: () => void
  onRefresh: () => void
}

/**
 * Identity of the canvas, keyed on what the USER selected, never on the
 * entity currently resolved from the list: those differ while a fetch is in
 * flight, and keying on the resolved one rebuilt the canvas after every save.
 */
export function canvasKey(agentSlug: string | null, crewSlug: string | null) {
  return agentSlug ?? crewSlug ?? "empty"
}

/**
 * /crews (Harbor 4): the secondary panel as a stack (Crews › crew › agent),
 * the list or the crew or agent page beside it, and the dock (Terminal and
 * Files). With nothing selected the section opens its first list, All crews
 * (rule 7: no home page, no crew opened for you).
 */
/** Hands the create dialogs' API to the layout that hosts them. */
function CreateBridge({ target }: { target: { current: CrewsCreateApi | null } }) {
  target.current = useCrewsCreate()
  return null
}

export function CrewsLayout({
  crews,
  agents,
  missions,
  workspaceId,
  loaded = false,
  crewsTotal = null,
  hasMore = false,
  loadingMore = false,
  onLoadMore,
  onRefresh,
}: CrewsLayoutProps) {
  const isMobile = useIsMobile()
  const closePanelSheet = useCloseSecondaryPanelSheet()
  const createApi = useRef<CrewsCreateApi | null>(null)
  const newCrew = useCallback((start: CrewStart) => createApi.current?.newCrew(start), [])
  const provisioning = useProvisioningStatus(workspaceId)
  const provisioningByCrew = useMemo(
    () => new Map(provisioning.detail.map((d) => [d.id, d.status] as const)),
    [provisioning.detail],
  )
  const readiness = useCredentialReadiness(workspaceId)
  const gapsByCrew = useMemo(() => {
    const out = new Map<string, number>()
    for (const gaps of readiness.gapsByCredential.values()) {
      for (const g of gaps) out.set(g.crewId, (out.get(g.crewId) ?? 0) + 1)
    }
    return out
  }, [readiness.gapsByCredential])

  const { selectedAgentSlug, selectedCrewSlug, tab, setTab, update, selectCrew } = useCrewsSelection()
  const saveGuardRef: PageSaveGuardRef = useRef(null)
  // The list's view, grouping and Crews | Agents switch, read by the panel
  // (which sets them) and by the list on the right (which they filter).
  const [panelState, setPanelState] = usePanelUrlState()
  const [search, setSearch] = useState("")

  const [resolvedCrew, setResolvedCrew] = useState<CrewRecord | null>(null)
  const [resolvedAgent, setResolvedAgent] = useState<AgentRecord | null>(null)
  const selectedCrew = useMemo(
    () => (selectedCrewSlug ? (resolvedCrew?.slug === selectedCrewSlug ? resolvedCrew : crews.find((c) => c.slug === selectedCrewSlug)) || null : null),
    [crews, selectedCrewSlug, resolvedCrew],
  )
  const selectedAgent = useMemo(
    () => (selectedAgentSlug ? (resolvedAgent?.slug === selectedAgentSlug ? resolvedAgent : agents.find((a) => a.slug === selectedAgentSlug)) || null : null),
    [agents, selectedAgentSlug, resolvedAgent],
  )
  // An agent renamed on its own page keeps that page: the address changes, the
  // canvas and the edits in it do not.
  const [renamed, setRenamed] = useState<{ from: string; to: string } | null>(null)
  const canvasAgent = renamed && renamed.to === selectedAgentSlug ? renamed.from : selectedAgentSlug
  const crewAgents = useMemo(
    () => (selectedCrew ? agents.filter((a) => a.crew_id === selectedCrew.id) : []),
    [agents, selectedCrew],
  )

  // The crew whose agents the panel lists: the open one, or the open agent's.
  const openCrewId = selectedAgent ? selectedAgent.crew_id : selectedCrew?.id ?? null
  const creation = useCrewCreationAccess(workspaceId, openCrewId)
  // The URL names a crew the lists have not brought yet: its answer is still open.
  const access = { ...creation, loading: creation.loading || (!loaded && !openCrewId && !!(selectedCrewSlug || selectedAgentSlug)) }

  const [dockRequest, setDockRequest] = useState<{ tab: BottomTab; at: number } | null>(null)
  // A phone keeps no resting dock: its strip would take a row from every crew
  // page. It is mounted when Terminal or Files is asked for and leaves again
  // when closed, so "Open terminal" on a phone opens something (#5621).
  const [phoneDock, setPhoneDock] = useState(false)
  const openTerminal = useCallback(() => { setPhoneDock(true); setDockRequest({ tab: "terminal", at: Date.now() }) }, [])
  const openFiles = useCallback(() => { setPhoneDock(true); setDockRequest({ tab: "files", at: Date.now() }) }, [])
  // Kept at every width: a phone turned upright keeps the dock that was open on
  // its side, and the file being edited in it.
  const onDockChange = useCallback((open: boolean) => setPhoneDock(open), [])

  // A crew's Files is the dock: a link that says ?tab=files on a crew page
  // opens the dock on Files and the page stays on Overview. An agent's Files
  // is its own tab (the chat panel's "Open in Crews › Files" lands there).
  useEffect(() => {
    if (!opensFilesDock(tab, !!selectedAgentSlug)) return
    openFiles()
    setTab(null)
  }, [tab, openFiles, setTab, selectedAgentSlug])

  const bottomContext = useMemo(() => {
    // The crew's icon and its agents' faces, so the explorer shows the same ones as the sidebar.
    const peopleOf = (crewId: string | null) => {
      if (!crewId) return null
      const crew = crews.find((c) => c.id === crewId)
      return {
        crew: crew ? { icon: crew.icon, color: crew.color } : null,
        agents: agents.filter((a) => a.crew_id === crewId).map((a) => ({ slug: a.slug, name: a.name, seed: a.avatar_seed || a.slug, style: a.avatar_style || a.crew?.avatar_style, url: a.avatar_url })),
      }
    }
    if (selectedAgent) {
      const parentCrew = selectedAgent.crew_id ? crews.find((c) => c.id === selectedAgent.crew_id) : null
      return {
        kind: "agent" as const,
        agentId: selectedAgent.id,
        agentSlug: selectedAgent.slug,
        agentName: selectedAgent.name,
        crewId: selectedAgent.crew_id,
        crewSlug: parentCrew?.slug ?? selectedAgent.crew?.slug ?? null,
        crewName: parentCrew?.name ?? selectedAgent.crew?.name ?? null,
        people: peopleOf(selectedAgent.crew_id),
      }
    }
    if (selectedCrew) return { kind: "crew" as const, crewId: selectedCrew.id, crewSlug: selectedCrew.slug, crewName: selectedCrew.name, people: peopleOf(selectedCrew.id) }
    return null
  }, [selectedAgent, selectedCrew, crews, agents])

  const nothingOpen = !selectedAgentSlug && !selectedCrewSlug
  const rootModel = useMemo(
    () => buildPanel({ crews, agents, provisioningByCrew, gapsByCrew, state: panelState, search }),
    [crews, agents, provisioningByCrew, gapsByCrew, panelState, search],
  )
  const emptyWorkspace = loaded && crews.length === 0 && agents.length === 0

  const panel = (
    <SecondaryPanel id="crews" label="Crews">
      <CrewsPanel
        workspaceId={workspaceId}
        state={panelState}
        onStateChange={setPanelState}
        search={search}
        onSearchChange={setSearch}
        tab={tab}
        // The open page's save guard: switching a section from the panel asks
        // before dropping unsaved edits, like the page's own tabs (KIT-04).
        onTabChange={(t) => (saveGuardRef.current ?? ((go: () => void) => go()))(() => setTab(tabParam(t)))}
        // ‹ leaves the page too, and the dock with it: whoever holds unsaved
        // work, a form or an open file, asks first.
        onBack={() => guardNavigation(() => {
          // From an agent up to its crew; from a crew up to the list.
          if (selectedAgentSlug) {
            const crewSlug = selectedAgent?.crew_id ? crews.find((c) => c.id === selectedAgent.crew_id)?.slug ?? null : null
            if (crewSlug) { selectCrew(crewSlug); return }
          }
          selectCrew(null)
        })}
        crews={crews}
        agents={agents}
        openCrewId={openCrewId}
        selectedCrewId={selectedCrew?.id ?? null}
        selectedAgentId={selectedAgent?.id ?? null}
        onCrewSelect={(slug) => { closePanelSheet(); guardNavigation(() => selectCrew(slug)) }}
        onAgentSelect={({ slug, crewSlug }) => { closePanelSheet(); guardNavigation(() => update({ agent: slug, crew: crewSlug })) }}
        onNewCrew={access.canCreateCrew ? () => newCrew("suggest") : undefined}
        crewsTotal={crewsTotal}
        hasMore={hasMore}
        loadingMore={loadingMore}
        onLoadMore={onLoadMore}
        provisioningByCrew={provisioningByCrew}
        gapsByCrew={gapsByCrew}
      />
    </SecondaryPanel>
  )

  const host = (children: ReactNode) => (
    <CrewsCreateProvider
      workspaceId={workspaceId}
      crews={crews}
      currentCrewSlug={selectedCrewSlug ?? (selectedAgent?.crew_id ? crews.find((c) => c.id === selectedAgent.crew_id)?.slug ?? null : null)}
      access={access}
      onCrewCreated={(slug) => {
        // Through the selection, not router.replace: it reads the URL once,
        // so a navigation left the auto-opened crew on the canvas.
        onRefresh()
        guardNavigation(() => selectCrew(slug))
      }}
      onAgentCreated={(slug) => {
        onRefresh()
        if (slug !== selectedAgentSlug) {
          const a = agents.find((x) => x.slug === slug)
          guardNavigation(() => update({ agent: slug, crew: a?.crew_id ? crews.find((c) => c.id === a.crew_id)?.slug ?? null : selectedCrewSlug }))
        }
      }}
    >
      <CreateBridge target={createApi} />
      {children}
    </CrewsCreateProvider>
  )

  if (emptyWorkspace) {
    return host(
      <div className="flex h-app-content flex-col bg-background">
        <CrewsRootBar />
        <PageEmpty
          icon={Users}
          title="No crews yet"
          description={access.canCreateCrew || access.loading
            ? "A crew is a team of agents with one container, memory and set of tools."
            : "A crew is a team of agents with one container, memory and set of tools. A workspace owner, admin or manager creates the first one."}
          primary={access.canCreateCrew ? { label: "New crew", onClick: () => newCrew("suggest") } : undefined}
          cli={access.canCreateCrew ? "crewship crew create" : undefined}
        />
      </div>,
    )
  }

  return host(
    <div className="flex h-app-content flex-col bg-background">
      {nothingOpen && <CrewsRootBar view={viewLabel(panelState.view, panelState.list)} />}
      <div className="relative flex min-h-0 flex-1">
        {panel}
        <div className="min-h-0 min-w-0 flex-1 overflow-y-auto" key={canvasKey(canvasAgent, selectedCrewSlug)}>
            {nothingOpen ? (
              <div className="mx-auto w-full max-w-5xl px-4 py-5 md:px-8 md:py-6">
                <CrewsRootList
                  model={rootModel}
                  list={panelState.list}
                  crews={crews}
                  onOpenCrew={(slug) => selectCrew(slug)}
                  onOpenAgent={({ slug, crewSlug }) => update({ agent: slug, crew: crewSlug })}
                  filtered={search.trim() !== "" || panelState.view !== "all"}
                  onClear={() => { setSearch(""); setPanelState({ ...panelState, view: "all" }) }}
                />
              </div>
            ) : selectedAgentSlug ? (
              <AgentCanvas
                workspaceId={workspaceId}
                agentSlug={selectedAgentSlug}
                onLoaded={setResolvedAgent}
                crews={crews}
                tab={agentTabFromParam(tab)}
                onTabChange={(t) => setTab(tabParam(t))}
                saveGuardRef={saveGuardRef}
                onOpenTerminal={openTerminal}
                onAgentChanged={(nextSlug) => {
                  if (nextSlug && nextSlug !== selectedAgentSlug) {
                    setRenamed({ from: canvasAgent ?? selectedAgentSlug, to: nextSlug })
                    update({ agent: nextSlug, tab })
                  }
                  onRefresh()
                }}
                onSelectCrew={(slug) => guardNavigation(() => selectCrew(slug))}
              />
            ) : selectedCrewSlug ? (
              <CrewCanvas
                onLoaded={setResolvedCrew}
                workspaceId={workspaceId}
                crewSlug={selectedCrewSlug}
                agentsForCrew={crewAgents}
                missions={missions}
                tab={crewTabFromParam(tab)}
                onTabChange={(t) => setTab(tabParam(t))}
                saveGuardRef={saveGuardRef}
                onCrewChanged={onRefresh}
                onSelectAgent={(slug, agentTab) => {
                  const a = agents.find((x) => x.slug === slug)
                  guardNavigation(() => update({ agent: slug, crew: a?.crew_id ? crews.find((c) => c.id === a.crew_id)?.slug ?? selectedCrewSlug : selectedCrewSlug, tab: agentTab ? tabParam(agentTab) : null }))
                }}
                onOpenTerminal={openTerminal}
                onOpenFiles={openFiles}
                onBackToCrews={() => selectCrew(null)}
                provisioning={provisioning}
              />
            ) : null}
        </div>
      </div>
      {/* Terminal and Files of the crew container; on a phone only while open. */}
      {(!isMobile || phoneDock) && !nothingOpen && (
        <BottomPanel
          initialOpen={isMobile}
          onOpenChange={onDockChange}
          workspaceId={workspaceId}
          context={bottomContext}
          // Terminal and Files for an agent and for a crew alike; a run's log
          // is read on its record in Activity.
          tabs={["terminal", "files"]}
          initialTab="terminal"
          request={dockRequest}
        />
      )}
    </div>,
  )
}
