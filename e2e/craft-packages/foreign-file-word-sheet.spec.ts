// Word and Sheet keep the one document Crewship opened. Open, New and a dropped file change
// nothing, neither at once nor through the automatic save, and ordinary saves go on.
import { expect, test, type Frame, type Page } from "@playwright/test"
import { strFromU8, strToU8, unzipSync, zipSync } from "fflate"
import { emptyGridCraftWorkbook } from "../../lib/mooring/gridcraft-empty-workbook"
import { apiAs, loginStorageState } from "../acceptance/prd/auth"
import * as N from "../acceptance/prd/outage-lostack/native"

const ORIGIN = process.env.CRAFT_GATE_ORIGIN ?? ""
const WORKSPACE = process.env.CRAFT_GATE_WORKSPACE ?? ""
const ACCOUNT = { email: process.env.CRAFT_GATE_EMAIL ?? "", password: process.env.CRAFT_GATE_PASSWORD ?? "" }
const SAVE_MS = 45_000
const FOREIGN = "foreignfiletext"

const xml = (body: string) => strToU8(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n${body}`)

/** A Word file with one paragraph. */
const wordFile = () => zipSync({
  "[Content_Types].xml": xml('<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>'),
  "_rels/.rels": xml('<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/></Relationships>'),
  "word/document.xml": xml(`<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>${FOREIGN}</w:t></w:r></w:p><w:sectPr/></w:body></w:document>`),
})

/** The blank workbook with another sheet name. */
function sheetFile() {
  const files = unzipSync(emptyGridCraftWorkbook())
  const book = strFromU8(files["xl/workbook.xml"])
  const renamed = book.replace(/(<(?:\w+:)?sheet\b[^>]*\bname=")[^"]*/, `$1${FOREIGN}`)
  expect(renamed, "the other workbook has a sheet name of its own").not.toBe(book)
  return zipSync({ ...files, "xl/workbook.xml": strToU8(renamed) })
}

const drop = (frame: Frame, name: string, bytes: Uint8Array) => frame.locator("canvas").first().evaluate((canvas, file) => {
  const dataTransfer = new DataTransfer()
  dataTransfer.items.add(new File([Uint8Array.from(atob(file.bytes), c => c.charCodeAt(0))], file.name))
  for (const type of ["dragenter", "dragover", "drop"]) canvas.dispatchEvent(new DragEvent(type, { bubbles: true, cancelable: true, dataTransfer }))
}, { name, bytes: Buffer.from(bytes).toString("base64") })

for (const { app, title, file, make } of [
  { app: "wordcraft", title: "Word", file: "other.docx", make: wordFile },
  { app: "gridcraft", title: "Sheet", file: "other.xlsx", make: sheetFile },
] as const) {
  test(`${title} never puts another file in place of the document Crewship opened`, async ({ browser }) => {
    expect(ORIGIN && WORKSPACE && ACCOUNT.email && ACCOUNT.password, "CRAFT_GATE_ORIGIN, _WORKSPACE, _EMAIL and _PASSWORD are required").toBeTruthy()
    const other = make()
    const api = await apiAs(ORIGIN, await loginStorageState(ORIGIN, ACCOUNT))
    const context = await browser.newContext({ baseURL: ORIGIN, storageState: await loginStorageState(ORIGIN, ACCOUNT), viewport: N.VIEWPORT })
    try {
      const ref = await N.createNative(api, WORKSPACE, app, `Foreign file ${title}`, app === "gridcraft" ? emptyGridCraftWorkbook() : undefined)
      const saves = N.instrument(context)
      const page: Page = await context.newPage()
      let choosers = 0
      page.on("filechooser", (chooser) => {
        choosers++
        void chooser.setFiles({ name: file, mimeType: "application/octet-stream", buffer: Buffer.from(other) })
      })
      await N.openEditor(page, ref)
      const frame = await N.acquire(page, app)

      /** Types `text`, saves, and returns the new version. */
      const saved = async (text: string, cell: string, after: string) => {
        await N.typeMarker(page, frame, app, text, cell)
        await page.keyboard.press("Control+s")
        await expect.poll(async () => (await N.readHead(api, ref)).text.toLowerCase().includes(text), { timeout: SAVE_MS, message: `the document holds ${text}` }).toBe(true)
        expect(await N.waitSaved(page, SAVE_MS, after), "the editor shows the save").toBeTruthy()
        const head = await N.readHead(api, ref)
        expect(BigInt(head.version), "the save made a version").toBeGreaterThan(BigInt(after))
        return head
      }

      const first = `first${Date.now().toString(36)}`
      const before = await saved(first, "B2", ref.initVersion)
      const sent = saves.length

      for (const [what, attempt] of [
        ["Open", () => page.keyboard.press("Control+o")],
        ["New", () => page.keyboard.press("Control+n")],
        ["a dropped file", () => drop(frame, file, other)],
      ] as const) {
        await attempt()
        // Longer than the automatic save waits after a change.
        await N.pause(6_000)
        expect(choosers, `${what} asks for no file`).toBe(0)
        expect(saves, `${what} sends no save`).toHaveLength(sent)
        expect(await N.status(page), `${what} leaves the editor connected`).toMatch(/^(Saved|Ready to edit)/)
        const now = await N.readHead(api, ref)
        expect({ version: now.version, hash: now.hash }, `${what} leaves the document as it was`).toEqual({ version: before.version, hash: before.hash })
        // Sheet shows its message in a box.
        await page.keyboard.press("Escape")
      }

      const second = `second${Date.now().toString(36)}`
      const after = await saved(second, "B3", before.version)
      expect(after.text.toLowerCase(), "the document keeps its own text").toContain(first)
      expect(after.text, "nothing of the other file is in it").not.toContain(FOREIGN)
    } finally {
      await context.close()
      await api.dispose()
    }
  })
}
