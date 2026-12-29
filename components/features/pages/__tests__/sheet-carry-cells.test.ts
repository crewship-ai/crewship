import { strToU8, unzipSync, zipSync } from "fflate"
import { describe, expect, it } from "vitest"
import type { CraftAgentVersionEvent } from "@/lib/mooring/craft-agent-tools"
import { parseCraftAgentVersionEvent } from "@/lib/mooring/craft-agent-tools"
import { addressesKept, addsSheet, carryCommands, changedCells } from "../sheet-carry-cells"
import { readConflictCells, readSheetIds } from "../sheet-conflict-cells"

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
  describe("in a cell whose format changes what is typed", () => {
    const styles = '<styleSheet><numFmts count="3"><numFmt numFmtId="164" formatCode="[Red]0.0%;-0.0%"/><numFmt numFmtId="165" formatCode="0&quot;%&quot;"/><numFmt numFmtId="166" formatCode="0.00E+00"/></numFmts><cellStyleXfs><xf numFmtId="9"/></cellStyleXfs>'
      + '<cellXfs>' + [0, 9, 10, 164, 165, 166, 12, 49].map(id => `<xf numFmtId="${id}"/>`).join("") + '</cellXfs></styleSheet>'
    const [plain, percent, , coloured, quoted, scientific, fraction, asText] = [0, 1, 2, 3, 4, 5, 6, 7]
    // One cell with a format; without a value only the format is there.
    const file = (style: number, content = "", more: Sheet[] = []) => {
      const files = unzipSync(book(data(`<c r="B2" s="${style}">${content}</c>`), ...more))
      return zipSync({ ...files, "xl/styles.xml": strToU8(styles) })
    }
    const v = (value: string) => `<v>${value}</v>`
    const typed = (value: string, base: number, head = base, mine = base) =>
      carryCommands(at("B2"), { mine: file(mine, v(value)), base: file(base), head: file(head, "", [notes]) })?.flat()[0].params

    it.each([["2.5", "2.5E0"], ["1", "1E0"], ["-3", "-3E0"], ["0", "0E0"], ["0.005", "0.005E0"], ["1.3333333333333333", "1.3333333333333333E0"], ["1E20", "1E20"], ["1.5E-7", "1.5E-7"]])(
      "types %s so that it stays that number", (value, input) => {
        expect(typed(value, percent)).toEqual({ cell: "'Data'!B2", input })
        expect(typed(value, coloured)).toEqual({ cell: "'Data'!B2", input })
      })
    it("types a number into any other cell as it is", () => {
      for (const style of [plain, quoted, scientific, fraction]) expect(typed("2.5", style)).toEqual({ cell: "'Data'!B2", input: "2.5" })
      expect(typed("2.5", plain, scientific)).toEqual({ cell: "'Data'!B2", input: "2.5" })
    })
    it("types no number, formula or TRUE into a text cell, where each would become text", () => {
      expect(typed("5", asText)).toBeUndefined()
      expect(typed("5", plain, asText)).toBeUndefined()
      const carry = (content: string, type = "") => carryCommands(at("B2"), { mine: zipSync({ ...unzipSync(book(data(`<c r="B2" s="${asText}"${type}>${content}</c>`))), "xl/styles.xml": strToU8(styles) }), base: file(asText), head: file(asText, "", [notes]) })
      expect(carry("<f>A2*2</f><v>2</v>")).toBeUndefined()
      expect(carry("<v>1</v>", ' t="b"')).toBeUndefined()
      expect(carry("<is><t>Rent</t></is>", ' t="inlineStr"')).toHaveLength(1)
    })
    it("asks the person when percent came or went", () => {
      expect(typed("5", plain, percent)).toBeUndefined()
      expect(typed("5", percent, plain)).toBeUndefined()
      expect(typed("0.05", plain, plain, percent)).toBeUndefined()
      expect(typed("5", 99)).toBeUndefined()
    })
    it("leaves a formula, a text and an emptied cell as they are", () => {
      const carry = (content: string) => carryCommands(at("B2"), { mine: file(percent, content), base: file(percent, v("7")), head: file(percent, v("7"), [notes]) })?.flat()[0].params
      expect(carry("<f>A2*2</f><v>2.5</v>")).toEqual({ cell: "'Data'!B2", input: "=A2*2" })
      expect(carry("")).toEqual({ cell: "'Data'!B2", input: "" })
    })
    it("knows the percent of a cell that is not written from its row and its column", () => {
      const sheet = (xml: string) => {
        const files = unzipSync(book(data("")))
        return zipSync({ ...files, "xl/styles.xml": strToU8(styles), "xl/worksheets/sheet1.xml": strToU8(`<worksheet ${NS}>${xml}</worksheet>`) })
      }
      const read = (xml: string) => [...readConflictCells(sheet(xml), at("B2")).entry.values()]
      expect(read('<cols><col min="1" max="3" style="1"/></cols><sheetData/>')).toEqual(["percent"])
      expect(read('<cols><col min="1" max="3" style="1"/></cols><sheetData><row r="2" s="0" customFormat="1"/></sheetData>')).toEqual(["plain"])
      expect(read('<sheetData><row r="2" s="1" customFormat="1"/></sheetData>')).toEqual(["percent"])
      expect(read('<sheetData><row r="2" s="1"/></sheetData>')).toEqual(["plain"])
    })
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

  it("carries over a changed workbook only when it says that no cell moved, in every version on the way", () => {
    // As the server sends it, through the page's own reader.
    const edit = (version: string, ...changes: { kind: string; target?: string; count?: number }[]) => [version, parseCraftAgentVersionEvent({ type: "craft.agent_version", app: "gridcraft", page_id: "p", version,
      base_version: String(BigInt(version) - 1n), mode: "reload", tool: "edit_workbook", agent_id: "a", run_id: "r", changes })!] as const
    const range = { kind: "range", target: "'Data'!A1:B5", count: 10 }, stays = { kind: "addresses", target: "kept" }
    const kept = (...told: ReturnType<typeof edit>[]) => addressesKept(new Map(told), "3", String(3 + told.length))
    expect(kept(edit("4", stays, { kind: "sheet_added", target: "Costs" }, range, { kind: "truncated", count: 3 }))).toBe(true)
    expect(kept(edit("4", { kind: "addresses", target: "moved" }, range))).toBe(false)
    // An older server says nothing about addresses, or the word is not where it belongs.
    expect(kept(edit("4", range))).toBe(false)
    expect(kept(edit("4"))).toBe(false)
    expect(kept(edit("4", range, stays))).toBe(false)
    // Deleted in one version, made again under the same name and number in the next.
    expect(kept(edit("4", stays, { kind: "sheet_deleted", target: "Data" }), edit("5", stays, { kind: "sheet_added", target: "Data" }))).toBe(false)
    // A formula typed before still names the sheet as it was called.
    expect(kept(edit("4", stays, { kind: "sheet_renamed", target: "Costs 2027" }))).toBe(false)
    expect(addsSheet(edit("4", stays, { kind: "sheet_added", target: "Costs" })[1])).toBe(true)
    expect(addsSheet(edit("4", stays, range)[1])).toBe(false)
  })
})
