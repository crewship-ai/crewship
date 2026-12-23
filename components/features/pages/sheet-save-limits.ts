import type { NativeRefusedPart } from "@/lib/mooring/single-editor-save"

/** What saving a Sheet from the editor keeps today. The editor offers more than its writer can store. */
export const SHEET_SAVES_CELLS = "Saving here keeps what you type: values and formulas. Formatting the workbook already has stays as it is, but new formatting, column widths, and new or renamed sheets and named ranges can't be saved yet."

/** The fields of a worksheet as the writer names them when it refuses their change. */
const WORKSHEET_CHANGES: Record<string, string> = {
  cols: "Column widths", default_col_width: "Column widths", rows: "Row heights", default_row_height: "Row heights",
  name: "Sheet names", merges: "Merged cells", freeze: "Frozen rows and columns", autofilter: "Filters",
  cond_formats: "Conditional formats", validations: "Data validation rules", tables: "Tables", comments: "Comments",
  hyperlinks: "Links", charts: "Charts", images: "Images", pivots: "Pivot tables",
}

/**
 * Why the editor refused to store a change, in one sentence, from the codes it gave; "" when they say nothing.
 * `arrays` names the array formulas of the workbook. The writer has one code for everything that concerns the
 * whole workbook, so formatting and a new sheet read the same.
 */
export function refusedChangeText(parts: NativeRefusedPart[], arrays: string): string {
  const edits = parts.filter(part => part.code === "package_edit")
  if (!edits.length) return ""
  const formula = edits.some(part => part.element === "spill" || part.element === "spill_ranges"
    || part.element === "formula" && (part.check === "unsupported_attributes" || part.check === "unsupported_formula_kind"))
  if (formula) return arrays || "A formula that fills several cells, such as SORT or FILTER, can't be saved here yet."
  if (edits.some(part => part.check === "style_changed")) return "Formatting can't be saved here yet."
  if (edits.some(part => part.element === "workbook" && part.check === "non_cell_change")) return "Formatting, and new or renamed sheets and named ranges, can't be saved here yet."
  const field = edits.map(part => part.check === "non_cell_change" && part.element ? WORKSHEET_CHANGES[part.element] : undefined).find(Boolean)
  return field ? `${field} can't be changed here yet.` : "This kind of change can't be saved here yet."
}
