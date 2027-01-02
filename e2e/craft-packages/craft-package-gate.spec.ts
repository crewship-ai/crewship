// Craft package gate (tools/craft-components/README.md, "Browser gate"):
// a Craft package may be pinned only when its editor works with the real
// host. scripts/ci/craft-package-gate.sh starts a throwaway server that trusts
// the freshly built packages, installs them through the CLI and runs this spec in
// full Chromium. The PDF sample checks editor activation and original bytes. Other applications go through: open, edit, save, reopen, edit,
// save. The server's head must hold both markers, so the reopened editor started
// from the saved document rather than a blank one.
import { execFileSync } from "node:child_process"
import { randomUUID } from "node:crypto"
import { readFile } from "node:fs/promises"
import { fileURLToPath } from "node:url"
import { expect, test, type Browser, type ConsoleMessage, type Page, type Response } from "@playwright/test"
import { strToU8, unzipSync, zipSync } from "fflate"
import { watchEditorStart } from "./editor-start-report"
import { sampleResponses } from "./sample-responses"
import { emptyGridCraftNativeDocument } from "../../lib/mooring/gridcraft-empty"
import { emptyGridCraftWorkbook } from "../../lib/mooring/gridcraft-empty-workbook"
import workbookParts from "../../lib/mooring/gridcraft-empty-workbook-parts.json" with { type: "json" }
import { apiAs, loginStorageState, type StorageState } from "../acceptance/prd/auth"
import { openMore } from "../acceptance/prd/craft-session/frame"
import * as N from "../acceptance/prd/outage-lostack/native"
import { enableHistory, restoreFromHistory } from "./version-history"
import { activateWordDefault } from "./word-upgrade"

const ORIGIN = process.env.CRAFT_GATE_ORIGIN ?? ""
const WORKSPACE = process.env.CRAFT_GATE_WORKSPACE ?? ""
const ACCOUNT = { email: process.env.CRAFT_GATE_EMAIL ?? "", password: process.env.CRAFT_GATE_PASSWORD ?? "" }
const CONNECT_MS = 60_000
const SAVE_MS = 45_000
// The host's own refusals. Any of them means the package must not be pinned.
const REFUSED = /did not connect safely|cannot be opened safely|connection to the editor ended|only available at|could not be converted/

let owner: StorageState
test.beforeAll(async () => {
  expect(ORIGIN && WORKSPACE && ACCOUNT.email && ACCOUNT.password, "CRAFT_GATE_ORIGIN, _WORKSPACE, _EMAIL and _PASSWORD are required").toBeTruthy()
  owner = await loginStorageState(ORIGIN, ACCOUNT)
})

/**
 * Opens the document in a new browser context with its own login and waits for the
 * editor's verified read-only start, failing at once on a host refusal. A login per
 * context: a context that refreshed its session rotates the refresh token, so a
 * second context started from the same cookies would be signed out.
 */
async function open(browser: Browser, ref: N.NativeRef, log: string[]): Promise<Page> {
  const context = await browser.newContext({ baseURL: ORIGIN, storageState: await loginStorageState(ORIGIN, ACCOUNT), viewport: N.VIEWPORT })
  const page = await context.newPage()
  await page.addInitScript(observeReady)
  page.on("console", (m) => { if (m.type() === "error" || m.type() === "warning") log.push(m.type()) })
  page.on("pageerror", () => log.push("pageerror"))
  // Only HTTP status codes and elapsed time reach the job log. A zero means
  // this stage had no response before the editor refused or timed out.
  const started = Date.now()
  const stages = { availability: 0, sessions: 0, document: 0, editor: 0 }
  const observe = (response: Response) => {
    const url = new URL(response.url())
    if (url.origin !== ORIGIN) return
    for (const stage of ["availability", "sessions", "document"] as const) {
      if (url.pathname.endsWith("/craft/" + stage)) stages[stage] = response.status()
    }
    if (url.pathname.startsWith("/_editor/b/") && url.pathname.endsWith("/index.html")) stages.editor = response.status()
  }
  page.on("response", observe)
  try {
    await page.goto(N.editorURL(ref))
    const ready = page.getByRole("status").filter({ hasText: /Read-only|Ready to edit/ }).first()
    const refused = page.getByText(REFUSED).first()
    await expect(ready.or(refused)).toBeVisible({ timeout: CONNECT_MS })
    if (await refused.isVisible()) throw new Error("The host refused to open the editor")
    return page
  } catch (error) {
    console.error("Craft editor startup failed", { elapsedMs: Date.now() - started, ...stages })
    await context.close().catch(() => {})
    throw error
  } finally {
    page.off("response", observe)
  }
}

// Word may capitalise a marker that starts a sentence ("Gate-wordcraft-…"). Markers are
// lower case and unique, so a case-insensitive match still identifies them.
const holds = (text: string, marker: string) => text.toLowerCase().includes(marker)

/** Read the cell from the persisted XLSX. A shared string elsewhere is insufficient. */
async function expectMarker(page: Page, app: N.NativeApp, head: N.Head, cell: string, marker: string) {
  if (app === "wordcraft") {
    expect(holds(head.text, marker), "the saved document holds " + marker).toBe(true)
    return
  }
  const sheet = head.workbookParts?.["xl/worksheets/sheet1.xml"]
  expect(sheet, "the saved XLSX contains Sheet1").toBeTruthy()
  const actual = await page.evaluate(({ sheet, strings, cell }) => {
    const parser = new DOMParser()
    const sheetDoc = parser.parseFromString(sheet, "application/xml")
    const item = Array.from(sheetDoc.getElementsByTagNameNS("*", "c")).find(node => node.getAttribute("r") === cell)
    const value = item?.getElementsByTagNameNS("*", "v")[0]?.textContent
    const text = (node?: Element) => node && Array.from(node.getElementsByTagNameNS("*", "t"), tag => tag.textContent).join("")
    if (item?.getAttribute("t") === "s" && value != null && strings) {
      const lookup = parser.parseFromString(strings, "application/xml")
      return text(lookup.getElementsByTagNameNS("*", "si")[Number(value)])
    }
    return item?.getAttribute("t") === "inlineStr" ? text(item) : value
  }, { sheet: sheet!, strings: head.workbookParts?.["xl/sharedStrings.xml"], cell })
  expect(actual, "the saved value at " + cell).toBe(marker)
}

function edited(status: string, after: string): boolean {
  const saved = status.match(/^Saved · version (\d+)/)
  return saved ? BigInt(saved[1]) > BigInt(after) : /^(Unsaved draft|Saving)/.test(status)
}

// The archived trace contains action timings only. Report individual milestones as they happen,
// so even a test deadline leaves evidence. Only fixed stage names, HTTP codes and times go out.
async function acquireForGate(page: Page, app: N.NativeApp, report = console.info) {
  const origin = new URL(page.url()).origin
  const started = Date.now()
  const mark = (stage: string) => report(`Craft ${app} edit +${Date.now() - started}ms ${stage}`)
  const observe = (response: Response) => {
    const url = new URL(response.url())
    if (url.origin !== origin) return
    const stage = url.pathname.match(/\/craft\/(lease\/acquire|lease|document|lease\/release)$/)?.[1]
    if (stage) mark(`${stage} HTTP ${response.status()}`)
  }
  const message = (entry: ConsoleMessage) => {
    const text = entry.text()
    if (text === `craft-gate:${app}:ready`) mark("editor ready")
    const failed = text.match(/^native_acquire_failed stage=(lease|read|mount|journal|recovery|final-proof|writable|busy) /)
    if (failed) mark(`refused at ${failed[1]}`)
  }
  page.on("response", observe)
  page.on("console", message)
  const startReported = await watchEditorStart(page, app, mark)
  mark("requesting editing")
  try {
    const frame = await N.acquire(page, app)
    mark("editing")
    return frame
  } catch (error) {
    mark("editing failed")
    throw error
  } finally {
    await startReported()
    page.off("response", observe)
    page.off("console", message)
  }
}

// Word starts another editor when a reader becomes a writer. Observe its handshake without
// starting the port or forwarding the message body.
function observeReady() {
  if (window !== window.top) return
  window.MessageChannel = class extends window.MessageChannel {
    constructor() {
      super()
      this.port1.addEventListener("message", ({ data }) => {
        if (data?.type === "wordcraft:ready" || data?.type === "gridcraft:ready") console.debug("craft-gate:" + data.type)
      })
    }
  }
}

/** Takes the lease, types a marker, saves with Ctrl+S and returns the new server version. */
async function editAndSave(page: Page, app: N.NativeApp, marker: string, cell: string, after: string): Promise<string> {
  const frame = await acquireForGate(page, app)
  await N.typeMarker(page, frame, app, marker, cell)
  // Save only once the editor has told the host about the edit: the host shows an
  // unsaved draft, a save in progress, or a save newer than `after`.
  await expect.poll(async () => edited(await N.status(page), after), { timeout: SAVE_MS, message: `the editor never reported the ${marker} edit` }).toBe(true)
  await page.keyboard.press("Control+s")
  const version = await N.waitSaved(page, SAVE_MS, after)
  expect(version, `no "Saved · version" after ${marker}; status: ${await N.status(page)}`).toBeTruthy()
  await N.release(page)
  return version!
}

test("WordCraft upgrade: old editor stays on its profile across live default activation", async ({ browser }, info) => {
  const oldBundle = process.env.CRAFT_GATE_RETAINED_WORD_BUNDLE
  test.skip(!oldBundle, "this run uses the historical WordCraft package as its default")
  const nextArchive = process.env.CRAFT_GATE_NEW_WORD_PACKAGE
  if (!nextArchive) throw new Error("the two-profile gate requires the next WordCraft package")

  const log: string[] = []
  const api = await apiAs(ORIGIN, owner)
  try {
    const { heading, table, media, image, original, ref, page, frame, previewURL } = await activateWordDefault(async () => {
      // This fixture is a synthetic demo document made with the historical model.
      const fixture = new URL("../../cmd/crewship/seeddata/showcase/word/02-zapis-z-porady.json", import.meta.url)
      const legacy = JSON.parse(await readFile(fixture, "utf8"))
      const heading = legacy.body[0]
      const table = legacy.body.find((block: { kind: string }) => block.kind === "table")
      expect(heading.props.style).toBe("Heading1")
      expect(table).toBeTruthy()
      const media = { "image1.png": "iVBORw0KGgoAAAANSUhEUgAAACAAAAAQCAYAAAB3AH1ZAAAAKElEQVR4nGMQibrznxJ8R0ODIsww6oBRB4w6YNQBow4YdcCoAwbaAQCfenQ9EOdSfAAAAABJRU5ErkJggg==" }
      legacy.media = media
      const image = { type: "image", media: "image1.png", w: 32, h: 16, alt: "Synthetic picture" }
      legacy.body.push({ kind: "para", text: "\uFFFC", runs: [{ len: 3 }], objects: [image] })

      const original = Buffer.from(JSON.stringify(legacy))
      const ref = await N.createNative(api, WORKSPACE, "wordcraft", "Retained Word profile", original)
      expect((await N.readHead(api, ref)).hash).toBe(N.sha256(original))
      const page = await open(browser, ref, log)
      const frame = await acquireForGate(page, "wordcraft")
      expect(frame.url()).toContain(`/b/${oldBundle}/index.html`)
      const previewURL = `/api/v1/pages/${encodeURIComponent("@" + ref.pageId)}/craft/preview?workspace_id=${encodeURIComponent(WORKSPACE)}`
      await openMore(page)
      const publish = page.getByRole("menuitem", { name: "Publish preview" })
      await expect(publish).toBeEnabled({ timeout: 30_000 })
      await publish.click({ timeout: 30_000 })
      await expect.poll(async () => (await api.get(previewURL)).status(), { timeout: 30_000 }).toBe(200)
      return { heading, table, media, image, original, ref, page, frame, previewURL }
    }, async () => {
      const install = await api.post("/api/v1/admin/instance/artifacts/applications/wordcraft/install", {
        data: await readFile(nextArchive), headers: { "Content-Type": "application/octet-stream" }, timeout: 120_000,
      })
      expect(install.status(), "activate the new WordCraft default").toBe(200)
    })
    expect(frame.url()).toContain(`/b/${oldBundle}/index.html`)
    const untouched = await N.readHead(api, ref)
    expect(untouched.version).toBe(ref.initVersion)
    expect(untouched.hash).toBe(N.sha256(original))
    const marker = "edit-through-retained-word-profile"
    await frame.locator("canvas").first().click({ position: { x: 520, y: 420 } })
    await N.typeMarker(page, frame, "wordcraft", marker, "B2")
    await expect.poll(async () => edited(await N.status(page), ref.initVersion), { timeout: SAVE_MS }).toBe(true)
    await page.keyboard.press("Control+s")
    const saved = await N.waitSaved(page, SAVE_MS, ref.initVersion)
    expect(saved).toBeTruthy()
    await N.release(page)
    await page.context().close()

    const again = await open(browser, ref, log)
    expect((await N.frameOf(again, "wordcraft")).url()).toContain(`/b/${oldBundle}/index.html`)
    const head = await N.readHead(api, ref)
    expect(head.version).toBe(saved)
    expect(holds(head.text, marker)).toBe(true)
    const current = JSON.parse(head.text)
    expect(current.body[0]).toEqual(heading)
    expect(current.body.find((block: { kind: string }) => block.kind === "table")).toEqual(table)
    expect(current.media).toEqual(media)
    expect(current.body.flatMap((block: { objects?: unknown[] }) => block.objects ?? [])).toContainEqual(expect.objectContaining(image))
    const shared = await api.get(previewURL)
    expect(shared.status()).toBe(200)
    const pinned = await shared.json() as { version: string; bytes: string; editorBundle: string }
    expect(pinned.version).toBe(ref.initVersion)
    expect(pinned.editorBundle).toBe(oldBundle)
    expect(N.sha256(Buffer.from(pinned.bytes, "base64"))).toBe(N.sha256(original))
    await again.context().close()
  } finally {
    await info.attach("console", { body: log.join("\n") || "(none)", contentType: "text/plain" })
    await api.dispose()
  }
})

for (const app of ["wordcraft", "gridcraft"] as const) {
  test(`${N.APP_LABEL[app]} package: open, edit, save, reopen`, async ({ browser }, info) => {
    test.setTimeout(6 * 60_000)
    const log: string[] = []
    const api = await apiAs(ORIGIN, owner)
    try {
      const ref = await N.createNative(api, WORKSPACE, app, `Package gate ${N.APP_LABEL[app]}`, app === "gridcraft" ? emptyGridCraftWorkbook() : undefined)
      const first = `gate-${app}-one-${Date.now().toString(36)}`, second = `gate-${app}-two-${Date.now().toString(36)}`

      const page = await open(browser, ref, log)
      if (app === "wordcraft" && process.env.CRAFT_GATE_RETAINED_WORD_BUNDLE) {
        expect((await N.frameOf(page, app)).url()).not.toContain(process.env.CRAFT_GATE_RETAINED_WORD_BUNDLE)
      }
      const v1 = await editAndSave(page, app, first, "B2", ref.initVersion)
      const head1 = await N.readHead(api, ref)
      expect(head1.version).toBe(v1)
      await expectMarker(page, app, head1, "B2", first)
      await page.context().close()

      // Reopen in a fresh browser context: a new frame, a new bootstrap from the saved version.
      const again = await open(browser, ref, log)
      const v2 = await editAndSave(again, app, second, "B3", v1)
      const head2 = await N.readHead(api, ref)
      expect(head2.version).toBe(v2)
      await expectMarker(again, app, head2, "B2", first)
      await expectMarker(again, app, head2, "B3", second)
      await again.context().close()
    } finally {
      await info.attach("console", { body: log.join("\n") || "(none)", contentType: "text/plain" })
      await api.dispose()
    }
  })
}

test("Sheet without a styles part opens for editing without a dialog", async ({ browser }, info) => {
  const workbook = zipSync(Object.fromEntries(Object.entries(workbookParts)
    .filter(([name]) => name !== "xl/styles.xml")
    .map(([name, lines]) => [name, strToU8(lines.filter(line => !line.includes("styles.xml")).join("\n"))])))
  const log: string[] = []
  const api = await apiAs(ORIGIN, owner)
  try {
    const ref = await N.createNative(api, WORKSPACE, "gridcraft", "Package gate Sheet without styles", workbook)
    const page = await open(browser, ref, log)

    // Edit through the canvas without dismissing a dialog. GridCraft's modal
    // blocks the name box, so a successful open alone cannot prove usability.
    const marker = `gate-no-styles-${Date.now().toString(36)}`
    const version = await editAndSave(page, "gridcraft", marker, "B2", ref.initVersion)
    const head = await N.readHead(api, ref)
    expect(head.version).toBe(version)
    await expectMarker(page, "gridcraft", head, "B2", marker)
    await page.context().close()
  } finally {
    await info.attach("console", { body: log.join("\n") || "(none)", contentType: "text/plain" })
    await api.dispose()
  }
})

test("Legacy Sheet: convert nonempty JSON, edit, reload and download the original", async ({ browser }, info) => {
  const database = process.env.CRAFT_GATE_LEGACY_DB
  if (!database || new URL(ORIGIN).hostname !== "127.0.0.1") {
    throw new Error("the legacy fixture requires the disposable Craft browser gate server")
  }
  const log: string[] = []
  const api = await apiAs(ORIGIN, owner)
  try {
    const created = await api.post(`/api/v1/pages?workspace_id=${encodeURIComponent(WORKSPACE)}`, {
      data: { name: "Legacy package gate Sheet", slug: `craft-gate-legacy-${Date.now()}`, panels: [], allow_empty: true, created_by_test: true },
    })
    expect(created.status(), `create legacy fixture Page: ${(await created.text()).slice(0, 300)}`).toBe(201)
    const { id: pageId } = await created.json() as { id: string }
    const ref = { pageId, workspaceId: WORKSPACE, initVersion: "1" }

    const legacyMarker = "legacy-cell-before-conversion"
    const editMarker = "edited-after-conversion"
    const reloadMarker = "edited-after-reload"
    const legacy = JSON.parse(new TextDecoder().decode(emptyGridCraftNativeDocument()))
    legacy.sheets[0].cells = {
      bands: { 0: { rows: { 1: { 1: { value: { t: "Text", v: legacyMarker }, formula: null, style: 0 } } } } },
      len: 1,
    }
    const original = Buffer.from(JSON.stringify(legacy, null, 2) + "\n")
    execFileSync("python3", [
      fileURLToPath(new URL("./seed-legacy-sheet.py", import.meta.url)), database, WORKSPACE, pageId,
    ], { input: original, timeout: 15_000 })

    const page = await open(browser, ref, log)
    const converted = await N.readHead(api, ref)
    expect(converted.version).toBe("2")
    await expectMarker(page, "gridcraft", converted, "B2", legacyMarker)
    const saved = await editAndSave(page, "gridcraft", editMarker, "B3", converted.version)
    const editedHead = await N.readHead(api, ref)
    expect(editedHead.version).toBe(saved)
    await expectMarker(page, "gridcraft", editedHead, "B2", legacyMarker)
    await expectMarker(page, "gridcraft", editedHead, "B3", editMarker)
    await page.context().close()

    const reopened = await open(browser, ref, log)
    const final = await editAndSave(reopened, "gridcraft", reloadMarker, "B4", saved)
    const head = await N.readHead(api, ref)
    expect(head.version).toBe(final)
    await expectMarker(reopened, "gridcraft", head, "B2", legacyMarker)
    await expectMarker(reopened, "gridcraft", head, "B3", editMarker)
    await expectMarker(reopened, "gridcraft", head, "B4", reloadMarker)

    const [download] = await Promise.all([
      reopened.waitForEvent("download", { timeout: 30_000 }),
      reopened.getByRole("button", { name: "Download original Sheet" }).click(),
    ])
    expect(download.suggestedFilename()).toBe("sheet-original.json")
    const actual = await readFile(await download.path())
    expect(actual.equals(original), "the downloaded JSON matches the original byte for byte").toBe(true)
    await reopened.context().close()
  } finally {
    await info.attach("console", { body: log.join("\n") || "(none)", contentType: "text/plain" })
    await api.dispose()
  }
})

type FileApp = "cadcraft" | "figcraft"

// Observe the editor's own dirty event. The file host shows "Editing" even before a change.
async function draw(page: Page, app: FileApp, second: boolean) {
  const canvas = page.frameLocator('[data-testid="file-craft-editor"] iframe').locator("canvas")
  await canvas.evaluate((el, id) => {
    el.addEventListener(id + ":dirty", event => {
      if ((event as CustomEvent).detail.dirty) el.dataset.changed = "yes"
    })
  }, app)
  const paint = () => canvas.evaluate(() => new Promise<void>(resolve =>
    requestAnimationFrame(() => requestAnimationFrame(() => resolve()))))
  await paint()
  await canvas.click({ position: { x: 530, y: 420 } })
  if (app === "cadcraft") {
    // The second coordinate is relative to the first.
    for (const command of ["line", second ? "234,567" : "123,456", "789,1234"]) {
      await page.keyboard.type(command, { delay: 45 })
      await page.keyboard.press("Enter")
    }
    await page.keyboard.press("Escape")
  } else {
    // FigCraft processes input on animation frames. Let focus settle, then
    // let the rectangle tool activate before sending the drag.
    await paint()
    await page.keyboard.press("r")
    await paint()
    const box = await canvas.boundingBox()
    if (!box) throw Error("FigCraft canvas disappeared")
    const x = box.x + box.width / 2 + (second ? 30 : -140)
    const y = box.y + box.height / 2 - 60
    await page.mouse.move(x, y)
    await page.mouse.down()
    await page.mouse.move(x + 110, y + 120, { steps: 10 })
    await page.mouse.up()
  }
  await expect(canvas).toHaveAttribute("data-changed", "yes", { timeout: 15_000 })
  await page.keyboard.press("ControlOrMeta+s")
}

const cadLines = ["123,456,0,912,1690,0", "234,567,0,1023,1801,0"]

function markers(app: FileApp, bytes: Buffer) {
  if (app === "cadcraft") {
    // Keep every matching LINE, including duplicates. DXF stores pairs of group codes and values.
    const lines = bytes.toString("ascii").trim().split(/\r?\n/).map(line => line.trim())
    const matches: string[] = []
    let line: Map<string, number> | undefined
    for (let i = 0; i < lines.length; i += 2) {
      const code = lines[i], value = lines[i + 1]
      if (code === "0") {
        if (line) {
          const coords = ["10", "20", "30", "11", "21", "31"].map(key => line?.get(key)).join(",")
          if (cadLines.includes(coords)) matches.push(coords)
        }
        line = value === "LINE" ? new Map() : undefined
      } else if (line) line.set(code, Number(value))
    }
    expect(new Set(matches).size, "each drawn CAD line must be unique").toBe(matches.length)
    return matches.map(id => ({ id }))
  }
  const doc = JSON.parse(Buffer.from(unzipSync(bytes)["document.json"]).toString("utf8"))
  const nodes = Object.values<{
    id: number; type: string; width: number; height: number; parent: number; transform: number[]; corners?: unknown
  }>(doc.nodes)
  expect(nodes.every(node => Number.isSafeInteger(node.id)), "FigCraft node IDs must be integers").toBe(true)
  expect(new Set(nodes.map(node => node.id)).size, "FigCraft node IDs must be unique").toBe(nodes.length)
  const rectangles = nodes.filter(node => node.type === "rectangle")
  expect(rectangles.every(node => node.width > 0 && node.height > 0), "FigCraft rectangles must have area").toBe(true)
  return rectangles.map(({ id, parent, width, height, transform, corners }) => {
    expect(transform).toHaveLength(6)
    expect(transform.every(Number.isFinite)).toBe(true)
    return { id: String(id), parent, width, height, transform, corners }
  })
}

// What the sample already contains, so a save that drops it fails the gate.
// CAD: the model-space ENTITIES section only. Blocks such as dimension and
// table renderings may be regenerated by the editor and are not compared.
// FigCraft: every node by ID with its type, geometry, text and vector network.
type CadEntities = { counts: Record<string, number>; lines: string[] }
type FigNode = { type: string; width?: number; height?: number; transform?: number[]; characters?: string; network?: unknown }
const cadKept = ["CIRCLE", "ARC", "LWPOLYLINE"]

function cadEntities(bytes: Buffer): CadEntities {
  const rows = bytes.toString("latin1").trim().split(/\r?\n/).map(row => row.trim())
  const counts: Record<string, number> = {}
  const lines: string[] = []
  let section = "", entity: string | undefined, coords: Map<string, number> | undefined
  const close = () => {
    if (entity === "LINE" && coords) lines.push(["10", "20", "30", "11", "21", "31"].map(key => (coords?.get(key) ?? 0).toFixed(6)).join(","))
    entity = undefined
    coords = undefined
  }
  for (let i = 0; i + 1 < rows.length; i += 2) {
    const code = rows[i], value = rows[i + 1]
    if (code === "0") {
      close()
      if (value === "SECTION" && rows[i + 2] === "2") section = rows[i + 3]
      else if (value === "ENDSEC") section = ""
      else if (section === "ENTITIES") {
        counts[value] = (counts[value] ?? 0) + 1
        entity = value
        coords = new Map()
      }
    } else if (coords) coords.set(code, Number(value))
  }
  close()
  return { counts, lines: lines.sort() }
}

function figInventory(bytes: Buffer): Map<string, FigNode> {
  const doc = JSON.parse(Buffer.from(unzipSync(bytes)["document.json"]).toString("utf8"))
  // FigCraft's compact encoding moves repeated vector networks into a top-level
  // "vectors" table that nodes reference by index through "vectorRef".
  const vectors: unknown[] = Array.isArray(doc.vectors) ? doc.vectors : []
  return new Map(Object.values<FigNode & { id: number; vectorRef?: number }>(doc.nodes)
    .map(({ id, type, width, height, transform, characters, network, vectorRef }) => {
      if (vectorRef !== undefined) {
        expect(network, `vector ${id} has an inline network or a vectorRef, not both`).toBeUndefined()
        expect(vectors[vectorRef], `vector ${id} references an existing network`).toBeDefined()
      }
      return [String(id), { type, width, height, transform, characters, network: vectorRef === undefined ? network : vectors[vectorRef] }]
    }))
}

function expectSampleKept(app: FileApp, sample: Buffer, first: Buffer | undefined, current: Buffer, drawn: number) {
  if (app === "cadcraft") {
    const before = cadEntities(sample), now = cadEntities(current)
    expect(before.lines.length, "sample has model-space lines").toBeGreaterThan(0)
    const drawnLines = cadLines.slice(0, drawn).map(line => line.split(",").map(value => Number(value).toFixed(6)).join(","))
    expect(now.lines, "ENTITIES holds exactly the sample's lines plus the drawn ones").toEqual([...before.lines, ...drawnLines].sort())
    for (const type of cadKept) {
      expect(before.counts[type] ?? 0, `sample has ${type}`).toBeGreaterThan(0)
      expect(now.counts[type] ?? 0, `saved DXF keeps the sample's ${type} entities`).toBeGreaterThanOrEqual(before.counts[type] ?? 0)
    }
    if (first) {
      // After the first save the file is the editor's own: the second save adds one LINE and changes nothing else.
      const was = cadEntities(first)
      expect(now.counts, "second save keeps every entity of the first").toEqual({ ...was.counts, LINE: (was.counts.LINE ?? 0) + 1 })
      for (const line of was.lines) expect(now.lines, "first save's line keeps its geometry").toContain(line)
    }
    return
  }
  const before = figInventory(sample), now = figInventory(current)
  const count = (nodes: Map<string, FigNode>) => {
    const counts: Record<string, number> = {}
    for (const node of nodes.values()) counts[node.type] = (counts[node.type] ?? 0) + 1
    return counts
  }
  const expected = count(before)
  expected.rectangle = (expected.rectangle ?? 0) + drawn
  expect(count(now), "FigCraft keeps every sample node type").toEqual(expected)
  for (const [id, node] of before) {
    const saved = now.get(id)
    expect(saved?.type, `sample node ${id} keeps its type`).toBe(node.type)
    if (node.type === "text") expect(saved?.characters, `sample text ${id} keeps its characters`).toBe(node.characters)
    if (node.type === "vector") {
      const network = saved?.network as { vertices?: unknown[]; segments?: unknown[] } | undefined
      const original = node.network as { vertices?: unknown[]; segments?: unknown[] }
      expect(network?.vertices?.length ?? 0, `sample vector ${id} keeps its vertices`).toBe(original.vertices?.length ?? 0)
      expect(network?.segments?.length ?? 0, `sample vector ${id} keeps its segments`).toBe(original.segments?.length ?? 0)
      expect(network?.vertices?.length ?? 0, `sample vector ${id} has a network`).toBeGreaterThan(0)
    }
  }
  if (first) {
    const was = figInventory(first)
    for (const id of before.keys()) expect(now.get(id), `sample node ${id} keeps its geometry across saves`).toEqual(was.get(id))
  }
}

for (const [app, sample] of [["cadcraft", "apartment.dxf"], ["figcraft", "glass-and-vectors.figcraft"]] as const) {
  test(app + " keeps both drawing edits, restores the original and saves again", async ({ browser }) => {
    const api = await apiAs(ORIGIN, owner)
    try {
      const bytes = await readFile(new URL("../../public/craft-samples/" + sample, import.meta.url))
      const ref = await N.createNative(api, WORKSPACE, app, "Package gate " + app, bytes)
      await enableHistory(api, WORKSPACE)
      const format = app === "cadcraft" ? "dxf" : "figcraft"
      const original = await N.readDocument(api, ref, format)
      let previous = markers(app, bytes)
      if (app === "cadcraft") expect(previous).toEqual([])
      let version = ref.initVersion
      let firstSave: Buffer | undefined
      for (const step of ["first", "second", "after restore"] as const) {
        const second = step === "second"
        const context = await browser.newContext({ baseURL: ORIGIN, storageState: await loginStorageState(ORIGIN, ACCOUNT), viewport: N.VIEWPORT })
        try {
          const page = await context.newPage()
          await page.goto(N.editorURL(ref))
          const host = page.getByTestId("file-craft-editor")
          // A restore also announces the new version in a separate live region.
          const bar = host.getByTestId("craft-status-bar")
          const status = bar.getByRole("status")
          await expect(status).toHaveText(/^Editing/, { timeout: CONNECT_MS })
          await expect(host).toHaveAttribute("data-shown-version", version, { timeout: CONNECT_MS })
          await draw(page, app, second)
          await expect(status).toHaveText("Saved", { timeout: SAVE_MS })
          const head = await N.readDocument(api, ref, format)
          expect(BigInt(head.version)).toBeGreaterThan(BigInt(version))
          const current = markers(app, head.raw)
          expect(current).toEqual(expect.arrayContaining(previous))
          const added = current.filter(shape => !previous.some(old => old.id === shape.id))
          expect(added, "one new shape per save").toHaveLength(1)
          expect(current).toHaveLength(previous.length + 1)
          if (app === "cadcraft") expect(added[0].id).toBe(cadLines[second ? 1 : 0])
          expectSampleKept(app, bytes, firstSave, head.raw, second ? 2 : 1)
          firstSave ??= head.raw
          previous = current
          version = head.version
          if (second) {
            const restored = await restoreFromHistory(api, page, ref, format, original)
            await expect(status).toHaveText(/^(Editing|Saved)/, { timeout: CONNECT_MS })
            version = restored.version
            previous = markers(app, original.raw)
            firstSave = undefined
          }
          await bar.getByRole("button", { name: "Stop editing", exact: true }).click()
          await expect(status).toHaveText("View only")
        } finally {
          await context.close()
        }
      }
    } finally {
      await api.dispose()
    }
  })
}

test("Artifacts creates and opens installed CAD, FigCraft and PDF samples in the workspace", async ({ browser }) => {
  // The gate discards its isolated instance and the new pages on exit.
  const context = await browser.newContext({ baseURL: ORIGIN, storageState: await loginStorageState(ORIGIN, ACCOUNT), viewport: N.VIEWPORT })
  try {
    const page = await context.newPage()
    const workspaceURL = (url: URL) => url.origin === new URL(ORIGIN).origin && url.searchParams.get("workspace_id") === WORKSPACE
    const [status] = await Promise.all([
      page.waitForResponse(response => {
        const url = new URL(response.url())
        return workspaceURL(url) && url.pathname === "/api/v1/documents/status" && response.request().method() === "GET"
      }, { timeout: CONNECT_MS }),
      page.goto(`/artifacts?workspace_id=${encodeURIComponent(WORKSPACE)}`),
    ])
    expect(status.status()).toBe(200)
    const pins = await readFile(process.env.CRAFT_GATE_CATALOG!, "utf8")
    const hasPDF = pins.split(",").some(pin => pin.startsWith("pdfcraft="))
    expect(await status.json()).toMatchObject({ craft_files: { cadcraft: true, figcraft: true, ...(hasPDF ? { pdfcraft: true } : {}) } })

    const menu = page.getByRole("dialog", { name: "New artifact menu", exact: true })
    const dialog = page.getByRole("dialog", { name: /New artifact$/ })
    const createdIds = new Set<string>()
    for (const [label, kind, app, format, sample] of [
      ...(hasPDF ? [["PDF", "pdf", "pdfcraft", "pdf", "form.pdf"] as const] : []),
      ["CAD", "cad", "cadcraft", "dxf", "apartment.dxf"],
      ["FigCraft", "fig", "figcraft", "figcraft", "glass-and-vectors.figcraft"],
    ] as const) {
      await page.getByRole("button", { name: "All ways to make an artifact" }).click()
      await menu.getByRole("button", { name: /^All kinds/ }).click()
      const entry = menu.getByRole("button", { name: `New ${label}`, exact: true })
      await expect(entry).toBeVisible()
      await expect(entry).toBeEnabled()
      await entry.click()

      const selected = dialog.getByRole("group", { name: "Kind", exact: true }).getByRole("button", { pressed: true })
      await expect(selected).toHaveAttribute("data-kind", kind)
      const option = dialog.getByRole("radio", { name: "Sample file", exact: true })
      await expect(option).toBeVisible()
      await expect(option).toBeEnabled()
      await option.click()
      await expect(option).toBeChecked()
      await expect(dialog.getByText(sample, { exact: true })).toBeVisible()
      const name = `Gate ${label} ${randomUUID()}`
      await dialog.getByRole("textbox", { name: "Name", exact: true }).fill(name)
      const bytes = await readFile(new URL("../../public/craft-samples/" + sample, import.meta.url))
      const [source, created, initialized] = await sampleResponses(
        page, new URL("/craft-samples/" + sample, ORIGIN), WORKSPACE, CONNECT_MS,
        signal => dialog.getByRole("button", { name: "Create and edit", exact: true }).click({ signal }),
      )
      expect(source.status).toBe(200)
      expect(N.sha256(source.body)).toBe(N.sha256(bytes))
      expect(created.status).toBe(201)
      const artifact = created.json()
      expect(artifact).toMatchObject({ name, id: expect.stringMatching(/^\S+$/) })
      const pageId: string = artifact.id
      expect(createdIds.has(pageId), "each sample creates a separate page").toBe(false)
      createdIds.add(pageId)
      expect(decodeURIComponent(new URL(initialized.url).pathname)).toBe(`/api/v1/pages/@${pageId}/craft/initialize`)
      expect(initialized.status).toBe(201)
      const { page_id, application_id, version } = initialized.json()
      expect({ page_id, application_id, version }).toEqual({ page_id: pageId, application_id: app, version: "1" })

      await expect(dialog).toBeHidden({ timeout: CONNECT_MS })
      await expect(page).toHaveURL(url => workspaceURL(url) && url.pathname === `/artifacts/${encodeURIComponent(pageId)}`, { timeout: CONNECT_MS })
      const host = page.getByTestId("file-craft-editor")
      const editorStatus = host.getByRole("status")
      await expect(editorStatus).toHaveText(/^Editing/, { timeout: CONNECT_MS })
      await expect(host.frameLocator("iframe").locator("canvas")).toBeVisible({ timeout: CONNECT_MS })
      const head = await N.readDocument(context.request, { pageId, workspaceId: WORKSPACE, initVersion: version }, format)
      expect(head.version).toBe(version)
      expect(N.sha256(head.raw)).toBe(N.sha256(bytes))

      await host.getByRole("button", { name: "Stop editing", exact: true }).click()
      await expect(editorStatus).toHaveText("View only", { timeout: CONNECT_MS })
      await page.getByRole("button", { name: "All artifacts", exact: true }).click()
      await expect(page).toHaveURL(url => workspaceURL(url) && url.pathname === "/artifacts", { timeout: CONNECT_MS })
    }
  } finally {
    await context.close()
  }
})

test("taking over a document stops on the editor's refusal without logging document content", async ({ page }) => {
  const reason = "The editor did not connect safely. The draft was not marked as saved. Reload the page to try again."
  await page.route("https://gate.invalid/**", route => route.fulfill({ status: 200, contentType: "text/html", body: "" }))
  await page.addInitScript(observeReady)
  await page.goto("https://gate.invalid/")
  await page.setContent(`<section aria-label="WordCraft document">
    <div role="toolbar" aria-label="Document editing"><button>Edit</button></div>
    <p role="status">Read-only</p><p role="alert">Unrelated notice</p>
  </section>`)
  const bundle = "/_editor/b/PRIVATE/"
  await page.route("https://gate.invalid" + bundle + "index.html", route => route.fulfill({ status: 200, contentType: "text/html", body: `<script>
    parent.postMessage({ type: "crewship:editor-code", body: "PRIVATE" }, "*")
    parent.postMessage({ type: "PRIVATE" }, "*")
    fetch("engine.wasm").catch(() => {}).then(() => parent.postMessage({ type: "wordcraft:hello", body: "PRIVATE" }, "*"))
  </script>` }))
  await page.route("https://gate.invalid" + bundle + "engine.wasm", route => route.abort())
  await page.evaluate(({ message, bundle }) => {
    document.querySelector("button")!.onclick = async () => {
      await fetch("/craft/lease/acquire?private=PRIVATE", { method: "POST" })
      const frame = document.createElement("iframe")
      frame.title = "WordCraft editor"
      frame.setAttribute("sandbox", "allow-scripts")
      const hello = new Promise<void>(resolve => {
        const receive = (event: MessageEvent) => {
          if (event.origin !== "null" || !frame.contentWindow || event.source !== frame.contentWindow) return
          if (event.data?.type !== "wordcraft:hello") return
          window.removeEventListener("message", receive)
          resolve()
        }
        window.addEventListener("message", receive)
      })
      frame.src = bundle + "index.html"
      const reported = new Promise<void>(resolve => Object.assign(window, { stepsReported: resolve }))
      document.body.append(frame)
      // A different window with the same opaque origin must not advance the report.
      window.dispatchEvent(new MessageEvent("message", { origin: "null", source: window, data: { type: "wordcraft:hello" } }))
      await hello
      await reported
      const channel = new MessageChannel()
      channel.port1.onmessage = () => {
        console.warn("native_acquire_failed stage=mount error=PRIVATE")
        const alert = document.createElement("p")
        alert.role = "alert"
        alert.textContent = message + " PRIVATE"
        document.querySelector("section")!.append(alert)
      }
      channel.port2.postMessage({ type: "wordcraft:ready", body: "PRIVATE" })
    }
  }, { message: reason, bundle })
  const log: string[] = []
  // The browser reports these in no fixed order. The refusal comes once the last one is there.
  const steps = ["editor page requested", "editor page HTTP 200", "editor page loaded", "editor asked for its code", "editor code for the editor requested", "editor code for the editor failed", "editor said hello"]
  const report = (line: string) => {
    log.push(line)
    if (steps.some(step => line.endsWith(step)) && steps.every(step => log.some(line => line.endsWith(step)))) void page.evaluate(() => (window as unknown as { stepsReported(): void }).stepsReported())
  }
  await expect(acquireForGate(page, "wordcraft", report)).rejects.toThrow(new Error(reason))
  expect(log.join(" ")).toMatch(/lease\/acquire HTTP 200.*editor ready.*refused at mount/)
  // A start that stops half way shows the last step it reached.
  for (const step of steps) expect(log.join(" ")).toContain(step)
  expect(log.filter(line => line.endsWith("editor said hello"))).toHaveLength(1)
  expect(log.join(" ")).toMatch(/page's longest stall \d+ms/)
  expect(log.join(" ")).not.toContain("PRIVATE")
})
