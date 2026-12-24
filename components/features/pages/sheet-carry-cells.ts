import type { NativeExecuteCommand } from "@/lib/mooring/native-editor-port"
import type { CraftAgentVersionEvent } from "@/lib/mooring/craft-agent-tools"
import { UNKNOWN, cellKey, conflictCells, conflictCommands, readConflictValues, readSheetIds, type ConflictCell, type ConflictRow, type ConflictValue } from "./sheet-conflict-cells"

/**
 * An agent's new sheet cannot be merged under a person's unsaved cells, so the page opens the version that has it
 * and types those cells in again. Only when all of them come back as they were typed and nobody else changed them;
 * otherwise nothing is moved and the person decides as before.
 */

// Tools that change the workbook but move no cell: an address means the same place after them.
const KEEPS_ADDRESSES = new Set(["insert_sheet", "insert_chart", "set_column_width", "set_row_height"])

/** Whether every version after `base` up to `head` is known to leave each cell at its address. */
export function addressesKept(told: ReadonlyMap<string, CraftAgentVersionEvent | undefined>, base: string, head: string): boolean {
  for (let v = BigInt(base) + 1n; v <= BigInt(head); v++) {
    const craft = told.get(String(v))
    if (!craft || craft.undo || craft.mode !== "replay" && !KEEPS_ADDRESSES.has(craft.tool)) return false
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

// A formula is the same while its text is; its result may follow other cells.
function untouched(base: ConflictValue | undefined, head: ConflictValue | undefined): boolean {
  if (base === undefined || head === undefined || base === UNKNOWN || head === UNKNOWN) return false
  if (base === null || head === null) return base === head
  return base.input !== undefined || head.input !== undefined ? base.input === head.input : base.text === head.text
}

/**
 * The commands that type the person's cells into `head` again, as typed (a formula as a formula). undefined when one
 * of them cannot be read or typed back exactly, was changed since `base`, or its sheet is not the same sheet any more.
 */
export function carryCommands(cells: readonly ConflictCell[], files: { mine: Uint8Array; base: Uint8Array; head: Uint8Array }): NativeExecuteCommand[][] | undefined {
  try {
    const ids = { mine: readSheetIds(files.mine), base: readSheetIds(files.base), head: readSheetIds(files.head) }
    const [mine, base, head] = [files.mine, files.base, files.head].map(bytes => readConflictValues(bytes, cells))
    const rows: ConflictRow[] = []
    for (const cell of cells) {
      const id = ids.base.get(cell.sheet), key = cellKey(cell), typed = mine.get(key)
      if (!id || ids.head.get(cell.sheet) !== id || ids.mine.get(cell.sheet) !== id) return undefined
      if (typed === undefined || typed === UNKNOWN || typed !== null && typed.input === undefined || !untouched(base.get(key), head.get(key))) return undefined
      rows.push({ ...cell, mine: typed, agent: head.get(key)! })
    }
    return conflictCommands(rows, new Map(rows.map(row => [cellKey(row), "mine"])))
  } catch { return undefined }
}

/** Whether `now` (the editor's own copy after typing them in) holds every cell as in `mine`. */
export function carried(cells: readonly ConflictCell[], mine: Uint8Array, now: Uint8Array): boolean {
  try {
    const [want, have] = [readConflictValues(mine, cells), readConflictValues(now, cells)]
    return cells.every(cell => untouched(want.get(cellKey(cell)), have.get(cellKey(cell))))
  } catch { return false }
}
