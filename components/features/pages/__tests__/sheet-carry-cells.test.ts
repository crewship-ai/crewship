import { strToU8, zipSync } from "fflate"
import { describe, expect, it } from "vitest"
import type { CraftAgentVersionEvent } from "@/lib/mooring/craft-agent-tools"
import { addressesKept, carried, carryCommands, changedCells } from "../sheet-carry-cells"
import { readSheetIds } from "../sheet-conflict-cells"

const NS = 'xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"'
const REL = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
type Sheet = { name: string; id: number; cells?: string }
function book(...sheets: Sheet[]): Uint8Array {
  return zipSync({
    "[Content_Types].xml": strToU8('<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="xml" ContentType="application/xml"/></Types>'),
    "xl/workbook.xml": strToU8(`<workbook ${NS}><sheets>${sheets.map((s, i) => `<sheet name="${s.name}" sheetId="${s.id}" r:id="rId${i + 1}"/>`).join("")}</sheets></workbook>`),
    "xl/_rels/workbook.xml.rels": strToU8(`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">${sheets.map((_, i) => `<Relationship Id="rId${i + 1}" Type="${REL}/worksheet" Target="worksheets/sheet${i + 1}.xml"/>`).join("")}</Relationships>`),
    ...Object.fromEntries(sheets.map((s, i) => [`xl/worksheets/sheet${i + 1}.xml`, strToU8(`<worksheet ${NS}><sheetData><row r="2">${s.cells ?? ""}</row></sheetData></worksheet>`)])),
  })
}
const number = (cell: string, value: number) => `<c r="${cell}"><v>${value}</v></c>`
const text = (cell: string, value: string) => `<c r="${cell}" t="inlineStr"><is><t>${value}</t></is></c>`
const formula = (cell: string, source: string, result: number) => `<c r="${cell}"><f>${source}</f><v>${result}</v></c>`
const data = (cells: string): Sheet => ({ name: "Data", id: 1, cells })
const notes: Sheet = { name: "Notes", id: 2 }
const at = (...cells: string[]) => cells.map(cell => ({ sheet: "Data", cell }))

describe("the person's unsaved cells over an agent's new sheet", () => {
  it("types them in again as they were typed: a formula as a formula, an emptied cell as empty", () => {
    const base = book(data(number("A2", 1) + number("B2", 2)))
    const mine = book(data(number("A2", 1) + formula("C2", "A2*2", 2) + text("D2", "Rent")))
    const head = book(data(number("A2", 1) + number("B2", 2)), notes)
    expect(carryCommands(at("B2", "C2", "D2"), { mine, base, head })?.flat()).toEqual([
      { command: "cell.set", params: { cell: "'Data'!B2", input: "" } },
      { command: "cell.set", params: { cell: "'Data'!C2", input: "=A2*2" } },
      { command: "cell.set", params: { cell: "'Data'!D2", input: "Rent" } },
    ])
  })
  it("carries nothing when the agent changed one of the cells", () => {
    const base = book(data(number("A2", 1))), mine = book(data(number("A2", 5) + number("B2", 6)))
    expect(carryCommands(at("A2", "B2"), { mine, base, head: book(data(number("A2", 9)), notes) })).toBeUndefined()
    // Also when both wrote the same value, or the agent emptied it: the person decides.
    expect(carryCommands(at("A2"), { mine, base, head: book(data(number("A2", 5)), notes) })).toBeUndefined()
    expect(carryCommands(at("A2"), { mine, base, head: book(data(""), notes) })).toBeUndefined()
  })
  it("takes a formula whose result followed other cells as unchanged", () => {
    const base = book(data(formula("A2", "Z1", 1))), mine = book(data(number("A2", 5)))
    expect(carryCommands(at("A2"), { mine, base, head: book(data(formula("A2", "Z1", 7)), notes) })).toHaveLength(1)
    expect(carryCommands(at("A2"), { mine, base, head: book(data(formula("A2", "Z2", 1)), notes) })).toBeUndefined()
  })
  it("carries nothing when one cell can't be typed back exactly", () => {
    const base = book(data("")), head = book(data(""), notes)
    expect(carryCommands(at("A2", "B2"), { mine: book(data(number("A2", 5) + text("B2", "007"))), base, head })).toBeUndefined()
  })
  it("follows a moved sheet and never writes to another one under the same name", () => {
    const base = book(data(""), notes), mine = book(data(number("A2", 5)), notes)
    expect(carryCommands(at("A2"), { mine, base, head: book(notes, data("")) })).toHaveLength(1)
    // Renamed, its name given to another sheet; removed and made again; renamed.
    expect(carryCommands(at("A2"), { mine, base, head: book({ name: "Old data", id: 1 }, { name: "Data", id: 2 }) })).toBeUndefined()
    expect(carryCommands(at("A2"), { mine, base, head: book(notes, { name: "Data", id: 3 }) })).toBeUndefined()
    expect(carryCommands(at("A2"), { mine, base, head: book({ name: "Renamed", id: 1 }, notes) })).toBeUndefined()
  })
  it("carries nothing from a file it can't read", () => {
    const file = book(data(""))
    expect(carryCommands(at("A2"), { mine: file, base: file, head: Uint8Array.of(1, 2, 3) })).toBeUndefined()
  })
  it("knows whether every cell came back", () => {
    const mine = book(data(number("A2", 5) + formula("B2", "A2", 5)))
    expect(carried(at("A2", "B2"), mine, book(data(number("A2", 5) + formula("B2", "A2", 6)), notes))).toBe(true)
    expect(carried(at("A2", "B2"), mine, book(data(number("A2", 5)), notes))).toBe(false)
  })
  it("reads the workbook's own sheet ids", () => {
    expect([...readSheetIds(book(notes, data("")))]).toEqual([["Notes", "2"], ["Data", "1"]])
  })
  it("reads the editor's list of changed cells, or says that it is not known", () => {
    expect(changedCells(["'Sheet1'!F2", "'It''s'!A1:A2", "Data!B1"])).toEqual([
      { sheet: "Sheet1", cell: "F2" }, { sheet: "It's", cell: "A1" }, { sheet: "It's", cell: "A2" }, { sheet: "Data", cell: "B1" }])
    for (const unknown of [undefined, "unknown", [], ["F2"], ["Data!A1:Z100"]]) expect(changedCells(unknown)).toBeUndefined()
  })
  it("trusts addresses only across changes it knows, each one up to the newest", () => {
    const craft = (version: string, tool: string, mode = "adopt_bytes", more = {}) => [version, { version, tool, mode, ...more } as unknown as CraftAgentVersionEvent] as const
    const kept = (...told: ReturnType<typeof craft>[]) => addressesKept(new Map(told), "3", "5")
    expect(kept(craft("4", "insert_sheet"), craft("5", "write_range", "replay"))).toBe(true)
    expect(kept(craft("4", "insert_sheet"))).toBe(false)
    expect(kept(craft("4", "insert_sheet"), craft("5", "insert_rows"))).toBe(false)
    expect(kept(craft("4", "insert_sheet"), craft("5", "insert_sheet", "adopt_bytes", { undo: true }))).toBe(false)
  })
})
