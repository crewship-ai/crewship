"use client"

import { useEffect, useMemo, useState } from "react"
import { Library, Plus, Terminal } from "lucide-react"

import { SecondaryPanel, useCloseSecondaryPanelSheet } from "@/components/layout/secondary-panel"
import { SubBar, SubBarIconButton, SubBarPrimary } from "@/components/layout/sub-bar"
import { PageEmpty, PageError, PageLoading, PageNoResults } from "@/components/layout/page-state"
import { useIsMobile } from "@/hooks/use-mobile"
import { useUrlSelection } from "@/hooks/use-issue-detail"
import { useProposedSkills, useReviewProposedSkill, useSetSkillLifecycle, useSkillsAgents, useSkillsCrews, useSkillsList } from "@/hooks/use-skills"
import { toast } from "@/lib/toast"
import { useWorkspace } from "@/hooks/use-workspace"
import type { BreadcrumbItem } from "@/lib/store"
import { AddSkillDialog } from "./add-skill-dialog"
import { GiveToPicker } from "./give-to-picker"
import { SkillEditor, type SkillEditorTarget } from "./skill-editor"
import { SKILL_DRAFT_PARAM, takeSkillDraft } from "./skill-draft-handoff"
import { SkillPage } from "./skill-page"
import { SkillsCliDialog } from "./skills-cli-dialog"
import { SkillsExplorer, visibleViews } from "./skills-explorer"
import { SkillsLibrary } from "./skills-library"
import { ArchivedBanner, AttentionView, ProposedView, reviewToast } from "./skills-views"
import {
  STATUS_LABEL,
  TRUST_LABEL,
  VIEW_LABEL,
  activeFilterCount,
  canGiveSkills,
  canManageSkills,
  domainMeta,
  isLegacyTab,
  isSkillGroup,
  isSkillSort,
  legacyView,
  skillSource,
  sortSkills,
  tabFromParam,
  viewFromParam,
  visibleSkills,
  type ProposedSkill,
  type SkillFilters,
  type SkillGroup,
  type SkillRow,
  type SkillSort,
  type SkillStatus,
  type SkillTab,
  type TrustLevel,
} from "./skills-model"

// /skills (Harbor 4) on the shared skeleton: the path and actions in the top
// bar, the SecondaryPanel as a stack (root: views and filters; an open skill:
// its level), and the page. The section opens on its first list, the Library
// (rule 7); the path is Skills › view › facets › skill and every crumb is a
// link to its level (rule 2), so the page has no visible heading repeating it.
// The URL holds what a reload must keep — the open skill and its tab, the
// view, every facet, the agent chip, sort and group; only the search text is
// the panel's own.

const TRUST_PARAM = new Set<TrustLevel>(["verified", "unreviewed", "flagged"])
const STATUS_PARAM = new Set<SkillStatus>(["stale", "made"])

export function SkillsLayout() {
  const { workspaceId, role, loading: wsLoading } = useWorkspace()
  const phone = useIsMobile()
  const closePanelSheet = useCloseSecondaryPanelSheet()

  const list = useSkillsList(workspaceId)
  const agentsQ = useSkillsAgents(workspaceId)
  const crewsQ = useSkillsCrews(workspaceId)
  const skills = useMemo(() => list.data ?? [], [list.data])
  const agents = useMemo(() => agentsQ.data ?? [], [agentsQ.data])
  const crews = useMemo(() => crewsQ.data ?? [], [crewsQ.data])
  const canGive = canGiveSkills(role)
  // Approving and rejecting is ADMIN+ on the server (roleManage); the view
  // shows only to the roles whose buttons work.
  const canReview = canManageSkills(role)
  const crewIds = useMemo(() => (canReview ? crews.map((c) => c.id) : []), [crews, canReview])
  const proposals = useProposedSkills(workspaceId, crewIds)
  const { proposed } = proposals
  const review = useReviewProposedSkill(workspaceId)
  const lifecycle = useSetSkillLifecycle(workspaceId)

  const [skillId, setSkillId] = useUrlSelection("skill")
  const [tabParam, setTabParam] = useUrlSelection("tab")
  const [viewParam, setViewParam] = useUrlSelection("view")
  const [agentParam, setAgentParam] = useUrlSelection("agent")
  const [crewParam, setCrewParam] = useUrlSelection("crew")
  const [domainParam, setDomainParam] = useUrlSelection("domain")
  const [sourceParam, setSourceParam] = useUrlSelection("source")
  const [trustParam, setTrustParam] = useUrlSelection("trust")
  const [statusParam, setStatusParam] = useUrlSelection("status")
  const [sortParam, setSortParam] = useUrlSelection("sort")
  const [groupParam, setGroupParam] = useUrlSelection("group")
  const [draftParam, setDraftParam] = useUrlSelection(SKILL_DRAFT_PARAM)
  // `?q=` seeds the search once (links that carry a search); typing stays local.
  const [query, setQuery] = useState(() => (typeof window === "undefined" ? "" : (new URLSearchParams(window.location.search).get("q") ?? "")))

  // Old links: ?view=all|assigned|unassigned and ?tab=content|agents|activity
  // land on their new names, keeping every other parameter.
  useEffect(() => {
    const v = legacyView(viewParam)
    if (v) setViewParam(v === "library" ? null : v, { replace: true })
  }, [viewParam, setViewParam])
  useEffect(() => {
    if (isLegacyTab(tabParam)) {
      const t = tabFromParam(tabParam)
      setTabParam(t === "overview" ? null : t, { replace: true })
    }
  }, [tabParam, setTabParam])

  let view = viewFromParam(viewParam) ?? "library"
  if (view === "proposed" && !canReview && !wsLoading) view = "library"
  const filters: SkillFilters = {
    view,
    agentId: agentParam,
    crewId: crewParam,
    domain: domainParam,
    source: sourceParam,
    trust: trustParam && TRUST_PARAM.has(trustParam as TrustLevel) ? (trustParam as TrustLevel) : null,
    status: statusParam && STATUS_PARAM.has(statusParam as SkillStatus) ? (statusParam as SkillStatus) : null,
    query,
  }
  const sort: SkillSort = isSkillSort(sortParam) ? sortParam : "used"
  const group: SkillGroup = isSkillGroup(groupParam) ? groupParam : "none"
  const tab: SkillTab = tabFromParam(tabParam)

  const [giveTo, setGiveTo] = useState<SkillRow[] | null>(null)
  const [editor, setEditor] = useState<SkillEditorTarget | null>(null)
  // `?draft=<key>`: a draft handed over from a chat's skill proposal ("Edit
  // first", K4) opens in the editor, written out; the key is used once.
  useEffect(() => {
    if (!draftParam) return
    const draft = takeSkillDraft(draftParam)
    setDraftParam(null, { replace: true })
    if (draft) setEditor({ kind: "prefill", name: draft.name, description: draft.description, body: draft.body })
  }, [draftParam, setDraftParam])
  const [adding, setAdding] = useState(false)
  const [cli, setCli] = useState(false)
  const takenSlugs = useMemo(() => new Set(skills.map((x) => x.slug)), [skills])
  const recentSources = useMemo(() => {
    const m = new Map<string, { label: string; url: string; n: number }>()
    for (const s of skills) {
      const src = skillSource(s)
      if (src.kind !== "repo" || !src.url) continue
      const cur = m.get(src.key) ?? { label: src.label, url: src.url, n: 0 }
      cur.n++
      m.set(src.key, cur)
    }
    return [...m.values()].sort((a, b) => b.n - a.n).slice(0, 4)
  }, [skills])

  const closeSkill = () => {
    setTabParam(null, { replace: true })
    setSkillId(null)
  }
  const openSkill = (id: string, nextTab?: SkillTab) => {
    setTabParam(nextTab && nextTab !== "overview" ? nextTab : null, { replace: true })
    setSkillId(id)
  }

  const onChange = (patch: Partial<SkillFilters>) => {
    const r = { replace: true }
    if (patch.view !== undefined) setViewParam(patch.view === "library" ? null : patch.view, r)
    if (patch.agentId !== undefined) setAgentParam(patch.agentId, r)
    if (patch.crewId !== undefined) setCrewParam(patch.crewId, r)
    if (patch.domain !== undefined) setDomainParam(patch.domain, r)
    if (patch.source !== undefined) setSourceParam(patch.source, r)
    if (patch.trust !== undefined) setTrustParam(patch.trust, r)
    if (patch.status !== undefined) setStatusParam(patch.status, r)
    if (patch.query !== undefined) setQuery(patch.query)
    // A facet narrows a list: Attention and Proposed are not lists of rows.
    const facet = ["crewId", "domain", "source", "trust", "status"].some((k) => patch[k as keyof SkillFilters] != null)
    if (facet && patch.view === undefined && (view === "attention" || view === "proposed")) setViewParam(null, r)
    // Changing what the list shows means "show me the list".
    if (skillId && Object.keys(patch).some((k) => k !== "query" || patch.query)) closeSkill()
  }
  const clearFilters = () => {
    onChange({ agentId: null, crewId: null, domain: null, source: null, trust: null, status: null, query: "" })
  }

  // `/` focuses the panel search; 1–6 switch views, as in Issues.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const t = e.target as HTMLElement | null
      if (t && (t.tagName === "INPUT" || t.tagName === "TEXTAREA" || t.isContentEditable)) return
      if (e.metaKey || e.ctrlKey || e.altKey) return
      if (document.querySelector("[role=dialog]")) return
      if (e.key === "/") {
        const el = document.querySelector<HTMLInputElement>("[data-skills-search] input")
        if (el) {
          e.preventDefault()
          el.focus()
        }
        return
      }
      const views = visibleViews(canReview)
      const n = Number(e.key)
      if (Number.isInteger(n) && n >= 1 && n <= views.length) {
        e.preventDefault()
        onChange({ view: views[n - 1] })
      }
    }
    window.addEventListener("keydown", onKey)
    return () => window.removeEventListener("keydown", onKey)
  })

  const onReview = async (p: ProposedSkill, approve: boolean) => {
    try {
      await review.mutateAsync({ proposal: p, approve })
      reviewToast(p, approve)
    } catch (e) {
      reviewToast(p, approve, e)
      throw e
    }
  }

  const onLifecycle = async (picked: SkillRow[], action: "archive" | "restore") => {
    const results = await Promise.allSettled(picked.map((s) => lifecycle.mutateAsync({ skillId: s.id, action })))
    const failed = results.flatMap((r, i) => (r.status === "rejected" ? [{ s: picked[i], e: r.reason }] : []))
    const done = picked.length - failed.length
    const noun = `${done} ${done === 1 ? "skill" : "skills"}`
    if (failed.length === 0) toast.success(action === "archive" ? `Archived ${noun} · agents keep them until removed` : `Restored ${noun}`)
    else toast.error(`${failed[0].e instanceof Error ? failed[0].e.message : "Could not change the skills"} (${failed.length} of ${picked.length} unchanged)`)
  }

  const loading = list.isLoading || wsLoading
  const rows = useMemo(() => visibleSkills(skills, filters), [skills, filters.view, filters.agentId, filters.crewId, filters.domain, filters.source, filters.trust, filters.status, filters.query]) // eslint-disable-line react-hooks/exhaustive-deps
  const sortedRows = useMemo(() => sortSkills(rows, sort), [rows, sort])
  const selectedRow = skillId ? skills.find((s) => s.id === skillId) : undefined

  const agent = filters.agentId ? agents.find((a) => a.id === filters.agentId) : undefined
  const pageTitle = agent
    ? `Agent: ${agent.name}`
    : filters.source
      ? (skills.map(skillSource).find((s) => s.key === filters.source)?.label ?? VIEW_LABEL[view])
      : filters.domain
        ? domainMeta(filters.domain).label
        : VIEW_LABEL[view]

  const filterWords = [
    agent && `Agent: ${agent.name}`,
    filters.source && `Source: ${pageTitle}`,
    filters.domain && `Domain: ${domainMeta(filters.domain).label}`,
    filters.trust && `Trust: ${TRUST_LABEL[filters.trust]}`,
    filters.status && `Status: ${STATUS_LABEL[filters.status]}`,
    filters.crewId && `Used by: ${crews.find((c) => c.id === filters.crewId)?.name ?? "crew"}`,
    filters.query && `“${filters.query}”`,
  ]
    .filter(Boolean)
    .join(" · ")

  // The path (rule 2): the view, then each facet in a fixed order; a crumb
  // keeps the facets before it and drops the ones after it. With a skill
  // open every list crumb is a link that closes it.
  const crumbs: { label: string; drop: Partial<SkillFilters> }[] = []
  const after: (keyof SkillFilters)[] = ["source", "domain", "crewId", "agentId", "trust", "status"]
  const dropFrom = (i: number) => Object.fromEntries(after.slice(i).map((k) => [k, null])) as Partial<SkillFilters>
  crumbs.push({ label: VIEW_LABEL[view], drop: dropFrom(0) })
  if (filters.source) crumbs.push({ label: skills.map(skillSource).find((s) => s.key === filters.source)?.label ?? "Source", drop: dropFrom(1) })
  if (filters.domain) crumbs.push({ label: domainMeta(filters.domain).label, drop: dropFrom(2) })
  if (filters.crewId) crumbs.push({ label: `Used by ${crews.find((c) => c.id === filters.crewId)?.name ?? "crew"}`, drop: dropFrom(3) })
  if (agent) crumbs.push({ label: agent.name, drop: dropFrom(4) })
  if (filters.trust) crumbs.push({ label: TRUST_LABEL[filters.trust], drop: dropFrom(5) })
  if (filters.status) crumbs.push({ label: STATUS_LABEL[filters.status], drop: {} })
  const listLabel = crumbs[crumbs.length - 1].label
  const path: BreadcrumbItem[] = crumbs.map((c, i) => {
    const last = i === crumbs.length - 1
    if (last && !skillId) return { label: c.label }
    return {
      label: c.label,
      onClick: () => {
        // onChange closes an open skill itself when it changes the list.
        if (Object.keys(c.drop).length) onChange(c.drop)
        else if (skillId) closeSkill()
      },
    }
  })

  const addSkill = () => setAdding(true)

  let content: React.ReactNode
  if (loading) content = <PageLoading variant="cards" onRetry={() => void list.refetch()} />
  else if (list.isError) content = <PageError title="Skills could not be loaded" description="Nothing in the library changed. Try again in a moment." onRetry={() => void list.refetch()} />
  else if (skills.length === 0)
    content = (
      <PageEmpty
        icon={Library}
        title="No skills yet"
        description="Add Agent Skills from a repository or write one here."
        primary={{ label: "Add skill", onClick: addSkill }}
        cli="crewship skill import --repo <git-url>"
      />
    )
  else if (view === "attention") content = <AttentionView skills={rows} onOpen={openSkill} />
  else if (view === "proposed") content = (
    <ProposedView
      proposed={proposed}
      crews={crews}
      busy={review.isPending}
      onReview={onReview}
      loading={crewsQ.isLoading || proposals.loading}
      // Without the crews nobody was asked for proposals.
      onRetry={crewsQ.isError || proposals.failed ? () => { if (crewsQ.isError) void crewsQ.refetch(); proposals.retry() } : undefined}
    />
  )
  else
    content = (
      <div className="flex flex-col gap-3">
        {view === "archived" && <ArchivedBanner />}
        <SkillsLibrary
          rows={rows}
          sort={sort}
          group={group}
          onSort={(s) => setSortParam(s === "used" ? null : s, { replace: true })}
          onGroup={(g) => setGroupParam(g === "none" ? null : g, { replace: true })}
          onOpen={(id) => openSkill(id)}
          onShowGroup={(g, key) => {
            setGroupParam(null, { replace: true })
            onChange(g === "source" ? { source: key } : { domain: key })
          }}
          canGive={canGive}
          onGiveToCrew={setGiveTo}
          onLifecycle={canReview ? onLifecycle : undefined}
          phone={phone}
          showCount={activeFilterCount(filters) > 0 || Boolean(filters.query)}
          empty={
            activeFilterCount(filters) > 0 || filters.query ? (
              <PageNoResults filters={filterWords} onClear={clearFilters} />
            ) : (
              <PageEmpty
                icon={Library}
                title={view === "archived" ? "Nothing archived" : view === "used" ? "No skill is on an agent yet" : "Every skill is on an agent"}
                description={view === "archived" ? "A skill nobody used for 90 days is archived here." : "Give skills to agents from a skill's page."}
              />
            )
          }
        />
      </div>
    )

  return (
    <div className="flex h-app-content flex-col bg-background">
      {!skillId && (
        <SubBar
          icon={Library}
          title="Skills"
          section={pageTitle}
          path={path}
          heading={false}
          ariaLabel="Skills"
          actions={
            workspaceId ? (
              <>
                <SubBarIconButton icon={Terminal} className="max-md:hidden" aria-label="Command line" title="Skills from the command line" onClick={() => setCli(true)} />
                {phone ? (
                  <SubBarIconButton icon={Plus} aria-label="Add skill" onClick={addSkill} />
                ) : (
                  <SubBarPrimary icon={Plus} onClick={addSkill}>
                    Add skill
                  </SubBarPrimary>
                )}
              </>
            ) : undefined
          }
        />
      )}

      <div className="relative flex flex-1 overflow-hidden">
        <SecondaryPanel id="skills" label="Skills explorer">
          <SkillsExplorer
            skills={skills}
            agents={agents}
            crews={crews}
            proposedCount={proposed.length}
            canReview={canReview}
            filters={filters}
            onChange={onChange}
            onPicked={closePanelSheet}
            skillOpen={!!skillId}
            level={
              skillId && selectedRow
                ? {
                    skill: selectedRow,
                    listLabel,
                    siblings: sortedRows,
                    tab,
                    onTab: (t) => setTabParam(t === "overview" ? null : t, { replace: true }),
                    onBack: closeSkill,
                    onOpen: (id) => openSkill(id),
                  }
                : null
            }
          />
        </SecondaryPanel>

        <main className="relative min-w-0 flex-1 overflow-y-auto" data-slot="skills-content">
          {skillId && workspaceId ? (
            <SkillPage
              key={skillId}
              workspaceId={workspaceId}
              skillId={skillId}
              row={selectedRow}
              agents={agents}
              crews={crews}
              tab={tab}
              onTab={(t) => setTabParam(t === "overview" ? null : t, { replace: true })}
              onBack={closeSkill}
              onGive={(s) => setGiveTo([s])}
              onDeleted={closeSkill}
              onEditor={setEditor}
              canGive={canGive}
              canManage={canManageSkills(role)}
              path={path}
            />
          ) : (
            <div className="mx-auto flex w-full max-w-[1240px] flex-col gap-4 p-4 pb-24 md:p-6" data-slot="skills-page">
              {/* The path names the list (rule 1): the heading stays for assistive technology only. */}
              <h1 className="sr-only" data-slot="skills-head">
                {pageTitle}
              </h1>
              {content}
            </div>
          )}
        </main>
      </div>

      {workspaceId && (
        <>
          <GiveToPicker skills={giveTo} workspaceId={workspaceId} agents={agents} crews={crews} onClose={() => setGiveTo(null)} />
          <AddSkillDialog
            open={adding}
            onOpenChange={setAdding}
            workspaceId={workspaceId}
            crews={crews}
            agents={agents}
            takenSlugs={takenSlugs}
            recentSources={recentSources}
            onEditor={(method) => setEditor({ kind: "new", method })}
            onAdded={(ids) => {
              void list.refetch()
              if (ids.length === 1) openSkill(ids[0])
            }}
          />
          <SkillsCliDialog open={cli} onOpenChange={setCli} />
          <SkillEditor
            target={editor}
            workspaceId={workspaceId}
            takenSlugs={takenSlugs}
            onClose={() => setEditor(null)}
            onSaved={(id) => {
              const wasEdit = editor?.kind === "edit"
              setEditor(null)
              if (!wasEdit) openSkill(id)
            }}
          />
        </>
      )}
    </div>
  )
}
