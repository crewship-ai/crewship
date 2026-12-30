import { randomUUID } from "node:crypto"
import { expect, test, type APIRequestContext, type Frame, type Page, type Request, type WebSocketRoute } from "@playwright/test"
import { strToU8, unzipSync, strFromU8, zipSync } from "fflate"
import { workbookHeaders, WORKBOOK_MEDIA } from "../../lib/mooring/workbook-wire"
import { loginStorageState } from "../acceptance/prd/auth"
import * as native from "../acceptance/prd/outage-lostack/native"
import { watchSheetClick } from "./sheet-click-report"

const origin = process.env.CRAFT_GATE_ORIGIN!
const workspace = process.env.CRAFT_GATE_WORKSPACE!
const account = { email: process.env.CRAFT_GATE_EMAIL!, password: process.env.CRAFT_GATE_PASSWORD! }
// Room for one copy of this small workbook, also with software rendering. Together the waits stay well inside the
// ten idle seconds after which the Sheet saves by itself.
const COPY_SETTLED_MS = 750
const query = new URLSearchParams({ workspace_id: workspace })

function workbookSave(req: Request) {
  const headers = req.headers()
  expect(headers["content-type"]).toBe(WORKBOOK_MEDIA)
  expect(headers.accept).toBe(WORKBOOK_MEDIA)
  expect(headers["content-encoding"]).toBeUndefined()
  expect(Boolean(headers["x-craft-session"])).toBe(true)
  const metadata = native.saveMetadata(req)
  for (const key of ["bytes", "format", "rebase", "touched", "touchedBase"]) expect(metadata).not.toHaveProperty(key)
  for (const key of ["attemptId", "baseVersion", "editorRevision", "sessionId", "generation"]) expect(metadata[key]).toMatch(/.+/)
  const bytes = req.postDataBuffer()
  if (!bytes || bytes.readUInt32BE(0) !== 0x504b0304) throw Error("Expected a raw XLSX save")
  expect(metadata).toMatchObject({ applicationId: "gridcraft", workspaceId: workspace, contentHash: native.sha256(bytes) })
  return { metadata: metadata as Record<string, string>, bytes }
}

// Match writeWorkbookBinary: the length counts UTF-8 bytes, excluding the prefix and workbook.
function mergedResponse(metadata: object, bytes: Buffer) {
  const json = Buffer.from(JSON.stringify(metadata))
  const prefix = Buffer.alloc(4)
  prefix.writeUInt32BE(json.length)
  return { contentType: WORKBOOK_MEDIA, headers: { Vary: "Accept", "Cache-Control": "no-store" }, body: Buffer.concat([prefix, json, bytes]) }
}

function workbook(): Buffer {
  const types = "http://schemas.openxmlformats.org/package/2006/content-types"
  const rels = "http://schemas.openxmlformats.org/package/2006/relationships"
  const refs = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
  const sheet = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
  const prefix = "application/vnd.openxmlformats-officedocument.spreadsheetml"
  const files = {
    "[Content_Types].xml": `<Types xmlns="${types}"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="${prefix}.sheet.main+xml"/><Override PartName="/xl/worksheets/sheet1.xml" ContentType="${prefix}.worksheet+xml"/><Override PartName="/xl/worksheets/sheet2.xml" ContentType="${prefix}.worksheet+xml"/><Override PartName="/xl/styles.xml" ContentType="${prefix}.styles+xml"/></Types>`,
    "_rels/.rels": `<Relationships xmlns="${rels}"><Relationship Id="rId1" Type="${refs}/officeDocument" Target="xl/workbook.xml"/></Relationships>`,
    "xl/workbook.xml": `<workbook xmlns="${sheet}" xmlns:r="${refs}"><sheets><sheet name="Data" sheetId="1" r:id="rId1"/><sheet name="Other" sheetId="2" r:id="rId2"/></sheets></workbook>`,
    "xl/_rels/workbook.xml.rels": `<Relationships xmlns="${rels}"><Relationship Id="rId1" Type="${refs}/worksheet" Target="worksheets/sheet1.xml"/><Relationship Id="rId2" Type="${refs}/worksheet" Target="worksheets/sheet2.xml"/><Relationship Id="rId3" Type="${refs}/styles" Target="styles.xml"/></Relationships>`,
    "xl/styles.xml": `<styleSheet xmlns="${sheet}"><fonts count="1"><font><sz val="11"/><name val="Calibri"/></font></fonts><fills count="2"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill></fills><borders count="1"><border><left/><right/><top/><bottom/><diagonal/></border></borders><cellStyleXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs><cellXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0"/></cellXfs></styleSheet>`,
    "xl/worksheets/sheet1.xml": `<worksheet xmlns="${sheet}"><sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>saved base</t></is></c></row></sheetData></worksheet>`,
    "xl/worksheets/sheet2.xml": `<worksheet xmlns="${sheet}"><sheetData/></worksheet>`,
  }
  return Buffer.from(zipSync(Object.fromEntries(Object.entries(files).map(([path, xml]) => [path, strToU8(xml)]))))
}

const hasValue = (bytes: Buffer, value: string) =>
  Object.entries(unzipSync(bytes)).some(([path, file]) => path.endsWith(".xml") && strFromU8(file).includes(value))

async function workbookCell(page: Page, bytes: Buffer, sheet: string, address: string, input?: string) {
  const files = unzipSync(bytes)
  const result = await page.evaluate(({ parts, sheet, address, input }) => {
    const parse = (xml: string) => new DOMParser().parseFromString(xml, "application/xml")
    const tags = (node: Document | Element, name: string) => Array.from(node.getElementsByTagNameNS("*", name))
    const workbook = parse(parts["xl/workbook.xml"])
    const namedSheet = tags(workbook, "sheet").find(node => node.getAttribute("name") === sheet)
    const id = namedSheet?.getAttributeNS("http://schemas.openxmlformats.org/officeDocument/2006/relationships", "id")
    const rels = parse(parts["xl/_rels/workbook.xml.rels"])
    const target = tags(rels, "Relationship").find(node => node.getAttribute("Id") === id)?.getAttribute("Target")
    if (!target) throw new Error("No workbook relationship for " + sheet)
    const path = new URL(target, "https://workbook.invalid/xl/workbook.xml").pathname.slice(1)
    if (!parts[path]) throw new Error("Missing worksheet part " + path)
    const worksheet = parse(parts[path])
    let cell = tags(worksheet, "c").find(node => node.getAttribute("r") === address)
    if (input !== undefined) {
      const create = (name: string) => worksheet.createElementNS(worksheet.documentElement.namespaceURI, name)
      if (!cell) {
        const rowNumber = Number(address.match(/\d+$/)![0])
        const data = tags(worksheet, "sheetData")[0]
        let row = tags(data, "row").find(node => Number(node.getAttribute("r")) === rowNumber)
        if (!row) {
          row = create("row")
          row.setAttribute("r", String(rowNumber))
          data.insertBefore(row, tags(data, "row").find(node => Number(node.getAttribute("r")) > rowNumber) ?? null)
        }
        cell = create("c")
        cell.setAttribute("r", address)
        // The fixture uses single-letter columns.
        row.insertBefore(cell, tags(row, "c").find(node => node.getAttribute("r")! > address) ?? null)
      }
      cell.setAttribute("t", "inlineStr")
      const inline = create("is"), text = create("t")
      text.textContent = input
      inline.append(text)
      cell.replaceChildren(inline)
      return { path, xml: new XMLSerializer().serializeToString(worksheet) }
    }
    const value = cell && tags(cell, "v")[0]?.textContent
    const text = (node?: Element) => node && tags(node, "t").map(tag => tag.textContent).join("")
    if (cell?.getAttribute("t") === "s" && value != null) {
      const strings = parse(parts["xl/sharedStrings.xml"])
      return { value: text(tags(strings, "si")[Number(value)]) }
    }
    return { value: cell?.getAttribute("t") === "inlineStr" ? text(cell) : value ?? undefined }
  }, { parts: Object.fromEntries(Object.entries(files).filter(([path]) => path.endsWith(".xml") || path.endsWith(".rels")).map(([path, content]) => [path, strFromU8(content)])), sheet, address, input })
  if ("xml" in result && result.xml !== undefined) {
    files[result.path] = strToU8(result.xml)
    return { bytes: Buffer.from(zipSync(files)) }
  }
  return { value: result.value }
}

async function createWorkbook(api: APIRequestContext, chatId: string) {
  const slug = `sheet-concurrency-${randomUUID()}`
  const name = slug
  const creation = await api.post(`/api/v1/pages?${query}`, { data: { name, slug, panels: [], allow_empty: true, created_by_test: true } })
  expect(creation.status(), await creation.text()).toBe(201)
  const { id: pageId } = await creation.json() as { id: string }
  const craft = (path: string) => `/api/v1/pages/${encodeURIComponent("@" + pageId)}/craft/${path}?${query}`
  const init = await api.post(craft("initialize"), {
    headers: { "X-Craft-Chat": chatId, ...workbookHeaders({ application_id: "gridcraft" }) },
    data: workbook(),
  })
  expect(init.status(), await init.text()).toBe(201)
  const { generation, session_token, version } = await init.json() as { generation: string; session_token: string; version: string }
  const release = await api.post(craft("lease/release"), { headers: { "X-Craft-Session": session_token }, data: { generation } })
  expect(release.status(), await release.text()).toBe(200)
  return { name, craft, ref: { pageId, workspaceId: workspace, initVersion: version } }
}

async function fixture(api: APIRequestContext) {
  const agents = await api.get(`/api/v1/agents?${query}`)
  expect(agents.status()).toBe(200)
  const raw = await agents.json()
  const agent = (Array.isArray(raw) ? raw : raw.agents)[0]
  expect(agent, "offline seed includes a chat agent").toBeTruthy()
  const chats = `/api/v1/agents/${encodeURIComponent(agent.id)}/chats`
  const createChat = async (title: string) => {
    const response = await api.post(`${chats}?${query}`, { data: { origin: "UI" } })
    expect(response.status()).toBe(201)
    const { id } = await response.json() as { id: string }
    const rename = await api.patch(`${chats}/${id}?${query}`, { data: { title } })
    expect(rename.ok()).toBe(true)
    return id
  }
  const title = `Sheet concurrency ${randomUUID().slice(0, 8)}`, otherTitle = `Other chat ${randomUUID().slice(0, 8)}`
  const chat = await createChat(title)
  const otherChat = await createChat(otherTitle)
  return { ...await createWorkbook(api, chat), chat, title, otherChat, otherTitle, url: `/chat/${agent.slug}?session=${chat}&${query}` }
}

async function readWorkbook(api: APIRequestContext, craft: (path: string) => string) {
  const session = await api.post(craft("sessions"), { data: {} })
  expect(session.status()).toBe(201)
  const { session_token } = await session.json() as { session_token: string }
  const stored = await api.get(craft("document"), { headers: { "X-Craft-Session": session_token, Accept: WORKBOOK_MEDIA } })
  expect(stored.status()).toBe(200)
  expect(stored.headers()["content-type"]).toBe(WORKBOOK_MEDIA)
  const { bytes, version, enginePin, format } = await native.workbookResponse(stored) as { bytes: Uint8Array; version: string; enginePin: string; format: string }
  expect(format).toBe("xlsx")
  expect(version).toMatch(/^[1-9][0-9]*$/)
  expect(enginePin).toMatch(/^[a-f0-9]{64}$/)
  return { bytes: Buffer.from(bytes), version, pin: enginePin }
}

test("Sheet reconciles a committed save whose reply was lost", async ({ browser }, info) => {
  const context = await browser.newContext({ baseURL: origin, storageState: await loginStorageState(origin, account), viewport: native.VIEWPORT, acceptDownloads: true })
  const page = await context.newPage()
  try {
    const { name, craft, url, ref } = await fixture(context.request)
    await watchEditor(page)
    const isSave = (request: Request) => request.method() === "POST" && new URL(request.url()).pathname.endsWith("/craft/document/save")
    let saves = 0
    page.on("request", request => { if (isSave(request)) saves++ })
    await page.goto(url)
    const open = page.getByRole("button", { name: `Open ${name}`, exact: true })
    await open.click()
    const frame = await openEditor(page)
    // Playwright routing disables HTTP caching. Intercept only the first
    // save (fetch or XHR), keeping the passive counter across both opens.
    let lostVersion: string | undefined
    let lostAttempt: Record<string, string> | undefined
    const saveRoute = "**/craft/document/save?**"
    await page.route(saveRoute, async route => {
      lostAttempt = workbookSave(route.request()).metadata
      const reply = await route.fetch()
      expect(reply.ok(), "the server committed before the browser lost the reply").toBe(true)
      lostVersion = (await reply.json() as { version: string }).version
      await route.abort()
    }, { times: 1 })
    const reconcile = page.waitForResponse(response => response.request().method() === "POST" && new URL(response.url()).pathname.endsWith("/craft/document/reconcile"))
    await editCell(page, frame, "lost acknowledgement cell", "B2")
    await page.keyboard.press("Control+s")
    const reconciled = await reconcile
    await page.unroute(saveRoute)
    expect(reconciled.ok()).toBe(true)
    expect(reconciled.request().headers().accept).toBe(WORKBOOK_MEDIA)
    expect(reconciled.request().headers()["content-type"]).toBe("application/json")
    expect(lostAttempt).toBeDefined()
    expect(reconciled.request().postDataJSON()).toEqual(lostAttempt)
    expect(await reconciled.json()).toMatchObject({ version: lostVersion, candidateHash: lostAttempt!.contentHash })
    expect(lostVersion).toBe(String(Number(ref.initVersion) + 1))
    await expect.poll(() => page.evaluate(() => window.sheetTestEvents.find(event => event.type === "gridcraft:save-ack")?.version)).toBe(lostVersion)
    const panel = page.getByTestId("sheet-side-panel")
    await expect(panel.getByTestId("sheet-panel-state")).toHaveText("Saved")
    await expect(panel.getByTestId("sheet-panel-state")).toHaveAttribute("data-version", lostVersion!)
    expect(saves, "the browser asks about the original save without sending it again").toBe(1)

    await panel.getByRole("button", { name: "Close Sheet" }).click()
    await open.evaluate(button => button.addEventListener("click", () => {
      performance.clearResourceTimings()
      performance.mark("sheet-reopen")
      const observer = new MutationObserver(() => {
        if (!document.querySelector('[data-testid="sheet-panel-state"][data-version]')) return
        performance.mark("sheet-badge")
        observer.disconnect()
      })
      observer.observe(document.body, { childList: true, subtree: true, attributes: true, attributeFilter: ["data-version"] })
    }, { once: true, capture: true }))
    await open.click()
    try {
      // The panel exposes a version only after the host verifies the reopened
      // document. Check the first ready version instead of polling for a match.
      await expect(panel).toHaveAttribute("data-version", /.+/, { timeout: 30_000 })
      expect(await panel.getAttribute("data-version")).toBe(lostVersion)
      expect(await panel.getByTestId("sheet-panel-state").getAttribute("data-version")).toBe(lostVersion)
    } finally {
      // Consecutive milliseconds from click to snapshot response end, ready,
      // opened and the version badge. Missing intervals are -1. No URLs or data.
      const durations = await page.evaluate(() => {
        const start = performance.getEntriesByName("sheet-reopen", "mark")[0]?.startTime
        const snapshot = (performance.getEntriesByType("resource") as PerformanceResourceTiming[])
          .find(entry => entry.startTime >= start && new URL(entry.name).pathname.endsWith("/craft/document"))?.responseEnd
        const marks = ["gridcraft:ready", "gridcraft:opened", "sheet-badge"].map(name =>
          performance.getEntriesByName(name, "mark").find(mark => mark.startTime >= start)?.startTime)
        const times = [start, snapshot, ...marks]
        return times.slice(1).map((end, i) => {
          const begin = times[i]
          return begin === undefined || end === undefined ? -1 : Math.round(end - begin)
        })
      })
      console.log(durations.join(" "))
    }
    expect(saves, "reopening must not submit another save").toBe(1)
    const head = await readWorkbook(context.request, craft)
    expect(head.version).toBe(lostVersion)
    expect(hasValue(head.bytes, "lost acknowledgement cell")).toBe(true)
    await panel.getByRole("button", { name: "More for this Sheet" }).click()
    const downloading = page.waitForEvent("download")
    await page.getByRole("menuitem", { name: /^Download Excel/ }).click()
    const exported = await (await downloading).createReadStream()
    expect(hasValue(Buffer.concat(await exported.toArray()), "lost acknowledgement cell")).toBe(true)

    const verifyHistory = async () => {
      const chatURL = page.url()
      await panel.getByRole("button", { name: "More for this Sheet" }).click()
      await page.getByRole("menuitem", { name: "Version history" }).click()
      const history = page.getByRole("dialog", { name: "Version history" })
      await expect(history.getByText("Latest", { exact: true })).toBeVisible()
      await expect(history).not.toContainText(/Take over editing|Hand back|Edit anyway|Keep reading/i)
      await expect(panel.getByRole("button", { name: /^(Take over editing|Edit anyway)$/i })).toHaveCount(0)
      await expect(page).toHaveURL(chatURL)
      await history.getByRole("button", {name: "Close", exact: true}).click()
    }
    await panel.getByRole("button", { name: "Expand Sheet" }).click()
    await verifyHistory()
    await page.reload()
    await expect(panel.getByTestId("sheet-panel-state")).toHaveAttribute("data-version", lostVersion!, { timeout: 30_000 })
    await openEditor(page)
    await verifyHistory()
    expect(saves, "reload must not submit another save").toBe(1)
  } finally {
    const events = await page.evaluate(() => window.sheetTestEvents).catch(() => [])
    await info.attach("editor revisions", { body: JSON.stringify(events ?? [], null, 2), contentType: "application/json" })
    await context.close()
  }
})

async function openEditor(page: Page) {
  // The editor starts read-only while software WebGL initializes and write access is verified.
  await expect(page.getByTestId("sheet-panel-state")).toHaveAttribute("data-editing", "true", { timeout: 30_000 })
  const frame = await native.frameOf(page, "gridcraft")
  await frame.locator("canvas").first().click({ position: { x: 54, y: 240 } })
  return frame
}

async function editCell(page: Page, frame: Frame, value: string, cell: "A3" | "B2" | "C2") {
  // The chat panel can resize while the agent status changes. Select by
  // address so a repeated edit cannot land one row below the intended cell.
  await native.typeMarker(page, frame, "gridcraft", value, cell)
  await expect(page.getByTestId("sheet-panel-state")).toHaveAttribute("data-dirty", "true")
}

interface EditorEvent {
  type: string
  document?: string
  revision?: string
  savedRevision?: string
  baseRevision?: string
  code?: string
  version?: string
  keep?: string
  build?: string
  dirty?: boolean
  conflicts?: Array<{ sheet: string; cell: string }>
}

declare global {
  interface Window {
    sheetTestEvents: EditorEvent[]
    sheetTestFiles: Array<{ document?: string; revision?: string; bytes: number[] }>
    /** The copies kept in the browser: the editor gives them out beside its saves, without a save ticket. */
    sheetTestCopies: Array<{ document?: string; revision?: string; bytes: number[] }>
    sheetTestHoldPaint: boolean
    sheetTestReleasePaint(): void
    sheetTestHasDeferredPaint(): boolean
  }
}

async function watchEditor(page: Page) {
  await page.addInitScript(() => {
    if (window !== window.top) return
    window.sheetTestEvents = []
    window.sheetTestFiles = []
    window.sheetTestCopies = []
    const channel = window.MessageChannel, outgoing = MessagePort.prototype.postMessage
    const remember = (message: EditorEvent & { bytes?: ArrayBuffer | Uint8Array }) => {
      if (message?.type === "gridcraft:ready" || message?.type === "gridcraft:opened") performance.mark(message.type)
      if (/^gridcraft:(ready|execute|executed|opened|changed|save-ack|adopt-merged|merged-adopted)$/.test(message?.type)) window.sheetTestEvents.push(message)
      if ((message?.type === "gridcraft:save" || message?.type === "gridcraft:copy") && message.bytes) {
        const bytes = message.bytes instanceof Uint8Array ? message.bytes : new Uint8Array(message.bytes)
        const files = message.type === "gridcraft:save" ? window.sheetTestFiles : window.sheetTestCopies
        files.push({ document: message.document, revision: message.revision, bytes: Array.from(bytes) })
      }
    }
    window.MessageChannel = class extends channel {
      constructor() {
        super()
        this.port1.addEventListener("message", event => remember(event.data))
        this.port2.addEventListener("message", event => remember(event.data))
      }
    }
    MessagePort.prototype.postMessage = function (message: unknown, transfer?: Transferable[] | StructuredSerializeOptions) {
      remember(message as EditorEvent)
      Reflect.apply(outgoing, this, transfer === undefined ? [message] : [message, transfer])
    }
    const frame = window.requestAnimationFrame.bind(window)
    const timeout = window.setTimeout.bind(window)
    const deferred: Array<() => void> = []
    window.requestAnimationFrame = cb => window.sheetTestHoldPaint
      ? (deferred.push(() => frame(cb)), 0)
      : frame(cb)
    window.setTimeout = ((cb: TimerHandler, ms?: number, ...args: unknown[]) =>
      window.sheetTestHoldPaint && ms === 100 ? (deferred.push(() => timeout(cb, 0, ...args)), 0) : timeout(cb, ms, ...args)) as typeof window.setTimeout
    window.sheetTestHasDeferredPaint = () => deferred.length > 0
    window.sheetTestReleasePaint = () => {
      window.sheetTestHoldPaint = false
      for (const start of deferred.splice(0)) start()
    }
  })
}

const cellSet = (cell: string, input: string) => ({ command: "cell.set", params: { cell, input } })

for (const race of ["saved revision", "same cell", "other cell", "other sheet", "after local captures", "worker busy", "edit during busy", "slow save during reauthorization", "head-only change", "late head-only edit", "undeclared head edit"] as const) {
  test(`Sheet adopts canonical bytes for ${race}`, async ({ browser }) => {
    const context = await browser.newContext({ baseURL: origin, storageState: await loginStorageState(origin, account), viewport: native.VIEWPORT, acceptDownloads: true })
    try {
      const { name, craft, ref, chat, url } = await fixture(context.request)
      const { pin } = await readWorkbook(context.request, craft)
      expect(pin, "workbook has a real engine pin").toBeTruthy()
      const page = await context.newPage()
      await watchEditor(page)
      let socket: WebSocketRoute | undefined
      await page.routeWebSocket(/\/ws(?:\?|$)/, ws => {
        const server = ws.connectToServer()
        ws.onMessage(message => {
          if (typeof message === "string") {
            const body = JSON.parse(message) as { type?: string; channel?: string }
            if (body.type === "subscribe" && body.channel === `session:${chat}`) socket = ws
          }
          server.send(message)
        })
      })
      await page.goto(url)
      await page.getByRole("button", { name: `Open ${name}`, exact: true }).click()
      const panel = page.getByTestId("sheet-side-panel")
      const frame = await openEditor(page)
      await editCell(page, frame, "human seed", "A3")
      const firstSave = page.waitForResponse(response => response.url().includes("/craft/document/save?") && response.status() === 200)
      await page.keyboard.press("Control+s")
      await expect(panel.getByTestId("sheet-panel-state")).toHaveText("Saved", { timeout: 15_000 })
      const saved = await firstSave
      const { metadata: binding, bytes: seed } = workbookSave(saved.request())
      expect(binding).toMatchObject({ enginePin: pin, pageId: ref.pageId, baseVersion: ref.initVersion })
      expect((await workbookCell(page, seed, "Data", "A3")).value).toBe("human seed")
      const session = await saved.request().headerValue("X-Craft-Session")
      expect(session).toBeTruthy()
      const headers = { "X-Craft-Session": session!, Accept: WORKBOOK_MEDIA }
      const receipt = await saved.json()
      expect(receipt).toMatchObject({ candidateHash: binding.contentHash, phase: "committed" })
      const savedVersion = receipt.version
      const base = Number(savedVersion)
      const agentFootprints = new Map<number, { sheet: string; a1: string }>()
      const headFootprints = new Map<number, { sheet: string; a1: string }>()
      const headOnly = race === "head-only change" || race === "late head-only edit" || race === "undeclared head edit"
      const lateEdit = race === "edit during busy"
      const busy = race === "worker busy" || lateEdit
      const slowSave = race === "slow save during reauthorization"
      let receivedStaleSave!: () => void, releaseStaleSave!: () => void
      const receivedCapture = new Promise<void>(resolve => { receivedStaleSave = resolve })
      const holdResponse = new Promise<void>(resolve => { releaseStaleSave = resolve })
      // Seed real versions while stubbing the agent role and the merge response in this browser test.
      // Go integration tests exercise the server's authorization and merge rules with an actual agent grant.
      const send = async (version: number, command: ReturnType<typeof cellSet>) => {
        const head = await readWorkbook(context.request, craft)
        expect(head.version).toBe(String(version - 1))
        const [, sheet, address] = /^'([^']+)'!([A-Z]+\d+)$/.exec(command.params.cell)!
        const { bytes } = await workbookCell(page, head.bytes, sheet, address, command.params.input)
        expect(bytes).toBeDefined()
        const hash = native.sha256(bytes!)
        const commit = await context.request.post(craft("document/save"), {
          headers: { ...headers, ...workbookHeaders({ ...binding, baseVersion: head.version, editorRevision: "fixture:" + randomUUID(), attemptId: randomUUID(), contentHash: hash }) },
          data: bytes!,
        })
        expect(commit.status(), await commit.text()).toBe(200)
        expect(await commit.json()).toMatchObject({ version: String(version), candidateHash: hash })
        if (headOnly) headFootprints.set(version, { sheet, a1: address })
        else agentFootprints.set(version, { sheet, a1: address })
        const id = `sheet-change-${version}`
        const emit = (type: string, content: string, metadata: Record<string, unknown> = {}) =>
          socket!.send(JSON.stringify({ type: "chat_event", channel: `session:${chat}`, payload: { type, content, metadata } }))
        emit("tool_call", "craft_sheet_apply", { tool_id: id, tool_name: "craft_sheet_apply" })
        emit("tool_result", JSON.stringify({ page_id: ref.pageId, slug: name, version: String(version), base_version: String(version - 1), content_hash: hash, commands: [command] }), { tool_use_id: id })
        emit("done", "")
      }
      await expect.poll(() => Boolean(socket), { message: "real chat WebSocket connected" }).toBe(true)
      const adoptions = () => page.evaluate(() => window.sheetTestEvents.filter(event => event.type === "gridcraft:merged-adopted"))
      const failedSaves: string[] = []
      if (race === "slow save during reauthorization") page.on("requestfailed", request => {
        if (new URL(request.url()).pathname.endsWith("/craft/document/save")) failedSaves.push(request.failure()?.errorText ?? "")
      })
      const busyAttempts: ReturnType<typeof workbookSave>[] = []
      let reconciles = 0
      let savesBeforeBusy = 0
      if (busy) {
        page.on("request", request => {
          if (new URL(request.url()).pathname.endsWith("/craft/document/reconcile")) reconciles++
        })
      }
      const operation = cellSet(race === "other sheet" ? "'Other'!B2" : race === "other cell" || race === "after local captures" || busy || slowSave || headOnly ? "'Data'!C2" : "'Data'!B2", "agent")
      await page.route("**/craft/document/save?**", async route => {
        const { metadata: request, bytes } = workbookSave(route.request())
        expect(request).toMatchObject({ enginePin: pin, pageId: ref.pageId, sessionId: binding.sessionId })
        const head = await readWorkbook(context.request, craft)
        if (head.version === request.baseVersion) return route.continue()
        if (busy && busyAttempts.length < 6) {
          busyAttempts.push({ metadata: request, bytes })
          if (lateEdit && busyAttempts.length === 2) {
            receivedStaleSave()
            await holdResponse
          }
          // Exercise more refusals than the editor can hold export tickets.
          if (busyAttempts.length <= 5) return route.fulfill({ status: 503, json: { reason: "busy" } })
        }
        const agentRanges = [...agentFootprints].filter(([version]) => version > Number(request.baseVersion)).map(([, range]) => range)
        const headRanges = race === "undeclared head edit" ? [] : [...headFootprints].filter(([version]) => version > Number(request.baseVersion)).map(([, range]) => range)
        if (race === "late head-only edit" || slowSave) { receivedStaleSave(); await holdResponse }
        if (slowSave && failedSaves.length > 0) return
        const captured = await workbookCell(page, bytes, "Data", "B2")
        if (busy || race === "after local captures") {
          expect(captured.value, "the submitted workbook includes the replacement edit").toBe("human")
        }
        const human = captured.value === "human"
        const overlap = human ? agentRanges.filter(range => range.sheet === "Data" && range.a1 === "B2") : []
        let canonical = head.bytes, version = head.version
        if (human && overlap.length === 0) {
          const preserved = await workbookCell(page, canonical, "Data", "B2", "human")
          if (!preserved.bytes) throw Error("The fixture could not preserve the independent edit")
          canonical = preserved.bytes
          const hash = native.sha256(canonical)
          const reply = await context.request.post(craft("document/save"), {
            headers: { ...headers, ...workbookHeaders({ ...request, baseVersion: head.version, attemptId: randomUUID(), contentHash: hash }) },
            data: canonical,
          })
          expect(reply.status(), await reply.text()).toBe(200)
          version = (await reply.json() as { version: string }).version
        }
        const hash = native.sha256(canonical)
        const { attemptId, ...scope } = request
        await route.fulfill(mergedResponse({
          kind: "merged",
          submitted: { attempt_id: attemptId, base_version: request.baseVersion, editor_revision: request.editorRevision, content_hash: request.contentHash },
          receipt: { ...scope, baseVersion: head.version, version, ...(version === head.version ? { unchanged: true } : {}),
            contentHash: hash, candidateHash: hash, durability: "node", issuedBy: "crewship", phase: "committed" },
          head_content_hash: hash, overlap, agent_ranges: agentRanges, head_ranges: headRanges,
        }, canonical))
      })

      if (race === "after local captures" || busy) {
        const saves = () => page.evaluate(() => window.sheetTestFiles.length)
        const copies = () => page.evaluate(() => window.sheetTestCopies.length)
        const hide = () => page.evaluate(() => {
          Object.defineProperty(document, "visibilityState", { configurable: true, value: "hidden" })
          document.dispatchEvent(new Event("visibilitychange"))
          Reflect.deleteProperty(document, "visibilityState")
        })
        const copied = async () => {
          const bytes = await page.evaluate(() => window.sheetTestCopies.at(-1)?.bytes)
          return bytes && (await workbookCell(page, Buffer.from(bytes), "Data", "B2")).value
        }
        const savesBefore = await saves()
        // More local captures than the editor can hold export tickets (four), each of new work.
        for (let capture = 1; capture <= 5; capture++) {
          const draft = `draft ${capture} before the agent starts`
          const before = await copies()
          await editCell(page, frame, draft, "B2")
          await hide()
          await expect.poll(copied, { message: `the copy holds edit ${capture}` }).toBe(draft)
          expect(await copies()).toBeGreaterThan(before)
        }
        // Work that is copied already is not exported again, however often the tab is hidden. The first hide makes
        // at once any copy that is still due, so that none of it is counted against the ones after it.
        await hide()
        await page.waitForTimeout(COPY_SETTLED_MS)
        const kept = await copies()
        for (let again = 1; again <= 3; again++) {
          await hide()
          await page.waitForTimeout(COPY_SETTLED_MS)
        }
        expect(await copies(), "hiding the tab without a new edit makes no copy").toBe(kept)
        expect(await saves(), "a local copy takes no save ticket").toBe(savesBefore)
        savesBeforeBusy = await saves()
      }
      if (race === "late head-only edit") {
        await send(base + 1, operation)
        await receivedCapture
        try { await editCell(page, frame, "late local value", "C2") }
        finally { releaseStaleSave() }
        await expect.poll(async () => (await adoptions()).at(-1)).toMatchObject({ code: "head_range_conflict" })
        await expect(panel.getByText("The same cell changed elsewhere. Your edit is still here.")).toBeVisible()
        const download = page.waitForEvent("download")
        await panel.getByRole("button", { name: "Download my changes" }).click()
        const stream = await (await download).createReadStream()
        expect((await workbookCell(page, Buffer.concat(await stream.toArray()), "Data", "C2")).value).toBe("late local value")
        return
      }
      if (slowSave) {
        await editCell(page, frame, "human", "B2")
        await send(base + 1, operation)
        await receivedCapture
        try {
          const renewed = page.waitForResponse(response => response.url().includes("/craft/sessions/reauthorize?") && response.status() === 200)
          await page.evaluate(() => window.dispatchEvent(new PageTransitionEvent("pageshow")))
          await renewed
          await page.keyboard.press("Control+s")
          // The first transport is still the only publication after its former
          // ten-second deadline has passed.
          await new Promise(resolve => setTimeout(resolve, 12_000))
        } finally { releaseStaleSave() }
      } else if (race === "saved revision") {
        await send(base + 1, cellSet("'Data'!A2", "first agent change"))
        await expect.poll(async () => (await adoptions()).length).toBe(1)
        await editCell(page, frame, "human", "B2")
        await send(base + 2, operation)
      } else {
        await page.evaluate(() => { window.sheetTestHoldPaint = true })
        await send(base + 1, operation)
        await expect.poll(() => page.evaluate(() => window.sheetTestHasDeferredPaint())).toBe(true)
        await editCell(page, frame, "human", "B2")
        await page.evaluate(() => window.sheetTestReleasePaint())
      }
      if (lateEdit) {
        // The retry must send the original bytes. A new edit made after the
        // first refusal must survive adoption and publish as another version.
        await receivedCapture
        try { await editCell(page, frame, "newer", "B2") }
        finally { releaseStaleSave() }
      }
      if (race === "undeclared head edit") {
        await expect.poll(async () => (await adoptions()).at(-1)).toMatchObject({ code: "stale_base" })
        const alert = panel.getByRole("alert").filter({
          has: page.getByText("The server saved a merged version. Load the latest version to see it and keep your local changes for comparison.", { exact: true }),
        })
        await expect(alert).toBeVisible()
        const reload = alert.getByRole("button", { name: "Load the latest version", exact: true })
        const downloadChanges = alert.getByRole("button", { name: "Download my changes", exact: true })
        await expect(reload).toBeVisible()
        await expect(reload).toBeEnabled()
        await expect(downloadChanges).toBeVisible()
        await expect(downloadChanges).toBeEnabled()
        const download = page.waitForEvent("download")
        await downloadChanges.click()
        const stream = await (await download).createReadStream()
        expect((await workbookCell(page, Buffer.concat(await stream.toArray()), "Data", "B2")).value).toBe("human")
        return
      }
      if (slowSave) expect(failedSaves).toEqual([])
      const overlaps = race === "saved revision" || race === "same cell"
      const mergedVersion = String(base + (race === "same cell" ? 1 : 2))
      await expect.poll(async () => (await adoptions()).at(-1), { timeout: busy || slowSave ? 15_000 : 5_000 }).toMatchObject({ version: mergedVersion, dirty: lateEdit })
      const finalVersion = lateEdit ? String(base + 3) : mergedVersion
      if (lateEdit) {
        await page.keyboard.press("Control+s")
        await expect(panel.getByTestId("sheet-panel-state")).toHaveAttribute("data-version", finalVersion, { timeout: 15_000 })
      }
      const expectedHuman = lateEdit ? "newer" : "human"
      const head = await readWorkbook(context.request, craft)
      expect(head.version).toBe(finalVersion)
      expect((await workbookCell(page, head.bytes, "Data", "B2")).value).toBe(overlaps ? "agent" : expectedHuman)
      const [, sheet, address] = /^'([^']+)'!([A-Z]+\d+)$/.exec(operation.params.cell)!
      expect((await workbookCell(page, head.bytes, sheet, address)).value).toBe("agent")
      if (busy) {
        expect(busyAttempts).toHaveLength(6)
        for (const retry of busyAttempts.slice(1)) {
          expect(retry.metadata).toEqual(busyAttempts[0].metadata)
          expect(retry.bytes.equals(busyAttempts[0].bytes), "identical workbook bytes on retry").toBe(true)
        }
        expect(reconciles).toBe(0)
        // One save, sent six times: a busy server never makes the editor export it again.
        if (!lateEdit) expect(await page.evaluate(() => window.sheetTestFiles.length)).toBe(savesBeforeBusy + 1)
      }
      if (headOnly || race === "after local captures" || busy || slowSave) {
        await panel.getByRole("button", { name: "Close Sheet" }).click()
        await page.getByTestId("sheet-chat-card").getByRole("button", { name: `Open ${name}`, exact: true }).click()
        await expect(panel.getByTestId("sheet-panel-state")).toHaveAttribute("data-version", finalVersion, { timeout: 30_000 })
        const reopened = await readWorkbook(context.request, craft)
        expect((await workbookCell(page, reopened.bytes, "Data", "B2")).value).toBe(expectedHuman)
        expect((await workbookCell(page, reopened.bytes, "Data", "C2")).value).toBe("agent")
      }
      if (overlaps) {
        // The overlap is a Conflict with Compare (P2a): the person's values are kept, never shown as Saved.
        const conflict = panel.getByTestId("sheet-agent-conflict")
        await expect(conflict).toHaveText(/changed cells you also edited \(Data!B2\)\. Your changes are kept\./)
        const download = page.waitForEvent("download")
        await conflict.getByRole("button", { name: "Download my copy" }).click()
        const stream = await (await download).createReadStream()
        const copy = Buffer.concat(await stream.toArray())
        expect((await workbookCell(page, copy, "Data", "B2")).value).toBe("human")
      }
    } finally {
      await context.close()
    }
  })
}

for (const transition of ["switch chat", "narrow window"] as const) {
  test(`Sheet draft survives ${transition} before autosave`, async ({ browser }) => {
    const context = await browser.newContext({ baseURL: origin, storageState: await loginStorageState(origin, account), viewport: native.VIEWPORT, acceptDownloads: true })
    try {
      const { name, craft, ref, chat, title, otherChat, otherTitle, url } = await fixture(context.request)
      const page = await context.newPage()
      await page.goto(url)
      const open = page.getByRole("button", { name: `Open ${name}`, exact: true })
      await open.click()
      const panel = page.getByTestId("sheet-side-panel")
      const frame = await openEditor(page)
      const marker = "draft" + randomUUID().replaceAll("-", "")
      await editCell(page, frame, marker, "B2")

      if (transition === "switch chat") {
        const conversation = (name: string) => page.getByRole("button").filter({ has: page.getByText(name, { exact: true }) })
        await conversation(otherTitle).click({ timeout: 30_000 })
        await expect(page).toHaveURL(new RegExp(`session=${otherChat}`))
        await expect(panel).toBeHidden()
        await conversation(title).click({ timeout: 30_000 })
        await expect(page).toHaveURL(new RegExp(`session=${chat}`))
      } else {
        // The open Sheet stays at every width, in the same editor: nothing of the chat is mounted again.
        await page.setViewportSize({ width: 600, height: 1000 })
        await expect(page.getByTestId("v5-step-thread")).toBeVisible()
        await expect(panel).toBeVisible()
        expect(frame.isDetached(), "the editor stays when the window gets narrow").toBe(false)
        await page.setViewportSize(native.VIEWPORT)
        await expect(page.getByTestId("v5-step-thread")).toHaveCount(0)
        await expect(panel).toBeVisible()
        expect(frame.isDetached(), "the editor stays when the window gets wide again").toBe(false)
      }

      // The edit made inside the autosave wait is saved, not left behind as a local draft (P2a): leaving the
      // realtime Sheet saves it at once, and a kept draft still on its version is saved when the Sheet is back.
      const savedVersion = String(Number(ref.initVersion) + 1)
      await expect.poll(async () => (await readWorkbook(context.request, craft)).version, { timeout: 30_000 }).toBe(savedVersion)
      const stored = await readWorkbook(context.request, craft)
      expect(hasValue(stored.bytes, "saved base")).toBe(true)
      expect(hasValue(stored.bytes, marker), "the edit made before autosave is on the server").toBe(true)
      await expect(panel.filter({ visible: true }).or(open.filter({ visible: true })).first()).toBeVisible({ timeout: 30_000 })
      if (await open.isVisible()) await open.click({ timeout: 30_000 })
      await openEditor(page)
      await expect(panel.getByTestId("sheet-panel-state")).toHaveAttribute("data-version", savedVersion, { timeout: 30_000 })
    } finally {
      await context.close()
    }
  })
}

test("Sheet autosaves the full cell input when typing continues after a partial save", async ({ browser }) => {
  const context = await browser.newContext({ baseURL: origin, storageState: await loginStorageState(origin, account), viewport: native.VIEWPORT })
  try {
    const { name, craft, url } = await fixture(context.request)
    const page = await context.newPage()
    const report = await watchSheetClick(page)
    await page.goto(url)
    await page.getByRole("button", { name: `Open ${name}`, exact: true }).click()
    const frame = await openEditor(page)
    const saved = (version: number) => page.waitForResponse(async response => {
      if (!response.url().includes("/craft/document/save?") || response.status() !== 200) return false
      return (await response.json() as { version?: string }).version === String(version)
    }, { timeout: 25_000 })
    const partial = saved(2)
    await frame.locator("canvas").first().click({ position: { x: 104, y: 239 } })
    await page.keyboard.type("1")
    // Both are needed, and the save's 25 s still end the test. It then says why before it fails.
    try {
      await Promise.all([partial, frame.waitForFunction(() => document.activeElement?.tagName === "INPUT")])
    } catch (error) {
      await report(frame, [{ x: 54, y: 240 }, { x: 104, y: 239 }])
      throw error
    }
    const first = await readWorkbook(context.request, craft)
    expect((await workbookCell(page, first.bytes, "Data", "B2")).value).toBe("1")

    const complete = saved(3)
    await page.keyboard.type("234")
    await page.keyboard.press("Enter")
    await complete
    const head = await readWorkbook(context.request, craft)
    expect((await workbookCell(page, head.bytes, "Data", "B2")).value).toBe("1234")
    await page.reload()
    await expect(page.getByTestId("sheet-panel-state")).toHaveAttribute("data-version", head.version, { timeout: 30_000 })
    await openEditor(page)
  } finally { await context.close() }
})
