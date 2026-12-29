"use client"

import { useEffect, useState, useRef } from "react"
import { CONCEPT_ICON } from "@/lib/concept-icons"
import { Button } from "@/components/ui/button"
import { apiFetch } from "@/lib/api-fetch"

/**
 * "Here is what has been built so far" — the left pane's running record of
 * everything the Crewship Guide has actually created in this workspace.
 *
 * Why this exists at all: the Guide can create three different kinds of
 * thing, and only ONE of them used to be visible. A crew arrives through the
 * proposal card, so the wizard knows about it; a routine and a page are
 * created by the agent calling save_routine / save_page inside its own
 * container, which the browser never hears about. A person who asked for
 * uptime monitoring watched the Guide announce a routine and a page in prose
 * and then saw an empty panel — the only proof those objects existed was the
 * agent's own word for it, which is exactly the thing the proposal card was
 * built to stop being the proof.
 *
 * So this polls the three list endpoints rather than trusting the transcript.
 * What it shows is what the workspace actually contains; if the Guide says it
 * made a page and the page is not here, the panel is right and the sentence
 * was wrong.
 *
 * The setup crew itself is filtered out on purpose — `_crewship-setup` is the
 * Guide's own machinery, not something the person asked for, and listing it
 * would make every fresh workspace look like it already had a crew.
 */

interface CreatedCrew {
  id: string
  slug: string
  name: string
  agentCount: number
}
interface CreatedRoutine {
  slug: string
  name: string
  status: string
}
interface CreatedPage {
  slug: string
  name: string
  panelCount: number
}

interface CreatedInventory {
  crews: CreatedCrew[]
  routines: CreatedRoutine[]
  pages: CreatedPage[]
}

const EMPTY: CreatedInventory = { crews: [], routines: [], pages: [] }

/** The Guide's own crew. Never shown — see the component doc comment. */
const SETUP_CREW_SLUG = "_crewship-setup"

function asArray(v: unknown): Record<string, unknown>[] | null {
  const rows = Array.isArray(v) ? v : v && typeof v === "object" ? (v as Record<string, unknown>).items : null
  if (!Array.isArray(rows)) return null
  return rows.filter((row): row is Record<string, unknown> => row !== null && typeof row === "object" && !Array.isArray(row))
}

function str(o: Record<string, unknown>, ...keys: string[]): string {
  for (const k of keys) {
    const v = o[k]
    if (typeof v === "string" && v) return v
  }
  return ""
}

function num(o: Record<string, unknown>, ...keys: string[]): number {
  for (const k of keys) {
    const v = o[k]
    if (typeof v === "number") return v
    if (Array.isArray(v)) return v.length
  }
  return 0
}

export function OnboardingCreatedPanel({
  workspaceId,
  onCrewsFound,
  onCrewCheck,
}: {
  workspaceId: string | null
  /** Called after every poll with the number of real (non-setup) crews the
   *  workspace holds. The wizard uses it to keep Launch reachable after a
   *  reload: the crews a Create click made are durable, but the page state
   *  that enabled Launch was not, and a person who refreshed after Create
   *  used to land on a disabled Launch with no way to finish setup. */
  onCrewsFound?: (count: number) => void
  onCrewCheck?: (state: "checking" | "failed" | "ready") => void
}) {
  const [snapshot, setSnapshot] = useState<{ workspaceId: string | null; inventory: CreatedInventory }>({ workspaceId: null, inventory: EMPTY })
  const inv = snapshot.workspaceId === workspaceId ? snapshot.inventory : EMPTY

  const [check, setCheck] = useState<"checking" | "failed" | "ready">("checking")
  const retry = useRef<() => void>(() => {})
  useEffect(() => {
    let stopped = false
    const report = (state: "checking" | "failed" | "ready") => {
      setCheck(state)
      onCrewCheck?.(state)
    }
    setSnapshot({ workspaceId, inventory: EMPTY })
    report("checking")
    if (!workspaceId) { onCrewsFound?.(0); return }

    const q = `?workspace_id=${encodeURIComponent(workspaceId)}`
    const urls = {
      crews: `/api/v1/crews${q}`,
      routines: `/api/v1/workspaces/${encodeURIComponent(workspaceId)}/pipelines${q}`,
      pages: `/api/v1/pages${q}`,
    }
    // Launch depends only on crews. A stalled auxiliary list must neither
    // delay that answer nor block a manual recheck.
    const pending = new Map<keyof CreatedInventory, AbortController>()
    const load = async (key: keyof CreatedInventory) => {
      if (pending.has(key)) return
      const controller = new AbortController()
      pending.set(key, controller)
      const timer = setTimeout(() => {
        controller.abort()
        pending.delete(key)
        if (!stopped && key === "crews") report("failed")
      }, 15_000)
      try {
        const response = await apiFetch(urls[key], { signal: controller.signal })
        const rows = response.ok ? asArray(await response.json()) : null
        if (stopped || controller.signal.aborted) return
        if (!rows) throw Error("inventory_unavailable")
        const items = rows.filter(row => key !== "crews" || str(row, "slug") !== SETUP_CREW_SLUG).map(row => {
          const slug = str(row, "slug")
          const name = str(row, "name") || slug
          if (key === "crews") return { slug, name, id: str(row, "id"), agentCount: num(row, "agent_count", "agentCount", "agents") }
          if (key === "pages") return { slug, name, panelCount: num(row, "panel_count", "panelCount") }
          return { slug, name, status: str(row, "status") }
        })
        if (key === "crews") {
          onCrewsFound?.(items.length)
          report("ready")
        }
        setSnapshot(previous => ({ workspaceId, inventory: { ...previous.inventory, [key]: items } }))
      } catch {
        if (!stopped && !controller.signal.aborted && key === "crews") report("failed")
      } finally {
        clearTimeout(timer)
        if (pending.get(key) === controller) pending.delete(key)
      }
    }
    retry.current = () => { report("checking"); void load("crews") }
    const poll = () => { void load("crews"); void load("routines"); void load("pages") }
    poll()
    const timer = setInterval(poll, 4000)
    return () => {
      stopped = true
      clearInterval(timer)
      for (const controller of pending.values()) controller.abort()
      retry.current = () => {}
    }
  }, [workspaceId, onCrewsFound, onCrewCheck])

  const notice = !workspaceId || check === "ready" ? null : check === "failed"
    ? <div role="alert" className="text-sm">We couldn’t load your crews.{" "}
        <Button type="button" size="sm" variant="outline" onClick={() => retry.current()}>Try again</Button>
      </div>
    : <p role="status" className="text-sm">We’re checking for a crew you already created. Don’t create another one yet.</p>
  const total = inv.crews.length + inv.routines.length + inv.pages.length
  if (total === 0) return notice

  const Crews = CONCEPT_ICON.crews
  const Routines = CONCEPT_ICON.routines
  const Pages = CONCEPT_ICON.pages

  return (
    <div data-testid="onboarding-created-panel" className="space-y-1.5">
      {notice}
      {/* The page heads this column "Built so far"; this names the source. */}
      <div className="text-micro font-semibold uppercase tracking-wider text-muted-foreground-soft">
        In this workspace
      </div>

      {inv.crews.map((c) => (
        <Row
          key={`crew-${c.slug}`}
          testid="onboarding-created-crew"
          icon={<Crews className="h-3.5 w-3.5" />}
          kind="Crew"
          name={c.name}
          // "2 agents" says what a crew IS to someone who has never met the
          // word. A bare name does not.
          detail={c.agentCount > 0 ? `${c.agentCount} ${c.agentCount === 1 ? "agent" : "agents"}` : ""}
        />
      ))}

      {inv.routines.map((r) => (
        <Row
          key={`routine-${r.slug}`}
          testid="onboarding-created-routine"
          icon={<Routines className="h-3.5 w-3.5" />}
          kind="Routine"
          name={r.name}
          // A routine saved by an agent lands "proposed", not running, and
          // that difference is the whole question a person has about it.
          // Saying "runs automatically" for something awaiting approval would
          // be the panel telling the same lie the transcript might.
          detail={r.status === "active" ? "runs automatically" : "waiting for approval"}
        />
      ))}

      {inv.pages.map((p) => (
        <Row
          key={`page-${p.slug}`}
          testid="onboarding-created-page"
          icon={<Pages className="h-3.5 w-3.5" />}
          kind="Page"
          name={p.name}
          detail={p.panelCount > 0 ? `${p.panelCount} ${p.panelCount === 1 ? "panel" : "panels"}` : ""}
        />
      ))}
    </div>
  )
}

function Row({
  testid,
  icon,
  kind,
  name,
  detail,
}: {
  testid: string
  icon: React.ReactNode
  kind: string
  name: string
  detail?: string
}) {
  return (
    <div
      data-testid={testid}
      className="flex items-center gap-2 rounded-lg border border-hairline bg-card px-2.5 py-2 text-label"
    >
      <span className="shrink-0 text-muted-foreground">{icon}</span>
      <span className="min-w-0 flex-1 truncate">
        <span className="font-medium">{name}</span>
        {/* The KIND is spelled out next to every row on purpose. "Routine" and
            "Page" are Crewship's words, not the user's, and a first-run person
            has met neither — a labelled row teaches the vocabulary in place,
            which a bare list of names cannot. */}
        <span className="ml-1.5 text-muted-foreground">{kind}</span>
      </span>
      {detail ? <span className="shrink-0 text-muted-foreground">{detail}</span> : null}
    </div>
  )
}
