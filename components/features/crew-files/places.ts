import { classifyAgentFile } from "@/components/features/chat/files/file-scope"
import { crewSharedKey } from "@/lib/crew-files/paths"

/**
 * The places of the crew file explorer (docs/specs/crew-files.md): where a
 * file lives decides who sees it, so the explorer names the place and its
 * audience before anything is dropped there.
 */
export type PlaceId = "chat" | "home" | "shared" | "runs" | "trash" | `agent:${string}`

export interface Place {
  id: PlaceId
  label: string
  /** The name on a narrow tab ("Home", "Shared"). */
  short: string
  /** Who sees what is in it, after "Visible to". */
  who: string
  /** Storage key of the place's root folder ("" for none: the trash). */
  root: string
  /** Who sees what is in it, said in one sentence. */
  audience: string
  /** The runtime writes here; nobody else does. */
  runtimeOnly?: boolean
  /** Folders of the root that are other places (an agent home's attachments and runs). */
  hidden?: string[]
  /** What stands for the place: the agent's avatar, the crew's icon. */
  face?: PlaceFace
}

export type PlaceFace =
  | { kind: "agent"; seed: string; style?: string | null; url?: string | null }
  | { kind: "crew"; icon?: string | null; color?: string | null }

/** The crew and its agents as the rest of the app shows them. */
export interface CrewFilesPeople {
  crew?: { icon?: string | null; color?: string | null } | null
  agents?: { slug: string; name: string; seed?: string | null; style?: string | null; url?: string | null }[]
}

export interface PlaceContext {
  crewId: string
  crewName?: string | null
  agentSlug?: string | null
  agentName?: string | null
  chatId?: string | null
  /** The crew's agents (folders at the crew root): their homes are places when no agent is in view. */
  agents: string[]
  people?: CrewFilesPeople | null
}

const AGENT_HIDDEN = ["attachments", "runs"]

export function buildPlaces(ctx: PlaceContext): Place[] {
  const crew = ctx.crewName || "this crew"
  // "Operations members", or "crew members" before the crew's name is known.
  const members = ctx.crewName ? `${ctx.crewName} members` : "crew members"
  const places: Place[] = []
  const agent = ctx.agentSlug
  const person = (slug: string) => ctx.people?.agents?.find(a => a.slug === slug)
  const agentLabel = ctx.agentName || (agent && person(agent)?.name) || agent || "Agent"
  const faceOf = (slug: string): PlaceFace => {
    const p = person(slug)
    return { kind: "agent", seed: p?.seed || slug, style: p?.style, url: p?.url }
  }
  const crewFace: PlaceFace = { kind: "crew", icon: ctx.people?.crew?.icon, color: ctx.people?.crew?.color }
  if (agent && ctx.chatId) {
    places.push({ id: "chat", label: "This chat", short: "Chat", who: "chat participants", root: `${ctx.crewId}/${agent}/attachments/${ctx.chatId}`, audience: "This chat · chat participants" })
  }
  if (agent) {
    places.push({ id: "home", label: `${agentLabel}’s files`, short: "Home", who: members, root: `${ctx.crewId}/${agent}`, audience: `${agentLabel}’s files · ${crew} members`, hidden: AGENT_HIDDEN, face: faceOf(agent) })
  }
  places.push({ id: "shared", label: "Crew shared", short: "Shared", who: ctx.crewName ? `everyone in ${ctx.crewName}` : "everyone in the crew", root: crewSharedKey(ctx.crewId), audience: `Crew shared · everyone in ${crew}`, face: crewFace })
  if (agent) {
    places.push({ id: "runs", label: "Run records", short: "Runs", who: "the run’s chat participants · read-only", root: `${ctx.crewId}/${agent}/runs`, audience: "Runs · each run’s records follow its chat", runtimeOnly: true })
  } else {
    // Without an agent in view (the crew's own page), each agent's home is a place.
    for (const other of ctx.agents) {
      const name = person(other)?.name || other
      places.push({ id: `agent:${other}`, label: `${name}’s files`, short: name, who: members, root: `${ctx.crewId}/${other}`, audience: `${name}’s files · ${crew} members`, hidden: AGENT_HIDDEN, face: faceOf(other) })
    }
  }
  places.push({ id: "trash", label: "Trash", short: "Trash", who: "those who could see what was removed", root: "", audience: "Trash · what was removed, for those who could see it" })
  return places
}

/**
 * Whether a run record is one of the files the platform writes into every
 * run's folder before the agent starts: the system prompt under five names
 * (AGENTS.md, CLAUDE.md, GEMINI.md, .cursor/rules/crewship.md,
 * .factory/AGENTS.md) and the skill folders. The run didn't make them, so a
 * run's listing and its file count leave them out; Show hidden files puts
 * them back.
 */
export function isRunPlatformFile(runsRoot: string | null | undefined, path: string): boolean {
  if (!runsRoot || !path.startsWith(`${runsRoot}/`)) return false
  const rest = path.slice(runsRoot.length + 1)
  const slash = rest.indexOf("/")
  // `rest` is `<runId>/<path inside the run>`; the run folder itself is not a record.
  if (slash < 0) return false
  return classifyAgentFile(rest.slice(slash + 1)) === "plumbing"
}

/** The place a storage key belongs to, the most specific first. */
export function placeOf(places: Place[], key: string): Place | null {
  let best: Place | null = null
  for (const place of places) {
    if (!place.root) continue
    if ((key === place.root || key.startsWith(`${place.root}/`)) && (!best || place.root.length > best.root.length)) best = place
  }
  return best
}

/** The breadcrumb of a folder inside its place: the place, then each folder below it. */
export function crumbs(place: Place, folder: string): { key: string; label: string }[] {
  const out = [{ key: place.root, label: place.label }]
  if (!folder.startsWith(`${place.root}/`)) return out
  const rest = folder.slice(place.root.length + 1).split("/")
  let key = place.root
  for (const segment of rest) {
    key = `${key}/${segment}`
    out.push({ key, label: segment })
  }
  return out
}
