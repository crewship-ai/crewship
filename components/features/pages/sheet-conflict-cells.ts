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
/** `kind`: what the file stores. The text 1E3 and the number 1000 are never the same value. */
export type ConflictValue = { text: string; input?: string; kind?: "number" | "text" | "boolean" | "error" | "formula" } | null | typeof UNKNOWN
/** What a cell's format makes of a number typed into it: a hundredth, a text, or the number. */
export type CellEntry = "percent" | "text" | "plain"
/** `entry`: of the cell a value would go into, in the open Sheet; UNKNOWN when its format was not read. */
export interface ConflictRow extends ConflictCell { before?: ConflictValue; mine: ConflictValue; agent: ConflictValue; entry?: CellEntry | typeof UNKNOWN }
/** Cells as read from a file. A cell whose format was not read is missing in `entry`. */
export interface ConflictCells { values: Map<string, ConflictValue>; entry: Map<string, CellEntry> }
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
const AMBIGUOUS_TEXT = /^\s*$|^[=+\-@'#]|^[\d.,\s%$€£¥()/:-]+$|^(true|false)$/i
// More of what the engine reads as a number: 1E3, 12:30 PM, 3-Feb, January 5, 2026.
const NUMBER_LIKE_TEXT = /^\s*[\d.,]+E[+-]?\d+\s*%?\s*$|^\s*[\d:.\s]+[ap]\.?m?\.?\s*$|^(?=.*\d)[\d\s\-/.,]*(jan(uary)?|feb(ruary)?|mar(ch)?|apr(il)?|may|june?|july?|aug(ust)?|sept?(ember)?|oct(ober)?|nov(ember)?|dec(ember)?)[\d\s\-/.,:]*$/i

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
export const readConflictValues = (bytes: Uint8Array, cells: readonly ConflictCell[]): Map<string, ConflictValue> => readConflictCells(bytes, cells).values

/** `readConflictValues` with the one thing of a cell's format that changes what typing a number into it means. */
export function readConflictCells(bytes: Uint8Array, cells: readonly ConflictCell[]): ConflictCells {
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
    if (!target.split("/").some(p => p === ".." || p === ".")) relations.set(attrs.Id, attrs.Type === `${REL}/sharedStrings` ? "shared:" + target : attrs.Type === `${REL}/styles` ? "styles:" + target : target)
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
  const stylesPath = [...relations.values()].find(v => v.startsWith("styles:"))?.slice(7) ?? "xl/styles.xml"
  if (large) {
    const parts = new Set([sharedPath, stylesPath])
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
  const entryOf = cellEntries(files.cut?.has(stylesPath) ? undefined : files.get(stylesPath))
  const entry = new Map<string, CellEntry>()
  const out = new Map<string, ConflictValue>()
  const wanted = new Map<string, Set<string>>()
  for (const c of cells) { out.set(cellKey(c), UNKNOWN); const set = wanted.get(c.sheet) ?? new Set<string>(); set.add(c.cell); wanted.set(c.sheet, set) }
  for (const [sheet, addresses] of wanted) {
    const path = sheets.get(sheet), xml = path ? part(path) : undefined
    // A sheet or part not found proves nothing about its cells: they stay UNKNOWN.
    if (!xml) continue
    const found = new Map<string, ConflictValue>()
    // A cell's format is its own, else its row's, else its column's.
    const styled = new Map<string, string>(), rows = new Map<string, string>(), columns: { min: number; max: number; style: string }[] = []
    let at: ReadCell | null = null
    inspectWorkbookXml(xml, { nodes: 0 }, {
      open(name, attrs, stack) {
        // A cell without its address would need positions counted: not covered here, nothing is proven.
        if (name === "c" && !attrs.r) throw workbookRefusal("Workbook sheet cells have no addresses.")
        if (name === "c") {
          const cell = attrs.r.replace(/\$/g, "")
          if (addresses.has(cell)) styled.set(cell, attrs.s ?? "0")
          at = addresses.has(cell) ? { cell, type: attrs.t ?? "n", shared: false, value: "", inline: "", rich: false, content: false, inValue: false, inFormula: false, inInline: false } : null
        } else if (name === "row") { if (attrs.r && attrs.s && (attrs.customFormat === "1" || attrs.customFormat === "true")) rows.set(attrs.r, attrs.s) }
        else if (name === "col") { if (attrs.style) columns.push({ min: Number(attrs.min), max: Number(attrs.max), style: attrs.style }) }
        else if (at && name === "f") { at.content = true; at.inFormula = true; at.formula = ""; at.shared = attrs.t === "shared" }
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
    for (const cell of addresses) {
      const [, letters, row] = A1.exec(cell) ?? [], column = letters ? columnNumber(letters) : 0
      const known = entryOf(styled.get(cell) ?? rows.get(row ?? "") ?? columns.find(c => column >= c.min && column <= c.max)?.style ?? "0")
      if (known) entry.set(cellKey({ sheet, cell }), known)
    }
  }
  return { values: out, entry }
}

/** Says of a cell format, by its number, what it makes of a typed number; undefined when the styles don't tell. */
function cellEntries(styles: Uint8Array | undefined): (style: string) => CellEntry | undefined {
  // Without styles every cell has the plain format, unless it names one.
  if (!styles) return style => style === "0" ? "plain" : undefined
  const codes = new Map<string, string>(), formats: string[] = []
  try {
    inspectWorkbookXml(styles, { nodes: 0 }, { open(name, attrs, stack) {
      if (name === "numFmt" && stack.at(-2) === "numFmts" && attrs.numFmtId) codes.set(attrs.numFmtId, attrs.formatCode ?? "")
      else if (name === "xf" && stack.at(-2) === "cellXfs") formats.push(attrs.numFmtId ?? "0")
    } })
  } catch { return () => undefined }
  return style => {
    const id = formats[Number(style)]
    if (id === undefined) return undefined
    // 9 and 10 are the built-in 0% and 0.00%, 49 is text. What is inside quotes is only shown.
    const code = (codes.get(id) ?? (id === "9" || id === "10" ? "0%" : id === "49" ? "@" : "0")).replace(/"[^"]*"/g, "")
    return code.includes("%") ? "percent" : code.includes("@") && !/[0#?dmyhs]|general/i.test(code) ? "text" : "plain"
  }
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
  if (c.formula !== undefined) return { text: result ? `=${c.formula} → ${result}` : `=${c.formula}`, input: `=${c.formula}`, kind: "formula" }
  // A cell that is there but reads as nothing is not proven empty.
  if (!result) return UNKNOWN
  if (c.type === "e") return { text: result, kind: "error" }
  if (c.type === "s" || c.type === "inlineStr" || c.type === "str") return AMBIGUOUS_TEXT.test(result) || NUMBER_LIKE_TEXT.test(result) ? { text: result, kind: "text" } : { text: result, input: result, kind: "text" }
  return { text: result, input: result, kind: c.type === "b" ? "boolean" : "number" }
}

/** Whether a row's chosen value can go back into the editor (the agent's value is already in the Sheet). */
export function restorable(row: ConflictRow): boolean {
  // Either side unread: nothing is written for this cell, least of all a clear.
  if (row.mine === UNKNOWN || row.agent === UNKNOWN) return false
  return typedInput(row.mine, row.entry) !== undefined
}

const NUMBER = /^[+-]?(\d+\.?\d*|\.\d+)(E[+-]?\d+)?$/i
/** Whether a value is a plain number: what a cell takes depends on its format then. */
export const isNumber = (value: ConflictValue | undefined) => typeof value === "object" && value?.input !== undefined && (value.kind ?? "number") === "number" && NUMBER.test(value.input)

/**
 * What to type into a cell so that it holds exactly `value`; undefined when that can't be done. A number typed into
 * a percent cell means percent: 1.5 becomes 0.015. With an exponent it is taken as it is, to the last digit ("150%"
 * is not: the editor divides, and 133.33333333333333% ends one digit off). A text cell makes text of anything typed.
 */
export function typedInput(value: ConflictValue, entry: CellEntry | typeof UNKNOWN = "plain"): string | undefined {
  if (value === null) return ""
  if (value === UNKNOWN || value.input === undefined) return undefined
  if (entry === "text" && /^=|^(true|false)$/i.test(value.input)) return undefined
  if (entry === "plain" || !isNumber(value)) return value.input
  if (entry !== "percent") return undefined
  return /e/i.test(value.input) ? value.input : `${value.input}E0`
}

/** Whether two cells hold the same. A formula is the same while its text is; its result may follow other cells. */
export function sameContent(a: ConflictValue | undefined, b: ConflictValue | undefined): boolean {
  if (a === undefined || b === undefined || a === UNKNOWN || b === UNKNOWN) return false
  if (a === null || b === null) return a === b
  // A text that reads like the number, the error or TRUE is another value: typing it lost what it was.
  if (a.kind && b.kind && a.kind !== b.kind) return false
  if (isNumber(a) && isNumber(b)) return Number(a.input) === Number(b.input)
  return a.input !== undefined || b.input !== undefined ? a.input === b.input : a.text === b.text
}

// The editor's own answers: it changed nothing.
const REFUSED = new Set(["busy", "invalid", "not_replayable", "open_failed", "stale_base", "too_large"])
// Stands for what a cell holds after a write that went wrong: it equals nothing, so the cell is typed again.
const STALE: ConflictValue = { text: "" }
/** The editor may hold a value nobody typed, and could not be brought back: it must not save. */
export class SheetValuesUnproven extends Error {}

/**
 * Types the person's values into the open editor and reads every one of them back. The caller keeps input and saving
 * stopped meanwhile. `changed`: the editor did not hold what the rows say it does, so nothing was typed. `refused`: it
 * did not take the values exactly and holds what it held before again. Throws SheetValuesUnproven when neither is sure.
 */
export async function putBack(rows: readonly ConflictRow[], editor: {
  execute(batch: NativeExecuteCommand[]): Promise<unknown>
  read(): Promise<ConflictCells>
}): Promise<"done" | "changed" | "refused"> {
  const before = await editor.read()
  if (rows.some(row => !sameContent(row.agent, before.values.get(cellKey(row))) || (row.entry ?? "plain") !== (before.entry.get(cellKey(row)) ?? UNKNOWN))) return "changed"
  const type = async (wanted: readonly ConflictRow[]) => {
    let taken = 0
    try {
      for (const batch of conflictCommands(wanted, new Map(wanted.map(row => [cellKey(row), "mine"])))) { await editor.execute(batch); taken++ }
      const now = await editor.read()
      return { taken, held: wanted.every(row => sameContent(row.mine, now.values.get(cellKey(row)))) }
    } catch (error) { return { taken, held: false, refused: error instanceof Error && REFUSED.has(error.message) } }
  }
  const put = await type(rows)
  if (put.held) return "done"
  if (put.refused && !put.taken) return "refused"
  if ((await type(rows.map(row => ({ ...row, mine: row.agent, agent: STALE })))).held) return "refused"
  throw new SheetValuesUnproven("sheet_values_unproven")
}
/** Whether a row could not be read on either side. */
export const unread = (row: ConflictRow) => row.mine === UNKNOWN || row.agent === UNKNOWN

/** The editor commands that put the person's chosen values back, in batches the editor takes in one step each. */
export function conflictCommands(rows: readonly ConflictRow[], choices: ReadonlyMap<string, ConflictChoice>): NativeExecuteCommand[][] {
  const commands: NativeExecuteCommand[] = []
  for (const row of rows) {
    if (choices.get(cellKey(row)) !== "mine" || sameContent(row.mine, row.agent) || !restorable(row)) continue
    // The editor takes a person's own change only as typed input; edit.clearContents is for an agent's log.
    commands.push({ command: "cell.set", params: { cell: qualifiedCell(row), input: typedInput(row.mine, row.entry)! } })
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
