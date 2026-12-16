import { readFileSync } from "node:fs"
import { describe, expect, it } from "vitest"
import { zipSync, strToU8 } from "fflate"
import { parseXlsxWorkbook } from "../xlsx-data"
import { unpackBoundedWorkbook, XLSX_LIMITS } from "../xlsx-archive"

const NS = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
const REL = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
function workbook(sheets: string[], extras: Record<string, string> = {}, options: { styles?: string; shared?: string; epoch1904?: boolean } = {}) {
  const files: Record<string, Uint8Array> = {
    "[Content_Types].xml": strToU8('<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/></Types>'),
    "xl/workbook.xml": strToU8(`<workbook xmlns="${NS}" xmlns:r="${REL}"><workbookPr date1904="${Number(!!options.epoch1904)}"/><sheets>${sheets.map((_, i) => `<sheet name="Sheet ${i + 1}" sheetId="${i + 1}" r:id="r${i}"/>`).join("")}</sheets></workbook>`),
    "xl/_rels/workbook.xml.rels": strToU8(`<Relationships>${sheets.map((_, i) => `<Relationship Id="r${i}" Type="${REL}/worksheet" Target="worksheets/sheet${i}.xml"/>`).join("")}</Relationships>`),
  }
  sheets.forEach((data, i) => { files[`xl/worksheets/sheet${i}.xml`] = strToU8(`<worksheet xmlns="${NS}"><sheetData>${data}</sheetData></worksheet>`) })
  if (options.shared) files["xl/sharedStrings.xml"] = strToU8(options.shared)
  if (options.styles) files["xl/styles.xml"] = strToU8(options.styles)
  for (const [path, value] of Object.entries(extras)) files[path] = strToU8(value)
  return zipSync(files)
}

describe("bounded local XLSX data", () => {
  it("retains real openpyxl cells while ignoring hyperlinks and chartsheets", async () => {
    const bytes = readFileSync("components/features/chat/artifact/__tests__/fixtures/openpyxl-hyperlink-chartsheet.xlsx")
    const result = await parseXlsxWorkbook(bytes)
    expect(result.sheets.map(sheet => sheet.name)).toEqual(["Data", "After chart"])
    expect(result.sheets[0].table.rows).toEqual([["Žofie", "42"]])
    expect(result.sheets[1].table.rows).toEqual([["retained"]])
    expect(JSON.stringify(result)).not.toContain("untrusted.test")
  })
  it("labels malformed ISO dates before passing data to the reader", async () => {
    const result = await parseXlsxWorkbook(workbook(['<row><c r="A1" t="d"><v>not-a-date</v></c></row>']))
    expect(result.sheets[0].table.rows).toEqual([["[Invalid date]"]])
  })
  it("labels out-of-range saved dates without throwing RangeError", async () => {
    const result = await parseXlsxWorkbook(workbook(['<row><c r="A1" s="0"><v>1e100</v></c></row>'], {}, { styles: '<styleSheet><cellXfs><xf numFmtId="14"/></cellXfs></styleSheet>' }))
    expect(result.sheets[0].table.rows).toEqual([["[Invalid date]"]])
  })
  it("preserves Unicode, leading gaps, empty cells and sheet coordinates", async () => {
    const bytes = workbook(['<row r="3"><c r="B3" t="inlineStr"><is><t> Žofie &amp; 文 </t></is></c><c r="D3" t="b"><v>1</v></c></row>', '<row r="1"><c r="A1"><v>12345678901234567890</v></c></row>'])
    const result = await parseXlsxWorkbook(bytes)
    expect(result.sheets).toHaveLength(2)
    expect(result.sheets[0].table.rows).toEqual([["", "", "", ""], ["", "", "", ""], ["", " Žofie & 文 ", "", "TRUE"]])
    expect(result.sheets[1].table.rows).toEqual([["12345678901234567890"]])
  })
  it("decodes XLSX escapes once across sheet names, shared strings, inline strings and saved formula results", async () => {
    const bytes = workbook(['<row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="inlineStr"><is><r><t>_x00</t></r><r><t>41_ _x005F_x0042_</t></r></is></c><c r="C1" t="str"><f>CONCAT(A1)</f><v>_x0043_ _x005F_x0044_</v></c></row>'], {
      "xl/workbook.xml": `<workbook xmlns="${NS}" xmlns:r="${REL}"><sheets><sheet name="_x0053_heet _x005F_x0041_" sheetId="1" r:id="r0"/></sheets></workbook>`,
    }, { shared: '<sst><si><r><t>_x017</t></r><r><t>D_ _x005F_x0041_</t></r></si></sst>' })
    const result = await parseXlsxWorkbook(bytes)
    expect(result.sheets[0].name).toBe("Sheet _x0041_")
    expect(result.sheets[0].table.rows).toEqual([["Ž _x0041_", "A _x0042_", "C _x0044_"]])
    expect(result.formulas).toBe(1)
  })
  it("renders only cached formula values and labels missing caches explicitly", async () => {
    const result = await parseXlsxWorkbook(workbook(['<row r="1"><c r="A1"><f>HYPERLINK("https://untrusted.test")</f><v>42</v></c><c r="B1" t="str"><f>CONCAT(A1)</f><v>saved result</v></c><c r="C1" t="str"><f>UNCACHED()</f></c><c r="D1"><f>UNCACHED()</f><v/></c><c r="E1" t="str"><f>EMPTY()</f><v/></c></row>']))
    expect(result.formulas).toBe(5)
    expect(result.missingFormulaResults).toBe(2)
    expect(result.sheets[0].table.rows[0]).toEqual(["42", "saved result", "[Formula not evaluated: no cached result]", "[Formula not evaluated: no cached result]", ""])
    expect(JSON.stringify(result)).not.toContain("HYPERLINK")
  })
  it("resolves shared and rich strings and saved date styles without trimming", async () => {
    const result = await parseXlsxWorkbook(workbook(['<row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" s="0"><v>1</v></c></row>'], {}, {
      shared: '<sst><si><r><t>one </t></r><r><t>two</t></r><rPh><t>ignored</t></rPh></si></sst>',
      styles: '<styleSheet><cellXfs><xf numFmtId="14"/></cellXfs></styleSheet>', epoch1904: true,
    }))
    expect(result.sheets[0].table.rows).toEqual([["one two", "1904-01-02T00:00:00.000Z"]])
  })
  it("shows a window when a stray far-away cell or an inflated used range would have refused the preview", async () => {
    const result = await parseXlsxWorkbook(workbook([
      '<row r="1"><c r="A1" t="inlineStr"><is><t>Strategy</t></is></c><c r="B1"><v>2</v></c></row>'
      + '<row r="2"><c r="A2"><v>3</v></c><c r="CV2"/></row>'
      + '<row r="1048576"><c r="XFD1048576"/></row>',
    ], { "xl/worksheets/sheet0.xml": `<worksheet xmlns="${NS}"><dimension ref="A1:XFD1048576"/><sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>Strategy</t></is></c><c r="B1"><v>2</v></c></row><row r="2"><c r="A2"><v>3</v></c><c r="CV2"/></row><row r="1048576"><c r="XFD1048576"/></row></sheetData></worksheet>` }))
    // The declared dimension and the empty stray cells count for nothing.
    expect(result.sheets[0].table.rows).toEqual([["Strategy", "2"], ["3", ""]])
    expect(result.sheets[0].extent).toEqual({ rows: 2, columns: 2 })
  })
  it("counts a far-away cell that holds a value in the extent without allocating up to it", async () => {
    const result = await parseXlsxWorkbook(workbook(['<row r="1"><c r="A1"><v>1</v></c></row><row r="20000"><c r="CV20000"><v>9</v></c></row>']))
    expect(result.sheets[0].table.rows).toEqual([["1"]])
    expect(result.sheets[0].extent).toEqual({ rows: 20000, columns: 100 })
  })
  it("keeps the first rows and columns of a workbook larger than the window, and its real size", async () => {
    const rows = Array.from({ length: 620 }, (_, r) => `<row r="${r + 1}">${Array.from({ length: 60 }, (_, c) => `<c><v>${r * 100 + c}</v></c>`).join("")}</row>`).join("")
    const result = await parseXlsxWorkbook(workbook([rows]))
    const sheet = result.sheets[0]
    expect(sheet.table.rows).toHaveLength(XLSX_LIMITS.windowRows)
    expect(sheet.table.columns).toBe(XLSX_LIMITS.windowColumns)
    expect(sheet.table.rows[499][49]).toBe(String(499 * 100 + 49))
    expect(sheet.extent).toEqual({ rows: 620, columns: 60 })
  })
  it("parses a 300,000-cell sheet into its window without reading the rows past it", async () => {
    const col = (n: number) => { let s = ""; for (; n > 0; n = Math.floor((n - 1) / 26)) s = String.fromCharCode(65 + (n - 1) % 26) + s; return s }
    const letters = Array.from({ length: 100 }, (_, c) => col(c + 1))
    const rows = Array.from({ length: 3000 }, (_, r) => `<row r="${r + 1}">${letters.map(l => `<c r="${l}${r + 1}"><v>${r}</v></c>`).join("")}</row>`).join("")
    const started = performance.now()
    const result = await parseXlsxWorkbook(workbook([rows]))
    const sheet = result.sheets[0]
    expect(sheet.table.rows).toHaveLength(XLSX_LIMITS.windowRows)
    expect(sheet.table.columns).toBe(XLSX_LIMITS.windowColumns)
    expect(sheet.table.rows[499][0]).toBe("499")
    expect(sheet.extent).toEqual({ rows: 3000, columns: 100 })
    expect(performance.now() - started).toBeLessThan(15_000)
  })
  it("keeps the cell cap for the cells it shows", async () => {
    // 10 sheets of a full 500 by 50 window are 250,000 shown cells: over the cap.
    const full = Array.from({ length: 500 }, (_, r) => `<row r="${r + 1}">${Array.from({ length: 50 }, () => "<c><v>1</v></c>").join("")}</row>`).join("")
    await expect(parseXlsxWorkbook(workbook(Array(10).fill(full)))).rejects.toThrow("200,000")
  })
  it.each([
    ['<row r="1"><c r="XFE1"><v>1</v></c></row>', "worksheet limits"],
    ['<row r="1048577"><c r="A1048577"><v>1</v></c></row>', "coordinate"],
    ['<row r="1"><c r="A1"><v>1</v></c><c r="A1"><v>2</v></c></row>', "duplicated"],
  ])("refuses impossible or out-of-order coordinates", async (xml, reason) => {
    await expect(parseXlsxWorkbook(workbook([xml]))).rejects.toThrow(reason)
  })
  it("bounds worksheets and strings before the library allocates a grid", async () => {
    await expect(parseXlsxWorkbook(workbook(Array(11).fill("")))).rejects.toThrow("10-sheet")
    await expect(parseXlsxWorkbook(workbook([`<row r="1"><c r="A1" t="inlineStr"><is><t>${"x".repeat(XLSX_LIMITS.cellCharacters + 1)}</t></is></c></row>`]))).rejects.toThrow("32,768-character")
    const repeated = Array.from({ length: 321 }, (_, i) => `<row r="${i + 1}"><c r="A${i + 1}" t="s"><v>0</v></c></row>`).join("")
    await expect(parseXlsxWorkbook(workbook([repeated], {}, { shared: `<sst><si><t>${"x".repeat(32768)}</t></si></sst>` }))).rejects.toThrow("10 MiB text")
  })
  it("refuses DTDs, macros and external relationships", async () => {
    await expect(parseXlsxWorkbook(workbook([""] , { "xl/workbook.xml": '<!DOCTYPE workbook [<!ENTITY payload "unsafe">]><workbook/>' }))).rejects.toThrow("declarations")
    await expect(parseXlsxWorkbook(workbook([""], { "xl/theme/unused.xml": '<!DOCTYPE theme><theme/>' }))).rejects.toThrow("declarations")
    await expect(parseXlsxWorkbook(workbook([""], { "xl/vbaProject.bin": "macro" }))).rejects.toThrow("Macros")
    await expect(parseXlsxWorkbook(workbook([""], { "xl/worksheets/_rels/sheet0.xml.rels": '<Relationships><Relationship Id="link" TargetMode="External" Target="https://untrusted.test"/></Relationships>' }))).rejects.toThrow("External")
  })
  it("bounds ignored XML complexity and rejects cells outside worksheet rows", async () => {
    await expect(parseXlsxWorkbook(workbook([""], { "xl/theme/unused.xml": "<a>".repeat(65) + "</a>".repeat(65) }))).rejects.toThrow("complexity")
    await expect(parseXlsxWorkbook(workbook(['<c r="A1"><v>1</v></c>']))).rejects.toThrow("cell structure")
    await expect(parseXlsxWorkbook(workbook([""], { "xl/theme/unused.xml": "<a/><b/>" }))).rejects.toThrow("multiple roots")
  })
})

describe("actual ZIP expansion budget", () => {
  it("counts actual inflated output even with a falsified tiny originalSize", () => {
    const bytes = zipSync({ "bomb.xml": strToU8("x".repeat(100_000)) })
    const view = new DataView(bytes.buffer)
    view.setUint32(22, 1, true)
    for (let at = 0; at < bytes.length - 46; at++) if (view.getUint32(at, true) === 0x02014b50) view.setUint32(at + 24, 1, true)
    expect(() => unpackBoundedWorkbook(bytes, 4096)).toThrow("expanded ZIP")
  })
  it("rejects duplicate entries and traversal paths", () => {
    expect(() => unpackBoundedWorkbook(zipSync({ "../bad.xml": strToU8("x") }))).toThrow("unsafe path")
    const original = zipSync({ "one.xml": strToU8("x"), "two.xml": strToU8("x") })
    const duplicate = original.slice(), from = strToU8("two.xml"), to = strToU8("one.xml")
    for (let at = 0; at <= duplicate.length - from.length; at++) {
      if (from.every((value, i) => duplicate[at + i] === value)) duplicate.set(to, at)
    }
    expect(() => unpackBoundedWorkbook(duplicate)).toThrow("duplicate")
  })
  it("rejects truncated, encrypted/legacy and oversized inputs", () => {
    const valid = workbook([""])
    expect(() => unpackBoundedWorkbook(valid.slice(0, -2))).toThrow("incomplete")
    const corrupt = valid.slice(), view = new DataView(corrupt.buffer)
    for (let at = 0; at < corrupt.length - 46; at++) if (view.getUint32(at, true) === 0x02014b50) { view.setUint32(at + 16, 1234, true); break }
    expect(() => unpackBoundedWorkbook(corrupt)).toThrow("checksum")
    const encrypted = valid.slice()
    new DataView(encrypted.buffer).setUint16(6, 1, true)
    expect(() => unpackBoundedWorkbook(encrypted)).toThrow("Encrypted workbooks")
    expect(() => unpackBoundedWorkbook(Uint8Array.of(0xd0, 0xcf, 0x11, 0xe0))).toThrow("Encrypted or legacy")
    expect(() => unpackBoundedWorkbook(new Uint8Array(XLSX_LIMITS.compressedBytes + 1))).toThrow("5 MiB input")
  })
})
