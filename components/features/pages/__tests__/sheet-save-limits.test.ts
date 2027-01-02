// @vitest-environment node
import { expect, it } from "vitest"
import { refusedChangeText } from "../sheet-save-limits"

const part = (part: string, element: string, check: string) => [{ code: "package_edit", count: 1, part, element, check }]
it.each([
  ["a new sheet, an inserted row or a typed date", part("workbook", "workbook", "non_cell_change"), "Only text, numbers and formulas can be saved here yet, not new formatting (also of a typed percentage or date), inserted, deleted or sorted rows and columns, or changes to sheets."],
  ["a cell style", part("worksheet", "cell", "style_changed"), "New formatting can't be saved here yet, also when it comes with a pasted cell or a typed percentage or date."],
  ["a column width", part("worksheet", "cols", "non_cell_change"), "Column widths can't be changed here yet."],
  ["a spilling formula", part("worksheet", "spill", "non_cell_change"), "A formula that fills several cells, such as SORT or FILTER, can't be saved here yet."],
  ["a field without a name of its own", part("worksheet", "preserved", "non_cell_change"), "This kind of change can't be saved here yet."],
  ["no detail", [{ code: "package_edit", count: 1 }], "This kind of change can't be saved here yet."],
  ["another refusal", [{ code: "charts", count: 2 }], ""],
])("says what was refused: %s", (_, parts, text) => expect(refusedChangeText(parts, "")).toBe(text))
it("names the array formulas of the workbook when one of them is the reason", () => {
  expect(refusedChangeText(part("worksheet", "formula", "unsupported_attributes"), "Data!A6 holds an array formula.")).toBe("Data!A6 holds an array formula.")
  expect(refusedChangeText(part("worksheet", "cols", "non_cell_change"), "Data!A6 holds an array formula.")).toBe("Column widths can't be changed here yet.")
})
