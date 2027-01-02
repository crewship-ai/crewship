import type { NativeExecuteCommand } from "@/lib/mooring/native-editor-port"
import type { CraftAgentVersionEvent } from "@/lib/mooring/craft-agent-tools"
import { UNKNOWN, cellKey, conflictCells, conflictCommands, isNumber, readConflictCells, readSheetIds, restorable, sameContent, type ConflictCell, type ConflictRow } from "./sheet-conflict-cells"

/**
 * An agent's new sheet cannot be merged under a person's unsaved cells, so the page opens the version that has it
 * and types those cells in again. Only when all of them come back as they were typed and nobody else changed them;
 * otherwise nothing is moved and the person decides as before.
 */

// Tools that change the workbook but move no cell: an address means the same place after them.
const KEEPS_ADDRESSES = new Set(["insert_sheet", "insert_chart", "set_column_width", "set_row_height"])

// A whole workbook changed in one call says itself whether an address still means the same place. A sheet it deleted
// may come back in a later version under the same name and even the same number, as another sheet. A sheet with another
// name is not where a formula typed before looks for it.
function saysKept(changes: CraftAgentVersionEvent["changes"]): boolean {
  return changes[0]?.kind === "addresses" && changes[0].target === "kept" && !changes.some(change => change.kind === "sheet_deleted" || change.kind === "sheet_renamed")
}

/** Whether the change added a sheet, for the words that wait for the person's cell. */
export const addsSheet = (craft: CraftAgentVersionEvent): boolean => craft.tool === "insert_sheet" || craft.changes.some(change => change.kind === "sheet_added")

/** Whether every version after `base` up to `head` is known to leave each cell at its address. */
export function addressesKept(told: ReadonlyMap<string, CraftAgentVersionEvent | undefined>, base: string, head: string): boolean {
  for (let v = BigInt(base) + 1n; v <= BigInt(head); v++) {
    const craft = told.get(String(v))
    if (!craft || craft.undo || craft.mode !== "replay" && !(craft.tool === "edit_workbook" ? saysKept(craft.changes) : KEEPS_ADDRESSES.has(craft.tool))) return false
  }
  return true
}

/** The cells the editor named as changed; undefined when they are not all known or are too many. */
export function changedCells(touched: unknown): ConflictCell[] | undefined {
  if (!Array.isArray(touched) || !touched.length) return undefined
  const ranges = touched.map(address => {
    const at = typeof address === "string" ? address.lastIndexOf("!") : -1
    if (at < 1) return undefined
    const name = address.slice(0, at)
    return { sheet: name.startsWith("'") && name.endsWith("'") ? name.slice(1, -1).replace(/''/g, "'") : name, a1: address.slice(at + 1) }
  })
  return ranges.every(range => range !== undefined) ? conflictCells(ranges) : undefined
}

/**
 * The person's cells as they go into `head`. undefined when one of them cannot be read or typed back exactly, was
 * changed since `base`, or its sheet is not the same sheet any more. Also when a number's cell became
 * percent or stopped being it: 5 and 500% are the same number, and only the person knows which one they meant.
 */
export function carryRows(cells: readonly ConflictCell[], files: { mine: Uint8Array; base: Uint8Array; head: Uint8Array }): ConflictRow[] | undefined {
  try {
    const ids = { mine: readSheetIds(files.mine), base: readSheetIds(files.base), head: readSheetIds(files.head) }
    const [mine, base, head] = [files.mine, files.base, files.head].map(bytes => readConflictCells(bytes, cells))
    const rows: ConflictRow[] = []
    for (const cell of cells) {
      const id = ids.base.get(cell.sheet), key = cellKey(cell), typed = mine.values.get(key), entry = head.entry.get(key)
      if (!id || ids.head.get(cell.sheet) !== id || ids.mine.get(cell.sheet) !== id) return undefined
      if (typed === undefined || !sameContent(base.values.get(key), head.values.get(key))) return undefined
      if (isNumber(typed) && (!entry || mine.entry.get(key) !== entry || base.entry.get(key) !== entry)) return undefined
      const row = { ...cell, mine: typed, agent: head.values.get(key)!, entry: entry ?? UNKNOWN }
      if (!restorable(row)) return undefined
      rows.push(row)
    }
    return rows
  } catch { return undefined }
}

/** The commands that type the rows of `carryRows` in again, as typed (a formula as a formula). */
export function carryCommands(cells: readonly ConflictCell[], files: { mine: Uint8Array; base: Uint8Array; head: Uint8Array }): NativeExecuteCommand[][] | undefined {
  const rows = carryRows(cells, files)
  return rows && conflictCommands(rows, new Map(rows.map(row => [cellKey(row), "mine"])))
}
