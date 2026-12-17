import { unpackBoundedWorkbook, workbookRefusal } from "@/components/features/chat/artifact/xlsx-archive"
import { inspectWorkbookXml, StopReading, trimPartialUtf8 } from "@/components/features/chat/artifact/xlsx-xml"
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
/** One side's cell: `text` as shown, `input` as typed to put it back ("=…" for a formula); undefined: not restorable exactly. Null: empty. */
export type ConflictValue = { text: string; input?: string } | null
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

const REL = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
// Typed into a cell, these would not come back as the same text (a number, a date, a formula, TRUE).
const AMBIGUOUS_TEXT = /^\s*$|^[=+\-@']|^[\d.,\s%$€£¥()/:-]+$|^(true|false)$/i

/**
 * The values of `cells` in a workbook file, read in this page (bounded, no macros, no external links).
 * A cell not in the file is empty (null); a sheet not found leaves its cells undefined.
 */
export function readConflictValues(bytes: Uint8Array, cells: readonly ConflictCell[]): Map<string, ConflictValue> {
  const files = unpackBoundedWorkbook(bytes), cut = files.cut ?? new Set<string>()
  const part = (path: string) => { const b = files.get(path); return b && cut.has(path) ? trimPartialUtf8(b) : b }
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
  const strings: string[] = []
  const shared = part(sharedPath)
  if (shared) {
    let value: string | null = null
    try {
      inspectWorkbookXml(shared, { nodes: 0 }, {
        open(name) { if (name === "si") value = "" },
        text(text, stack) { if (value !== null && stack.at(-1) === "t" && !stack.includes("rPh")) value += text },
        close(name) { if (name === "si" && value !== null) { strings.push(value); value = null } },
      })
    } catch (error) { if (!(error instanceof StopReading)) throw error }
  }
  const out = new Map<string, ConflictValue>()
  const wanted = new Map<string, Set<string>>()
  for (const c of cells) { const set = wanted.get(c.sheet) ?? new Set<string>(); set.add(c.cell); wanted.set(c.sheet, set) }
  for (const [sheet, addresses] of wanted) {
    const path = sheets.get(sheet), xml = path ? part(path) : undefined
    if (!xml) continue
    for (const cell of addresses) out.set(cellKey({ sheet, cell }), null)
    let at: { cell: string; type: string; formula?: string; shared: boolean; value: string; inline: string; inValue: boolean; inFormula: boolean; inInline: boolean } | null = null
    try {
      inspectWorkbookXml(xml, { nodes: 0 }, {
        open(name, attrs) {
          if (name === "c") {
            const cell = (attrs.r ?? "").replace(/\$/g, "")
            at = addresses.has(cell) ? { cell, type: attrs.t ?? "n", shared: false, value: "", inline: "", inValue: false, inFormula: false, inInline: false } : null
          } else if (at && name === "f") { at.inFormula = true; at.formula = ""; at.shared = attrs.t === "shared" }
          else if (at && name === "v") at.inValue = true
          else if (at && name === "is") at.inInline = true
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
          else if (name === "c") { out.set(cellKey({ sheet, cell: at.cell }), cellValue(at, strings)); at = null }
        },
      })
    } catch (error) { if (!(error instanceof StopReading)) throw error }
  }
  return out
}

function cellValue(c: { type: string; formula?: string; shared: boolean; value: string; inline: string }, strings: string[]): ConflictValue {
  const result = c.type === "s" ? strings[Number(c.value)] ?? "" : c.type === "inlineStr" ? c.inline : c.type === "b" ? (c.value === "1" ? "TRUE" : "FALSE") : c.value
  if (c.formula !== undefined) {
    // A shared formula's later cells name only its group: the text to type is not in the cell itself.
    if (!c.formula) return { text: result ? `(formula) ${result}` : "(formula)" }
    return { text: result ? `=${c.formula} → ${result}` : `=${c.formula}`, input: `=${c.formula}` }
  }
  if (c.type === "s" || c.type === "inlineStr" || c.type === "str") {
    if (!result) return null
    return AMBIGUOUS_TEXT.test(result) ? { text: result } : { text: result, input: result }
  }
  if (c.type === "e") return { text: result }
  return result === "" ? null : { text: result, input: result }
}

/** Whether a row's chosen value can go back into the editor (the agent's value is already in the Sheet). */
export function restorable(row: ConflictRow): boolean { return row.mine === null || row.mine.input !== undefined }
export function sameValue(a: ConflictValue | undefined, b: ConflictValue | undefined): boolean { return (a?.text ?? null) === (b?.text ?? null) }

/** The editor commands that put the person's chosen values back, in batches the editor takes in one step each. */
export function conflictCommands(rows: readonly ConflictRow[], choices: ReadonlyMap<string, ConflictChoice>): NativeExecuteCommand[][] {
  const commands: NativeExecuteCommand[] = []
  for (const row of rows) {
    if (choices.get(cellKey(row)) !== "mine" || sameValue(row.mine, row.agent) || !restorable(row)) continue
    commands.push(row.mine === null
      ? { command: "edit.clearContents", params: { range: qualifiedCell(row) } }
      : { command: "cell.set", params: { cell: qualifiedCell(row), input: row.mine.input! } })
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
