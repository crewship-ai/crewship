// The editor keeps one Crewship document. Open, New, the place of the "+" and a dropped design
// file open nothing: the save after each is of the document. Save As is a download.
import { randomUUID } from "node:crypto"
import { readFile } from "node:fs/promises"
import { expect, test, type Page } from "@playwright/test"
import { strFromU8, strToU8, unzipSync, zipSync } from "fflate"
import { apiAs, loginStorageState } from "../acceptance/prd/auth"
import * as N from "../acceptance/prd/outage-lostack/native"

const ORIGIN = process.env.CRAFT_GATE_ORIGIN ?? ""
const WORKSPACE = process.env.CRAFT_GATE_WORKSPACE ?? ""
const ACCOUNT = { email: process.env.CRAFT_GATE_EMAIL ?? "", password: process.env.CRAFT_GATE_PASSWORD ?? "" }
const CONNECT_MS = 60_000
const SAVE_MS = 45_000
const UNSAVED = "Unsaved changes · save in the app"

interface Design { name: string; nodes: Record<string, { id: number; type: string }> }
const design = (bytes: Uint8Array) => JSON.parse(strFromU8(unzipSync(bytes)["document.json"])) as Design
const ids = (bytes: Uint8Array, type?: string) => Object.values(design(bytes).nodes).filter(node => !type || node.type === type).map(node => node.id)

function editor(page: Page) {
  const host = page.getByTestId("file-craft-editor")
  const status = host.getByTestId("craft-status-bar").getByRole("status")
  const canvas = host.frameLocator("iframe").locator("canvas")
  // FigCraft takes input on animation frames.
  const painted = () => canvas.evaluate(() => new Promise<void>(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))))
  /** A picture of the first tabs. */
  const tabs = async () => {
    const box = (await canvas.boundingBox())!
    return (await page.screenshot({ clip: { x: box.x, y: box.y, width: 600, height: 40 } })).toString("base64")
  }
  /** Where the open design's tab ends, or 0 while there is none: it is lit against the bar. Home's place is before x = 56. */
  const tabEnd = async () => page.evaluate(async data => {
    const image = await createImageBitmap(new Blob([Uint8Array.from(atob(data), c => c.charCodeAt(0))], { type: "image/png" }))
    const context = new OffscreenCanvas(image.width, image.height).getContext("2d")!
    context.drawImage(image, 0, 0)
    const row = context.getImageData(0, 8, image.width, 1).data
    const lit = (x: number) => [0, 1, 2].some(channel => Math.abs(row[4 * x + channel] - row[4 * (image.width - 1) + channel]) > 8)
    let end = 64
    while (end < image.width && lit(end)) end++
    return end === 64 ? 0 : end
  }, await tabs())
  return {
    status,
    painted,
    tabs,
    /** Drops a file on the design and waits until the editor shows its message. */
    drop: async (name: string, bytes: Uint8Array) => {
      const picture = async () => (await canvas.screenshot()).toString("base64")
      await painted()
      const before = await picture()
      await canvas.evaluate((element, file) => {
        const box = element.getBoundingClientRect(), dataTransfer = new DataTransfer()
        dataTransfer.items.add(new File([Uint8Array.from(atob(file.data), c => c.charCodeAt(0))], file.name))
        element.dispatchEvent(new DragEvent("drop", {
          dataTransfer, bubbles: true, cancelable: true, clientX: box.x + box.width / 2, clientY: box.y + box.height / 2,
        }))
      }, { name, data: Buffer.from(bytes).toString("base64") })
      await expect.poll(picture, { timeout: 30_000, message: "the editor answers the drop" }).not.toBe(before)
      await painted()
    },
    ready: async () => {
      await expect(status).toHaveText(/^Editing/, { timeout: CONNECT_MS })
      await expect.poll(tabEnd, { timeout: CONNECT_MS, message: "the design is open" }).toBeGreaterThan(0)
    },
    /** Clicks where FigCraft has its "+" outside Crewship: right after the last tab. */
    plus: async () => {
      await canvas.click({ position: { x: await tabEnd() + 22, y: 20 } })
      await painted()
    },
    /** Draws a rectangle that starts `dx` from the middle of the canvas. */
    draw: async (dx: number) => {
      await painted()
      await canvas.click({ position: { x: 530, y: 420 } })
      await painted()
      await page.keyboard.press("r")
      await painted()
      const box = (await canvas.boundingBox())!
      const x = box.x + box.width / 2 + dx, y = box.y + box.height / 2 - 60
      await page.mouse.move(x, y)
      await page.mouse.down()
      await page.mouse.move(x + 110, y + 120, { steps: 10 })
      await page.mouse.up()
      await painted()
      await expect(status).toHaveText(UNSAVED, { timeout: 15_000 })
    },
    /** Presses `keys` and returns the file the page downloads. */
    download: async (keys: string) => {
      const [download] = await Promise.all([page.waitForEvent("download", { timeout: SAVE_MS }), page.keyboard.press(keys)])
      return { name: download.suggestedFilename(), raw: await readFile(await download.path()) }
    },
  }
}

test("figcraft opens no other file and saves only the document Crewship opened", async ({ browser }) => {
  expect(ORIGIN && WORKSPACE && ACCOUNT.email && ACCOUNT.password, "CRAFT_GATE_ORIGIN, _WORKSPACE, _EMAIL and _PASSWORD are required").toBeTruthy()
  const api = await apiAs(ORIGIN, await loginStorageState(ORIGIN, ACCOUNT))
  const context = await browser.newContext({ baseURL: ORIGIN, storageState: await loginStorageState(ORIGIN, ACCOUNT), viewport: N.VIEWPORT, acceptDownloads: true })
  try {
    const sample = await readFile(new URL("../../public/craft-samples/glass-and-vectors.figcraft", import.meta.url))
    const blank = await readFile(new URL("../../internal/craftapps/blank/blank.figcraft", import.meta.url))
    // A valid design with a name of its own and no rectangle.
    const foreignName = `foreign-${randomUUID()}`
    const foreign = zipSync({ ...unzipSync(blank), "document.json": strToU8(JSON.stringify({ ...design(blank), name: foreignName })) })
    expect(ids(foreign, "rectangle")).toEqual([])

    const ref = await N.createNative(api, WORKSPACE, "figcraft", "Foreign file FigCraft", sample)
    const head = () => N.readDocument(api, ref, "figcraft")
    const saves = N.instrument(context)
    const page = await context.newPage()
    const app = editor(page)
    await page.goto(N.editorURL(ref))
    await app.ready()

    /** An ordinary save: a new version with everything `before` had and `added` rectangles more. */
    const saved = async (before: { version: string; raw: Buffer }, added: number) => {
      await page.keyboard.press("ControlOrMeta+s")
      await expect(app.status).toHaveText("Saved", { timeout: SAVE_MS })
      const now = await head()
      expect(BigInt(now.version), "the save made a version").toBeGreaterThan(BigInt(before.version))
      expect(design(now.raw).name, "the version is the document").toBe(design(sample).name)
      expect(ids(now.raw)).toEqual(expect.arrayContaining(ids(before.raw)))
      expect(ids(now.raw)).toHaveLength(ids(before.raw).length + added)
      expect(ids(now.raw, "rectangle")).toHaveLength(ids(before.raw, "rectangle").length + added)
      return now
    }
    /** Nothing was sent, the document is the same and its own changes still count as unsaved. */
    const untouched = async (before: { version: string; raw: Buffer }, sent: number) => {
      await expect(app.status).toHaveText(UNSAVED)
      expect(saves, "no save was sent").toHaveLength(sent)
      const now = await head()
      expect(now.version).toBe(before.version)
      expect(now.raw.equals(before.raw), "the document is the same byte for byte").toBe(true)
    }

    await app.draw(-140)
    let doc = await saved({ version: ref.initVersion, raw: sample }, 1)

    // The document has an unsaved rectangle each time the person tries to get to another file.
    let choosers = 0, downloads = 0
    page.on("filechooser", () => { choosers++ })
    page.on("download", () => { downloads++ })
    const ways: [string, number, () => Promise<unknown>][] = [
      ["a dropped file", 30, () => app.drop(`${foreignName}.figcraft`, foreign)],
      ["Open", -100, () => page.keyboard.press("ControlOrMeta+o")],
      ["New", 0, () => page.keyboard.press("ControlOrMeta+n")],
      ["the place of the +", -30, app.plus],
    ]
    for (const [what, dx, tryIt] of ways) {
      await app.draw(dx)
      const sent = saves.length, tabs = await app.tabs()
      await tryIt()
      await app.painted()
      expect(await app.tabs(), `${what} opens no document`).toBe(tabs)
      await untouched(doc, sent)
      // The save is of the document in front: an empty one there would replace everything.
      doc = await saved(doc, 1)
    }
    expect(choosers, "no file was asked for").toBe(0)
    expect(downloads, "nothing was downloaded").toBe(0)

    // Save As is a copy, and the next save is an ordinary one.
    await app.draw(-55)
    const beforeCopy = saves.length
    const copy = await app.download("ControlOrMeta+Shift+s")
    expect(ids(copy.raw, "rectangle")).toHaveLength(ids(doc.raw, "rectangle").length + 1)
    await untouched(doc, beforeCopy)
    await saved(doc, 1)
  } finally {
    await context.close()
    await api.dispose()
  }
})
