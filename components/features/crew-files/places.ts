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
}

export interface PlaceContext {
  crewId: string
  crewName?: string | null
  agentSlug?: string | null
  agentName?: string | null
  chatId?: string | null
  /** The crew's agents (folders at the crew root): their homes are places when no agent is in view. */
  agents: string[]
}

export function buildPlaces(ctx: PlaceContext): Place[] {
  const crew = ctx.crewName || "this crew"
  // "Operations members", or "crew members" before the crew's name is known.
  const members = ctx.crewName ? `${ctx.crewName} members` : "crew members"
  const places: Place[] = []
  const agent = ctx.agentSlug
  const agentLabel = ctx.agentName || agent || "Agent"
  if (agent && ctx.chatId) {
    places.push({ id: "chat", label: "This chat", short: "Chat", who: "chat participants", root: `${ctx.crewId}/${agent}/attachments/${ctx.chatId}`, audience: "This chat · chat participants" })
  }
  if (agent) {
    places.push({ id: "home", label: `${agentLabel} · home`, short: "Home", who: members, root: `${ctx.crewId}/${agent}`, audience: `${agentLabel} · home · ${crew} members`, hidden: ["attachments", "runs"] })
  }
  places.push({ id: "shared", label: "Crew · shared", short: "Shared", who: ctx.crewName ? `everyone in ${ctx.crewName}` : "everyone in the crew", root: crewSharedKey(ctx.crewId), audience: `Shared · ${crew}` })
  if (agent) {
    places.push({ id: "runs", label: "Runs", short: "Runs", who: "the run’s chat participants · read-only", root: `${ctx.crewId}/${agent}/runs`, audience: "Runs · each run’s records follow its chat", runtimeOnly: true })
  } else {
    // Without an agent in view (the crew's own page), each agent's home is a place.
    for (const other of ctx.agents) {
      places.push({ id: `agent:${other}`, label: `${other} · home`, short: other, who: members, root: `${ctx.crewId}/${other}`, audience: `${other} · home · ${crew} members` })
    }
  }
  places.push({ id: "trash", label: "Trash", short: "Trash", who: "those who could see what was removed", root: "", audience: "Trash · what was removed, for those who could see it" })
  return places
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
