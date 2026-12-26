/*
 * Does a document beside the chat stay in view? Measured on a real server with the real editors.
 *
 *   PLAYWRIGHT_BASE_URL=https://crewship-devN.example E2E_EMAIL=… E2E_PASSWORD=… \
 *     node e2e/chat-document-stays-live.mjs
 *
 * For a Word, a Sheet, a PDF, a CAD drawing and a Fig design it opens the file from the chat's Files, chooses Edit,
 * switches the panel's tab and back, leaves for another chat and returns, then closes the document and returns once
 * more. For each step it says how long no content was on the screen and what was loaded again. It sends no message
 * and starts no agent. The two chats it makes for each file are deleted at the end.
 *
 *   APPS=word,pdf      only these (word, sheet, pdf, cad, fig)
 *   AGENT=riley        the agent whose chats are used (slug prefix); otherwise the first one
 *   OUT=/dir           result.json and the pictures; otherwise a new directory under the system's temporary one
 *   KEEP=1             leave the chats on the server
 *   BROWSER=chromium   Playwright's own Chromium instead of the installed Google Chrome
 *
 * Exit code 0: nothing was hidden, reloaded or forgotten. 1: something was, or a step did not finish (see the table).
 */
import { chromium } from "@playwright/test"
import { mkdirSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { crc32 } from "node:zlib"

const env = process.env
const base = env.PLAYWRIGHT_BASE_URL
if (!base || !env.E2E_EMAIL || !env.E2E_PASSWORD) throw new Error("PLAYWRIGHT_BASE_URL, E2E_EMAIL and E2E_PASSWORD are needed")
const out = env.OUT ?? mkdtempSync(join(tmpdir(), "chat-document-stays-"))
mkdirSync(out, { recursive: true })
/** An editor that is not drawn by then counts as not opened. */
const OPEN_MS = 90_000
/** A chat that shows no trace of the document by then has forgotten it. */
const FORGOT_MS = 10_000
/** Shorter than this is a few frames, not a document that disappeared. */
const SEEN_MS = 100
const sample = path => readFileSync(new URL(`../cmd/crewship/seeddata/showcase/${path}`, import.meta.url))
const run = Date.now().toString(36)

/** The smallest .docx: three stored entries of a ZIP. */
function docx() {
  const paragraphs = Array.from({ length: 20 }, (_, i) => `<w:p><w:r><w:t>Paragraph ${i + 1}: the document stays in view.</w:t></w:r></w:p>`).join("")
  const files = {
    "[Content_Types].xml": `<?xml version="1.0" encoding="UTF-8"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>`,
    "_rels/.rels": `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/></Relationships>`,
    "word/document.xml": `<?xml version="1.0" encoding="UTF-8"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>${paragraphs}<w:sectPr><w:pgSz w:w="11906" w:h="16838"/><w:pgMar w:top="1440" w:right="1440" w:bottom="1440" w:left="1440" w:header="708" w:footer="708" w:gutter="0"/></w:sectPr></w:body></w:document>`,
  }
  const parts = [], central = []
  let at = 0
  for (const [name, text] of Object.entries(files)) {
    const data = Buffer.from(text), title = Buffer.from(name)
    const fields = Buffer.alloc(26)
    fields.writeUInt16LE(20, 0); fields.writeUInt16LE(33, 8)
    fields.writeUInt32LE(crc32(data), 10); fields.writeUInt32LE(data.length, 14); fields.writeUInt32LE(data.length, 18); fields.writeUInt16LE(title.length, 22)
    const entry = Buffer.alloc(16)
    entry.writeUInt32LE(at, 10)
    central.push(Buffer.from("PK\x01\x02\x14\x00", "latin1"), fields, entry.subarray(0, 14), title)
    parts.push(Buffer.from("PK\x03\x04", "latin1"), fields, title, data)
    at += 4 + 26 + title.length + data.length
  }
  const directory = Buffer.concat(central), end = Buffer.alloc(22)
  end.write("PK\x05\x06", "latin1"); end.writeUInt16LE(central.length / 4, 8); end.writeUInt16LE(central.length / 4, 10)
  end.writeUInt32LE(directory.length, 12); end.writeUInt32LE(at, 16)
  return Buffer.concat([...parts, directory, end])
}

const APPS = {
  word: { name: `stays-${run}.docx`, bytes: docx },
  sheet: { name: `stays-${run}.xlsx`, bytes: () => sample("sheet/quote-calculation.xlsx") },
  pdf: { name: `stays-${run}.pdf`, bytes: () => sample("file/bracket-quote.pdf") },
  cad: { name: `stays-${run}.dxf`, bytes: () => sample("file/motor-bracket.dxf") },
  fig: { name: `stays-${run}.figcraft`, bytes: () => sample("file/spring-banners.figcraft") },
}
const wanted = (env.APPS ?? Object.keys(APPS).join(",")).split(",").map(name => name.trim())
for (const name of wanted) if (!Object.hasOwn(APPS, name)) throw new Error(`unknown application ${name}`)

/** Runs in the page: in each frame, what of the document is really on top of the screen. */
function watch() {
  const on = (element, inside = element) => {
    if (!element?.checkVisibility({ opacityProperty: true, visibilityProperty: true })) return false
    const box = element.getBoundingClientRect()
    const right = Math.min(box.right, innerWidth), bottom = Math.min(box.bottom, innerHeight)
    if (right - box.left < 50 || bottom - box.top < 50) return false
    const top = document.elementFromPoint((Math.max(box.left, 0) + right) / 2, (Math.max(box.top, 0) + bottom) / 2)
    return Boolean(top && inside.contains(top))
  }
  const state = globalThis.__stays = { samples: [], on: true }
  const tick = () => {
    if (!state.on) return
    // The host keeps its opening surface over the frame until the editor has drawn, so a frame on top is a drawn one.
    const editor = [...document.querySelectorAll('iframe[title$=" editor"]')].some(frame => on(frame))
    const reading = [...document.querySelectorAll('[data-testid="readable-document"] canvas, [data-testid="readable-document"] img')].some(picture => on(picture))
    const surface = document.querySelector('[data-testid="opening-surface"]')
    const preview = Boolean(surface?.querySelector("[data-opening-preview]")) && on(surface)
    const wait = document.querySelector('[data-testid="craft-editor-wait-line"], [data-craft-editor-wait]')
    state.samples.push({ t: performance.timeOrigin + performance.now(), editor, reading, preview, there: Boolean(document.querySelector('[data-testid="chat-attachment-craft"], [data-testid="sheet-side-panel"]')), editing: Boolean(document.querySelector('[data-testid="chat-attachment-craft"][data-editing="true"], [data-testid="sheet-panel-state"][data-editing="true"]')), wait: wait?.textContent ?? "", failed: document.querySelector('[data-testid="chat-attachment-fallback"]')?.textContent || /Not connected|did not connect/.exec(document.querySelector('[data-testid="chat-attachment-craft"], [data-testid="sheet-side-panel"]')?.innerText ?? "")?.[0] })
    requestAnimationFrame(tick)
  }
  tick()
}
const shows = s => s.editor || s.reading || s.preview

const browser = await chromium.launch(env.BROWSER === "chromium" ? {} : { channel: "chrome" })
const context = await browser.newContext({ baseURL: base, viewport: { width: 1440, height: 900 } })
const home = await context.newPage()
await home.goto("/login")
const { csrfToken } = await (await context.request.get("/api/auth/csrf")).json()
const login = await context.request.post("/api/auth/callback/credentials", { data: { email: env.E2E_EMAIL, password: env.E2E_PASSWORD, csrfToken, redirect: "false" } })
if (!login.ok()) throw new Error(`sign in: ${login.status()}`)
await home.goto("/")

const api = async (path, method = "GET", body) => {
  const answer = await home.evaluate(async ([path, method, body]) => {
    const response = await fetch(path, { method, credentials: "include", headers: body ? { "Content-Type": "application/json" } : {}, body: body && JSON.stringify(body) })
    const text = await response.text()
    return { ok: response.ok, status: response.status, text }
  }, [path, method, body])
  if (!answer.ok) throw new Error(`${method} ${path.split("?")[0]}: ${answer.status}`)
  try { return JSON.parse(answer.text) } catch { return undefined }
}
const workspace = (await api("/api/v1/workspaces"))[0].id
const agents = await api(`/api/v1/agents?workspace_id=${workspace}`)
const agent = agents.find(row => row.slug.startsWith(env.AGENT ?? ""))
if (!agent) throw new Error("no such agent")
const chats = []
const newChat = async title => {
  const id = crypto.randomUUID()
  await api(`/api/v1/agents/${agent.id}/chats?workspace_id=${workspace}`, "POST", { session_id: id, origin: "UI" })
  chats.push(id)
  await api(`/api/v1/agents/${agent.id}/chats/${id}?workspace_id=${workspace}`, "PATCH", { title })
  return { id, title }
}
const url = chat => `/chat/${encodeURIComponent(agent.slug)}?session=${chat.id}`

async function measure(name, chat, other) {
  const { name: file, bytes } = APPS[name]
  await home.evaluate(async ([path, file, data]) => {
    const form = new FormData()
    form.append("file", new File([Uint8Array.from(atob(data), c => c.charCodeAt(0))], file)); form.append("share", "chat")
    const response = await fetch(path, { method: "POST", body: form, credentials: "include" })
    if (!response.ok) throw new Error(`upload: ${response.status}`)
  }, [`/api/v1/agents/${agent.id}/chats/${chat.id}/attachments?workspace_id=${workspace}`, file, bytes().toString("base64")])

  const page = await context.newPage()
  page.setDefaultTimeout(15_000)
  await page.addInitScript(`if (!sessionStorage.getItem("stays")) { localStorage.removeItem("crewship-chat-v5-panel"); sessionStorage.setItem("stays", "1") }`)
  const loads = { editor: 0, session: 0, view: 0 }
  page.on("request", request => {
    const { pathname, searchParams } = new URL(request.url())
    if (/\/b\/[a-f0-9]{64}\/index\.html$/.test(pathname)) loads.editor++
    else if (request.method() === "POST" && pathname.endsWith("/craft/sessions")) loads.session++
    else if ((pathname.endsWith("/craft/view") || pathname.endsWith("/preview")) && !searchParams.has("pdf") && !(Number(searchParams.get("slide")) > 1)) loads.view++
  })
  // Codes and messages of the browser, for a document that did not open. Never the content of a request.
  const trouble = new Set()
  page.on("console", message => { if (["error", "warning"].includes(message.type())) trouble.add(message.text().slice(0, 200)) })
  page.on("pageerror", error => trouble.add(String(error).slice(0, 200)))
  const result = {}
  let shot = 0
  const picture = step => page.screenshot({ path: join(out, `${name}-${++shot}-${step}.png`) }).catch(() => {})
  /** Does `act`, waits until `done` says so of a frame, and tells what was on the screen from the act until a moment after. */
  const timed = async (act, done, ms = OPEN_MS) => {
    const before = { ...loads }
    await page.evaluate(watch)
    let from = Date.now()
    // An act that first goes elsewhere tells when the way back began.
    from = await act() ?? from
    const until = Date.now() + ms
    let end, samples = []
    while (end === undefined && Date.now() < until) {
      await page.waitForTimeout(150)
      samples = await page.evaluate(() => globalThis.__stays?.samples ?? [])
      end = samples.find(s => s.t >= from && done(s))?.t
      if (end === undefined && (samples.at(-1)?.failed || Date.now() - from > FORGOT_MS && !samples.some(s => s.t >= from && s.there))) break
    }
    await page.waitForTimeout(600)
    samples = (await page.evaluate(() => { const state = globalThis.__stays; if (state) state.on = false; return state?.samples ?? [] })).filter(s => s.t >= from)
    let missing = 0, last = from
    for (const s of samples) { if (!shows(s)) missing += s.t - last; last = s.t }
    return { finished: end !== undefined, withoutContentMs: Math.round(missing), tookMs: end === undefined ? null : Math.round(end - from),
      loads: Object.fromEntries(Object.keys(loads).map(key => [key, loads[key] - before[key]])), wait: samples.findLast(s => s.wait)?.wait, failed: samples.at(-1)?.failed }
  }
  const view = page.locator('[data-testid="chat-attachment-craft"], [data-testid="sheet-side-panel"]').filter({ visible: true }).first()
  const row = page.getByTestId("crew-files-list").getByText(file, { exact: true }).first()
  const go = async to => {
    await page.getByText(to.title, { exact: true }).first().click()
    await page.waitForURL(at => at.searchParams.get("session") === to.id)
  }
  const still = s => s.editor || s.reading
  try {
    await page.goto(url(chat))
    await page.getByTestId("v5-composer").waitFor({ timeout: 60_000 })
    await page.waitForTimeout(1000)
    if (!await row.isVisible()) await page.getByTestId("v5-rail-files").click()
    await row.waitFor()
    result.open = await timed(async () => { await row.click() }, still)
    await picture("open")
    if (!result.open.finished) throw new Error(`did not open: ${result.open.wait || result.open.failed || "no reason shown"}`)

    const edit = view.getByRole("button", { name: "Edit", exact: true })
    if (await edit.isVisible()) {
      const early = page.waitForTimeout(1000).then(() => picture("one-second-after-edit"))
      result.edit = await timed(async () => { await edit.click() }, s => s.editor && s.editing)
      await early
      await picture("editor")
    }

    result.tab = await timed(async () => {
      await page.getByTestId("v5-rail-work").click()
      await page.waitForTimeout(800)
      const back = Date.now()
      await page.getByTestId("v5-rail-files").click()
      return back
    }, still, 15_000)
    await picture("back-on-tab")

    await go(other)
    await page.waitForTimeout(1500)
    result.return = await timed(() => go(chat), still, 60_000)
    await picture("back-in-chat")

    if (result.return.finished) {
      await view.getByRole("button", { name: /^(Back to files|Close document|Close Sheet)$/ }).click()
      await view.waitFor({ state: "hidden", timeout: 30_000 })
      await go(other)
      await page.waitForTimeout(1000)
      await go(chat)
      await page.waitForTimeout(4000)
      result.closed = { staysClosed: !await view.isVisible() }
      await picture("closed-stays-closed")
    }
  } catch (error) {
    result.error = String(error?.message ?? error).split("\n")[0]
    await picture("error")
  }
  await page.close()
  if (result.error) result.trouble = [...trouble].slice(0, 10)
  const bad = []
  if (result.error) bad.push(result.error)
  if (result.edit && (!result.edit.finished || result.edit.withoutContentMs > SEEN_MS)) bad.push("Edit hides the document")
  if (result.tab && (!result.tab.finished || result.tab.withoutContentMs > SEEN_MS)) bad.push("the document is gone after a switch of tabs")
  if (result.tab && Object.values(result.tab.loads).some(Boolean)) bad.push("a switch of tabs loads it again")
  if (result.return && !result.return.finished) bad.push("the chat forgot the open document")
  if (result.closed && !result.closed.staysClosed) bad.push("a closed document came back")
  return { ...result, bad }
}

const results = {}
try {
  for (const name of wanted) {
    // Its own pair of chats, so one document's panel says nothing about another's.
    const chat = await newChat(`Stays ${name} ${run}`), other = await newChat(`Elsewhere ${name} ${run}`)
    results[name] = await measure(name, chat, other)
    console.log(`${name}: ${results[name].bad.length ? results[name].bad.join("; ") : "ok"}`)
  }
} finally {
  if (env.KEEP !== "1") for (const id of chats) await api(`/api/v1/agents/${agent.id}/chats/${id}?workspace_id=${workspace}`, "DELETE").catch(error => console.error(`left a chat behind: ${error.message}`))
  writeFileSync(join(out, "result.json"), JSON.stringify({ base, at: new Date().toISOString(), results }, null, 1))
  await browser.close()
}
const cell = step => step ? `${step.finished ? `${step.withoutContentMs} ms` : "never"} / ${step.loads.editor}+${step.loads.session}+${step.loads.view}` : "–"
console.log("\nTime without the document / loads (editor + session + view)")
console.table(Object.fromEntries(Object.entries(results).map(([name, r]) => [name, { open: cell(r.open), Edit: cell(r.edit), "tab and back": cell(r.tab), "chat and back": cell(r.return), "closed stays closed": r.closed ? r.closed.staysClosed : "–" }])))
console.log(`Pictures and result.json: ${out}`)
process.exit(Object.values(results).some(r => r.bad.length) ? 1 : 0)
