import { KINDS, kindOf } from "../kinds"
import type { LibraryItem } from "../library-items"
import type { AccessSubject } from "./access-reason"
import { ACCESS_LEVEL_LABEL, type ShareLevel } from "./sharing-api"

/**
 * What Read and Comment open in the Craft kinds, as the server answers it:
 *
 * - PDF, CAD and FigCraft have no published version, and the file itself
 *   opens with Edit (or for an administrator and the crew that owns it).
 * - Word and Sheet show Read and Comment the version their owner published,
 *   and nothing until there is one.
 */
type Shared = Pick<LibraryItem, "kind" | "native" | "sharedVersion" | "craftApp" | "ownedByMe" | "ownedByMyCrew" | "ownerLabel">

const labelOf = (item: Shared) => KINDS[kindOf(item).kind].label

export const opensOnlyWithEdit = (item: Pick<LibraryItem, "kind">) => item.kind === "file"
/** A Word or Sheet whose readers see the published version. */
export const publishesPreview = (item: Pick<LibraryItem, "kind" | "native">) => item.native && (item.kind === "word" || item.kind === "sheet")

/** Why Share offers Edit alone; null where every level opens the artifact. */
export const editOnlyReason = (item: Shared) => opensOnlyWithEdit(item)
  ? `${labelOf(item)} files open only with Edit, so Read and Comment aren’t offered. Whoever you add can also change the file.` : null

/** The note on access given earlier that does not open the file. An agent reads it another way, and an administrator or the owning crew opens it anyway. */
export function unopenedNote(item: Shared, { entry, also }: Pick<AccessSubject, "entry" | "also">): string | null {
  if (!opensOnlyWithEdit(item) || entry.subjectType === "agent" || entry.inactive) return null
  if ([entry, ...also].some(way => !way.inactive && (way.level === "write" || (way.via !== "grant" && way.via !== "folder")))) return null
  return `${ACCESS_LEVEL_LABEL[entry.level]} alone doesn’t open ${labelOf(item)} files.`
}

/** The editor and the published preview run in the same frame, so both need the same browser (EDITOR_BROWSER_REQUIREMENT). */
const BROWSER = "It opens in Chrome or Edge on a computer."

/** What readers of a Word or Sheet see now, and where its owner publishes a newer version. `latest` is missing where only the list was read. */
export function publishedNote(item: Shared, latest?: number): string | null {
  if (!publishesPreview(item)) return null
  const shared = item.sharedVersion
  if (shared && latest !== undefined && shared >= latest) return `People with Read or Comment see v${shared}, the latest version. ${BROWSER}`
  const crew = item.ownedByMyCrew === true || (item.ownerLabel !== null && item.ownerLabel !== "You")
  const how = item.ownedByMe ? "To publish the latest version, open the document, start editing and choose … › Publish preview."
    : crew ? "A crew’s document can’t be published. People outside the crew need Edit to open the latest version."
    : "Only its owner can publish it, in the editor."
  const now = !shared ? "Nothing is published yet, so people with Read or Comment can’t see the content."
    : latest !== undefined ? `People with Read or Comment see v${shared}, latest is v${latest}.`
    : `People with Read or Comment see only the published version (v${shared}), not later changes.`
  return `${now} ${how} ${BROWSER}`
}

/** One artifact of a bulk share: refused where the level opens nothing, noted where nothing is published yet. */
export function bulkReaders(item: Shared, level: ShareLevel): { refusal?: string; note?: string } {
  if (level === "write") return {}
  if (opensOnlyWithEdit(item)) return { refusal: `${labelOf(item)} files open only with Edit` }
  return publishesPreview(item) && !item.sharedVersion ? { note: "Nothing is published yet, so they can’t see the content until its owner publishes it." } : {}
}
