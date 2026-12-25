import { craftActivitySaved } from "@/lib/craft-agent-activity"
import type { CraftAgentVersionEvent } from "@/lib/mooring/craft-agent-tools"

/**
 * Where an agent's saved version changed the open document, in words. The editors take no message that scrolls to
 * a place or marks one in a Word document, so the place is named beside the document. It comes from the
 * server's change list and, for Word, from the bytes of the version this person has open. What neither says is not said.
 */
export interface CraftAgentChangeNote { /** What was done, as the activity label says it. */ lead: string; text: string }

/** How long the note stays. */
export const AGENT_CHANGE_NOTE_MS = 12_000
/** A larger Word document is not read a second time only to quote it. */
const QUOTE_MAX_BYTES = 2 * 1024 * 1024
const QUOTE_MAX = 60
const RANGES_NAMED = 2

const OPENING = " Opening the new version…"
const CELLS = /^\$?[A-Z]{1,3}\$?[1-9][0-9]{0,6}(?::\$?[A-Z]{1,3}\$?[1-9][0-9]{0,6})?$/
const LINES = /^(?:[A-Z]{1,3}:[A-Z]{1,3}|[1-9][0-9]{0,6}:[1-9][0-9]{0,6})$/
// 'It''s, a name'!A1:B2 or A1:B2; a comma inside the quotes belongs to the name.
const ADDRESS = /(?:'((?:[^']|'')+)'!)?([^,'!]+)(?:,|$)/y

function addresses(target: string): { sheet?: string; area: string }[] | undefined {
  const out: { sheet?: string; area: string }[] = []
  ADDRESS.lastIndex = 0
  while (ADDRESS.lastIndex < target.length) {
    const found = ADDRESS.exec(target)
    if (!found || /[\x00-\x1f\x7f]/.test(found[0])) return undefined
    out.push({ ...(found[1] ? { sheet: found[1].replaceAll("''", "'") } : {}), area: found[2] })
  }
  return out.length ? out : undefined
}

function sheetPlace(event: CraftAgentVersionEvent): string | undefined {
  const change = event.changes.length === 1 ? event.changes[0] : undefined
  const found = change?.target ? addresses(change.target) : undefined
  if (!change || !found) return undefined
  const cells = change.kind === "cells"
  if (cells ? !found.every(a => CELLS.test(a.area)) : !found[0].sheet) return undefined
  const name = (a: { sheet?: string; area: string }) => a.sheet ? `${a.sheet}!${a.area}` : a.area
  // A chart or a new sheet is reported with a cell that is not its place: only its sheet is named.
  if (!cells) return change.kind === "lines" && LINES.test(found[0].area) ? ` in ${name(found[0])}` : ` on ${found[0].sheet}`
  const more = found.length - RANGES_NAMED
  // The server names a bounded number of ranges; the count of cells is the whole change.
  const count = more > 0 && change.count ? ` (${change.count} cells in all)` : ""
  return ` in ${found.slice(0, RANGES_NAMED).map(name).join(", ")}${more > 0 ? " and more" : ""}${count}`
}

type Block = { kind?: unknown; text?: unknown }
function bodyOf(bytes: Uint8Array | undefined): Block[] | undefined {
  if (!bytes || bytes.byteLength > QUOTE_MAX_BYTES) return undefined
  try {
    const document = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(bytes)) as { body?: unknown } | null
    return Array.isArray(document?.body) ? document.body as Block[] : undefined
  } catch { return undefined }
}

function quote(block: Block | undefined): string | undefined {
  if (block?.kind !== "para" || typeof block.text !== "string") return undefined
  // Pictures and fields stand in the text as single characters nobody can read.
  const text = block.text.replace(/[\x00-\x1f\x7f\ufffc\ue000-\uf8ff]+/g, " ").replace(/\s+/g, " ").trim()
  if (!text) return undefined
  const letters = [...text]
  return `“${letters.length > QUOTE_MAX ? `${letters.slice(0, QUOTE_MAX).join("").trimEnd()}…` : text}”`
}

const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b)

function wordPlace(event: CraftAgentVersionEvent, shown: CraftAgentDocument, before: CraftAgentDocument | undefined): string | undefined {
  const change = event.changes.length === 1 ? event.changes[0] : undefined
  const body = change && bodyOf(shown.bytes)
  if (!change || !body) return undefined
  const base = before?.version === event.baseVersion ? bodyOf(before.bytes) : undefined
  if (change.target === "document") {
    if (!base || base.length !== body.length) return undefined
    const text = quote(body.find((block, i) => !same(block, base[i]) && quote(block)))
    return text && `, for example in ${text}`
  }
  const index = /^p:(0|[1-9][0-9]{0,6})$/.exec(change.target ?? "")?.[1]
  if (index === undefined) return undefined
  const at = Number(index)
  if (base && same(body[at], base[at])) return undefined
  const text = quote(body[at])
  if (!text) return undefined
  if (change.kind === "blocks_inserted") return ` that starts with ${text}`
  // The paragraph itself, or something inside it.
  return ["paragraph", "paragraph_inserted", "page_break_before"].includes(change.kind) ? `: ${text}` : ` in ${text}`
}

export interface CraftAgentDocument { version: string; bytes?: Uint8Array }

/** The note for the newest of the versions the editor has just shown; undefined when its place is not known. */
export function craftAgentChangeNote(event: CraftAgentVersionEvent, shown: CraftAgentDocument, before?: CraftAgentDocument, earlier = 0): CraftAgentChangeNote | undefined {
  // An undo names the version it took back, not a place.
  if (event.undo) return undefined
  // Another version is on the screen: a sheet may have another name there, a paragraph another number.
  if (event.version !== shown.version) return undefined
  const lead = craftActivitySaved(event)?.slice(0, -OPENING.length - 1) ?? (event.app === "gridcraft" && event.changes[0]?.kind === "cells" ? "The agent changed cells" : undefined)
  const place = event.app === "gridcraft" ? sheetPlace(event) : event.app === "wordcraft" ? wordPlace(event, shown, before) : undefined
  if (!lead || !place) return undefined
  const more = earlier === 0 ? "" : earlier === 1 ? " 1 earlier change is shown too." : ` ${earlier} earlier changes are shown too.`
  return { lead, text: `${lead}${place}${/[”)]$/.test(place) && !more ? "" : "."}${more}` }
}
