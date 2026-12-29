// Native Word/Sheet helpers for the outage-lostack scenario: page creation from
// the product's canonical blanks, a fresh read admission for the server head,
// save/reconcile instrumentation, editor driving, and a local CONNECT proxy
// that cuts the browser's network for real (every tunnel, including the
// editor's lease event stream) instead of mocking replies.
import type { APIRequestContext, BrowserContext, Frame, Page, Request } from "@playwright/test"
import { expect } from "@playwright/test"
import { createHash } from "node:crypto"
import { strFromU8, unzipSync } from "fflate"
import * as net from "node:net"
import { readCraftResponse, WORKBOOK_MEDIA } from "../../../../lib/mooring/workbook-wire"
import { emptyGridCraftNativeDocument } from "../../../../lib/mooring/gridcraft-empty"
import { readFileSync } from "node:fs"
import { lockControls } from "../craft-session/frame"

// The product's canonical blank Word (what lib/mooring/wordcraft-native-create.ts
// sends); read as a file because the test loader needs import attributes for JSON.
function createEmptyNativeWord(): Uint8Array {
  const raw = readFileSync(new URL("../../../../lib/mooring/wordcraft-native-empty.json", import.meta.url), "utf8")
  return new TextEncoder().encode(JSON.stringify(JSON.parse(raw)))
}

export type NativeApp = "wordcraft" | "gridcraft"
export const APP_LABEL: Record<NativeApp, string> = { wordcraft: "Word", gridcraft: "Sheet" }

export const sha256 = (b: Buffer | Uint8Array | string) => "sha256:" + createHash("sha256").update(b).digest("hex")
export const pause = (ms: number) => new Promise((r) => setTimeout(r, ms))

const q = (ws: string) => "?workspace_id=" + encodeURIComponent(ws)
const craft = (pageId: string, ws: string, path: string) => `/api/v1/pages/${encodeURIComponent("@" + pageId)}/craft/${path}${q(ws)}`

export interface NativeRef {
  pageId: string
  workspaceId: string
  initVersion: string
}

// Activation starts background compilation. Only this explicit refusal proves
// nothing was stored. A lost response must never replay the write.
async function initialize(api: APIRequestContext, url: string, app: string, bytes: Buffer) {
  const data = { application_id: app, bytes: bytes.toString("base64") }
  const deadline = performance.now() + 120_000
  for (;;) {
    const timeout = Math.floor(deadline - performance.now())
    if (timeout <= 0) throw new Error(`${app} engine is still preparing`)
    const response = await api.post(url, { data, timeout })
    if (response.status() !== 503 || (await response.json().catch(() => null))?.code !== "craft_engine_preparing") return response
    const delay = Number(response.headers()["retry-after"] ?? 2) * 1000
    if (!Number.isFinite(delay) || delay <= 0 || performance.now() + delay >= deadline) return response
    await new Promise(resolve => setTimeout(resolve, delay))
  }
}

/** Creates an empty page and initializes it as a native document; releases the init lease. */
export async function createNative(api: APIRequestContext, ws: string, app: NativeApp, name: string, initialBytes?: Uint8Array): Promise<NativeRef>
export async function createNative(api: APIRequestContext, ws: string, app: "cadcraft" | "figcraft" | "pdfcraft", name: string, initialBytes: Uint8Array): Promise<NativeRef>
export async function createNative(api: APIRequestContext, ws: string, app: NativeApp | "cadcraft" | "figcraft" | "pdfcraft", name: string, initialBytes?: Uint8Array): Promise<NativeRef> {
  const slug = `prd-outage-${app}-${Date.now().toString(36)}${Math.random().toString(36).slice(2, 6)}`
  const c = await api.post(`/api/v1/pages${q(ws)}`, { data: { name, slug, panels: [], allow_empty: true, created_by_test: true } })
  expect(c.status(), `create page: ${(await c.text()).slice(0, 300)}`).toBe(201)
  const page = (await c.json()) as { id: string }
  const bytes = Buffer.from(initialBytes ?? (app === "wordcraft" ? createEmptyNativeWord() : emptyGridCraftNativeDocument()))
  const init = await initialize(api, craft(page.id, ws, "initialize"), app, bytes)
  expect(init.status(), `initialize ${app}: ${(await init.text()).slice(0, 300)}`).toBe(201)
  const i = (await init.json()) as { generation: string; session_token: string; version: string }
  const rel = await api.post(craft(page.id, ws, "lease/release"), { data: { generation: i.generation }, headers: { "X-Craft-Session": i.session_token } })
  expect(rel.status(), "release init lease").toBe(200)
  return { pageId: page.id, workspaceId: ws, initVersion: i.version }
}

/**
 * Whether this origin edits native documents: initializes a probe page and asks
 * its availability (an uninitialized page always reports native editing off).
 */
export async function nativeEnabled(api: APIRequestContext, ws: string): Promise<{ enabled: boolean; detail: string }> {
  const slug = `prd-outage-probe-${Date.now().toString(36)}`
  const c = await api.post(`/api/v1/pages${q(ws)}`, { data: { name: "PRD outage probe", slug, panels: [], allow_empty: true, created_by_test: true } })
  if (c.status() !== 201) return { enabled: false, detail: `create page ${c.status()}` }
  const id = ((await c.json()) as { id: string }).id
  const bytes = Buffer.from(createEmptyNativeWord())
  const init = await initialize(api, craft(id, ws, "initialize"), "wordcraft", bytes)
  if (init.status() !== 201) return { enabled: false, detail: `initialize ${init.status()} ${(await init.text()).slice(0, 120)}` }
  const i = (await init.json()) as { generation: string; session_token: string }
  await api.post(craft(id, ws, "lease/release"), { data: { generation: i.generation }, headers: { "X-Craft-Session": i.session_token } })
  const a = await api.get(craft(id, ws, "availability"))
  const body = (await a.json().catch(() => ({}))) as { enabled?: boolean }
  return { enabled: a.status() === 200 && body.enabled === true, detail: `availability ${a.status()} ${JSON.stringify(body)}` }
}

export interface Head {
  version: string
  hash: string
  text: string
  workbookParts?: Record<string, string>
}

/** Reads the native head with a fresh read admission (no lease). */
export async function readDocument(api: APIRequestContext, ref: NativeRef, fileFormat?: "dxf" | "figcraft" | "pdf") {
  const s = await api.post(craft(ref.pageId, ref.workspaceId, "sessions"), { data: {} })
  expect(s.status(), "read admission").toBe(201)
  const tok = ((await s.json()) as { session_token: string }).session_token
  const r = await api.get(craft(ref.pageId, ref.workspaceId, "document"), { headers: { "X-Craft-Session": tok, "Cache-Control": "no-cache" }, timeout: 120_000 })
  expect(r.status(), "read document").toBe(200)
  const d = (await r.json()) as { version: string; bytes: string; format?: string }
  // Native Word and legacy Sheet omit format. File editors must return their own extension.
  if (fileFormat) expect(d.format, "saved file format").toBe(fileFormat)
  else expect([undefined, "xlsx", "xlsm"], "unsupported native document format").toContain(d.format)
  return { version: String(d.version), raw: Buffer.from(d.bytes, "base64"), format: d.format }
}

export async function readHead(api: APIRequestContext, ref: NativeRef): Promise<Head> {
  const { version, raw, format } = await readDocument(api, ref)
  const workbookParts = format === "xlsx" || format === "xlsm"
    ? Object.fromEntries(Object.entries(unzipSync(raw, { filter: entry => entry.name.startsWith("xl/") && entry.name.endsWith(".xml") })).map(([name, bytes]) => [name, strFromU8(bytes)]))
    : undefined
  const text = workbookParts ? Object.values(workbookParts).join("\n") : raw.toString("utf8")
  return { version, hash: sha256(raw), text, workbookParts }
}

export interface Op {
  n: number
  kind: "save" | "reconcile"
  sentAt: string
  baseVersion?: string
  contentHash?: string
  /** The snapshot identity of the request body (the save accounting matches a reconcile to its save by it). */
  editorRevision?: string
  sessionId?: string
  attemptId?: string
  /** SHA-256 of the request body as sent (the snapshot the editor sent, for the evidence chain). */
  bodySha256?: string
  status?: number
  version?: string
  phase?: string
  /** The save answer's #5075 flag: no version was created. */
  unchanged?: boolean
  failed?: string
}

/** Workbook saves carry metadata in a header. Reconcile and legacy saves use JSON. */
export function saveMetadata(req: Request): Record<string, unknown> {
  const headers = req.headers()
  if (headers["content-type"] !== WORKBOOK_MEDIA) return req.postDataJSON()
  const encoded = headers["x-craft-metadata"]
  if (!encoded || encoded.length > 16 * 1024 || !/^[A-Za-z0-9_-]+$/.test(encoded)) throw new Error("Missing or invalid workbook metadata")
  const data = Buffer.from(encoded, "base64url")
  if (data.toString("base64url") !== encoded) throw new Error("Non-canonical workbook metadata")
  return JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(data))
}

/** Playwright exposes buffered bytes instead of a Fetch response. */
export async function workbookResponse(res: { body(): Promise<Buffer> }) {
  const body = await res.body()
  return await readCraftResponse(new Response(new Uint8Array(body), { headers: { "Content-Type": WORKBOOK_MEDIA } })) as Record<string, unknown>
}

/** Records every native save/reconcile request of a context and its reply or failure. */
export function instrument(ctx: BrowserContext): Op[] {
  const ops: Op[] = []
  const byReq = new WeakMap<Request, Op>()
  ctx.on("request", (req) => {
    const p = new URL(req.url()).pathname
    const kind = p.endsWith("/craft/document/save") ? "save" : p.endsWith("/craft/document/reconcile") ? "reconcile" : undefined
    if (req.method() !== "POST" || !kind) return
    let body: { baseVersion?: unknown; contentHash?: string; editorRevision?: string; sessionId?: string; attemptId?: string } | undefined
    try {
      body = saveMetadata(req)
    } catch {}
    const raw = req.postDataBuffer()
    const op: Op = { n: ops.length + 1, kind, sentAt: new Date().toISOString(), baseVersion: body?.baseVersion === undefined ? undefined : String(body.baseVersion), contentHash: body?.contentHash, editorRevision: body?.editorRevision, sessionId: body?.sessionId, attemptId: body?.attemptId, bodySha256: raw ? sha256(raw) : undefined }
    ops.push(op)
    byReq.set(req, op)
  })
  ctx.on("response", (res) => {
    const op = byReq.get(res.request())
    if (!op) return
    op.status = res.status()
    const receipt = res.headers()["content-type"] === WORKBOOK_MEDIA
      ? workbookResponse(res).then(merged => merged.receipt)
      : res.json()
    void receipt
      .then((b: { version?: unknown; phase?: string; unchanged?: unknown }) => {
        op.version = b?.version === undefined ? undefined : String(b.version)
        op.phase = b?.phase
        if (b?.unchanged === true) op.unchanged = true
      })
      .catch(() => {})
  })
  ctx.on("requestfailed", (req) => {
    const op = byReq.get(req)
    if (op) op.failed = req.failure()?.errorText ?? "failed"
  })
  return ops
}

export const editorURL = (ref: NativeRef) => "/pages/craft/editor?" + new URLSearchParams({ workspace_id: ref.workspaceId, page_id: ref.pageId }).toString()
const FRAME_TITLE: Record<NativeApp, string> = { wordcraft: "WordCraft editor", gridcraft: "GridCraft editor" }
// Click targets inside the engine canvas at a 1440×1000 viewport (body text / cell A1 area).
const CLICK: Record<NativeApp, { x: number; y: number }> = { wordcraft: { x: 678, y: 324 }, gridcraft: { x: 54, y: 240 } }
export const VIEWPORT = { width: 1440, height: 1000 }

const documentStatuses = (page: Page) =>
  page.getByRole("region", { name: /^(WordCraft document|GridCraft workbook)$/ }).getByRole("status")

export const status = (page: Page) => documentStatuses(page).first().innerText().catch(() => "?")

export async function openEditor(page: Page, ref: NativeRef): Promise<void> {
  page.setDefaultTimeout(60_000)
  await page.goto(editorURL(ref))
  await documentStatuses(page).filter({ hasText: /Read-only|Ready to edit/ }).first().waitFor()
}

export async function frameOf(page: Page, app: NativeApp): Promise<Frame> {
  const h = await page.locator(`iframe[title="${FRAME_TITLE[app]}"]`).elementHandle()
  const f = await h?.contentFrame()
  if (!f) throw new Error(`${FRAME_TITLE[app]} frame not found`)
  await f.locator("canvas").first().waitFor()
  return f
}

async function barrier(page: Page, app: NativeApp) {
  const f = await frameOf(page, app)
  await f.evaluate(() => new Promise<void>((r) => requestAnimationFrame(() => requestAnimationFrame(() => r()))))
}

// Match only the host's fixed messages. Never copy a document name, server body or arbitrary
// console text into a failure. Other alerts (for example a storage warning) can accompany success.
const acquireRefusals = [
  /^The editor did not connect safely\.(?: The draft was not marked as saved\. Reload the page to try again\.)?/,
  /^The document cannot be opened safely\.(?: (?:Opening|The connection) timed out; reload the page to try again\.)?/,
  /^The connection to the editor ended\.(?: The last changes are not confirmed; the original editor stays locked\.)?/,
  /^(?:Taking over editing did not finish|The draft storage in this browser could not be opened, so editing did not start)\.(?: The document is free again; try Edit again\.| Editing could not be released with confirmation; use Stop editing, or reload the page\.)?/,
  /^This (?:document|workbook) took too long to open in the editor\./,
  /^The editor is only available at/,
  /^The workbook exceeds the editor’s size limit\./,
  /^This (?:workbook|document) is larger than the 32 MiB (?:a Sheet|a document) can hold once opened, so it cannot be opened in the editor\./,
  /^An administrator turned (?:Word|Sheet|WordCraft|GridCraft) off on this server\./,
  /^(?:Couldn’t confirm changes|Editor access was not confirmed|Access to the (?:Sheet|document) could not be confirmed)\./,
]
const refusedEditing = new RegExp(acquireRefusals.map(pattern => pattern.source).join("|"))

/** Takes the edit lease through the UI and focuses the document. */
export async function acquire(page: Page, app: NativeApp): Promise<Frame> {
  await lockControls(page)
  await page.getByRole("button", { name: "Edit", exact: true }).click({ timeout: 60_000 })
  const ready = documentStatuses(page).filter({ hasText: "Ready to edit" })
  const refused = page.getByRole("region", { name: /^(WordCraft document|GridCraft workbook)$/ })
    .getByRole("alert").filter({ hasText: refusedEditing })
  const result = ready.or(refused).filter({ visible: true }).first()
  const reason = await result.evaluate((node, source) =>
    node.textContent?.trim().match(new RegExp(source))?.[0], refusedEditing.source)
  if (reason) throw new Error(reason)
  const f = await frameOf(page, app)
  await pause(800)
  await f.locator("canvas").first().click({ position: CLICK[app] })
  await barrier(page, app)
  return f
}

export async function release(page: Page): Promise<void> {
  const controls = await lockControls(page)
  await controls.getByRole("button", { name: /^Stop editing$/ }).click({ timeout: 60_000 })
  await documentStatuses(page).filter({ hasText: "Read-only" }).first().waitFor()
  await pause(500)
}

async function gotoCell(page: Page, f: Frame, app: NativeApp, cell: string): Promise<"INPUT" | "CANVAS"> {
  const kb = page.keyboard
  for (let k = 0; k < 3; k++) {
    await kb.press("Control+PageUp")
    await barrier(page, app)
  }
  await f.locator("canvas").first().click({ position: { x: 68, y: 178 } }) // name box
  const nameBox = f.locator("canvas + input:focus")
  await nameBox.waitFor({ state: "attached" })
  const nameBoxTop = await nameBox.evaluate(input => (input as HTMLInputElement).offsetTop)
  await kb.press("Control+a")
  await kb.type(cell)
  await kb.press("Enter")

  // GridCraft can focus the grid's invisible text agent for IME, including
  // before a cell editor opens. Wait for the caret to move below the name
  // box into the sheet or for older editors to return focus to the canvas.
  const target = await f.waitForFunction(top => {
    const active = document.activeElement
    if (!document.hasFocus()) return false
    if (active instanceof HTMLCanvasElement) return "CANVAS"
    if (active instanceof HTMLInputElement && active.previousElementSibling instanceof HTMLCanvasElement && active.offsetTop > top) return "INPUT"
    return false
  }, nameBoxTop, { timeout: 30_000 }).catch(async cause => {
    const focus = await f.evaluate(() => {
      const active = document.activeElement
      return { tag: active?.tagName, top: active instanceof HTMLElement ? active.offsetTop : undefined, frameFocused: document.hasFocus() }
    }).catch(() => undefined)
    throw new Error("Grid did not receive focus after the name box committed " + cell + " (" + JSON.stringify(focus) + ")", { cause })
  })
  try {
    const kind = await target.jsonValue()
    if (kind === "INPUT" || kind === "CANVAS") return kind
    throw new Error("Grid focus target was unavailable")
  } finally {
    await target.dispose()
  }
}

/** Types a unique marker: a new paragraph in Word, a cell value in Sheet. */
export async function typeMarker(page: Page, f: Frame, app: NativeApp, text: string, cell: string): Promise<void> {
  const kb = page.keyboard
  if (app === "wordcraft") {
    await kb.press("Control+End")
    await kb.press("Enter")
    await kb.type(text)
  } else {
    const target = await gotoCell(page, f, app, cell)
    // One input event gives GridCraft the complete marker when starting the
    // cell edit. Older canvas-focused builds still take real key events.
    if (target === "INPUT") await kb.insertText(text)
    else {
      await kb.type(text)
      await f.locator("canvas + input:focus").waitFor({ state: "attached" })
    }
    await barrier(page, app)
    await kb.press("Enter")
  }
  await barrier(page, app).catch(() => {})
}

/** Waits for "Saved · version N" and returns N. */
/** Waits for "Saved · version N"; with `after`, only for N newer than it (an older save's label stays on screen). */
export async function waitSaved(page: Page, timeout = 30_000, after?: string): Promise<string | undefined> {
  const end = Date.now() + timeout
  while (Date.now() < end) {
    const m = (await status(page)).match(/^Saved · version (\d+)/)
    if (m && (after === undefined || BigInt(m[1]) > BigInt(after))) return m[1]
    await pause(100)
  }
  return undefined
}

export async function uiState(page: Page) {
  const recoveries = await page.getByText(/^(Local draft|Incomplete copy|Copy) .*· version/).allInnerTexts().catch(() => [] as string[])
  const al = (await page.getByRole("alert").allInnerTexts().catch(() => [] as string[])).map((s) => s.trim()).filter(Boolean)
  return { status: await status(page), alerts: al, recoveries, verify: (await page.getByRole("button", { name: "Check the result", exact: true }).count()) > 0, at: new Date().toISOString() }
}

export interface Comparison {
  row: string
  caption: string
  equal: boolean
  draftHas: Record<string, boolean>
}

/** Opens "Compare" for every recovery row and records what the comparison shows. */
export async function compareRecoveries(page: Page, markers: Record<string, string>): Promise<Comparison[]> {
  const rows = page.getByText(/^(Local draft|Incomplete copy|Copy) .*· version/)
  const out: Comparison[] = []
  const n = await rows.count()
  for (let i = 0; i < n; i++) {
    const row = rows.nth(i)
    const label = (await row.innerText()).trim()
    await row.locator("..").getByRole("button", { name: "Compare", exact: true }).click()
    const draftBox = page.locator('textarea[aria-label="Local draft"]')
    await draftBox.waitFor({ timeout: 20_000 })
    const draft = await draftBox.inputValue()
    const caption = (await page.getByText(/^Server version \d+ a /).innerText()).trim()
    out.push({ row: label, caption, equal: /identical data/.test(caption), draftHas: Object.fromEntries(Object.entries(markers).map(([k, v]) => [k, draft.includes(v)])) })
    await page.getByRole("button", { name: "Close comparison", exact: true }).click()
  }
  return out
}

export interface Proxy {
  server: string
  down(): number
  up(): void
  close(): void
}

/**
 * Local CONNECT proxy. `down()` destroys every open tunnel (including the
 * lease event stream) and refuses new ones until `up()`: a real outage for
 * the browser, while the test's own API context keeps its direct connection.
 */
export async function startProxy(): Promise<Proxy> {
  const socks = new Set<net.Socket>()
  let isDown = false
  const srv = net.createServer((c) => {
    if (isDown) return void c.destroy()
    socks.add(c)
    c.on("error", () => {})
    c.once("data", (buf) => {
      const m = buf.toString("latin1").match(/^CONNECT ([^:\s]+):(\d+) /)
      if (!m || isDown) return void c.destroy()
      const u = net.connect(Number(m[2]), m[1], () => {
        if (isDown) {
          u.destroy()
          c.destroy()
          return
        }
        c.write("HTTP/1.1 200 Connection Established\r\n\r\n")
        u.pipe(c)
        c.pipe(u)
      })
      socks.add(u)
      const rm = () => {
        socks.delete(c)
        socks.delete(u)
        c.destroy()
        u.destroy()
      }
      u.on("error", rm)
      c.on("close", rm)
      u.on("close", rm)
    })
  })
  await new Promise<void>((r) => srv.listen(0, "127.0.0.1", () => r()))
  const port = (srv.address() as net.AddressInfo).port
  return {
    server: `http://127.0.0.1:${port}`,
    down() {
      isDown = true
      const n = socks.size
      for (const s of socks) s.destroy()
      socks.clear()
      return n
    },
    up() {
      isDown = false
    },
    close() {
      srv.close()
    },
  }
}
