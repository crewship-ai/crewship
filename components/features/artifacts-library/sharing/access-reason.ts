import type { StatusTone } from "@/lib/format-status"
import { ACCESS_LEVEL_LABEL, AGENT_LEVELS, entryKey, levelRank, SHARE_LEVELS, type AccessEntry, type AccessLevel, type AgentLevel, type ShareLevel } from "./sharing-api"

export const LEVEL_TONE: Record<AccessLevel, StatusTone> = { write: "blue", propose: "purple", comment: "purple", read: "muted" }
/** Edit first, as the dialog and the Access tab list them. */
export const LEVELS_DESC: ShareLevel[] = [...SHARE_LEVELS].reverse()
/** An agent's levels, Edit first. */
export const AGENT_LEVELS_DESC: AgentLevel[] = [...AGENT_LEVELS].reverse()
/** Every group the Access tab can show, Edit first. */
export const ACCESS_LEVELS_DESC: AccessLevel[] = ["write", "propose", "comment", "read"]

export function accessVia(entry: AccessEntry): string {
  switch (entry.via) {
    case "owner": return "Owner"
    case "grant": return entry.inactive ? `Shared directly, not in effect: ${entry.inactive}` : "Shared directly"
    case "folder": return `Via folder ${entry.folderName ?? entry.folderSlug ?? ""}`.trim()
    case "role": return "Workspace role"
    case "crew": return entry.crew === "withheld" || !entry.crew ? "Through a crew" : `Member of crew ${entry.crew}`
  }
}

/**
 * Why a row cannot be changed here; null for a direct grant. An agent's direct
 * grant is changed by the artifact's owner only (only the Owner delegates Edit).
 */
export function lockedReason(entry: AccessEntry, ownedByMe = false): string | null {
  if (entry.subjectType === "agent") {
    if (entry.via !== "grant") return "An agent's access is set with crewship page grant"
    return ownedByMe ? null : "Only the owner changes an agent's access"
  }
  switch (entry.via) {
    case "owner": return "The owner always has Edit"
    case "folder": return "Change in folder settings"
    case "role": return "Set by their workspace role"
    case "crew": return "Set by crew membership"
    case "grant": return null
  }
}

/** One person, group or agent on the access list: the strongest way in, and every other one beside it. */
export interface AccessSubject {
  entry: AccessEntry
  /** Weaker or equal ways in: removing one leaves the others. */
  also: AccessEntry[]
  /** The direct grant, wherever it is: the only way in that this list can change. */
  grant: AccessEntry | null
}

const VIA_ORDER: readonly AccessEntry["via"][] = ["owner", "grant", "folder", "crew", "role"]
const strongestFirst = (a: AccessEntry, b: AccessEntry) =>
  Number(Boolean(a.inactive)) - Number(Boolean(b.inactive)) || levelRank(b.level) - levelRank(a.level) || VIA_ORDER.indexOf(a.via) - VIA_ORDER.indexOf(b.via)

/** The server lists every path to an artifact; people read one row per person. */
export function accessSubjects(entries: readonly AccessEntry[]): AccessSubject[] {
  const paths = new Map<string, AccessEntry[]>()
  for (const entry of entries) {
    // People the server does not name share one id and are not one person.
    const key = entry.subjectId === "withheld" ? `${entryKey(entry)}:${paths.size}` : entryKey(entry)
    paths.set(key, [...(paths.get(key) ?? []), entry])
  }
  return [...paths.values()].map(list => {
    const [entry, ...also] = [...list].sort(strongestFirst)
    return { entry, also, grant: list.find(path => path.via === "grant") ?? null }
  }).sort((a, b) => byAccess(a.entry, b.entry))
}

/** "Also: Workspace role (Read)"; null when there is one way in. */
export function alsoVia(also: readonly AccessEntry[]): string | null {
  const ways = [...new Set(also.map(entry => `${accessVia(entry)} (${ACCESS_LEVEL_LABEL[entry.level]})`))]
  return ways.length ? `Also: ${ways.join(", ")}` : null
}

export const byAccess = (a: AccessEntry, b: AccessEntry) =>
  Number(b.via === "owner") - Number(a.via === "owner") || levelRank(b.level) - levelRank(a.level) || a.label.localeCompare(b.label)

/**
 * Whether the server lets this person change who opens an artifact, so Share
 * is offered only where it works: its owner, the members of the crew that owns
 * it and the workspace owner always, an administrator unless it is personal (they may read that, not administer it).
 */
export const mayChangeAccess = (item: { ownedByMe?: boolean; ownedByMyCrew?: boolean; private: boolean }, role: string | null): boolean =>
  item.ownedByMe === true || item.ownedByMyCrew === true || role === "OWNER" || (role === "ADMIN" && !item.private)
