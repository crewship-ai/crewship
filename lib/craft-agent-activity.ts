import { useCallback, useLayoutEffect, useRef, useState, useSyncExternalStore } from "react"
import { craftCallPlace, craftSavedPlace, craftSavedWhat, nameOf } from "@/lib/craft-agent-place"
import type { CraftAgentVersionEvent } from "@/lib/mooring/craft-agent-tools"

/**
 * What an agent does to a Craft document, in words, from the tool it really called.
 * A tool without words here says nothing, and neither does the caller: a sentence that names no change is not shown.
 */
const OPENING = " Opening the new version…"
type Words = readonly [doing: string, done: string, what: string]

const TOOLS: Record<string, Record<string, Words>> = {
  wordcraft: {
    replace_text: ["replacing", "replaced", "text"],
    start_on_new_page: ["moving", "moved", "text to a new page"],
    rewrite_paragraph: ["rewriting", "rewrote", "a paragraph"],
    insert_paragraph: ["adding", "added", "a paragraph"],
    insert_blocks: ["writing", "wrote", "a section"],
    set_paragraph_style: ["changing", "changed", "a paragraph style"],
    format_text: ["formatting", "formatted", "text"],
    set_list: ["formatting", "formatted", "a list"],
    insert_table: ["adding", "added", "a table"],
    edit_table: ["changing", "changed", "a table"],
    delete_blocks: ["deleting", "deleted", "paragraphs or tables"],
  },
  gridcraft: {
    write_range: ["writing", "wrote", "cells"],
    set_cell: ["writing", "wrote", "a cell"],
    clear_range: ["clearing", "cleared", "cells"],
    replace_in_range: ["replacing", "replaced", "values"],
    format_range: ["formatting", "formatted", "cells"],
    edit_workbook: ["changing", "changed", "the workbook"],
    insert_chart: ["adding", "added", "a chart"],
    set_column_width: ["changing", "changed", "a column width"],
    set_row_height: ["changing", "changed", "a row height"],
    insert_sheet: ["adding", "added", "a sheet"],
  },
  cadcraft: {
    move: ["moving", "moved", "objects"],
    copy: ["copying", "copied", "objects"],
    rotate: ["rotating", "rotated", "objects"],
    scale: ["scaling", "scaled", "objects"],
    mirror: ["mirroring", "mirrored", "objects"],
    stretch: ["stretching", "stretched", "objects"],
    offset: ["offsetting", "offset", "objects"],
    erase: ["erasing", "erased", "objects"],
    line: ["drawing", "drew", "a line"],
    circle: ["drawing", "drew", "a circle"],
    arc: ["drawing", "drew", "an arc"],
    pline: ["drawing", "drew", "a polyline"],
    text: ["adding", "added", "text"],
    mtext: ["adding", "added", "text"],
    textedit: ["changing", "changed", "text"],
    "properties.set": ["changing", "changed", "object properties"],
    laymch: ["moving", "moved", "objects to another layer"],
    "layer.new": ["adding", "added", "a layer"],
    "layer.set": ["changing", "changed", "a layer"],
    rename: ["renaming", "renamed", "a named item"],
    hatchedit: ["changing", "changed", "a hatch"],
    dimlinear: ["adding", "added", "a dimension"],
    dimaligned: ["adding", "added", "a dimension"],
    dimedit: ["changing", "changed", "a dimension"],
    dimtedit: ["changing", "changed", "a dimension"],
    draw_objects: ["drawing", "drew", "objects"],
    block: ["making", "made", "a block"],
    insert: ["inserting", "inserted", "a block"],
    set_units: ["changing", "changed", "the drawing units"],
  },
  pdfcraft: {
    comment_add: ["adding", "added", "a comment"],
    comment_reply: ["replying to", "replied to", "a comment"],
    comment_edit: ["changing", "changed", "a comment"],
    comment_delete: ["deleting", "deleted", "a comment"],
    form_fill: ["filling in", "filled in", "the form"],
    form_add_field: ["adding", "added", "a form field"],
    form_add_field_table: ["adding", "added", "form fields"],
    page_rotate: ["rotating", "rotated", "pages"],
    page_insert_blank: ["adding", "added", "a blank page"],
    page_move: ["moving", "moved", "pages"],
    page_duplicate: ["duplicating", "duplicated", "pages"],
    page_delete: ["deleting", "deleted", "pages"],
    page_reverse: ["reversing", "reversed", "the page order"],
    page_number: ["adding", "added", "page numbers"],
    page_add_text: ["adding", "added", "text"],
    redact_mark: ["marking", "marked", "text for redaction"],
    redact_apply: ["applying", "applied", "redactions"],
    text_replace: ["replacing", "replaced", "text"],
    text_edit: ["changing", "changed", "text"],
    sign_document: ["signing", "signed", "the document"],
    doc_set_info: ["changing", "changed", "the document properties"],
    bookmark_add: ["adding", "added", "a bookmark"],
    bookmark_rename: ["renaming", "renamed", "a bookmark"],
    bookmark_set_page: ["changing", "changed", "a bookmark"],
    bookmark_set_style: ["changing", "changed", "a bookmark"],
    bookmark_delete: ["deleting", "deleted", "a bookmark"],
    measure_distance: ["adding", "added", "a measurement"],
    measure_perimeter: ["adding", "added", "a measurement"],
    measure_area: ["adding", "added", "a measurement"],
  },
  figcraft: {
    "text.set": ["changing", "changed", "text"],
    "instance.setProperties": ["changing", "changed", "a component instance"],
    "node.set": ["changing", "changed", "a layer"],
    "layout.add": ["adding", "added", "auto layout"],
    "node.create": ["adding", "added", "a layer"],
    "edit.delete": ["deleting", "deleted", "layers"],
    "component.create": ["creating", "created", "a component"],
    "component.addProperty": ["adding", "added", "a component property"],
    "instance.create": ["adding", "added", "a component instance"],
    "command.batch": ["making", "made", "several changes"],
  },
  deckcraft: {
    "text.set": ["changing", "changed", "text"],
    "slide.notes": ["changing", "changed", "speaker notes"],
    "slide.new": ["adding", "added", "a slide"],
    "slides.insert": ["adding", "added", "slides"],
    "design.theme": ["changing", "changed", "the theme"],
    "slide.duplicate": ["duplicating", "duplicated", "a slide"],
    "slide.hide": ["changing", "changed", "whether a slide is hidden"],
    "slide.move": ["moving", "moved", "a slide"],
    "slide.delete": ["deleting", "deleted", "a slide"],
    "insert.picture": ["adding", "added", "a picture"],
    "command.batch": ["making", "made", "several changes"],
  },
}

function words(app: string, tool: string): Words | undefined {
  return Object.hasOwn(TOOLS, app) && Object.hasOwn(TOOLS[app], tool) ? TOOLS[app][tool] : undefined
}
/** Words that name no part of the document: said only with a place. */
const GENERAL = new Set(["the workbook", "several changes"])
const named = (name?: string) => nameOf(name) ?? "The agent"

/** "Alex is writing cells Sales!B2:D9…" for a call that runs now; undefined when it does not say what it changes. */
export function craftActivityRunning(app: string, tool: string, params: Record<string, unknown>, agentName?: string): string | undefined {
  const w = words(app, tool)
  const what = w && callWhat(app, tool, params, w)
  return what && `${named(agentName)} is ${w![0]} ${what}…`
}

function callWhat(app: string, tool: string, params: Record<string, unknown>, w: Words): string | undefined {
  return craftCallPlace(app, tool, params, w[2]) ?? (GENERAL.has(w[2]) ? undefined : w[2])
}

/**
 * Between two steps: "Alex wrote cells in Sales!B2:D9 and is still working…". What was done and where is said from the
 * version that was saved, never from what the call asked for; without one only the tool's own words are left.
 */
function craftActivityBetween(app: string | undefined, last: CraftAgentStep | undefined, agentName?: string): string | undefined {
  if (!app || !last || last.saved && last.saved.app !== app) return undefined
  const w = words(app, last.tool)
  const did = last.saved ? savedSentence(last.saved, agentName) : w && !GENERAL.has(w[2]) ? `${named(agentName)} ${w[1]} ${w[2]}` : undefined
  return did && `${did} and is still working…`
}

/** "The agent added a paragraph": what a saved version did, without its place. */
export function craftActivityDid(event: Pick<CraftAgentVersionEvent, "app" | "tool" | "changes">, agentName?: string): string | undefined {
  const w = words(event.app, event.tool)
  if (w) return `${named(agentName)} ${w[1]} ${craftSavedWhat(event) ?? w[2]}`
  return event.app === "gridcraft" && event.changes[0]?.kind === "cells" ? `${named(agentName)} changed cells` : undefined
}

/** "The agent wrote cells in Sales!B2:D9. Opening the new version…" for a version on its way to the editor. */
export function craftActivitySaved(event: Pick<CraftAgentVersionEvent, "app" | "tool" | "undo" | "changes">, agentName?: string): string | undefined {
  const did = savedSentence(event, agentName)
  return did && `${did}.${OPENING}`
}

/** "The agent wrote cells in Sales!B2:D9.": the same once that version is on the screen. */
export function craftActivityDone(event: Pick<CraftAgentVersionEvent, "app" | "tool" | "undo" | "changes">, agentName?: string): string | undefined {
  const did = savedSentence(event, agentName)
  return did && `${did}.`
}

function savedSentence(event: Pick<CraftAgentVersionEvent, "app" | "tool" | "undo" | "changes">, agentName?: string): string | undefined {
  if (event.undo) return `${named(agentName)} undid a change`
  const did = craftActivityDid(event, agentName), place = craftSavedPlace(event)
  if (!place && GENERAL.has(words(event.app, event.tool)?.[2] ?? "")) return undefined
  return did && `${did}${place ?? ""}`
}

// --- The chat beside the document knows the call that runs; the editor of that document shows it. ---
export interface CraftAgentCall { tool: string; params: Record<string, unknown>; agentName?: string }
/** A step whose result was confirmed, with the version it saved when the server named it. */
export interface CraftAgentStep { tool: string; saved?: CraftAgentVersionEvent }

const keyOf = (workspaceId: string | undefined, pageId: string) => JSON.stringify([workspaceId, pageId])
const running = new Map<string, Map<symbol, CraftAgentCall>>()
const listeners = new Set<() => void>()

/** A call to the document started; the answer ends it. */
export function noteCraftAgentCall(pageId: string, callId: string, call: CraftAgentCall, workspaceId?: string): () => void {
  pageId = keyOf(workspaceId, pageId)
  const token = Symbol(callId)
  let calls = running.get(pageId)
  if (!calls) running.set(pageId, calls = new Map())
  calls.set(token, call)
  listeners.forEach(tell => tell())
  return () => {
    calls.delete(token)
    if (calls.size === 0 && running.get(pageId) === calls) running.delete(pageId)
    listeners.forEach(tell => tell())
  }
}

/** Between two steps the agent still works on the document; after this long without a step nothing is claimed. */
export const CRAFT_AGENT_BETWEEN_MS = 20_000
const between = new Map<string, { agentName?: string; last?: CraftAgentStep }>()

/** The agent's turn goes on and its last step was in this document. Ends with the turn, a step elsewhere, or the time above. */
export function noteCraftAgentBetween(pageId: string, agentName?: string, workspaceId?: string, last?: CraftAgentStep): () => void {
  pageId = keyOf(workspaceId, pageId)
  const entry = { agentName, last }
  const end = () => {
    clearTimeout(timer)
    if (between.get(pageId) !== entry) return
    between.delete(pageId)
    listeners.forEach(tell => tell())
  }
  const timer = setTimeout(end, CRAFT_AGENT_BETWEEN_MS)
  between.set(pageId, entry)
  listeners.forEach(tell => tell())
  return end
}

const subscribe = (listener: () => void) => { listeners.add(listener); return () => { listeners.delete(listener) } }

/** The newest running call to this document that has words, as a sentence. */
export function useCraftAgentActivity(pageId: string, app: string | undefined, workspaceId?: string): string | undefined {
  const read = useCallback(() => {
    if (!app) return undefined
    return [...(running.get(keyOf(workspaceId, pageId))?.values() ?? [])].map(call => craftActivityRunning(app, call.tool, call.params, call.agentName)).findLast(Boolean)
  }, [workspaceId, pageId, app])
  return useSyncExternalStore(subscribe, read, () => undefined)
}

/** How long a finished step stays said, so a series of steps does not make the label blink. */
export const CRAFT_AGENT_LINGER_MS = 4_000

/**
 * One label for as long as the agent works on the document; only its words change. The running step comes first,
 * then the version on its way (`opening`), then what the agent did before the step it prepares, and at the end what it did last:
 * `done` for as long as the caller keeps it, otherwise for a moment.
 */
export function useCraftAgentLabel(pageId: string, app: string | undefined, opening: string | undefined, workspaceId?: string, done?: string): string | undefined {
  const call = useCraftAgentActivity(pageId, app, workspaceId)
  const pausing = useSyncExternalStore(subscribe, useCallback(() => {
    const entry = between.get(keyOf(workspaceId, pageId))
    return entry && craftActivityBetween(app, entry.last, entry.agentName)
  }, [workspaceId, pageId, app]), () => undefined)
  const now = call ?? opening ?? pausing
  const last = useRef<string | undefined>(undefined)
  const [lingering, setLingering] = useState<string>()
  useLayoutEffect(() => { last.current = undefined; setLingering(undefined) }, [workspaceId, pageId, app])
  useLayoutEffect(() => {
    if (call) last.current = undefined
    if (opening) last.current = opening.endsWith(OPENING) ? opening.slice(0, -OPENING.length) : undefined
    if (now) { setLingering(undefined); return }
    const finished = last.current
    last.current = undefined
    if (!finished) return
    setLingering(finished)
    const timer = setTimeout(() => setLingering(undefined), CRAFT_AGENT_LINGER_MS)
    return () => clearTimeout(timer)
  }, [now, opening, call])
  return now ?? done ?? lingering
}
