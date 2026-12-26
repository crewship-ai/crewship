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
type Shared = Pick<LibraryItem, "kind" | "native" | "sharedVersion" | "craftApp" | "ownedByMe" | "ownedByMyCrew" | "ownerLabel" | "private" | "projectBacked" | "hasApplication" | "designSystem" | "interactive" | "hasData">

const labelOf = (item: Shared) => KINDS[kindOf(item).kind].label

export const opensOnlyWithEdit = (item: Pick<LibraryItem, "kind">) => item.kind === "file"
/** A Word or Sheet whose readers see the published version. */
export const publishesPreview = (item: Pick<LibraryItem, "kind" | "native">) => item.native && (item.kind === "word" || item.kind === "sheet")

/**
 * Whether people can be added at all. The server refuses every person, crew and everyone on a private artifact, whatever
 * its kind, so this is its own flag (`private_audience`) and no list of kinds. An owner can still add an agent to a Craft document.
 */
export const refusesPeople = (item: Pick<LibraryItem, "private">) => item.private

/** What an artifact is called in "This … is private". */
const nounOf = (item: Shared) => {
  const { kind } = kindOf(item)
  return kind === "word" ? "Word document" : kind === "sheet" ? "Sheet" : kind === "pdf" ? "PDF" : kind === "cad" ? "CAD drawing" : kind === "fig" ? "FigCraft design" : KINDS[kind].noun
}

/** A workbook of the older kind: naming its first editor is a command of its own, and that ends its privacy. */
const oldWorkbook = (item: Pick<LibraryItem, "kind" | "native">) => item.kind === "sheet" && !item.native

/** Why Share offers no people; null where it does. Only a project opens to people from here: its first shared version ends the privacy. */
export function privateReason(item: Shared): string | null {
  if (!refusesPeople(item)) return null
  const what = `This ${nounOf(item)} is private`
  if (item.projectBacked) return `${what}. ${item.ownedByMe ? "Share a version first, then you can add people." : "People can be added after its owner shares a version."}`
  if (oldWorkbook(item)) return `${what}. ${item.ownedByMe ? "Name" : "Its owner names"} its first editor with crewship workbook share --publish.`
  return `${what} and can’t be shared with people yet.${publishesPreview(item) ? " Publishing a preview doesn’t change who can open it." : ""}`
}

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
  if (!publishesPreview(item) || refusesPeople(item)) return null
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

/** One artifact of a bulk share: skipped where the server takes no people or the level opens nothing, noted where nothing is published yet. */
export function bulkReaders(item: Shared, level: ShareLevel): { refusal?: string; note?: string } {
  if (refusesPeople(item)) return { refusal: item.projectBacked ? "Private. Share a version of it first." : oldWorkbook(item) ? "Private. Its owner names the first editor with crewship workbook share --publish." : "Private. It can’t be shared with people yet." }
  if (level === "write") return {}
  if (opensOnlyWithEdit(item)) return { refusal: `${labelOf(item)} files open only with Edit` }
  return publishesPreview(item) && !item.sharedVersion ? { note: "Nothing is published yet, so they can’t see the content until its owner publishes it." } : {}
}
