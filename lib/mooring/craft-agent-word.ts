// WordCraft's side of the Craft agent tools hand-off (docs/specs/craft-native.md,
// Go: internal/craftagent/wordcraft). WordCraft's editor cannot merge another
// writer's change into unsaved work, so its mode is lease_handoff: the agent
// writes only while it holds the edit lease, and the open editor takes an agent
// version only when the person has nothing unsaved. A dirty editor is never
// touched: the version waits ("deferred") and is taken after the person's save.

import type { CraftAgentAdoptOutcome, CraftAgentEditorTarget } from "./craft-agent-tools"

export interface WordCraftAgentHost {
  pageId: string
  /** What the open editor shows now. */
  state(): { shownVersion?: string; dirty: boolean; saving: boolean }
  /**
   * Opens the saved version through the editor's own authorised client
   * (the private port's wordcraft:open with that version's bytes). Resolves
   * false when it could not; the editor then still shows what it showed.
   */
  openVersion(version: string, signal: AbortSignal): Promise<boolean>
}

const newer = (version: string, shown?: string) => shown === undefined || BigInt(version) > BigInt(shown)

/** The CraftAgentEditorTarget of one open WordCraft document. */
export function createWordCraftAgentTarget(host: WordCraftAgentHost): CraftAgentEditorTarget & {
  /** The same for a saved version the editor host learnt of without the tool's event (the page's agent-version bus). */
  takeVersion(version: string, signal: AbortSignal): Promise<CraftAgentAdoptOutcome>
  pending(): { version: string } | undefined
  flush(signal: AbortSignal): Promise<CraftAgentAdoptOutcome>
} {
  let waiting: string | undefined
  let chain: Promise<unknown> = Promise.resolve()

  const open = async (version: string, signal: AbortSignal): Promise<CraftAgentAdoptOutcome> => {
    const state = host.state()
    if (!newer(version, state.shownVersion)) return "ignored"
    // Unsaved or saving work of the person: keep it, take the version later.
    if (state.dirty || state.saving) {
      if (!waiting || BigInt(version) > BigInt(waiting)) waiting = version
      return "deferred"
    }
    if (signal.aborted) return "reload_required"
    const opened = await host.openVersion(version, signal).catch(() => false)
    // The person may have typed while it loaded; the editor host refuses to
    // replace a dirty document, so a failed open is a reload request, never a loss.
    if (!opened) return "reload_required"
    if (waiting && !newer(waiting, version)) waiting = undefined
    return "adopted"
  }

  const serial = <T>(work: () => Promise<T>): Promise<T> => {
    const next = chain.then(work, work)
    chain = next.catch(() => undefined)
    return next
  }
  const valid = (version: string) => /^[1-9][0-9]{0,18}$/.test(version)

  return {
    app: "wordcraft",
    pageId: host.pageId,
    modes: ["lease_handoff", "reload"],
    take(event, signal) {
      if (event.app !== "wordcraft" || event.pageId !== host.pageId || !valid(event.version)) return Promise.resolve("ignored")
      return serial(() => open(event.version, signal))
    },
    takeVersion(version, signal) {
      if (!valid(version)) return Promise.resolve("ignored")
      return serial(() => open(version, signal))
    },
    pending: () => (waiting === undefined ? undefined : { version: waiting }),
    /** After the person saved: take the newest version that waited, if any. */
    flush(signal) {
      return serial(async () => {
        const version = waiting
        if (!version) return "ignored"
        return open(version, signal)
      })
    },
  }
}

// --- The person's side of the hand-over: an agent asks while the person edits. ---

/** One request to take over editing, as the lease view lists it (handoff_requested_by). */
export interface WordCraftHandoffRequest { request_id: string; display_name: string; kind: "human" | "agent" }

/**
 * The request this editor shows as "… wants to edit": only while this person holds the lease and edits here, the
 * oldest request of the given kinds the person has not answered with Keep editing. undefined: nothing to ask.
 */
export function handoverRequest(
  view: { mine: boolean; generation: string | null; handoff_requested_by: readonly WordCraftHandoffRequest[] },
  editingHere: boolean,
  keptEditing: ReadonlySet<string>,
  kinds: readonly ("human" | "agent")[],
): { requestId: string; generation: string; name: string; kind: "human" | "agent" } | undefined {
  if (!view.mine || !editingHere || !view.generation) return undefined
  const request = view.handoff_requested_by.find(r => kinds.includes(r.kind) && !keptEditing.has(r.request_id))
  if (!request) return undefined
  return { requestId: request.request_id, generation: view.generation, name: request.display_name.trim() || (request.kind === "agent" ? "The agent" : "Someone"), kind: request.kind }
}

export const WORD_HANDOVER = {
  wants: (name: string) => `${name} wants to edit`,
  detail: "Your changes are saved first. The agent then edits, and its version opens here.",
  detailHuman: "Your changes are saved first. They then edit, and you keep reading.",
  handOver: "Save and hand over",
  keepEditing: "Keep editing",
}

export const WORD_AGENT_WAITING = "The agent saved a new version. It opens here after your changes are saved."
export const WORD_AGENT_RELOAD = "The agent saved a new version that could not be shown here. Reload the page to see it; your saved work is in it."

// --- What the file this document was imported from held that the document doesn't keep. ---

/** One part of the imported file and the ignorable (mc:Ignorable) namespaces whose markup it lost. */
export interface WordDroppedMarkup { part: string; namespaces: string[] }

/**
 * importDropped of a WordCraft native document (recorded by `wordcraft-cli convert` at import):
 * empty for a document made here, one imported without loss, or bytes that are not one.
 */
export function wordImportDropped(bytes: Uint8Array): WordDroppedMarkup[] {
  let text: string
  try { text = new TextDecoder("utf-8", { fatal: true }).decode(bytes) } catch { return [] }
  // The field is rare: the whole model is parsed only when it is named.
  if (!text.includes('"importDropped"')) return []
  let raw: unknown
  try { raw = JSON.parse(text) } catch { return [] }
  const list = raw && typeof raw === "object" && !Array.isArray(raw) ? (raw as Record<string, unknown>).importDropped : undefined
  return wordDroppedList(list)
}

/** A list of import losses as the server or a document gives it; anything malformed is left out. */
export function wordDroppedList(list: unknown): WordDroppedMarkup[] {
  if (!Array.isArray(list)) return []
  const out: WordDroppedMarkup[] = []
  for (const item of list.slice(0, 200)) {
    if (!item || typeof item !== "object") continue
    const { part, namespaces } = item as Record<string, unknown>
    if (typeof part !== "string" || !part || part.length > 512 || !Array.isArray(namespaces)) continue
    const names = namespaces.filter((n): n is string => typeof n === "string" && n.length > 0 && n.length <= 512).slice(0, 50)
    if (names.length > 0) out.push({ part, namespaces: names })
  }
  return out
}

/** Tracked table rows and cells as importDropped lists them (internal/mooring/native_word_table_marks.go). */
const TABLE_MARKS = "http://schemas.openxmlformats.org/wordprocessingml/2006/main#"
const TABLE_MARK_TEXT: Record<string, string> = {
  "trPr/ins": "inserted table rows",
  "trPr/del": "deleted table rows",
  "tcPr/cellIns": "inserted table cells",
  "tcPr/cellDel": "deleted table cells",
  "tcPr/cellMerge": "merged or split table cells",
  unchecked: "tracked table rows and cells not checked",
}

/** One entry of a part's list in words, where it has any. */
export const wordDroppedName = (name: string) =>
  name.startsWith(TABLE_MARKS) ? TABLE_MARK_TEXT[name.slice(TABLE_MARKS.length)] ?? name : name

/** The notice for a document whose import left markup out, or could not tell. */
export function wordImportDroppedText(dropped: readonly WordDroppedMarkup[]): { title: string; detail: string } {
  const names = dropped.flatMap(d => d.namespaces)
  const unchecked = names.includes(`${TABLE_MARKS}unchecked`)
  const marks = names.some(n => n.startsWith(TABLE_MARKS) && n !== `${TABLE_MARKS}unchecked`)
  const parts = dropped.filter(d => !d.namespaces.every(n => n.startsWith(TABLE_MARKS))).map(d => d.part)
  const extension = parts.length > 0
  const where = parts.length <= 2 ? parts.join(" and ") : `${parts.slice(0, 2).join(", ")} and ${parts.length - 2} more`
  const said: string[] = []
  if (marks) said.push("The editor can't keep tracked changes that insert, delete or merge table rows or cells. The rows and cells are still here, but nobody can accept or reject those changes any more.")
  if (extension) said.push(`Extension markup in ${where} was left out when the file was opened.`)
  if (marks || extension) said.push("No version of this document has it; the original file still does.")
  if (unchecked) said.push("We couldn't check the whole file for tracked changes that insert, delete or merge table rows or cells. If it had any, this document doesn't keep them.")
  said.push("The agent won't edit this document.")
  // Extension markup is left out of a new upload too, and a file that can't be checked stays so: the agent stays out of both.
  if (marks) said.push(`To keep the result of those changes, accept or reject them in Word and attach the file to a chat again.${extension || unchecked ? "" : " The agent can edit the new document."}`)
  return {
    title: marks || extension ? "The original file had content this editor can't keep." : "The original file may have had content this editor can't keep.",
    detail: said.join(" "),
  }
}
