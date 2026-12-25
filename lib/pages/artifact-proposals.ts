import { dashboardName, entryPhotos, type EntryPhoto } from "@/lib/pages/artifact-dashboard"

/**
 * What agents propose for the entries of an App and its owner has not decided
 * about. The server gives it only to the owner and to the person whose message
 * it came from. It never enters the App's data, so an App with its own script
 * does not get it.
 */
export interface Proposal {
  id: string; collection: string; document: string
  /** A text or one photo; null in the place of a photo that could not be read, so nobody approves it unseen. */
  content: { value: Record<string, unknown> } | { photo: EntryPhoto | null }
  /** Somebody changed the text of the entry since. */
  stale: boolean
  can_accept: boolean; can_show: boolean
  /** This version of the App has no such collection: it can only be discarded. */
  no_place?: true
}
export interface Proposals { canDecide: boolean; proposals: Proposal[] }
export type Decision = "accept" | "show" | "discard"

/** Why the server refused a decision; the rest is told by the new list. */
export type Decided = "saved" | "changed" | "denied" | "unknown"

const object = (value: unknown): value is Record<string, unknown> => value !== null && typeof value === "object" && !Array.isArray(value)

export function parseProposals(raw: unknown): Proposals | null {
  if (!object(raw) || typeof raw.can_decide !== "boolean" || !Array.isArray(raw.proposals)) return null
  const proposals: Proposal[] = []
  for (const item of raw.proposals) {
    if (!object(item) || typeof item.id !== "string" || !/^[A-Za-z0-9_-]{1,128}$/.test(item.id) || !dashboardName(item.collection) || !dashboardName(item.document)) return null
    if (item.kind !== "photo" && (item.kind !== "text" || !object(item.value))) return null
    const content = item.kind === "photo" ? { photo: entryPhotos([item.photo])[0] } : { value: item.value as Record<string, unknown> }
    const seen = !("photo" in content) || content.photo !== null
    proposals.push({ id: item.id, collection: item.collection, document: item.document, content, stale: item.stale === true, can_accept: seen && item.can_accept === true, can_show: seen && item.can_show === true, ...(item.no_place === true && { no_place: true }) })
  }
  return { canDecide: raw.can_decide, proposals }
}
