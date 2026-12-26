import type { CraftAgentVersionEvent } from "@/lib/mooring/craft-agent-tools"

/**
 * Where in a document an agent works, in words: cells, a page, a slide, a layer. For a call that runs it comes from
 * the call's own addresses; for a saved version from the server's change list. Text the agent writes is never said,
 * and what neither names is left out.
 */
type Params = Record<string, unknown>

const MAX_NAMED = 3
const MAX_LIST = 200
const MAX_NAME = 60

const whole = (value: unknown): value is number => Number.isSafeInteger(value) && (value as number) >= 1
const object = (value: unknown): Params => typeof value === "object" && value !== null && !Array.isArray(value) ? value as Params : {}

/**
 * The name of a sheet, layer, block or agent, on one line and of bounded length. Line breaks and control characters
 * become spaces; characters that turn the direction of text or take no room would change what the sentence says, and go.
 */
export function nameOf(value: unknown): string | undefined {
  if (typeof value !== "string") return undefined
  // Longer than any name: only its start can be shown, so only that is read.
  const text = value.slice(0, 4 * MAX_NAME).replace(/[\u061c\u200b\u200e\u200f\u202a-\u202e\u2060-\u2069\ufeff\p{Cs}]/gu, "").replace(/[\p{Cc}\p{Zl}\p{Zp}\s]+/gu, " ").trim()
  if (!text) return undefined
  const letters = [...text]
  return letters.length > MAX_NAME ? `${letters.slice(0, MAX_NAME).join("").trimEnd()}…` : text
}

const and = (items: string[]) => items.length < 2 ? items.join("") : `${items.slice(0, -1).join(", ")} and ${items.at(-1)}`

/** "page 3", "pages 3, 4 and 7", "12 pages". */
function numbered(one: string, value: unknown): string | undefined {
  if (!Array.isArray(value) || value.length > MAX_LIST || !value.every(whole)) return undefined
  const numbers = [...new Set(value)]
  if (numbers.length === 0) return undefined
  if (numbers.length > MAX_NAMED) return `${numbers.length} ${one}s`
  return `${one}${numbers.length > 1 ? "s" : ""} ${and(numbers.map(String))}`
}
const counted = (one: string, n: number) => n === 1 ? `1 ${one}` : `${n} ${one}s`

// --- Sheet ---
const CELL = "\\$?[A-Z]{1,3}\\$?[1-9][0-9]{0,6}"
const CELLS = new RegExp(`^${CELL}(?::${CELL})?$`, "i")
const LINES = /^(?:\$?[A-Z]{1,3}(?::\$?[A-Z]{1,3})?|\$?[1-9][0-9]{0,6}(?::\$?[1-9][0-9]{0,6})?)$/i

/** One address, "'It''s'!A1:B2", "Data!A1" or "A1", and the sheet given beside it. */
function address(value: unknown, sheet: unknown, area: RegExp): { sheet?: string; area: string } | undefined {
  if (typeof value !== "string" || value.length > MAX_LIST) return undefined
  const found = /^(?:(?:'((?:[^']|'')+)'|([^'!,;]+))!)?([^'!,;]+)$/.exec(value.trim())
  if (!found || !area.test(found[3])) return undefined
  const own = found[1]?.replaceAll("''", "'") ?? found[2]
  const name = nameOf(own ?? sheet)
  // A sheet that can't be said must not leave its cells standing as if they were on the open one.
  if (own !== undefined && !name) return undefined
  return { ...(name && { sheet: name }), area: found[3].replaceAll("$", "").toUpperCase() }
}
const at = (a: { sheet?: string; area: string }) => a.sheet ? `${a.sheet}!${a.area}` : a.area

function sheetCall(tool: string, p: Params): string | undefined {
  if (["write_range", "clear_range", "format_range", "replace_in_range", "set_cell"].includes(tool)) {
    const cells = address(tool === "set_cell" ? p.cell : p.range, p.sheet, CELLS)
    if (!cells) return undefined
    return `${tool === "replace_in_range" ? "values in " : cells.area.includes(":") ? "cells " : "cell "}${at(cells)}`
  }
  if (tool === "insert_chart") {
    const place = address(p.at, undefined, CELLS), source = address(p.range, p.sheet, CELLS)
    return place?.sheet ? `a chart on ${place.sheet}` : source && `a chart from ${at(source)}`
  }
  if (tool === "set_column_width" || tool === "set_row_height") {
    const columns = tool === "set_column_width"
    const lines = address(columns ? p.cols : p.rows, p.sheet, LINES)
    if (!lines || /^[0-9]/.test(lines.area) === columns) return undefined
    const [from, to = from] = lines.area.split(":")
    const word = columns ? "column" : "row"
    return `the ${columns ? "width" : "height"} of ${from === to ? `${word} ${from}` : `${word}s ${from}:${to}`}${lines.sheet ? ` on ${lines.sheet}` : ""}`
  }
  if (tool === "insert_sheet") return nameOf(p.name) && `the sheet ${nameOf(p.name)}`
  if (tool === "edit_workbook") {
    if (!Array.isArray(p.sheets) || p.sheets.length > MAX_LIST) return undefined
    const names = p.sheets.map(entry => nameOf(object(entry).sheet) ?? nameOf(object(entry).name))
    if (names.length === 0 || names.some(name => !name)) return undefined
    const sheets = [...new Set(names as string[])]
    return sheets.length > MAX_NAMED ? `${sheets.length} sheets` : `the sheet${sheets.length > 1 ? "s" : ""} ${and(sheets)}`
  }
  return undefined
}

// --- Word: its tools index all body blocks from zero, including tables. ---
const AFTER = new Set(["insert_paragraph", "insert_table", "insert_blocks"])
function wordCall(tool: string, p: Params, what: string): string | undefined {
  const index = AFTER.has(tool) ? p.after : p.paragraph
  if (tool === "replace_text" || typeof index !== "number" || index < 0 || !Number.isSafeInteger(index + 1)) return undefined
  const block = `block ${index + 1}`
  return tool === "rewrite_paragraph" ? block : `${what} ${AFTER.has(tool) ? "after" : "in"} ${block}`
}

// --- PDF ---
const ON_PAGE = new Set(["comment_add", "comment_reply", "comment_edit", "comment_delete", "form_add_field", "form_add_field_table", "page_add_text", "text_edit", "text_replace",
  "redact_mark", "measure_distance", "measure_perimeter", "measure_area"])
function pdfCall(tool: string, p: Params, what: string): string | undefined {
  if (ON_PAGE.has(tool)) {
    if (!whole(p.page)) return undefined
    const part = tool !== "text_edit" ? what : whole(p.paragraph) ? `paragraph ${p.paragraph}` : whole(p.line) ? `line ${p.line}` : what
    return `${part} on page ${p.page}`
  }
  const pages = numbered("page", p.pages)
  if (!pages) return undefined
  if (["page_rotate", "page_move", "page_duplicate", "page_delete"].includes(tool)) return pages
  if (tool === "page_reverse") return `the order of ${pages}`
  return tool === "redact_apply" ? `redactions on ${pages}` : undefined
}

// --- CAD ---
const DRAWN = new Set(["line", "circle", "arc", "pline", "text", "mtext", "dimlinear", "dimaligned"])
const ON_OBJECTS = new Set(["move", "copy", "rotate", "scale", "mirror", "erase"])
function cadCall(tool: string, p: Params, what: string): string | undefined {
  const objects = Array.isArray(p.handles) && p.handles.length > 0 ? counted("object", p.handles.length) : undefined
  if (DRAWN.has(tool)) return nameOf(p.layer) && `${what} on layer ${nameOf(p.layer)}`
  if (ON_OBJECTS.has(tool)) return objects
  if (tool === "properties.set") return objects && `properties of ${objects}`
  if (tool === "laymch") return nameOf(p.layer) && `${objects ?? "objects"} to layer ${nameOf(p.layer)}`
  if (tool === "layer.new" || tool === "layer.set") return nameOf(p.name) && `layer ${nameOf(p.name)}`
  if (tool === "rename") return p.table === "layer" && nameOf(p.from) ? `layer ${nameOf(p.from)}` : undefined
  if (tool === "block" || tool === "insert") return nameOf(p.name) && `block ${nameOf(p.name)}`
  return undefined
}

// --- Fig: a layer the agent makes has a kind and a name; one it changes is only a number to it. ---
const FIG_KINDS: Record<string, string> = { rectangle: "a rectangle", ellipse: "an ellipse", polygon: "a polygon", star: "a star", line: "a line", arrow: "an arrow", vector: "a vector layer",
  text: "a text layer", frame: "a frame", section: "a section", component: "a component", slice: "a slice" }
const layerId = (id: unknown): id is number | string => Number.isSafeInteger(id) || typeof id === "string" && id.length > 0 && id.length <= 64
/** The layers a call names, each once. Undefined when one of them is not a layer's number: then their count is not known. */
function layerIds(p: Params): string[] | undefined {
  if (p.ids !== undefined && !Array.isArray(p.ids)) return undefined
  const ids: unknown[] = [...(p.ids as unknown[] | undefined ?? []), ...(p.id === undefined ? [] : [p.id])]
  return ids.every(layerId) ? [...new Set(ids.map(String))] : undefined
}

/**
 * The steps of a batch. "broken" when one of them is not a command with its parameters, or there are more than are
 * looked at: then neither their count nor their place is said, only the general words.
 */
function batch(p: Params): { command: string; params: Params }[] | "broken" | undefined {
  if (!Array.isArray(p.commands) || p.commands.length === 0) return undefined
  if (p.commands.length > MAX_LIST) return "broken"
  const steps: { command: string; params: Params }[] = []
  for (const step of p.commands as unknown[]) {
    const { command, params } = object(step)
    if (typeof command !== "string" || !command || params !== undefined && (typeof params !== "object" || params === null || Array.isArray(params))) return "broken"
    steps.push({ command, params: object(params) })
  }
  return steps
}
const someChanges = (p: Params) => (p.commands as unknown[]).length > 1 ? "several changes" : "a change"

function figCall(tool: string, p: Params): string | undefined {
  if (tool === "node.create") {
    const kind = typeof p.type === "string" && Object.hasOwn(FIG_KINDS, p.type) ? FIG_KINDS[p.type] : undefined
    // A text layer is often named after its text.
    const name = p.type === "text" ? undefined : nameOf(p.name)
    return kind && `${kind}${name ? ` “${name}”` : ""}`
  }
  if (tool === "command.batch") {
    const steps = batch(p)
    if (steps === "broken") return someChanges(p)
    if (!steps || steps.length < 2) return undefined
    const ids = steps.map(step => layerIds(step.params))
    const layers = ids.includes(undefined) ? 0 : new Set(ids.flat()).size
    return `${steps.length} changes${layers ? ` to ${counted("layer", layers)}` : ""}`
  }
  const layers = layerIds(p)?.length ?? 0
  if (layers < 2) return undefined
  if (tool === "node.set" || tool === "edit.delete") return counted("layer", layers)
  return tool === "layout.add" ? `auto layout to ${counted("layer", layers)}` : tool === "component.create" ? `a component from ${counted("layer", layers)}` : undefined
}

// --- Presentation ---
const ON_SLIDE = new Set(["text.set", "slide.notes", "insert.picture"])
function deckCall(tool: string, p: Params, what: string): string | undefined {
  if (tool === "command.batch") {
    const steps = batch(p)
    if (steps === "broken") return someChanges(p)
    if (!steps) return undefined
    // A step that adds, moves or deletes a slide renumbers those after it.
    const slides = steps.every(step => ON_SLIDE.has(step.command)) ? numbered("slide", steps.map(step => step.params.slide)) : undefined
    return slides ? `${steps.length === 1 ? "one thing" : `${steps.length} changes`} on ${slides}` : steps.length > 1 ? `${steps.length} changes` : undefined
  }
  if (tool === "slide.new") return whole(p.at) ? `a slide as slide ${p.at}` : undefined
  if (!whole(p.slide)) return undefined
  if (ON_SLIDE.has(tool)) return `${what} on slide ${p.slide}`
  if (tool === "slide.hide") return `whether slide ${p.slide} is hidden`
  if (tool === "slide.move") return `slide ${p.slide}${whole(p.to) ? ` to place ${p.to}` : ""}`
  return tool === "slide.duplicate" || tool === "slide.delete" ? `slide ${p.slide}` : undefined
}

/** What a call changes, with its place: "cells Sales!B2:D9". Undefined when the call names none. `what` is the tool's general word. */
export function craftCallPlace(app: string, tool: string, call: unknown, what: string): string | undefined {
  const params = object(call)
  switch (app) {
    case "gridcraft": return sheetCall(tool, params)
    case "wordcraft": return wordCall(tool, params, what)
    case "pdfcraft": return pdfCall(tool, params, what)
    case "cadcraft": return cadCall(tool, params, what)
    case "figcraft": return figCall(tool, params)
    case "deckcraft": return deckCall(tool, params, what)
  }
  return undefined
}

const PLACE_KEYS = ["page", "slide", "to", "at", "paragraph", "line", "after", "range", "cell", "sheet", "cols", "rows", "layer", "name", "table", "from", "type", "id"]
/** Only what says a place: the text, values and files of a call are not kept beside the document. */
export function craftPlaceParams(params: unknown): Params {
  const p = object(params), out: Params = {}
  for (const key of PLACE_KEYS) {
    const value = p[key]
    if (typeof value === "number" || typeof value === "string" && value.length <= MAX_LIST) out[key] = value
  }
  for (const key of ["pages", "handles", "ids"]) {
    // One that is not a page or an object leaves their number unknown, so none is kept.
    if (Array.isArray(p[key]) && p[key].every(layerId)) out[key] = p[key]
  }
  const short = (value: unknown) => typeof value === "string" ? value.slice(0, MAX_LIST) : undefined
  // One more than is looked at still says that there are too many.
  if (Array.isArray(p.sheets)) out.sheets = p.sheets.slice(0, MAX_LIST + 1).map(entry => { const { sheet, name } = object(entry); return { sheet: short(sheet), name: short(name) } })
  if (Array.isArray(p.commands)) out.commands = p.commands.slice(0, MAX_LIST + 1).map(step => {
    const { command, params: own } = object(step), { slide, id, ids } = object(own)
    // What is not a command stays recognisable as such, without its content.
    if (typeof command !== "string" || own !== undefined && object(own) !== own) return { command: null }
    return { command: short(command), params: { slide: whole(slide) ? slide : undefined, id: id === undefined || layerId(id) ? id : null, ids: ids === undefined || Array.isArray(ids) && ids.every(layerId) ? ids : null } }
  })
  return out
}

// --- A saved version ---
// 'It''s, a name'!A1:B2 or A1:B2; a comma inside the quotes belongs to the name.
const ADDRESS = /(?:'((?:[^']|'')+)'!)?([^,'!]+)(?:,|$)/y
const RANGES_NAMED = 2

function addresses(target: string): { sheet?: string; area: string }[] | undefined {
  const out: { sheet?: string; area: string }[] = []
  ADDRESS.lastIndex = 0
  while (ADDRESS.lastIndex < target.length) {
    const found = ADDRESS.exec(target)
    if (!found || /[\x00-\x1f\x7f]/.test(found[0])) return undefined
    const sheet = found[1] && nameOf(found[1].replaceAll("''", "'"))
    // As for a call: cells of a sheet that can't be said must not stand as if they were on the open one.
    if (found[1] && !sheet) return undefined
    out.push({ ...(sheet && { sheet }), area: found[2] })
  }
  return out.length ? out : undefined
}

function sheetSaved(event: Pick<CraftAgentVersionEvent, "changes">): string | undefined {
  // A change of the whole workbook names each range by itself, and first whether addresses moved.
  const ranges = event.changes.filter(change => change.kind === "range")
  const change = ranges.length ? { kind: "cells", target: ranges.map(range => range.target ?? "!").join(","), count: ranges.reduce((sum, range) => sum + (range.count ?? 0), 0) }
    : event.changes.length === 1 ? event.changes[0] : undefined
  const found = change?.target ? addresses(change.target) : undefined
  if (!change || !found) return undefined
  const cells = change.kind === "cells"
  if (cells ? !found.every(a => CELLS.test(a.area)) : !found[0].sheet) return undefined
  // A chart or a new sheet is reported with a cell that is not its place: only its sheet is named.
  if (!cells) return change.kind === "lines" && LINES.test(found[0].area) ? ` in ${at(found[0])}` : ` on ${found[0].sheet}`
  const more = found.length - RANGES_NAMED
  // The server names a bounded number of ranges; the count of cells is the whole change.
  const whole = !event.changes.some(other => other.kind === "truncated")
  const count = more > 0 && change.count && whole ? ` (${change.count} cells in all)` : ""
  return ` in ${found.slice(0, RANGES_NAMED).map(at).join(", ")}${more > 0 ? " and more" : ""}${count}`
}

/** The cells the server says an agent works in now: "cells Data!B1:B50", "cells Data!B8, Data!D5 and more". */
export function craftCellsPlace(ranges: readonly { sheet: string; a1: string }[], truncated = false): string | undefined {
  const cells = ranges.map(range => address(range.a1, range.sheet, CELLS))
  if (cells.length === 0 || cells.some(cell => !cell?.sheet)) return undefined
  const named = [...new Set(cells.map(cell => at(cell!)))]
  return `${named.length === 1 && !truncated && !named[0].includes(":") ? "cell" : "cells"} ${named.slice(0, RANGES_NAMED).join(", ")}${truncated || named.length > RANGES_NAMED ? " and more" : ""}`
}

/** The numbers after "page:" or "slide:" of every change, when each has one. */
function targets(event: Pick<CraftAgentVersionEvent, "changes">, of: "page" | "slide"): string | undefined {
  const pattern = new RegExp(`^${of}:([1-9][0-9]{0,6})(?: [a-z_]+)?$`)
  return numbered(of, event.changes.map(change => Number(pattern.exec(change.target ?? "")?.[1])))
}

/** What a saved version changed, counted or named by the server: "2 objects", "layer A-DOOR". Only a drawing and a design have it. */
export function craftSavedWhat({ app, tool, changes }: Pick<CraftAgentVersionEvent, "app" | "tool" | "changes">): string | undefined {
  if (app === "figcraft") {
    if (tool === "command.batch" || changes.length !== 1 || !/^node:[0-9]+(,node:[0-9]+)*$/.test(changes[0].target ?? "")) return undefined
    return figCall(tool, { ids: changes[0].target!.split(",") })
  }
  if (app !== "cadcraft") return undefined
  if (tool === "layer.new" || tool === "layer.set") {
    const layers = changes.flatMap(change => change.kind === "table_record" && change.target?.startsWith("LAYER/") ? [change.target.slice(6)] : [])
    return layers.length === 1 ? cadCall(tool, { name: layers[0] }, "") : undefined
  }
  // Past the server's limit the entries are not all of them.
  if (changes.some(change => change.kind === "entities")) return undefined
  const handles = changes.filter(change => /^entity(_added|_removed)?$/.test(change.kind))
  if (tool === "laymch") return handles.length ? `${counted("object", handles.length)} to another layer` : undefined
  return ON_OBJECTS.has(tool) || tool === "properties.set" ? cadCall(tool, { handles }, "") : undefined
}

/** Where a saved version changed the document, to follow what was done: " in Sales!B2:D9". Undefined when the server does not say. */
export function craftSavedPlace(event: Pick<CraftAgentVersionEvent, "app" | "tool" | "changes">): string | undefined {
  switch (event.app) {
    case "gridcraft": return sheetSaved(event)
    case "wordcraft": {
      const index = event.changes.length === 1 ? /^p:(0|[1-9][0-9]{0,6})$/.exec(event.changes[0].target ?? "")?.[1] : undefined
      return index === undefined ? undefined : ` (block ${Number(index) + 1})`
    }
    case "pdfcraft": { const pages = targets(event, "page"); return pages && ` on ${pages}` }
    case "deckcraft": {
      const slides = event.changes.every(change => ON_SLIDE.has(change.kind)) ? targets(event, "slide") : undefined
      return slides && ` on ${slides}`
    }
  }
  return undefined
}
