import { unpackBoundedWorkbook, unpackConflictWorkbook, workbookRefusal, XLSX_LIMITS } from "@/components/features/chat/artifact/xlsx-archive"
import { inspectWorkbookXml } from "@/components/features/chat/artifact/xlsx-xml"
import { NATIVE_EXECUTE_MAX_BYTES, NATIVE_EXECUTE_MAX_COMMANDS, type NativeExecuteCommand } from "@/lib/mooring/native-editor-port"
import type { SheetRange } from "@/lib/mooring/sheet-realtime"

/**
 * A realtime Sheet's overlap (A2): the agent changed cells the person had also changed, the server kept the
 * agent's values and this browser archived the person's workbook first. Compare reads the cells of both
 * workbooks here, in the page; cell contents never go to the server's logs. Choosing the person's value puts
 * it back into the open editor as an ordinary unsaved change, which the next save checks against the head.
 */

/** At most this many cells are compared; a larger overlap is offered as a download of the person's copy. */
export const SHEET_CONFLICT_CELL_LIMIT = 200

export interface ConflictCell { sheet: string; cell: string }
/**
 * One side's cell, read in three states. `{ text, input? }`: a value (`text` as shown, `input` as typed to put it
 * back, "=…" for a formula; no `input`: not restorable exactly). `null`: proven empty, the cell is absent (or has
 * no content) in a fully read sheet part. `UNKNOWN`: this page could not read it; never taken as empty.
 */
export const UNKNOWN = "unknown" as const
export type ConflictValue = { text: string; input?: string } | null | typeof UNKNOWN
export interface ConflictRow extends ConflictCell { before?: ConflictValue; mine: ConflictValue; agent: ConflictValue }
export type ConflictChoice = "mine" | "agent"

const A1 = /^\$?([A-Z]{1,3})\$?([1-9][0-9]{0,6})$/
function columnNumber(letters: string): number { let n = 0; for (const c of letters) n = n * 26 + c.charCodeAt(0) - 64; return n }
function columnName(column: number): string { let out = ""; for (let n = column; n > 0; n = Math.floor((n - 1) / 26)) out = String.fromCharCode(65 + (n - 1) % 26) + out; return out }

/** The cells of the overlap ranges, in order, without duplicates; undefined past `limit` cells. */
export function conflictCells(ranges: readonly SheetRange[], limit = SHEET_CONFLICT_CELL_LIMIT): ConflictCell[] | undefined {
  const out: ConflictCell[] = [], seen = new Set<string>()
  for (const range of ranges) {
    const [from, to = from] = range.a1.split(":")
    const a = A1.exec(from), b = A1.exec(to)
    if (!a || !b) return undefined
    const c1 = columnNumber(a[1]), c2 = columnNumber(b[1]), r1 = Number(a[2]), r2 = Number(b[2])
    if ((Math.abs(c2 - c1) + 1) * (Math.abs(r2 - r1) + 1) > limit) return undefined
    for (let row = Math.min(r1, r2); row <= Math.max(r1, r2); row++) {
      for (let column = Math.min(c1, c2); column <= Math.max(c1, c2); column++) {
        const cell = `${columnName(column)}${row}`, key = cellKey({ sheet: range.sheet, cell })
        if (seen.has(key)) continue
        seen.add(key)
        if (out.length >= limit) return undefined
        out.push({ sheet: range.sheet, cell })
      }
    }
  }
  return out
}

export const cellKey = (c: ConflictCell) => `${c.sheet}\u0000${c.cell}`
/** 'Sheet name'!B2, as the editor's commands name a cell. */
export const qualifiedCell = (c: ConflictCell) => `'${c.sheet.replace(/'/g, "''")}'!${c.cell}`

/** The workbook's own id of each sheet, by name: a renamed sheet keeps its id, a new one with the old name has another. */
export function readSheetIds(bytes: Uint8Array): Map<string, string> {
  const files = unpackConflictWorkbook(bytes, new Set(["xl/workbook.xml"]), XLSX_LIMITS.expandedBytes), workbook = files.get("xl/workbook.xml")
  if (!workbook || files.cut?.has("xl/workbook.xml")) throw workbookRefusal("Workbook is missing a required part.")
  const ids = new Map<string, string>()
  inspectWorkbookXml(workbook, { nodes: 0 }, { open(name, attrs, stack) {
    if (name === "sheet" && stack.at(-2) === "sheets" && attrs.name && attrs.sheetId) ids.set(attrs.name, attrs.sheetId)
  } })
  return ids
}

const REL = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
// Typed into a cell, these would not come back as the same text (a number, a date, a formula, TRUE).
const AMBIGUOUS_TEXT = /^\s*$|^[=+\-@']|^[\d.,\s%$€£¥()/:-]+$|^(true|false)$/i

/**
 * The values of `cells` in a workbook file, read in this page (bounded, no macros, no external links). Every
 * cell asked for is in the result: a value, null only when the cell is provably absent from a fully read sheet
 * part, UNKNOWN when it could not be read (sheet or part missing, a cell type, shared formula copy or rich text
 * this reader does not cover). A part it needs that is over the size limit or cannot be read whole throws: the
 * caller then offers only the download of the person's copy.
 *
 * TODO(gridcraft): this TS reader covers a narrow part of XLSX on purpose. Reading cell values for Compare
 * belongs in GridCraft, which loads the workbook anyway; move it there and drop this reader.
 */
export function readConflictValues(bytes: Uint8Array, cells: readonly ConflictCell[]): Map<string, ConflictValue> {
  const large = bytes.byteLength > XLSX_LIMITS.compressedBytes
  // The ZIP can put all worksheets before the sheet names. For a large
  // package, resolve the names first, then inflate only the requested sheets.
  let files = large ? unpackConflictWorkbook(bytes, new Set(["xl/workbook.xml", "xl/_rels/workbook.xml.rels"]), XLSX_LIMITS.expandedBytes) : unpackBoundedWorkbook(bytes)
  // A part cut at the size limit (or a node budget reached in it) is not read whole: nothing in it proves a cell empty.
  const part = (path: string) => { if (files.cut?.has(path)) throw workbookRefusal("A workbook part is too large to compare here."); return files.get(path) }
  const relations = new Map<string, string>()
  const rels = part("xl/_rels/workbook.xml.rels")
  if (rels) inspectWorkbookXml(rels, { nodes: 0 }, { open(name, attrs) {
    if (name !== "Relationship" || !attrs.Id || !attrs.Target || attrs.TargetMode?.toLowerCase() === "external") return
    const target = attrs.Target.startsWith("/") ? attrs.Target.slice(1) : `xl/${attrs.Target}`
    if (!target.split("/").some(p => p === ".." || p === ".")) relations.set(attrs.Id, attrs.Type === `${REL}/sharedStrings` ? "shared:" + target : target)
  } })
  const workbook = part("xl/workbook.xml")
  if (!workbook) throw workbookRefusal("Workbook is missing a required part.")
  const sheets = new Map<string, string>()
  inspectWorkbookXml(workbook, { nodes: 0 }, { open(name, attrs, stack) {
    if (name !== "sheet" || stack.at(-2) !== "sheets" || !attrs.name) return
    const target = relations.get(attrs.id ?? "")
    if (target) sheets.set(attrs.name, target)
  } })
  const sharedPath = [...relations.values()].find(v => v.startsWith("shared:"))?.slice(7) ?? "xl/sharedStrings.xml"
  if (large) {
    const parts = new Set([sharedPath])
    for (const cell of cells) {
      const path = sheets.get(cell.sheet)
      if (path) parts.add(path)
    }
    const used = (rels?.byteLength ?? 0) + workbook.byteLength
    files = unpackConflictWorkbook(bytes, parts, XLSX_LIMITS.expandedBytes - used)
  }
  // undefined: a rich-text string (runs), which typing back as plain text would not restore.
  const strings: (string | undefined)[] = []
  const shared = part(sharedPath)
  if (shared) {
    let value: string | null = null, rich = false
    inspectWorkbookXml(shared, { nodes: 0 }, {
      open(name, _attrs, stack) { if (name === "si") { value = ""; rich = false } else if (name === "r" && stack.at(-2) === "si") rich = true },
      text(text, stack) { if (value !== null && stack.at(-1) === "t" && !stack.includes("rPh")) value += text },
      close(name) { if (name === "si" && value !== null) { strings.push(rich ? undefined : value); value = null } },
    })
  }
  const out = new Map<string, ConflictValue>()
  const wanted = new Map<string, Set<string>>()
  for (const c of cells) { out.set(cellKey(c), UNKNOWN); const set = wanted.get(c.sheet) ?? new Set<string>(); set.add(c.cell); wanted.set(c.sheet, set) }
  for (const [sheet, addresses] of wanted) {
    const path = sheets.get(sheet), xml = path ? part(path) : undefined
    // A sheet or part not found proves nothing about its cells: they stay UNKNOWN.
    if (!xml) continue
    const found = new Map<string, ConflictValue>()
    let at: ReadCell | null = null
    inspectWorkbookXml(xml, { nodes: 0 }, {
      open(name, attrs, stack) {
        // A cell without its address would need positions counted: not covered here, nothing is proven.
        if (name === "c" && !attrs.r) throw workbookRefusal("Workbook sheet cells have no addresses.")
        if (name === "c") {
          const cell = attrs.r.replace(/\$/g, "")
          at = addresses.has(cell) ? { cell, type: attrs.t ?? "n", shared: false, value: "", inline: "", rich: false, content: false, inValue: false, inFormula: false, inInline: false } : null
        } else if (at && name === "f") { at.content = true; at.inFormula = true; at.formula = ""; at.shared = attrs.t === "shared" }
        else if (at && name === "v") { at.content = true; at.inValue = true }
        else if (at && name === "is") { at.content = true; at.inInline = true }
        else if (at && at.inInline && name === "r" && stack.at(-2) === "is") at.rich = true
      },
      text(text, stack) {
        if (!at) return
        if (at.inFormula) at.formula += text
        else if (at.inValue) at.value += text
        else if (at.inInline && stack.at(-1) === "t" && !stack.includes("rPh")) at.inline += text
      },
      close(name) {
        if (!at) return
        if (name === "f") at.inFormula = false
        else if (name === "v") at.inValue = false
        else if (name === "is") at.inInline = false
        else if (name === "c") { found.set(at.cell, cellValue(at, strings)); at = null }
      },
    })
    // The part was read whole: a cell not in it is empty.
    for (const cell of addresses) out.set(cellKey({ sheet, cell }), found.has(cell) ? found.get(cell)! : null)
  }
  return out
}

interface ReadCell { cell: string; type: string; formula?: string; shared: boolean; value: string; inline: string; rich: boolean; content: boolean; inValue: boolean; inFormula: boolean; inInline: boolean }

function cellValue(c: ReadCell, strings: readonly (string | undefined)[]): ConflictValue {
  // A cell element with no value, formula or inline string holds nothing (a styled blank cell).
  if (!c.content) return null
  // A shared formula's later cells name only its group: the formula is not in the cell itself.
  if (c.formula !== undefined && !c.formula) return UNKNOWN
  let result: string
  if (c.type === "s") {
    const index = /^\d+$/.test(c.value.trim()) ? Number(c.value) : -1
    const text = strings[index]
    if (text === undefined) return UNKNOWN
    result = text
  } else if (c.type === "inlineStr") {
    if (c.rich) return UNKNOWN
    result = c.inline
  } else if (c.type === "b") {
    if (c.value !== "0" && c.value !== "1") return UNKNOWN
    result = c.value === "1" ? "TRUE" : "FALSE"
  } else if (c.type === "n" || c.type === "str" || c.type === "e") result = c.value
  else return UNKNOWN
  if (c.formula !== undefined) return { text: result ? `=${c.formula} → ${result}` : `=${c.formula}`, input: `=${c.formula}` }
  // A cell that is there but reads as nothing is not proven empty.
  if (!result) return UNKNOWN
  if (c.type === "e") return { text: result }
  if (c.type === "s" || c.type === "inlineStr" || c.type === "str") return AMBIGUOUS_TEXT.test(result) ? { text: result } : { text: result, input: result }
  return { text: result, input: result }
}

/** Whether a row's chosen value can go back into the editor (the agent's value is already in the Sheet). */
export function restorable(row: ConflictRow): boolean {
  // Either side unread: nothing is written for this cell, least of all a clear.
  if (row.mine === UNKNOWN || row.agent === UNKNOWN) return false
  return row.mine === null || row.mine.input !== undefined
}
/** Whether a row could not be read on either side. */
export const unread = (row: ConflictRow) => row.mine === UNKNOWN || row.agent === UNKNOWN
export function sameValue(a: ConflictValue | undefined, b: ConflictValue | undefined): boolean {
  if (a === UNKNOWN || b === UNKNOWN || a === undefined || b === undefined) return false
  return (a?.text ?? null) === (b?.text ?? null)
}

/** The editor commands that put the person's chosen values back, in batches the editor takes in one step each. */
export function conflictCommands(rows: readonly ConflictRow[], choices: ReadonlyMap<string, ConflictChoice>): NativeExecuteCommand[][] {
  const commands: NativeExecuteCommand[] = []
  for (const row of rows) {
    if (choices.get(cellKey(row)) !== "mine" || sameValue(row.mine, row.agent) || !restorable(row)) continue
    const mine = row.mine
    if (mine === UNKNOWN) continue
    commands.push(mine === null
      // The editor takes a person's own change only as typed input; edit.clearContents is for an agent's log.
      ? { command: "cell.set", params: { cell: qualifiedCell(row), input: "" } }
      : { command: "cell.set", params: { cell: qualifiedCell(row), input: mine.input! } })
  }
  const batches: NativeExecuteCommand[][] = []
  let batch: NativeExecuteCommand[] = [], size = 2
  for (const command of commands) {
    const bytes = new TextEncoder().encode(JSON.stringify({ command: command.command, params: command.params })).length + 1
    if (batch.length && (batch.length >= NATIVE_EXECUTE_MAX_COMMANDS || size + bytes > NATIVE_EXECUTE_MAX_BYTES)) { batches.push(batch); batch = []; size = 2 }
    batch.push(command); size += bytes
  }
  if (batch.length) batches.push(batch)
  return batches
}
