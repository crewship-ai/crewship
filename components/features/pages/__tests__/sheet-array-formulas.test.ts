// @vitest-environment node
import { strToU8, zipSync } from "fflate"
import { describe, expect, it } from "vitest"
import { arrayFormulaText, readArrayFormulas, SHEET_ARRAY_CELL_LIMIT } from "../sheet-array-formulas"

const RELS = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
function book(sheets: Array<[name: string, cells: string]>, level: 0 | 6 = 6): Uint8Array {
  return zipSync({
    "xl/workbook.xml": strToU8(`<workbook xmlns:r="${RELS}"><sheets>${sheets.map(([name], i) => `<sheet name="${name}" sheetId="${i + 1}" r:id="rId${i + 1}"/>`).join("")}</sheets></workbook>`),
    "xl/_rels/workbook.xml.rels": strToU8(`<Relationships>${sheets.map((_, i) => `<Relationship Id="rId${i + 1}" Type="${RELS}/worksheet" Target="${i % 2 ? "/xl/" : ""}worksheets/sheet${i + 1}.xml"/>`).join("")}</Relationships>`),
    ...Object.fromEntries(sheets.map(([, cells], i) => [`xl/worksheets/sheet${i + 1}.xml`, strToU8(`<worksheet><sheetData>${cells}</sheetData></worksheet>`)])),
  }, { level })
}

describe("the array formulas of a workbook file", () => {
  it.each([0, 6] as const)("names them by sheet, whatever the order of the attributes (compression %i)", async level => {
    const file = book([
      ["Data", `<c r="A1"><f>SUM(B1:B3)</f><v>1</v></c><c r="B1"><f t="shared" ref="B1:B3" si="0">C1</f></c><c r="C1" t="str"><v>t="array"</v></c>`],
      ["Q4 &amp; it's", `<c r="D1"><f t="array" ref="D1">SUM(A1:A3*B1:B3)</f><v>1</v></c><x:c r="E1"><x:f ca='1' ref='E1:E4' t='array'>B1:B4</x:f></x:c>`],
    ], level)
    expect(await readArrayFormulas(file)).toEqual({ cells: ["'Q4 & it''s'!D1", "'Q4 & it''s'!E1"], count: 2 })
  })
  it("finds each once in a sheet that arrives in many pieces, and names only the first ones", async () => {
    let cells = ""
    for (let row = 1; row <= 20_000; row++) cells += `<c r="A${row}"><f>B${row}*2</f><v>${row}</v></c>${row % 100 ? "" : `<c r="C${row}"><f t="array" ref="C${row}">SUM(A${row}:B${row})</f><v>1</v></c>`}`
    const found = await readArrayFormulas(book([["Data", cells]]))
    expect(found?.count).toBe(200)
    expect(found?.cells).toHaveLength(SHEET_ARRAY_CELL_LIMIT)
    expect(found?.cells[0]).toBe("Data!C100")
  })
  it("says nothing about a file it cannot read", async () => {
    expect(await readArrayFormulas(new Uint8Array([0x50, 0x4b, 3, 4]))).toBeNull()
    const file = book([["Data", ""]])
    expect(await readArrayFormulas(file.subarray(0, file.length - 30))).toBeNull()
  })
  it("gives up on a tag without an end and on an oversized list of sheets, instead of searching them again and again", async () => {
    const array = `<c r="A1"><f t="array" ref="A1">SUM(B1:B3)</f></c>`
    expect(await readArrayFormulas(book([["Data", `${array}<c r="${"x".repeat(2 << 20)}`]]))).toBeNull()
    expect(await readArrayFormulas(book([["Data", array], ["x".repeat(8 << 20), ""]]))).toBeNull()
  })
  it("reads a file full of tag starts without an end in one go", async () => {
    const starts = (tag: string) => `<${tag} `.repeat(100_000), file = (parts: Record<string, string>) => zipSync(Object.fromEntries(Object.entries(parts).map(([name, text]) => [name, strToU8(text)])))
    const book = `<workbook><sheets><sheet name="Data" sheetId="1" r:id="rId1"/></sheets></workbook>`, links = `<Relationships><Relationship Id="rId1" Target="worksheets/sheet1.xml"/></Relationships>`, sheet = `<worksheet><c r="A1"><f t="array" ref="A1">SUM(B1:B3)</f></c></worksheet>`
    const began = performance.now()
    const found = await readArrayFormulas(file({ "xl/workbook.xml": starts("sheet") + book, "xl/_rels/workbook.xml.rels": starts("Relationship") + links, "xl/worksheets/sheet1.xml": `${starts("f")}t="array"${sheet}` }))
    expect(found).toEqual({ cells: ["Data!A1"], count: 1 })
    // Searched again from every start, this took far longer.
    expect(performance.now() - began).toBeLessThan(5_000)
  })
  it("stops when the page is left", async () => {
    const file = book([["Data", `<c r="A1"><f t="array" ref="A1">SUM(B1:B3)</f></c>`]]), left = new AbortController()
    expect((await readArrayFormulas(file, left.signal))?.count).toBe(1)
    left.abort()
    expect(await readArrayFormulas(file, left.signal)).toBeNull()
  })
  it("is told in one short sentence", () => {
    expect(arrayFormulaText({ cells: [], count: 0 })).toBe("")
    expect(arrayFormulaText({ cells: ["Data!A6"], count: 1 })).toBe("Data!A6 holds an array formula. A change that alters its result can't be saved here yet.")
    expect(arrayFormulaText({ cells: ["Data!A6", "Data!B6"], count: 2 })).toBe("Data!A6 and Data!B6 hold array formulas. A change that alters their results can't be saved here yet.")
    expect(arrayFormulaText({ cells: ["A!A1", "A!A2", "A!A3", "A!A4"], count: 9 })).toBe("A!A1, A!A2, A!A3 and 6 more cells hold array formulas. A change that alters their results can't be saved here yet.")
  })
})
