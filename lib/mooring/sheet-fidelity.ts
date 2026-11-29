// The package writer reports only these structural field names.
const sheetStructureFields = new Set([
  "name", "file_id", "cell_pictures", "spill", "spill_ranges",
  "cols", "rows", "default_col_width", "default_row_height", "merges",
  "freeze", "tab_color", "visibility", "show_gridlines", "show_headings",
  "show_formulas", "show_zeros", "show_outline_symbols", "summary_below", "summary_right",
  "right_to_left", "zoom", "cond_formats", "validations", "tables",
  "autofilter", "comments", "hyperlinks", "charts", "images",
  "shapes", "sparklines", "slicers", "controls", "pivots",
  "protection", "edit_ranges", "print", "view", "preserved",
])

export function isSheetStructureField(code: string, part: string, element: string, check: string): boolean {
  return code === "package_edit" && part === "worksheet" && check === "non_cell_change" && sheetStructureFields.has(element)
}

const DETAIL_LABELS: Record<string, string> = {
  "content_types/override/workbook_format": "Workbook file format changed",
  "workbook/workbook/non_cell_change": "Workbook metadata changed",
  "worksheet/worksheet/non_cell_change": "Worksheet structure changed",
  "worksheet/cell/style_changed": "Cell style changed",
  "worksheet/cell/python_cell": "The writer cannot update a Python cell safely",
  "worksheet/cell/unsupported_attribute": "Cell attributes could not be preserved",
  "worksheet/cell/invalid_cell_type": "Unsupported cell type",
  "worksheet/cell/invalid_style": "Invalid cell style",
  "worksheet/cell/unexpected_content": "Unexpected cell structure",
  "worksheet/formula/unsupported_attributes": "Formula attributes could not be preserved",
  "worksheet/formula/unsupported_formula_kind": "Unsupported formula kind",
  "worksheet/value/unsupported_attributes": "Cell value attributes could not be preserved",
  "worksheet/value/unsupported_value_kind": "Unsupported cell value type",
  "worksheet/inline_string/unsupported_structure": "Inline text structure could not be preserved",
  "worksheet/formula/invalid_shared_group": "Invalid shared formula group",
  "worksheet/formula_cache/cache_kind_compatible": "The stored formula result could not be updated safely",
  "worksheet/formula/plan_mismatch": "The saved formula did not match the requested formula",
  "worksheet/worksheet/outside_edit_scope": "Worksheet changes extended beyond the allowed cells",
  "calc_chain/relationships/dependencies_unchanged": "The calculation chain changed despite unchanged dependencies",
  "workbook/package/structure_changed": "The workbook package structure changed",
}

const LEGACY_LABELS: Record<string, string> = {
  package: "Workbook package",
  package_edit: "Workbook change could not be verified",
  worksheet: "Worksheet structure",
  formula_cache_type: "Stored formula result",
  formula_plan_mismatch: "Formula edit plan",
  calc_chain: "Calculation chain",
  charts: "Charts",
  pivot_tables: "Pivot tables",
  pivot_fields: "Pivot fields",
  vba_project: "Macros",
  custom_xml: "Custom workbook data",
  vba_signature: "Macro signature",
  xml_signatures: "Workbook signature",
}

export interface SheetFidelityDetail {
  label: string
  count: number
}

export function sheetFidelityDetails(value: unknown): SheetFidelityDetail[] {
  if (!Array.isArray(value) || value.length > 32) return []
  return value.flatMap(part => {
    if (!part || typeof part !== "object" || typeof part.code !== "string" || !Number.isSafeInteger(part.count) || part.count < 1) return []
    const key = typeof part.part === "string" && typeof part.element === "string" && typeof part.check === "string"
      ? [part.part, part.element, part.check].join("/")
      : ""
    const field = isSheetStructureField(part.code, part.part, part.element, part.check)
      ? `Worksheet field changed (${part.element.replaceAll("_", " ")})`
      : undefined
    const label = field ?? (Object.hasOwn(DETAIL_LABELS, key) ? DETAIL_LABELS[key] :
      Object.hasOwn(LEGACY_LABELS, part.code) ? LEGACY_LABELS[part.code] : undefined)
    return label ? [{ label, count: part.count as number }] : []
  })
}
