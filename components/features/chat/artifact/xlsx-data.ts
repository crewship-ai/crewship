import readExcelFile from "read-excel-file/universal"
import { zipSync } from "fflate"
import { unpackBoundedWorkbook, workbookRefusal, workbookSecurity, WorkbookSecurityError, XLSX_LIMITS } from "./xlsx-archive"
import { SHEET_NOT_SHOWN } from "./xlsx-limits"
export { SHEET_NOT_SHOWN } from "./xlsx-limits"
import { decodeWorkbookXml, inspectWorkbookXml, StopReading, trimPartialUtf8, xmlBytes, xmlEscape } from "./xlsx-xml"

/**
 * One sheet as the preview shows it: at most the first windowRows by
 * windowColumns, and the sheet's real extent from the cells that hold a value
 * (never its declared dimension). `partial`: reading stopped inside the window
 * (a limit, a cut part, the time), so the sheet has more than is shown.
 * `error`: nothing of the sheet could be shown; the other sheets still are.
 */
export interface WorkbookSheet {
  name: string
  table: { rows: string[][]; columns: number }
  extent?: { rows: number; columns: number }
  partial?: boolean
  error?: string
}
export interface WorkbookData { sheets: WorkbookSheet[]; formulas: number; missingFormulaResults: number }
const MISSING_FORMULA_RESULT = "[Formula not evaluated: no cached result]"
const NS = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
const REL = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
const PACKAGE_REL = "http://schemas.openxmlformats.org/package/2006/relationships"

function required(files: Map<string, Uint8Array>, path: string): Uint8Array {
  const bytes = files.get(path)
  if (!bytes) throw workbookRefusal("Workbook is missing a required part.")
  return bytes
}
function boundedInteger(value: string, maximum: number): number {
  if (!/^\d+$/.test(value) || !Number.isSafeInteger(Number(value)) || Number(value) > maximum) throw workbookRefusal("Workbook coordinate or style exceeds the preview limits.")
  return Number(value)
}
function relationPath(target: string): string {
  const path = target.startsWith("/") ? target.slice(1) : `xl/${target}`
  if (/[\\\0]/.test(path) || path.split("/").some(part => !part || part === "." || part === "..") || /^[\w+.-]+:/.test(path)) throw workbookSecurity("Workbook contains an unsafe relationship path.")
  return path
}
function coordinate(address: string): { row: number; column: number } {
  const match = /^([A-Z]{1,3})([1-9]\d{0,6})$/.exec(address)
  if (!match) throw workbookRefusal("Workbook cell coordinates are unsupported.")
  const row = boundedInteger(match[2], XLSX_LIMITS.rows)
  let column = 0
  for (const letter of match[1]) column = column * 26 + letter.charCodeAt(0) - 64
  if (column > XLSX_LIMITS.columns) throw workbookRefusal("Workbook cell coordinates exceed the worksheet limits.")
  return { row, column }
}
function columnName(column: number): string {
  let result = ""
  for (let n = column; n > 0; n = Math.floor((n - 1) / 26)) result = String.fromCharCode(65 + (n - 1) % 26) + result
  return result
}
/** A cell's text past the cap is cut, not refused. */
const boundedText = (value: string) => value.length > XLSX_LIMITS.cellCharacters ? `${value.slice(0, XLSX_LIMITS.cellCharacters - 1)}…` : value
const security = (error: unknown) => error instanceof WorkbookSecurityError
const readable = (bytes: Uint8Array, cut: boolean) => cut ? trimPartialUtf8(bytes) : bytes

/** Shared strings up to the cap, or up to where the part was cut or broke; later indexes read as empty. */
function sharedStrings(bytes: Uint8Array | undefined, cut: boolean): string[] {
  if (!bytes) return []
  const strings: string[] = []
  let value: string | null = null
  try {
    inspectWorkbookXml(readable(bytes, cut), { nodes: 0 }, {
      open(name) {
        if (name !== "si") return
        if (value !== null) throw workbookRefusal("Workbook shared strings are malformed.")
        if (strings.length >= XLSX_LIMITS.cells) throw new StopReading("shared strings")
        value = ""
      },
      text(text, stack) { if (value !== null && stack.at(-1) === "t" && !stack.includes("rPh")) value = boundedText(value + text) },
      close(name) { if (name === "si" && value !== null) { strings.push(value); value = null } },
    })
  } catch (error) { if (security(error)) throw error }
  return strings
}

/** Number formats and cell styles, for dates; past a cap or a fault the rest are left out (values show unformatted). */
function normalizeStyles(bytes: Uint8Array | undefined, cut: boolean): Uint8Array | undefined {
  if (!bytes) return undefined
  const formats: string[] = [], base: string[] = [], styles: string[] = []
  try {
    inspectWorkbookXml(readable(bytes, cut), { nodes: 0 }, {
      open(name, attrs, stack) {
        if (name === "numFmt") {
          if (formats.length >= 1024) throw new StopReading("number formats")
          const id = boundedInteger(attrs.numFmtId ?? "", 65_535)
          formats.push(`<numFmt numFmtId="${id}" formatCode="${xmlEscape(attrs.formatCode ?? "")}"/>`)
        }
        if (name === "xf" && (stack.at(-2) === "cellXfs" || stack.at(-2) === "cellStyleXfs")) {
          const group = stack.at(-2) === "cellXfs" ? styles : base
          if (group.length >= 10_000) throw new StopReading("styles")
          const format = attrs.numFmtId === undefined ? "" : ` numFmtId="${boundedInteger(attrs.numFmtId, 65_535)}"`
          const parent = attrs.xfId === undefined ? "" : ` xfId="${boundedInteger(attrs.xfId, 9999)}"`
          group.push(`<xf${format}${parent}/>`)
        }
      },
    })
  } catch (error) { if (security(error)) throw error }
  return xmlBytes(`<styleSheet xmlns="${NS}"><numFmts>${formats.join("")}</numFmts><cellStyleXfs>${base.join("")}</cellStyleXfs><cellXfs>${styles.join("")}</cellXfs></styleSheet>`)
}

/**
 * Cuts a worksheet down to the rows the preview shows before anything parses
 * it. Rows past the window are never parsed into cells: a cheap scan of their
 * row and cell references gives the sheet's real extent, counting only cells
 * that hold something. A part cut short loses its last, unfinished row.
 * What is kept keeps its own XML (and is then parsed and checked in full);
 * what follows the sheet data is dropped.
 */
export function windowSheetXml(bytes: Uint8Array, cut = false): { bytes: Uint8Array; extent: { rows: number; columns: number }; cut: boolean } {
  const xml = decodeWorkbookXml(readable(bytes, cut))
  const root = /<([\w.-]+:)?worksheet[\s>/]/.exec(xml)
  const open = /<([\w.-]+:)?sheetData\b[^>]*?(\/?)>/.exec(xml)
  if (!root || !open || open[2]) {
    if (cut) return { bytes: xmlBytes(`<worksheet xmlns="${NS}"><sheetData/></worksheet>`), extent: { rows: 0, columns: 0 }, cut }
    return { bytes, extent: { rows: 0, columns: 0 }, cut }
  }
  const p = open[1] ?? "", head = open.index + open[0].length
  let end = xml.indexOf(`</${p}sheetData>`, head)
  if (end < 0) {
    if (!cut) throw workbookRefusal("Workbook XML is incomplete.")
    end = xml.length
  }
  const kept: string[] = []
  let previous = 0, extentRow = 0, extentColumn = 0, past = false, from = head
  const q = p.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")
  const rowTag = new RegExp(`<${q}row\\b([^>]*?)(/?)>`, "g")
  const cellTag = new RegExp(`<${q}c\\b([^>]*?)(/?)>`, "g")
  const holdsValue = new RegExp(`<${q}(?:v|t)\\b[^>]*>[^<]`)
  rowTag.lastIndex = head
  // Anything between rows that is not a row is kept, so the full parse below refuses it.
  const between = (to: number) => { const gap = xml.slice(from, to); if (gap.trim() && !past) kept.push(gap) }
  for (let match = rowTag.exec(xml); match && match.index < end; match = rowTag.exec(xml)) {
    between(match.index)
    const r = /\br="(\d+)"/.exec(match[1])
    const number = r ? Number(r[1]) : previous + 1
    // A row past Excel's own limits ends the scan; the full parse refuses it if it is in the window.
    if (!Number.isSafeInteger(number) || number > XLSX_LIMITS.rows) { if (!past && number <= XLSX_LIMITS.windowRows) kept.push(xml.slice(match.index)); break }
    previous = number
    const close = match[2] ? match.index + match[0].length : xml.indexOf(`</${p}row>`, match.index)
    // An unfinished last row in a cut part is dropped.
    if (close < 0 || close > end) { if (cut) break; throw workbookRefusal("Workbook row structure is unsupported.") }
    const stop = match[2] ? close : close + `</${p}row>`.length
    if (!past && number <= XLSX_LIMITS.windowRows) kept.push(xml.slice(match.index, stop))
    else {
      // Past the window: only the references, never the cells.
      past = true
      const content = xml.slice(match.index, stop)
      if (holdsValue.test(content)) {
        extentRow = Math.max(extentRow, number)
        cellTag.lastIndex = 0
        for (let cell = cellTag.exec(content); cell; cell = cellTag.exec(content)) {
          const at = /\br="([A-Z]{1,3})\d+"/.exec(cell[1])
          if (cell[2] || !at) continue
          let column = 0
          for (const letter of at[1]) column = column * 26 + letter.charCodeAt(0) - 64
          if (column <= XLSX_LIMITS.columns) extentColumn = Math.max(extentColumn, column)
        }
      }
    }
    rowTag.lastIndex = from = stop
  }
  if (!cut) between(end)
  const rootName = `${root[1] ?? ""}worksheet`
  return { bytes: xmlBytes(`${xml.slice(0, head)}${kept.join("")}</${p}sheetData></${rootName}>`), extent: { rows: extentRow, columns: extentColumn }, cut }
}

interface Cell { address: string; row: number; column: number; type: string; style?: string; value: string; inline: string; hasValue: boolean; hasInline: boolean; formula: boolean; formulaCharacters: number }
interface WorkbookBudget { cells: number; projectedBytes: number; formulas: number; missing: number; rectangleCells: number; deadline: number }
interface NormalizedSheet { bytes: Uint8Array; rows: number; columns: number; extent: { rows: number; columns: number }; partial: boolean; values: { row: number; column: number; text: string }[] }

/**
 * The window of one sheet as canonical XML for the reader. Every limit is a
 * place to stop: the cells read before it stand, and the sheet says it is
 * partial. Only what must not be read at all (security) is thrown.
 */
function normalizeSheet(source: Uint8Array, cutPart: boolean, strings: string[], budget: WorkbookBudget): NormalizedSheet {
  const windowed = windowSheetXml(source, cutPart), bytes = windowed.bytes
  const rows: string[] = [], cells: string[] = [], values: NormalizedSheet["values"] = []
  let cell: Cell | null = null, row = 0, previousRow = 0, previousColumn = 0, maxRow = 0, maxColumn = 0, extentRow = windowed.extent.rows, extentColumn = windowed.extent.columns
  let explicitRow = false, hasSheetData = false, partial = windowed.cut
  const inWindow = (r: number, c: number) => r <= XLSX_LIMITS.windowRows && c <= XLSX_LIMITS.windowColumns
  const flushRow = () => { if (cells.length) rows.push(`<row r="${row}">${cells.join("")}</row>`); cells.length = 0; previousRow = row }
  try {
    inspectWorkbookXml(bytes, { nodes: 0 }, {
      open(name, attrs, stack) {
        if (Date.now() > budget.deadline) throw new StopReading("time")
        if (name === "sheetData") {
          if (hasSheetData || stack.length !== 2 || stack[0] !== "worksheet") throw workbookRefusal("Workbook worksheet data is unsupported.")
          hasSheetData = true
        }
        if (name === "row") {
          if (stack.length !== 3 || stack.at(-2) !== "sheetData") throw workbookRefusal("Workbook row structure is unsupported.")
          row = attrs.r === undefined ? previousRow + 1 : boundedInteger(attrs.r, XLSX_LIMITS.rows)
          if (!row || row <= previousRow) throw workbookRefusal("Workbook rows are out of order.")
          explicitRow = attrs.r !== undefined; previousColumn = 0
        }
        if (name === "c") {
          if (stack.length !== 4 || stack.at(-2) !== "row" || stack.at(-3) !== "sheetData" || cell) throw workbookRefusal("Workbook cell structure is unsupported.")
          const address = attrs.r ?? `${columnName(previousColumn + 1)}${row}`
          const position = coordinate(address)
          if (position.row !== row) {
            if (explicitRow || previousColumn || position.row <= previousRow) throw workbookRefusal("Workbook cell and row coordinates disagree.")
            row = position.row
          }
          if (position.column <= previousColumn) throw workbookRefusal("Workbook cells are duplicated or out of order.")
          previousColumn = position.column
          // Only the window is ever allocated as a grid, and only its cells count toward the caps.
          if (inWindow(row, position.column)) {
            const nextRow = Math.max(maxRow, row), nextColumn = Math.max(maxColumn, position.column)
            if (budget.cells + 1 > XLSX_LIMITS.cells || nextRow * nextColumn + budget.rectangleCells > XLSX_LIMITS.cells) throw new StopReading("cells")
            budget.cells++
            maxRow = nextRow; maxColumn = nextColumn
          }
          if (attrs.s !== undefined) boundedInteger(attrs.s, 9999)
          cell = { address, ...position, type: attrs.t ?? "n", style: attrs.s, value: "", inline: "", hasValue: false, hasInline: false, formula: false, formulaCharacters: 0 }
          if (!["n", "s", "str", "inlineStr", "b", "d", "e"].includes(cell.type)) throw workbookRefusal("Workbook cell type is unsupported.")
        }
        if (cell) {
          if (name === "f") cell.formula = true
          if (name === "v") cell.hasValue = true
          if (name === "is") cell.hasInline = true
        }
      },
      text(text, stack) {
        if (!cell) return
        if (stack.at(-1) === "v") cell.value = boundedText(cell.value + text)
        else if (stack.at(-1) === "t" && stack.includes("is") && !stack.includes("rPh")) cell.inline = boundedText(cell.inline + text)
        else if (stack.at(-1) === "f") cell.formulaCharacters += text.length
      },
      close(name, stack) {
        if (name === "c" && cell) {
          let type = cell.type, value = cell.value
          if (cell.formula) {
            budget.formulas++
            if (!cell.hasValue || type !== "str" && !value.trim()) { type = "inlineStr"; value = MISSING_FORMULA_RESULT; budget.missing++ }
          }
          if (type === "s") {
            // A shared string past where they were read shows empty.
            value = /^\d+$/.test(value) ? strings[Number(value)] ?? "" : ""
            type = "inlineStr"
          } else if (type === "inlineStr" && value !== MISSING_FORMULA_RESULT) {
            value = cell.hasInline ? cell.inline : ""
          } else if (type === "str") type = "inlineStr"
          if (type === "d" && !Number.isFinite(Date.parse(value))) { type = "inlineStr"; value = "[Invalid date]" }
          if (type === "n" && value && (!/^[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:[Ee][+-]?\d+)?$/.test(value) || !Number.isFinite(Number(value)))) { type = "inlineStr"; value = "[Invalid number]" }
          // The sheet's real extent: every cell in the window, and past it the cells that hold something.
          const shown = inWindow(cell.row, cell.column)
          if (shown || value !== "") { extentRow = Math.max(extentRow, cell.row); extentColumn = Math.max(extentColumn, cell.column) }
          if (!shown) { cell = null; return }
          const projected = xmlBytes(value).byteLength
          if (budget.projectedBytes + projected > XLSX_LIMITS.projectedTextBytes) throw new StopReading("text")
          budget.projectedBytes += projected
          const style = cell.style === undefined || type === "inlineStr" ? "" : ` s="${cell.style}"`
          const body = type === "inlineStr" ? `<is><t xml:space="preserve">${xmlEscape(value)}</t></is>` : cell.hasValue ? `<v>${xmlEscape(value)}</v>` : ""
          cells.push(`<c r="${cell.address}" t="${type}"${style}>${body}</c>`)
          values.push({ row: cell.row, column: cell.column, text: type === "b" ? value === "1" ? "TRUE" : "FALSE" : value })
          cell = null
        } else if (name === "row" && stack.at(-2) === "sheetData") flushRow()
      },
    })
    if (!hasSheetData) throw workbookRefusal("Workbook worksheet has no cell data part.")
  } catch (error) {
    if (security(error)) throw error
    // Stopped: what was read stands. A sheet with nothing read is the caller's to mark.
    partial = true
    if (cells.length) flushRow()
    if (!rows.length && !(error instanceof StopReading)) throw error
  }
  budget.rectangleCells += maxRow * maxColumn
  return { bytes: xmlBytes(`<worksheet xmlns="${NS}"><sheetData>${rows.join("")}</sheetData></worksheet>`), rows: maxRow, columns: maxColumn, extent: { rows: Math.max(extentRow, maxRow), columns: Math.max(extentColumn, maxColumn) }, partial, values }
}

function rawGrid(sheet: NormalizedSheet): string[][] {
  const grid = Array.from({ length: sheet.rows }, () => Array<string>(sheet.columns).fill(""))
  for (const { row, column, text } of sheet.values) if (row <= sheet.rows && column <= sheet.columns) grid[row - 1][column - 1] = text
  return grid
}

export interface ParseOptions {
  /** Each sheet as soon as it is read, so a slow workbook shows what it has. */
  onSheet?: (sheet: WorkbookSheet, index: number, names: string[]) => void
  /** When the reading stops and returns what it has (ms since the epoch). */
  deadline?: number
}

/** Never pass the original untrusted ZIP to the third-party reader. */
export async function parseXlsxWorkbook(bytes: Uint8Array, options: ParseOptions = {}): Promise<WorkbookData> {
  const files = unpackBoundedWorkbook(bytes), cut = files.cut ?? new Set<string>()
  const relations = new Map<string, { type: string; path: string }>()
  for (const [path, contents] of files) {
    if (!path.endsWith(".rels")) continue
    inspectWorkbookXml(readable(contents, cut.has(path)), { nodes: 0 }, { open(name, attrs) {
      if (name !== "Relationship") return
      // Hyperlink metadata never enters the canonical workbook or becomes a request.
      if (attrs.Type === `${REL}/hyperlink` && path !== "xl/_rels/workbook.xml.rels") return
      if (attrs.TargetMode?.toLowerCase() === "external" || /^[\w+.-]+:|^\/\//.test(attrs.Target ?? "")) throw workbookSecurity("External workbook relationships are not supported.")
      if (path === "xl/_rels/workbook.xml.rels") {
        if (!attrs.Id || relations.has(attrs.Id)) throw workbookRefusal("Workbook relationships are duplicated or missing.")
        relations.set(attrs.Id, { type: attrs.Type?.slice(attrs.Type.lastIndexOf("/") + 1) ?? "", path: relationPath(attrs.Target ?? "") })
      }
    } })
  }
  inspectWorkbookXml(required(files, "[Content_Types].xml"), { nodes: 0 }, { open(_, attrs) {
    if (/macroEnabled|vbaProject|macrosheet/i.test(attrs.ContentType ?? "")) throw workbookSecurity("Macro-enabled workbooks are not supported.")
  } })
  const sheets: { name: string; path?: string; skipped?: boolean }[] = [], names = new Set<string>()
  let epoch1904 = false
  inspectWorkbookXml(required(files, "xl/workbook.xml"), { nodes: 0 }, { open(name, attrs, stack) {
    if (name === "workbookPr") epoch1904 = attrs.date1904 === "1" || attrs.date1904 === "true"
    if (name !== "sheet" || stack.at(-2) !== "sheets") return
    const target = relations.get(attrs.id)
    // Excel's _xHHHH_ escapes, read left to right (_x005F_ is a literal underscore).
    const label = (attrs.name || `Sheet ${sheets.length + 1}`).replace(/_x([0-9A-Fa-f]{4})_/g, (_, hex: string) => String.fromCharCode(parseInt(hex, 16))).slice(0, 128)
    if (names.has(label.toLowerCase())) return
    names.add(label.toLowerCase())
    if (target && ["chartsheet", "dialogsheet"].includes(target.type)) return
    // Past the first sheets, or a sheet of a kind the preview does not read: listed, marked, not read.
    sheets.push({ name: label, path: target?.type === "worksheet" ? target.path : undefined, skipped: sheets.length >= XLSX_LIMITS.sheets })
  } })
  if (!sheets.length) throw workbookRefusal("Workbook contains no supported worksheets.")
  const shared = [...relations.values()].find(relation => relation.type === "sharedStrings")?.path ?? "xl/sharedStrings.xml"
  const style = [...relations.values()].find(relation => relation.type === "styles")?.path ?? "xl/styles.xml"
  const strings = sharedStrings(files.get(shared), cut.has(shared)), styles = normalizeStyles(files.get(style), cut.has(style))
  const budget: WorkbookBudget = { cells: 0, projectedBytes: 0, formulas: 0, missing: 0, rectangleCells: 0, deadline: options.deadline ?? Number.POSITIVE_INFINITY }
  const allNames = sheets.map(sheet => sheet.name)
  const out: WorkbookSheet[] = []
  let displayedBytes = 0
  for (const [index, sheet] of sheets.entries()) {
    const done = (result: WorkbookSheet) => { out.push(result); options.onSheet?.(result, index, allNames) }
    const notShown = (reason?: string): WorkbookSheet => ({ name: sheet.name, table: { rows: [], columns: 0 }, error: reason ?? SHEET_NOT_SHOWN })
    if (sheet.skipped) { done(notShown(`Not shown: the preview reads the first ${XLSX_LIMITS.sheets} sheets. Download to see it.`)); continue }
    if (!sheet.path || !files.has(sheet.path)) { done(notShown()); continue }
    if (Date.now() > budget.deadline || budget.cells >= XLSX_LIMITS.cells) { done(notShown("Not read: the preview stopped reading before this sheet. Download to see it.")); continue }
    let normalized: NormalizedSheet
    try { normalized = normalizeSheet(files.get(sheet.path)!, cut.has(sheet.path), strings, budget) }
    catch (error) { if (security(error)) throw error; done(notShown()); continue }
    let rows: string[][]
    try {
      // One sheet at a time: a sheet the reader cannot take falls back to its saved values.
      const canonical: Record<string, Uint8Array> = Object.create(null)
      canonical["xl/workbook.xml"] = xmlBytes(`<workbook xmlns="${NS}" xmlns:r="${REL}"><workbookPr date1904="${Number(epoch1904)}"/><sheets><sheet name="${xmlEscape(sheet.name)}" sheetId="1" r:id="sheet0"/></sheets></workbook>`)
      canonical["xl/_rels/workbook.xml.rels"] = xmlBytes(`<Relationships xmlns="${PACKAGE_REL}"><Relationship Id="sheet0" Type="${REL}/worksheet" Target="worksheets/sheet0.xml"/>${styles ? `<Relationship Id="styles" Type="${REL}/styles" Target="styles.xml"/>` : ""}</Relationships>`)
      if (styles) canonical["xl/styles.xml"] = styles
      canonical["xl/worksheets/sheet0.xml"] = normalized.bytes
      const parsed = await readExcelFile(zipSync(canonical, { level: 0 }).buffer as ArrayBuffer, { trim: false, parseNumber: value => value })
      const data = parsed[0]?.data ?? []
      // The reader trims trailing empty cells; restore the validated original
      // rectangle so cached empty strings and original coordinates survive.
      rows = Array.from({ length: normalized.rows }, (_, row) => Array.from({ length: normalized.columns }, (_, column) => {
        const value = data[row]?.[column] ?? null
        return value instanceof Date ? Number.isFinite(value.getTime()) ? value.toISOString() : "[Invalid date]" : value === null ? "" : typeof value === "boolean" ? value ? "TRUE" : "FALSE" : String(value)
      }))
    } catch { rows = rawGrid(normalized) }
    let partial = normalized.partial
    // Past the displayed-text cap the rest of the rows are left out.
    let keep = rows.length
    for (let row = 0; row < rows.length; row++) {
      for (const text of rows[row]) displayedBytes += text.length * 3
      if (displayedBytes > XLSX_LIMITS.projectedTextBytes * 2) { keep = row; partial = true; break }
    }
    if (!keep && (normalized.rows || partial)) { done(notShown()); continue }
    done({ name: sheet.name, table: { rows: rows.slice(0, keep), columns: normalized.columns }, extent: normalized.extent, ...(partial ? { partial } : {}) })
  }
  return { formulas: budget.formulas, missingFormulaResults: budget.missing, sheets: out }
}
