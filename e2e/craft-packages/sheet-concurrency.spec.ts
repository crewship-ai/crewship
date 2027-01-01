import { randomUUID } from "node:crypto"
import { expect, test, type APIRequestContext, type Frame, type Page, type Request, type WebSocketRoute } from "@playwright/test"
import { strToU8, unzipSync, strFromU8, zipSync } from "fflate"
import { workbookHeaders, WORKBOOK_MEDIA } from "../../lib/mooring/workbook-wire"
import { loginStorageState } from "../acceptance/prd/auth"
import * as native from "../acceptance/prd/outage-lostack/native"
import { spawn, type ChildProcess } from "node:child_process"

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

// A measurement, not a test: who receives a click into the Sheet, and how long after the page unlocked it.
type Round = { variant: string; load: boolean; plan: string }
const PLANS: Record<string, number[]> = {
  // Milliseconds after the unlock. Dense shows how long clicks miss, the others what one early click does.
  dense: Array.from({ length: 30 }, (_, i) => i * 100),
  now: [0, 150, 500, 1500, 4000],
  d300: [300, 450, 800, 1800, 4300],
  d800: [800, 950, 1300, 2300, 4800],
}
// `plain` is the product. Every other one takes away one thing that changes on the frame around the unlock.
const STYLES: Record<string, string> = {
  plain: "",
  size: "iframe{height:700px!important}",
  lock: "iframe{pointer-events:auto!important}",
  opacity: "iframe{opacity:1!important;visibility:visible!important}",
}

test("who gets the clicks after the Sheet is unlocked", async ({ browser }) => {
  test.setTimeout(23 * 60_000)
  const until = Date.now() + 20 * 60_000
  console.log(`chromium ${browser.version()}`)
  const rounds: Round[] = []
  for (const plan of Object.keys(PLANS)) for (const load of [false, true]) rounds.push({ variant: "plain", load, plan })
  for (const variant of ["size", "lock", "opacity"]) for (const plan of ["dense", "now"]) rounds.push({ variant, load: true, plan })
  const context = await browser.newContext({ baseURL: origin, storageState: await loginStorageState(origin, account), viewport: native.VIEWPORT })
  let busy: ChildProcess[] = []
  const rest = () => { for (const one of busy) one.kill("SIGKILL"); busy = [] }
  try {
    for (let n = 0; Date.now() < until; n++) {
      const round = rounds[n % rounds.length]
      const page = await context.newPage()
      try {
        const { name, url } = await fixture(context.request)
        await page.addInitScript(({ style, lock }) => {
          const now = () => performance.timeOrigin + performance.now()
          const seen: Array<{ at: number; what: string; x?: number }> = []
          Object.assign(window, { __seen: seen })
          const top = window === window.parent
          addEventListener("pointerdown", event => { if (!top || event.target instanceof HTMLIFrameElement) seen.push({ at: now(), what: "down", x: Math.round(event.clientX) }) }, true)
          addEventListener("resize", () => { if (!top) seen.push({ at: now(), what: `size ${innerHeight}` }) })
          if (!top) return
          if (lock) {
            const set = Element.prototype.setAttribute
            Element.prototype.setAttribute = function (key: string, value: string) { if (!(this instanceof HTMLIFrameElement && key === "inert")) set.call(this, key, value) }
          }
          addEventListener("DOMContentLoaded", () => { const tag = document.createElement("style"); tag.textContent = style; document.head.append(tag) })
          new MutationObserver(() => {
            if (!seen.some(one => one.what === "unlocked") && document.querySelector('[data-testid="sheet-panel-state"][data-editing="true"]')) seen.push({ at: now(), what: "unlocked" })
          }).observe(document, { subtree: true, childList: true, attributes: true, attributeFilter: ["data-editing"] })
        }, { style: STYLES[round.variant], lock: round.variant === "lock" })
        if (round.load) busy = Array.from({ length: 3 }, () => spawn(process.execPath, ["-e", "for(;;);"], { stdio: "ignore" }))
        await page.goto(url)
        await page.getByRole("button", { name: `Open ${name}`, exact: true }).click()
        await expect(page.getByTestId("sheet-panel-state")).toHaveAttribute("data-editing", "true", { timeout: 40_000 })
        const { at, box } = await page.evaluate(() => {
          const seen = (window as unknown as { __seen: Array<{ at: number; what: string }> }).__seen
          const { x, y } = document.querySelector('iframe[title="GridCraft editor"]')!.getBoundingClientRect()
          return { at: seen.find(one => one.what === "unlocked")!.at, box: { x, y } }
        })
        // Each click has its own x, so that both sides can say which one they got.
        const clicks: Array<{ sent: number; x: number }> = []
        for (const [i, delay] of PLANS[round.plan].entries()) {
          await native.pause(Math.max(0, at + delay - Date.now()))
          const x = 60 + i * 8
          clicks.push({ sent: Math.round(Date.now() - at), x })
          await page.mouse.click(box.x + x, box.y + 240)
        }
        await native.pause(300)
        rest()
        const frame = await native.frameOf(page, "gridcraft")
        const read = () => (window as unknown as { __seen: Array<{ at: number; what: string; x?: number }> }).__seen
        const outer = await page.evaluate(read), inner = await frame.evaluate(read)
        const has = (list: typeof outer, x: number) => list.some(one => one.what === "down" && Math.abs(one.x! - x) <= 2)
        const got = clicks.map(({ sent, x }) => `${sent}${has(inner, x) ? "E" : ""}${has(outer, Math.round(box.x + x)) ? "P" : ""}${!has(inner, x) && !has(outer, Math.round(box.x + x)) ? "-" : ""}`)
        const sizes = inner.filter(one => one.what.startsWith("size")).map(one => `${one.what.slice(5)}@${Math.round(one.at - at)}`)
        console.log(`ROUND ${n} ${round.variant} ${round.load ? "load" : "calm"} ${round.plan} | ${got.join(" ")} | ${sizes.join(" ")}`)
      } catch (error) {
        console.log(`ROUND ${n} ${round.variant} ${round.load ? "load" : "calm"} ${round.plan} | failed: ${String(error).split("\n")[0].slice(0, 160)}`)
      } finally { rest(); await page.close() }
    }
  } finally { rest(); await context.close() }
})
