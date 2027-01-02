// @vitest-environment node
import { strToU8, zipSync } from "fflate"
import { describe, expect, it } from "vitest"
import { datesTold, entryNoticeText, europeanEntry, mergeEntries, newEntries, readEntries, withoutRanges } from "../sheet-entry-notice"

const RELS = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
// 0 General, 1 a built-in date, 2 a custom date, 3 an amount, 4 text, 5 only a time, 6 a month
const STYLES = `<styleSheet><numFmts count="2"><numFmt numFmtId="164" formatCode="dd&quot;. &quot;mm\\.yyyy"/><numFmt numFmtId="165" formatCode="[Red]#,##0.00&quot; Kč md&quot;"/></numFmts><cellStyleXfs><xf numFmtId="14"/></cellStyleXfs><cellXfs count="7"><xf numFmtId="0"/><xf numFmtId="14"/><xf numFmtId="164"><alignment/></xf><xf numFmtId="165"/><xf numFmtId="49"/><xf numFmtId="20"/><xf numFmtId="17"/></cellXfs></styleSheet>`
function book(sheets: Array<[name: string, rows: string]>, properties = "", styles = STYLES): Uint8Array {
  return zipSync({
    "xl/workbook.xml": strToU8(`<workbook xmlns:r="${RELS}">${properties}<sheets>${sheets.map(([name], i) => `<sheet name="${name}" sheetId="${i + 1}" r:id="rId${i + 1}"/>`).join("")}</sheets></workbook>`),
    "xl/_rels/workbook.xml.rels": strToU8(`<Relationships>${sheets.map((_, i) => `<Relationship Id="rId${i + 1}" Type="${RELS}/worksheet" Target="worksheets/sheet${i + 1}.xml"/>`).join("")}</Relationships>`),
    "xl/styles.xml": strToU8(styles),
    ...Object.fromEntries(sheets.map(([, rows], i) => [`xl/worksheets/sheet${i + 1}.xml`, strToU8(`<worksheet><cols><col min="1" max="1"/></cols><sheetData>${rows}</sheetData></worksheet>`)])),
  })
}
const text = (at: string, value: string, s = 0) => `<c r="${at}" s="${s}" t="inlineStr"><is><t xml:space="preserve">${value}</t></is></c>`
const say = async (file: Uint8Array, touched: string[]) => { const found = mergeEntries(null, touched, newEntries(await readEntries(file, touched), datesTold())); return found ? entryNoticeText(found) : "" }
// 6 May 2026 as Excel counts days.
const MAY = 46148

describe("a text that was meant as a value", () => {
  it.each([
    ["1,5", "number", "1.5"], ["-0,25", "number", "-0.25"], ["1 234,50", "number", "1234.50"], ["1\u00a0234\u00a0567,8", "number", "1234567.8"], ["1.234,50", "number", "1234.50"],
    ["12,5 %", "percent", "12.5%"], ["100 Kč", "amount", "100"], ["1 500,50 Kč", "amount", "1500.50"], ["250,- Kč", "amount", "250"], ["€ 99,90", "amount", "99.90"], ["1.500 EUR", "amount", "1500"], ["99.90 Kč", "amount", "99.90"], ["€ 0.5", "amount", "0.5"], ["1,234.50 Kč", "amount", "1234.50"],
    ["23.12.2026", "date", "2026-12-23"], ["5. 6. 2026", "date", "2026-06-05"], ["23/12/2026", "date", "2026-12-23"], ["29.2.2028", "date", "2028-02-29"],
  ])("%s", (raw, kind, type) => expect(europeanEntry(raw)).toEqual({ kind, type }))
  it.each([["1 500", "1500"], ["12\u00a0500", "12500"], ["-1 500", "-1500"], ["123 456", "123456"], ["1 234 567", "1234567"]])("%s may be a number", (raw, type) => expect(europeanEntry(raw)).toEqual({ kind: "number", type, unsure: true }))
  it.each([
    "777 123 456", "+420 777 123 456", "00420777123456", "1.2.3", "2.10.0", "v1,5", "192.168.1.1", "10.0.0.1", "AB-1,5", "12-34", "10-20", "1-5", "1,5-2,5", "1,2,3", "01,5", "007", "602 00", "110 00", "12 345 678", "1 234 567 890", "+1 234 567 890", "1.234", "12 34,5",
    "30.2.2026", "31.13.2026", "29.2.2027", "23.12.26", "23.12.", "12.2026", "2026/12", "1.1.0.2026", "12-2026", "123/45", "1234567890/0100", "760506/1234", "8:30", "100", "100 ks", "Kč", "1,5 kg", "1,5x", "", ",5", "5,",
  ])("leaves %s alone", raw => expect(europeanEntry(raw)).toBeUndefined())
})

describe("the notice after a save", () => {
  it("names one text with what to type", async () => {
    expect(await say(book([["Data", `<row r="2">${text("A2", "x")}${text("B2", "1,5")}</row>`]]), ["'Data'!B2"])).toBe("B2 was saved as text, not as a number. Type 1.5 instead.")
    expect(await say(book([["Data", `<row r="2">${text("B2", "23.12.2026")}</row>`]]), ["Data!B2"])).toBe("B2 was saved as text, not as a date. In a cell with a date format, type 2026-12-23 instead.")
  })
  it("says only what to do if grouped digits were meant as a number", async () => {
    expect(await say(book([["Data", `<row r="2">${text("B2", "123 456")}</row>`]]), ["Data!B2"])).toBe("B2 was saved as text. If you meant a number, type 123456.")
    expect(await say(book([["Data", `<row r="2">${text("B2", "123 456 Kč")}</row>`]]), ["Data!B2"])).toBe("B2 was saved as text, not as an amount. Type 123456 instead.")
    expect(await say(book([["Data", `<row r="2">${text("B2", "123 456")}${text("C2", "1,5")}</row>`]]), ["Data!B2:C2"])).toBe("B2 and C2 were saved as text. If you meant numbers or dates, type numbers as 1.5, and dates as 2026-12-23 in cells with a date format.")
    expect(await say(book([["Data", `<row r="2">${text("B2", "777 123 456")}</row>`]]), ["Data!B2"])).toBe("")
  })
  it("writes out a date whose day and month could be swapped, in a built-in and a custom date format", async () => {
    const row = `<row r="4"><c r="C4" s="1"><v>${MAY}</v></c><c r="D4" s="2"><v>${MAY}.5</v></c></row>`
    expect(await say(book([["Data", row]]), ["Data!C4"])).toBe("C4 was saved as 6 May 2026. If you meant 5 June 2026, type 2026-06-05.")
    expect(await say(book([["Data", row]]), ["Data!C4:D4"])).toBe("C4 was saved as 6 May 2026 and D4 as 6 May 2026. If you meant 5 June 2026 in C4, type 2026-06-05.")
    expect(await say(book([["Data", `<row r="4"><c r="C4" s="1"><v>${MAY - 1462}</v></c></row>`]], `<workbookPr date1904="1"/>`), ["Data!C4"])).toContain("6 May 2026")
  })
  it("is quiet about dates that read one way, other formats, formulas and cells kept as text", async () => {
    const rows = `<row r="1"><c r="A1" s="1"><v>${MAY - 1}</v></c><c r="B1" s="1"><v>${MAY + 20}</v></c><c r="C1" s="3"><v>${MAY}</v></c><c r="D1" s="5"><v>${MAY}</v></c><c r="E1" s="6"><v>${MAY}</v></c><c r="F1"><v>${MAY}</v></c><c r="G1" s="1"><f>TODAY()</f><v>${MAY}</v></c>${text("H1", "1,5", 4)}<c r="I1" t="s"><v>${MAY}</v></c><c r="J1" s="1"/><c r="K1" t="str"><f>A1&amp;""</f><v>1,5</v></c></row>`
    expect(await say(book([["Data", rows]]), ["Data!A1:K1"])).toBe("")
  })
  it("looks only at the cells this save changed, on their own sheet", async () => {
    const rows = `<row r="1">${text("A1", "1,5")}${text("B1", "2,5")}</row><row r="2">${text("A2", "3,5")}</row>`
    const file = book([["One", rows], ["It&apos;s", rows]])
    expect((await readEntries(file, ["'It''s'!B1"]))?.found).toEqual([{ sheet: "It's", row: 1, col: 2, kind: "number", type: "2.5" }])
    expect(await say(file, ["'It''s'!B1"])).toBe("'It''s'!B1 was saved as text, not as a number. Type 2.5 instead.")
    expect(await say(file, ["One!C9"])).toBe("")
  })
  it("sums many cells up in one sentence of each kind", async () => {
    const rows = Array.from({ length: 6 }, (_, i) => `<row r="${i + 1}">${text(`A${i + 1}`, "1,5")}<c r="AB${i + 1}" s="1"><v>${MAY}</v></c></row>`).join("")
    expect(await say(book([["Data", rows]]), ["Data!A1:AB6"])).toBe("AB1 was saved as 6 May 2026, AB2 as 6 May 2026 and AB3 as 6 May 2026. If you meant 5 June 2026 in AB1, type 2026-06-05. Check 3 other dates too. A1, A2, A3 and 3 more cells were saved as text, not as numbers or dates. Type numbers as 1.5, and dates as 2026-12-23 in cells with a date format.")
  })
  it("says once why dates typed the same way in one column came out as a date and as text", async () => {
    const rows = `<row r="1">${text("C1", "23.12.2026", 1)}${text("D1", "1,5")}</row><row r="2"><c r="C2" s="1"><v>${MAY}</v></c></row>`
    expect(await say(book([["Data", rows]]), ["Data!C1:C2"])).toBe("C2 was saved as 6 May 2026 and C1 as text, because dates are read with the month first here. If you meant 5 June 2026 in C2, type 2026-06-05. Type C1 as 2026-12-23.")
    expect(await say(book([["Data", rows]]), ["Data!C1:D2"])).toBe("C2 was saved as 6 May 2026 and C1 as text, because dates are read with the month first here. If you meant 5 June 2026 in C2, type 2026-06-05. Type C1 as 2026-12-23. Check 1 other cell too.")
  })
  it("never offers the opposite date for a cell it named, and is quiet about dates after Got it", async () => {
    const told = datesTold(), save = async (cells: string, touched: string[]) => mergeEntries(null, touched, newEntries(await readEntries(book([["Data", `<row r="4">${cells}</row>`]]), touched), told))
    const date = (at: string, serial: number) => `<c r="${at}" s="1"><v>${serial}</v></c>`
    expect(entryNoticeText((await save(date("C4", MAY), ["Data!C4"]))!)).toBe("C4 was saved as 6 May 2026. If you meant 5 June 2026, type 2026-06-05.")
    expect(await save(date("C4", MAY + 30), ["Data!C4"])).toBeNull()
    expect(entryNoticeText((await save(`${date("C4", MAY + 30)}${text("C4", "23.12.2026")}`, ["Data!C4"]))!), "nor beside a text in its column").toBe("C4 was saved as text, not as a date. In a cell with a date format, type 2026-12-23 instead.")
    told.quiet = true
    expect(await save(date("D4", MAY), ["Data!D4"])).toBeNull()
    expect(await save(text("D4", "1,5"), ["Data!D4"])).not.toBeNull()
  })
  it("leaves out cells where another change was kept", async () => {
    const found = await readEntries(book([["It&apos;s", `<row r="1">${text("A1", "1,5")}${text("B1", "2,5")}</row>`]]), ["'It''s'!A1:B1"])
    expect(withoutRanges(found, [{ sheet: "It's", a1: "B1:B9" }])?.found.map(e => e.col)).toEqual([1])
  })
  it("reads the last cell of a sheet only to its own end", async () => {
    const file = book([["Data", `<row r="1">${text("A1", "1,5")}</row></sheetData><extLst><ext><xm:f>Data!A1</xm:f></ext></extLst><sheetData>`]])
    expect(await say(file, ["Data!A1"])).toContain("A1 was saved as text")
  })
  it.each([
    ["a number format of brackets", `<styleSheet><numFmts><numFmt numFmtId="164" formatCode="${"[".repeat(400_000)}"/></numFmts><cellXfs><xf numFmtId="164"/></cellXfs></styleSheet>`],
    ["one number format many cell formats use", `<styleSheet><numFmts><numFmt numFmtId="164" formatCode="${"[".repeat(1000)}"/></numFmts><cellXfs>${'<xf numFmtId="164"/>'.repeat(30_000)}</cellXfs></styleSheet>`],
    ["many starts of the cell formats", `<styleSheet>${"<cellXfs ".repeat(100_000)}</styleSheet>`],
    ["a long run of blanks", `<styleSheet><numFmts><numFmt ${" ".repeat(400_000)}/></numFmts></styleSheet>`],
  ])("is not held up by %s in a prepared file", async (_, styles) => {
    const from = performance.now()
    await readEntries(book([["Data", `<row r="1">${text("A1", "1,5")}</row>`]], "", styles), ["Data!A1"])
    expect(performance.now() - from).toBeLessThan(1000)
  })
  it("drops a cell once it is typed again and keeps the others", async () => {
    const one = await readEntries(book([["Data", `<row r="1">${text("A1", "1,5")}${text("B1", "2,5")}</row>`]]), ["Data!A1:B1"])
    const two = await readEntries(book([["Data", `<row r="1"><c r="A1"><v>1.5</v></c>${text("B1", "2,5")}</row>`]]), ["Data!A1"])
    const kept = mergeEntries(mergeEntries(null, ["Data!A1:B1"], one), ["Data!A1"], two)
    expect(kept?.found.map(e => e.col)).toEqual([2])
    expect(mergeEntries(kept, ["Data!B1"], null)).toBeNull()
  })
  it("says nothing of a file it cannot read or a scan that was ended", async () => {
    expect(await readEntries(strToU8("not a workbook"), ["Data!A1"])).toBeNull()
    expect(await readEntries(book([["Data", `<row r="1">${text("A1", "1,5")}</row>`]]), ["Data!A1"], AbortSignal.abort())).toBeNull()
  })
  it("finds the last cell of a sheet as large as a customer's, and stops after the last changed row", async () => {
    const rows = Array.from({ length: 23_000 }, (_, i) => `<row r="${i + 1}" spans="1:10">${"BCDEFGHIJ".split("").map(c => `<c r="${c}${i + 1}" s="3"><v>${i * 17.25}</v></c>`).join("")}${text(`K${i + 1}`, "2,5")}</row>`).join("")
    const file = book([["Data", rows], ["Other", rows]]), time = async (touched: string[]) => { const from = performance.now(), found = await readEntries(file, touched); return { ms: Math.round(performance.now() - from), found } }
    const top = await time(["Data!K3"]), end = await time(["Data!K23000"]), many = await time(["Data!A1:K23000"]), none = await time(["Data!A1:J23000"])
    console.info(`230 000 cells per sheet, ${(rows.length / 1e6).toFixed(1)} MB: top ${top.ms} ms, end ${end.ms} ms, all ${many.ms} ms, all without a finding ${none.ms} ms`)
    expect(top.found?.found).toHaveLength(1)
    expect(end.found?.found).toEqual([{ sheet: "Data", row: 23_000, col: 11, kind: "number", type: "2.5" }])
    expect(many.found).toMatchObject({ more: true })
    expect(many.found?.found).toHaveLength(200)
  })
})
