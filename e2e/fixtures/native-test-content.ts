import { expect, type APIRequestContext, type Page } from "@playwright/test"
import { strFromU8, unzipSync } from "fflate"
import { emptyGridCraftWorkbook } from "../../lib/mooring/gridcraft-empty-workbook"
import type { NativeApplication, NativePage } from "../acceptance/prd/craft-lease/native"
import { sheetCell, wordText } from "../acceptance/prd/craft-proposal/native"

export async function initializeNative(api: APIRequestContext, doc: NativePage) {
  const query = new URLSearchParams({ workspace_id: doc.workspaceId })
  if (doc.application === "gridcraft") {
    const status = await api.get("/api/v1/documents/status?" + query)
    expect(status.status()).toBe(200)
    if ((await status.json()).gridcraft_workbook) {
      const url = "/api/v1/pages/" + encodeURIComponent("@" + doc.pageId) + "/craft/initialize?" + query
      const init = await api.post(url, {
        data: { application_id: doc.application, bytes: Buffer.from(emptyGridCraftWorkbook()).toString("base64") },
      })
      expect(init.status()).toBe(201)
      const { session_token: token, session_id: sessionId, generation } = await init.json()
      const release = await doc.leaseOp(api, { token, sessionId }, "release", { generation })
      expect(release.status()).toBe(200)
      return
    }
  }
  expect(await doc.initialize(api), "Native editor available").toBe(true)
}

// These tests write consecutive paragraphs or cells A1, A2, ... in a blank document.
// Read cells by address. Merely finding a marker in sharedStrings proves nothing.
export async function testContent(page: Page, app: NativeApplication, bytes: Buffer) {
  if (app === "gridcraft" && bytes.subarray(0, 2).toString() === "PK") {
    const files = unzipSync(bytes, { filter: f => /^xl\/(sharedStrings|worksheets\/sheet1)\.xml$/.test(f.name) })
    const strings = files["xl/sharedStrings.xml"]
    const sheet = files["xl/worksheets/sheet1.xml"]
    if (!sheet) throw new Error("Missing worksheet")
    return page.evaluate(({ sheet, strings }) => {
      const xml = (s: string) => new DOMParser().parseFromString(s, "application/xml")
      const text = (e: Element) => Array.from(e.getElementsByTagNameNS("*", "t"), t => t.textContent).join("")
      const lookup = strings ? Array.from(xml(strings).getElementsByTagNameNS("*", "si"), text) : []
      const cells = Array.from(xml(sheet).getElementsByTagNameNS("*", "c"))
      return cells.flatMap(cell => {
        const type = cell.getAttribute("t")
        const raw = cell.getElementsByTagNameNS("*", "v")[0]?.textContent
        const value = type === "inlineStr" ? text(cell) : type === "s" ? lookup[Number(raw)] : raw
        return value ? [{ address: cell.getAttribute("r"), value }] : []
      }).map(({ address, value }, i) => {
        if (address !== "A" + (i + 1)) throw new Error("Unexpected populated cell " + address)
        return value
      })
    }, { sheet: strFromU8(sheet), strings: strings && strFromU8(strings) })
  }
  const data = JSON.parse(bytes.toString("utf8"))
  if (app === "wordcraft") return wordText(data).split("\n").filter(Boolean)
  return Array.from({ length: data.sheets[0].cells.len }, (_, row) => sheetCell(data, row, 0))
}
