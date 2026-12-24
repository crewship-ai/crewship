import type { NativeRefusedPart } from "@/lib/mooring/single-editor-save"

/** What saving a Sheet from the editor keeps today. The editor offers more than its writer can store. */
export const SHEET_SAVES_CELLS = "Saves text, numbers and formulas. Write 1.5, not 1,5 (1,500 is read as 1500), and dates as 2026-12-23 (5.6.2026 is read as May 6). Percentages, dates and amounts save only in cells that already have that format. New formatting and changes to rows, columns or sheets can't be saved yet."

/** The same for the bar beside the open editor: what to type now, and the rest on request. */
export const SHEET_SAVES_SHORT = "Write decimals as 1.5 and dates as 2026-12-23."
export const SHEET_SAVES_MORE = [
  "1,500 is read as 1500, and 5.6.2026 as May 6.",
  "You can save text, numbers and formulas. Percentages, dates and amounts save only in cells that already have that format.",
  "New formatting and changes to rows, columns or sheets can't be saved yet.",
]

/** How to get out of a refused save. Undo goes back one step at a time, and the editor hears keys only once it is clicked. */
export const SHEET_UNDO_REFUSED = "First copy any values you typed after the change that can't be saved: undo removes them too. Then click a cell and press Ctrl+Z (⌘Z on a Mac) until the Sheet says it is saved."

/** The fields of a worksheet as the writer names them when it refuses their change. */
const WORKSHEET_CHANGES: Record<string, string> = {
  cols: "Column widths", default_col_width: "Column widths", rows: "Row heights", default_row_height: "Row heights",
  name: "Sheet names", merges: "Merged cells", freeze: "Frozen rows and columns", autofilter: "Filters",
  cond_formats: "Conditional formats", validations: "Data validation rules", tables: "Tables", comments: "Comments",
  hyperlinks: "Links", charts: "Charts", images: "Images", pivots: "Pivot tables",
}

/**
 * Why the editor refused to store a change, in one sentence, from the codes it gave; "" when they say nothing.
 * `arrays` names the array formulas of the workbook. The writer has one code for everything that is not
 * the content of a cell in a known format, so a new date, an inserted row and a new sheet read the same.
 */
export function refusedChangeText(parts: NativeRefusedPart[], arrays: string): string {
  const edits = parts.filter(part => part.code === "package_edit")
  if (!edits.length) return ""
  const formula = edits.some(part => part.element === "spill" || part.element === "spill_ranges"
    || part.element === "formula" && (part.check === "unsupported_attributes" || part.check === "unsupported_formula_kind"))
  if (formula) return arrays || "A formula that fills several cells, such as SORT or FILTER, can't be saved here yet."
  if (edits.some(part => part.check === "style_changed")) return "New formatting can't be saved here yet, also when it comes with a pasted cell or a typed percentage or date."
  if (edits.some(part => part.element === "workbook" && part.check === "non_cell_change")) return "Only text, numbers and formulas can be saved here yet, not new formatting (also of a typed percentage or date), inserted, deleted or sorted rows and columns, or changes to sheets."
  const field = edits.map(part => part.check === "non_cell_change" && part.element ? WORKSHEET_CHANGES[part.element] : undefined).find(Boolean)
  return field ? `${field} can't be changed here yet.` : "This kind of change can't be saved here yet."
}
