// The editor keeps one Crewship document. Open, New, the place of the "+" and dropped files leave it alone, and a
// Save of any other drawing, and every Save As, is a download.
import { randomUUID } from "node:crypto"
import { readFile } from "node:fs/promises"
import { expect, test, type Page } from "@playwright/test"
import { apiAs, loginStorageState } from "../acceptance/prd/auth"
import * as N from "../acceptance/prd/outage-lostack/native"

const ORIGIN = process.env.CRAFT_GATE_ORIGIN ?? ""
const WORKSPACE = process.env.CRAFT_GATE_WORKSPACE ?? ""
const ACCOUNT = { email: process.env.CRAFT_GATE_EMAIL ?? "", password: process.env.CRAFT_GATE_PASSWORD ?? "" }
const CONNECT_MS = 60_000
const SAVE_MS = 45_000
const UNSAVED = "Unsaved changes · save in the app"
const REFUSED = "Add this file to Crewship to open it. Your document was not changed."

type CadWindow = Window & { cadcraft: { request: (method: string, params: unknown) => Promise<unknown> } }

/** The ends of every line in the drawing itself, as "x1,y1,x2,y2". */
function lines(bytes: Buffer): string[] {
  const rows = bytes.toString("latin1").split(/\r?\n/).map(row => row.trim())
  const found: Map<string, string>[] = []
  let section = "", line: Map<string, string> | undefined
  for (let i = 0; i + 1 < rows.length; i += 2) {
    const code = rows[i], value = rows[i + 1]
    if (code !== "0") {
      if (line && !line.has(code)) line.set(code, value)
      continue
    }
    line = undefined
    if (value === "SECTION") section = rows[i + 3]
    else if (section === "ENTITIES" && value === "LINE") found.push(line = new Map())
  }
  return found.map(groups => ["10", "20", "11", "21"].map(code => Number(groups.get(code)).toFixed(4)).join(",")).sort()
}

/** A line starts at `x`,456. The second point is typed relative to the first. */
const lineFrom = (x: number) => [x, 456, x + 789, 456 + 1234].map(n => n.toFixed(4)).join(",")

function editor(page: Page) {
  const host = page.getByTestId("file-craft-editor")
  const status = host.getByTestId("craft-status-bar").getByRole("status")
  const canvas = host.frameLocator("iframe").locator("canvas")
  /** Asks CADCraft itself, through the API it puts on its page. */
  const ask = (method: string, params: unknown = {}) =>
    canvas.evaluate((_, [m, p]) => (window as unknown as CadWindow).cadcraft.request(m as string, p), [method, params] as const)
  const lastMessage = async () => ((await ask("cmdline.state")) as { history: string[] }).history.at(-1)
  /** The drawing in front, by the name in the frame's title. */
  const drawing = async () => (await canvas.evaluate(() => document.title)).replace(/( •)? — CADCraft$/, "")
  const focus = async () => {
    // CADCraft takes input on animation frames.
    await canvas.evaluate(() => new Promise<void>(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))))
    await canvas.click({ position: { x: 530, y: 420 } })
  }
  return {
    status,
    drawing,
    lastMessage,
    focus,
    run: (command: string, params: unknown) => ask("engine.execute", { command, params }),
    ready: async () => {
      await expect(status).toHaveText(/^Editing/, { timeout: CONNECT_MS })
      await expect.poll(drawing, { timeout: CONNECT_MS, message: "the document is open" }).toMatch(/\.dxf$/i)
    },
    /** Clicks where CADCraft has its "+" outside Crewship: in the tab bar, under the toolbar and the menus. */
    plus: () => canvas.click({ position: { x: 37, y: 69 } }),
    draw: async (x: number) => {
      await focus()
      for (const text of ["line", `${x},456`, "789,1234"]) {
        await page.keyboard.type(text, { delay: 45 })
        await page.keyboard.press("Enter")
      }
      // CADCraft handles a shortcut before typed input of the same frame: a Ctrl+S that arrives together with the last
      // Enter cancels the line. The drawing has the line before anything else is pressed.
      await expect.poll(async () => JSON.stringify(((await ask("document.inspect")) as { entities: unknown }).entities), { timeout: 15_000, message: `the line from ${x} is drawn` }).toContain(`"x":${x},"y":456`)
      await page.keyboard.press("Escape")
      await expect(status).toHaveText(UNSAVED, { timeout: 15_000 })
    },
    drop: (name: string, bytes: Buffer) => canvas.evaluate((element, file) => {
      const dataTransfer = new DataTransfer()
      dataTransfer.items.add(new File([Uint8Array.from(atob(file.data), c => c.charCodeAt(0))], file.name))
      for (const type of ["dragenter", "dragover", "drop"]) {
        element.dispatchEvent(new DragEvent(type, { dataTransfer, bubbles: true, cancelable: true }))
      }
    }, { name, data: bytes.toString("base64") }),
    /** Presses `keys` and returns the file the page downloads. */
    download: async (keys: string) => {
      const [download] = await Promise.all([page.waitForEvent("download", { timeout: SAVE_MS }), page.keyboard.press(keys)])
      return { name: download.suggestedFilename(), raw: await readFile(await download.path()) }
    },
  }
}

test("cadcraft saves only the document Crewship opened and opens no other file", async ({ browser }) => {
  expect(ORIGIN && WORKSPACE && ACCOUNT.email && ACCOUNT.password, "CRAFT_GATE_ORIGIN, _WORKSPACE, _EMAIL and _PASSWORD are required").toBeTruthy()
  const api = await apiAs(ORIGIN, await loginStorageState(ORIGIN, ACCOUNT))
  const context = await browser.newContext({ baseURL: ORIGIN, storageState: await loginStorageState(ORIGIN, ACCOUNT), viewport: N.VIEWPORT, acceptDownloads: true })
  try {
    const sample = await readFile(new URL("../../public/craft-samples/apartment.dxf", import.meta.url))
    const foreign = await readFile(new URL("../../internal/craftapps/blank/blank.dxf", import.meta.url))
    const foreignName = `foreign-${randomUUID()}.dxf`
    expect(lines(foreign), "the other drawing is empty").toEqual([])

    const ref = await N.createNative(api, WORKSPACE, "cadcraft", "Foreign file CAD", sample)
    const head = () => N.readDocument(api, ref, "dxf")
    const saves = N.instrument(context)
    const page = await context.newPage()
    let choosers = 0
    page.on("filechooser", () => { choosers++ })
    const cad = editor(page)
    await page.goto(N.editorURL(ref))
    await cad.ready()
    const own = await cad.drawing()

    /** An ordinary save: a new version with everything `before` had and the lines from `added`. */
    const saved = async (before: { version: string; raw: Buffer }, added: number[]) => {
      await cad.focus()
      await page.keyboard.press("ControlOrMeta+s")
      await expect(cad.status).toHaveText("Saved", { timeout: SAVE_MS })
      const now = await head()
      expect(BigInt(now.version), "the save made a version").toBeGreaterThan(BigInt(before.version))
      expect(lines(now.raw), "the version is the document").toEqual([...lines(before.raw), ...added.map(lineFrom)].sort())
      return now
    }
    /** Nothing was sent, the document is the same and its own changes still count as unsaved. */
    const untouched = async (before: { version: string; raw: Buffer }, sent: number) => {
      await expect(cad.status).toHaveText(UNSAVED)
      expect(saves, "no save was sent").toHaveLength(sent)
      const now = await head()
      expect(now.version).toBe(before.version)
      expect(now.raw.equals(before.raw), "the document is the same byte for byte").toBe(true)
    }

    await cad.draw(100)
    let doc = await saved({ version: ref.initVersion, raw: sample }, [100])

    // Every way to another drawing only says where to add the file.
    let sent = saves.length
    const ways: [string, number, () => Promise<unknown>][] = [
      ["Open", 200, () => page.keyboard.press("ControlOrMeta+o")],
      ["New", 300, () => page.keyboard.press("ControlOrMeta+n")],
      ["a dropped file", 400, () => cad.drop(foreignName, foreign)],
    ]
    for (const [what, x, tryIt] of ways) {
      await cad.draw(x)
      expect(await cad.lastMessage()).not.toBe(REFUSED)
      await tryIt()
      await expect.poll(cad.lastMessage, { timeout: 15_000, message: `${what} is refused` }).toBe(REFUSED)
      expect(await cad.drawing(), `${what} shows no other drawing`).toBe(own)
      await untouched(doc, sent)
      // The save is of the document: an empty drawing in front would replace everything.
      doc = await saved(doc, [x])
      sent = saves.length
    }
    await cad.draw(450)
    await cad.plus()
    expect(await cad.drawing(), "the place of the + shows no other drawing").toBe(own)
    await untouched(doc, sent)
    expect(choosers, "no file dialog opened").toBe(0)
    doc = await saved(doc, [450])

    // A script can still open another drawing. Both its saves are downloads: the first copy
    // must not become the document.
    await cad.draw(500)
    sent = saves.length
    await cad.run("open", { name: foreignName, data: foreign.toString("base64") })
    await expect.poll(cad.drawing, { timeout: 15_000 }).toBe(foreignName)
    const drawn: number[] = []
    for (const x of [600, 700]) {
      await cad.draw(x)
      drawn.push(x)
      const copy = await cad.download("ControlOrMeta+s")
      expect(copy.name).toBe(foreignName)
      expect(lines(copy.raw), "the copy holds the edits").toEqual(drawn.map(lineFrom).sort())
      await untouched(doc, sent)
    }

    await cad.run("document.prev", {})
    await expect.poll(cad.drawing, { timeout: 15_000 }).toBe(own)
    doc = await saved(doc, [500])

    // Save As of the document is a copy as well, and its next save is an ordinary one.
    await cad.draw(800)
    sent = saves.length
    const copy = await cad.download("ControlOrMeta+Shift+s")
    expect(lines(copy.raw)).toEqual([...lines(doc.raw), lineFrom(800)].sort())
    await untouched(doc, sent)
    await saved(doc, [800])
  } finally {
    await context.close()
    await api.dispose()
  }
})
