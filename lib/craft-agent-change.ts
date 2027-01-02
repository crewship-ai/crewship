import { craftActivityDid, craftActivityDone } from "@/lib/craft-agent-activity"
import { craftSavedPlace } from "@/lib/craft-agent-place"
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

const earlierText = (earlier: number) => earlier === 0 ? "" : earlier === 1 ? " 1 earlier change is shown too." : ` ${earlier} earlier changes are shown too.`

/** What the agent did in the version now on the screen, of those that came with it; undefined when its own is not among them. */
export function craftAgentShownNote(events: readonly CraftAgentVersionEvent[], version: string): string | undefined {
  const own = events.find(event => event.version === version)
  const did = own && craftActivityDone(own)
  return did && `${did}${earlierText(events.length - 1)}`
}

/** The note for the newest of the versions the editor has just shown; undefined when its place is not known. */
export function craftAgentChangeNote(event: CraftAgentVersionEvent, shown: CraftAgentDocument, before?: CraftAgentDocument, earlier = 0): CraftAgentChangeNote | undefined {
  // An undo names the version it took back, not a place.
  if (event.undo) return undefined
  // Another version is on the screen: a sheet may have another name there, a paragraph another number.
  if (event.version !== shown.version) return undefined
  const lead = craftActivityDid(event)
  const place = event.app === "gridcraft" ? craftSavedPlace(event) : event.app === "wordcraft" ? wordPlace(event, shown, before) : undefined
  if (!lead || !place) return undefined
  const more = earlierText(earlier)
  return { lead, text: `${lead}${place}${/[”)]$/.test(place) && !more ? "" : "."}${more}` }
}
