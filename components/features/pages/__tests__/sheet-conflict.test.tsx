import { fireEvent, render, screen, waitFor } from "@testing-library/react"
import { strToU8, zipSync } from "fflate"
import { describe, expect, it, vi } from "vitest"
import { conflictCells, conflictCommands, readConflictValues, cellKey, type ConflictRow } from "../sheet-conflict-cells"
import { SheetConflictCompare } from "../sheet-conflict-compare"

const NS = 'xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"'
function workbook(cells: string): Uint8Array {
  return zipSync({
    "[Content_Types].xml": strToU8('<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="xml" ContentType="application/xml"/></Types>'),
    "xl/workbook.xml": strToU8(`<workbook ${NS}><sheets><sheet name="Data" sheetId="1" r:id="rId1"/><sheet name="Q&apos;1" sheetId="2" r:id="rId2"/></sheets></workbook>`),
    "xl/_rels/workbook.xml.rels": strToU8('<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/><Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet2.xml"/><Relationship Id="rId3" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/sharedStrings" Target="sharedStrings.xml"/></Relationships>'),
    "xl/sharedStrings.xml": strToU8(`<sst ${NS}><si><t>Rent</t></si><si><t>0042</t></si></sst>`),
    "xl/worksheets/sheet1.xml": strToU8(`<worksheet ${NS}><sheetData><row r="2">${cells}</row></sheetData></worksheet>`),
    "xl/worksheets/sheet2.xml": strToU8(`<worksheet ${NS}><sheetData><row r="1"><c r="A1"><v>7</v></c></row></sheetData></worksheet>`),
  })
}

describe("reading the cells of an overlap (A2)", () => {
  it("lists the cells of the ranges once, and refuses more than it can show", () => {
    expect(conflictCells([{ sheet: "Data", a1: "B2:C3" }, { sheet: "Data", a1: "B2" }])).toEqual([
      { sheet: "Data", cell: "B2" }, { sheet: "Data", cell: "C2" }, { sheet: "Data", cell: "B3" }, { sheet: "Data", cell: "C3" }])
    expect(conflictCells([{ sheet: "Data", a1: "A1:Z100" }])).toBeUndefined()
  })

  it("reads values, shared strings, formulas and empty cells, and says which can't be typed back exactly", () => {
    const bytes = workbook('<c r="A2" t="s"><v>0</v></c><c r="B2"><v>12.5</v></c><c r="C2"><f>SUM(B2:B9)</f><v>40</v></c><c r="D2"><f t="shared" si="0"/><v>41</v></c><c r="E2" t="s"><v>1</v></c><c r="F2" t="inlineStr"><is><t>Note</t></is></c><c r="G2" t="b"><v>1</v></c>')
    const cells = ["A2", "B2", "C2", "D2", "E2", "F2", "G2", "H2"].map(cell => ({ sheet: "Data", cell }))
    const values = readConflictValues(bytes, [...cells, { sheet: "Q'1", cell: "A1" }, { sheet: "Missing", cell: "A1" }])
    const at = (cell: string, sheet = "Data") => values.get(cellKey({ sheet, cell }))
    expect(at("A2")).toEqual({ text: "Rent", input: "Rent" })
    expect(at("B2")).toEqual({ text: "12.5", input: "12.5" })
    expect(at("C2")).toEqual({ text: "=SUM(B2:B9) → 40", input: "=SUM(B2:B9)" })
    expect(at("D2")).toEqual({ text: "(formula) 41" })
    expect(at("E2")).toEqual({ text: "0042" })
    expect(at("F2")).toEqual({ text: "Note", input: "Note" })
    expect(at("G2")).toEqual({ text: "TRUE", input: "TRUE" })
    expect(at("H2")).toBeNull()
    expect(at("A1", "Q'1")).toEqual({ text: "7", input: "7" })
    expect(values.has(cellKey({ sheet: "Missing", cell: "A1" }))).toBe(false)
  })

  it("puts back only the person's chosen, different, restorable values, as cell.set or a clear", () => {
    const rows: ConflictRow[] = [
      { sheet: "Data", cell: "B2", mine: { text: "5", input: "5" }, agent: { text: "9", input: "9" } },
      { sheet: "Data", cell: "B3", mine: null, agent: { text: "9", input: "9" } },
      { sheet: "Data", cell: "B4", mine: { text: "1", input: "1" }, agent: { text: "1", input: "1" } },
      { sheet: "Data", cell: "B5", mine: { text: "(formula) 3" }, agent: { text: "4", input: "4" } },
      { sheet: "Q'1", cell: "B6", mine: { text: "x", input: "x" }, agent: { text: "y", input: "y" } },
    ]
    const mine = new Map(rows.map(row => [cellKey(row), "mine" as const]))
    expect(conflictCommands(rows, mine)).toEqual([[
      { command: "cell.set", params: { cell: "'Data'!B2", input: "5" } },
      { command: "edit.clearContents", params: { range: "'Data'!B3" } },
      { command: "cell.set", params: { cell: "'Q''1'!B6", input: "x" } },
    ]])
    expect(conflictCommands(rows, new Map(rows.map(row => [cellKey(row), "agent" as const])))).toEqual([])
    const many = Array.from({ length: 130 }, (_, i): ConflictRow => ({ sheet: "Data", cell: `A${i + 1}`, mine: { text: "1", input: "1" }, agent: null }))
    expect(conflictCommands(many, new Map(many.map(row => [cellKey(row), "mine" as const]))).map(batch => batch.length)).toEqual([64, 64, 2])
  })
})

describe("Compare", () => {
  const rows: ConflictRow[] = [
    { sheet: "Data", cell: "B2", before: { text: "1", input: "1" }, mine: { text: "5", input: "5" }, agent: { text: "9", input: "9" } },
    { sheet: "Data", cell: "B3", before: null, mine: { text: "a", input: "a" }, agent: { text: "b", input: "b" } },
  ]
  const compare = (onApply = vi.fn(async () => {}), editing = true) => {
    render(<SheetConflictCompare agentName="Riley" comparison={{ rows }} editing={editing} onApply={onApply} onLater={vi.fn()} onDownload={vi.fn()} />)
    return onApply
  }

  it("shows the value before, yours and the agent's for each cell", () => {
    compare()
    const row = document.querySelector('[data-cell="Data!B2"]')!
    expect(row).toHaveTextContent("Data!B21" + "5" + "9")
    expect(screen.getByRole("columnheader", { name: "Riley’s" })).toBeInTheDocument()
  })

  it("decides per cell: yours for one, Riley's for the other", async () => {
    const onApply = compare()
    fireEvent.click(screen.getAllByRole("radio", { name: "Riley’s" })[1])
    fireEvent.click(screen.getByRole("button", { name: "Apply choices" }))
    await waitFor(() => expect(onApply).toHaveBeenCalledOnce())
    expect(onApply).toHaveBeenCalledWith([[{ command: "cell.set", params: { cell: "'Data'!B2", input: "5" } }]])
  })

  it("keeps all of Riley's without writing anything, also when not editing", async () => {
    const onApply = compare(undefined, false)
    expect(screen.getByRole("button", { name: "Keep all mine" })).toBeDisabled()
    fireEvent.click(screen.getByRole("button", { name: "Keep all Riley’s" }))
    await waitFor(() => expect(onApply).toHaveBeenCalledWith([]))
  })

  it("stays open with the reason when the values could not be put back", async () => {
    compare(vi.fn(async () => { throw Error("The Sheet could not take your values now.") }))
    fireEvent.click(screen.getByRole("button", { name: "Keep all mine" }))
    expect(await screen.findByRole("alert")).toHaveTextContent("The Sheet could not take your values now.")
    expect(screen.getByRole("region", { name: "Compare changes" })).toBeInTheDocument()
  })
})
