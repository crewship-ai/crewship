// Outages in a real browser: what a person wrote is never lost and never saved twice.
// The product's composer, chat hook, socket and New chat page run in real tabs against a small
// server with real HTTP and WebSocket connections that this test cuts, stops and starts again.
// The server keeps the contract of the real one: a message is saved once per client_message_id,
// a new chat once per client_request_id. No model, credential or live instance is used.
// Run: node e2e/chat-outages.browser.mjs [part of a scenario name]
// CHAT_OUTAGES_CHANNEL=chrome uses the installed Chrome instead of Playwright's Chromium.
import { build } from "esbuild"
import { chromium } from "@playwright/test"
import { WebSocketServer } from "ws"
import assert from "node:assert/strict"
import { createServer } from "node:http"
import { mkdtemp, readFile, rm } from "node:fs/promises"
import { tmpdir } from "node:os"
import { join } from "node:path"

const STUBS = {
  "use-auth": 'export const useSessionSafe = () => ({ data: { user: { id: "fixture-human", name: "Fixture" } }, status: "authenticated" }); export const useSession = useSessionSafe;',
  "use-workspace": 'const ws = { id: "ws-fixture", name: "Fixture" }; export const useCurrentWorkspaceId = () => ws.id; export const useWorkspace = () => ({ workspaces: [ws], workspace: ws, workspaceId: ws.id, role: "OWNER", capabilities: [], loading: false, error: null, setWorkspaceId() {} }); export const bindWorkspaceSession = () => {};',
  "next-navigation": 'export const useRouter = () => ({ push() {}, replace() {}, prefetch() {}, back() {}, refresh() {} }); export const usePathname = () => location.pathname; export const useSearchParams = () => new URLSearchParams(location.search); export const useParams = () => ({});',
}
const stubOf = (path) => path.includes("use-auth") ? "use-auth" : path.includes("use-workspace") ? "use-workspace" : "next-navigation"

class Server {
  chats = new Map()
  starts = new Map()
  sockets = new Set()
  /** What happens to the next message: "save" | "save-without-ack" | "save-then-cut" | "save-then-reply-cut" | "cut" | "hold" | "no-space" | "expired" */
  next = []
  /** New chats are saved, but every answer is lost (a browser may repeat a cut request by itself). */
  startAnswersLost = false
  /** Messages with these words are refused before they are saved, each named by its own id. */
  refuse = new Set()
  /** Like rc.5: it saves every copy and does not say that it recognises repeats. */
  oldVersion = false
  rooms = []
  /** How many first messages to a room fail before they are saved. */
  roomMessagesFail = 0
  /** What happens to the next restricted message: "save" | "save-then-lost" | "lost" */
  restricted = []
  historyDown = false
  port = 0
  constructor(files) { this.files = files }
  messages(chat) { if (!this.chats.has(chat)) this.chats.set(chat, []); return this.chats.get(chat) }
  saved(chat) { return this.messages(chat).filter((m) => m.role === "user").map((m) => m.content) }
  async up() {
    this.http = createServer((req, res) => void this.serve(req, res))
    this.ws = new WebSocketServer({ server: this.http, path: "/ws" })
    this.ws.on("connection", (socket) => {
      socket.on("message", (data) => this.frame(socket, JSON.parse(String(data))))
      if (this.expired) socket.close(4401, "session revoked")
    })
    this.http.on("connection", (s) => { this.sockets.add(s); s.on("close", () => this.sockets.delete(s)) })
    await new Promise((done) => this.http.listen(this.port, "127.0.0.1", done))
    this.port = this.http.address().port
  }
  cut() { for (const s of this.sockets) s.destroy() }
  async down() { const closed = new Promise((done) => this.http.close(done)); this.cut(); this.ws.close(); await closed }
  frame(socket, msg) {
    if (msg.type === "ping") return socket.send(JSON.stringify({ type: "pong", payload: this.oldVersion ? null : { client_message_id_dedupe: true } }))
    if (msg.type === "subscribe") socket.chat = msg.channel
    if (msg.type !== "send_message") return
    const p = typeof msg.payload === "string" ? JSON.parse(msg.payload) : msg.payload
    const chat = p.session_id
    const say = (type, payload) => socket.send(JSON.stringify({ type, channel: `session:${chat}`, payload }))
    const event = (type, content, metadata = {}) => say("chat_event", { type, content, metadata })
    // Like the real one: what is saved, and the reply, goes to every tab that has the chat open.
    const toAll = (type, content, metadata = {}) => {
      const data = JSON.stringify({ type: "chat_event", channel: `session:${chat}`, payload: { type, content, metadata } })
      for (const s of this.ws.clients) if (s === socket || s.chat === `session:${chat}`) s.send(data)
    }
    const step = this.next.shift() ?? "save"
    if (step === "cut") return this.cut()
    if (step === "hold") return
    if (step === "expired") { this.expired = true; return socket.close(4401, "session revoked") }
    if (step === "no-space") return event("error", "The message could not be saved.", { client_message_id: p.client_message_id })
    if (this.refuse.has(p.content)) return socket.send(JSON.stringify({ type: "error", channel: `session:${chat}`, payload: { message: "not allowed", client_message_id: p.client_message_id } }))
    const known = !this.oldVersion && this.messages(chat).find((m) => m.client && m.client === p.client_message_id)
    if (known) return say("message_accepted", { session_id: chat, duplicate: true, status: "saved", message_id: known.id, client_message_id: known.client })
    const message = { id: `m${Math.random()}`, role: "user", content: p.content, ts: new Date().toISOString(), author_user_id: "fixture-human", client: p.client_message_id }
    this.messages(chat).push(message)
    if (step === "save-without-ack") return
    if (step === "save-then-cut") return this.cut()
    toAll("user_message", p.content, { author_user_id: "fixture-human", message_id: message.id, client_message_id: message.client })
    if (step === "save-then-reply-cut") { toAll("text", "Half an ans"); return setTimeout(() => this.cut(), 100) }
    toAll("text", "Done.")
    this.messages(chat).push({ id: `a${Math.random()}`, role: "assistant", content: "Done.", ts: new Date().toISOString() })
    toAll("done", "")
  }
  async serve(req, res) {
    const { pathname } = new URL(req.url, "http://host")
    const json = (body, status = 200) => { res.writeHead(status, { "content-type": "application/json" }); res.end(JSON.stringify(body)) }
    let raw = ""
    for await (const part of req) raw += part
    if (pathname === "/bundle.js") { res.writeHead(200, { "content-type": "text/javascript" }); return res.end(this.files) }
    const history = pathname.match(/^\/api\/v1\/chats\/([^/]+)\/messages$/)
    if (history && this.historyDown) return json({ error: "unavailable" }, 503)
    if (history) return json({ messages: this.messages(history[1]).map(({ client: _, ...m }) => m) })
    if (pathname.endsWith("/chats/start")) {
      const body = JSON.parse(raw)
      const replayed = this.starts.has(body.client_request_id)
      if (!replayed) {
        const chat = `new-${this.starts.size + 1}`
        const message = { id: `s${this.starts.size + 1}`, role: "user", content: body.content, ts: new Date().toISOString(), author_user_id: "fixture-human" }
        this.messages(chat).push(message)
        this.starts.set(body.client_request_id, { chat_id: chat, message_id: message.id, state: "sent", attachments: [] })
      }
      if (this.startAnswersLost) return req.socket.destroy()
      return json({ ...this.starts.get(body.client_request_id), replayed })
    }
    if (pathname === "/api/v1/conversations" && req.method === "POST") {
      const body = JSON.parse(raw)
      const name = JSON.stringify([body.client_id, body.member_ids])
      let room = this.rooms.find((r) => body.client_id && r.name === name)
      if (room && (room.kind !== body.kind || room.visibility !== (body.visibility ?? "public"))) return json({ error: "client_id already used" }, 409)
      const made = !room
      if (made) this.rooms.push(room = { id: `room-${this.rooms.length + 1}`, name, kind: body.kind, visibility: body.visibility ?? "public", messages: [] })
      return json({ id: room.id, kind: room.kind, visibility: room.visibility }, made ? 201 : 200)
    }
    const roomMessage = pathname.match(/^\/api\/v1\/conversations\/([^/]+)\/messages$/)
    if (roomMessage && req.method === "POST") {
      if (this.roomMessagesFail > 0) { this.roomMessagesFail--; return json({ error: "unavailable" }, 503) }
      this.rooms.find((r) => r.id === roomMessage[1]).messages.push(JSON.parse(raw).content)
      return json({ id: "rm1" }, 201)
    }
    const restricted = pathname.match(/^\/api\/v1\/chats\/([^/]+)\/restricted-run$/)
    if (restricted) {
      const step = this.restricted.shift() ?? "save"
      const say = (role, content) => this.messages(restricted[1]).push({ id: `r${Math.random()}`, role, content, ts: new Date().toISOString() })
      if (step !== "lost") say("user", JSON.parse(raw).content)
      // The answer is lost behind a proxy. A cut connection would not do: the browser may repeat the request by itself.
      if (step !== "save") return json({ error: "gateway timeout" }, 504)
      say("assistant", "Done.")
      res.writeHead(200, { "content-type": "text/event-stream" })
      return res.end('data: {"type":"text","text":"Done."}\n\ndata: {"type":"done","text":""}\n\n')
    }
    if (pathname.startsWith("/api/")) return json([])
    res.writeHead(200, { "content-type": "text/html" })
    res.end('<!doctype html><html lang="en"><meta charset="utf-8"><title>Outages</title><body><div id="root"></div><script type="module" src="/bundle.js"></script></body></html>')
  }
}

const output = await mkdtemp(join(tmpdir(), "crewship-chat-outages-"))
let browser
try {
  await build({
    entryPoints: ["e2e/chat-outages.fixture.tsx"], bundle: true, outfile: join(output, "bundle.js"), platform: "browser", format: "esm", jsx: "automatic", minify: true,
    alias: { "@": process.cwd() }, logLevel: "error", loader: { ".woff2": "empty", ".woff": "empty", ".ttf": "empty", ".css": "empty" },
    define: { "process.env": JSON.stringify({ NODE_ENV: "production" }) },
    plugins: [{ name: "shell", setup(b) {
      b.onResolve({ filter: /(?:^@\/hooks\/use-auth$|\/hooks\/use-auth(?:\.tsx?)?$|^@\/hooks\/use-workspace$|^next\/navigation$)/ }, (args) => ({ path: stubOf(args.path), namespace: "shell" }))
      b.onLoad({ filter: /.*/, namespace: "shell" }, (args) => ({ loader: "js", contents: STUBS[args.path] }))
    } }],
  })
  const bundle = await readFile(join(output, "bundle.js"))
  browser = await chromium.launch({ headless: true, channel: process.env.CHAT_OUTAGES_CHANNEL })

  const TEXT = "Pay invoice 42 by Friday"
  const box = (page) => page.getByRole("textbox").first()
  const write = (page, text) => box(page).fill(text)
  const send = (page) => box(page).press("Enter")
  const online = (page) => page.getByTestId("connection").filter({ hasText: /^connected$/ }).waitFor()
  const own = (page) => page.locator('li[data-role="user"]').allTextContents()
  const until = async (what, ok, ms = 15_000) => {
    const end = Date.now() + ms
    let last
    for (;;) {
      try { last = await ok(); if (last === true) return } catch (error) { last = error.message }
      if (Date.now() > end) assert.fail(`${what}: ${JSON.stringify(last)}`)
      await new Promise((r) => setTimeout(r, 50))
    }
  }
  /** Saved once, shown once, and nothing left to send again; still so a moment later. */
  const once = async (server, page, chat = "c1", text = TEXT) => {
    const state = async () => ({ saved: server.saved(chat), shown: await own(page), box: await box(page).inputValue() })
    const want = JSON.stringify({ saved: [text], shown: [text], box: "" })
    await until("saved and shown once", async () => { const s = JSON.stringify(await state()); return s === want || s })
    await new Promise((r) => setTimeout(r, 1500))
    assert.equal(JSON.stringify(await state()), want)
  }

  /** Leaves no room in the browser storage of this page. */
  const fill = (page) => page.evaluate(() => { for (let size = 1 << 20; size >= 1; size = Math.floor(size / 2)) for (let i = 0; ; i++) try { localStorage.setItem(`fill-${size}-${i}`, "x".repeat(size)) } catch { break } })

  const scenarios = {
    "unknown fixture chat opens a new chat without reading history": async ({ server, open }) => {
      const page = await open("?chat=unlisted")
      assert.equal(await page.getByTestId("connection").count(), 0)
      await write(page, TEXT); await send(page)
      await until("new chat opens", async () => JSON.stringify(await own(page)) === JSON.stringify([TEXT]) || await own(page))
      assert.deepEqual([...server.chats.keys()], ["new-1"])
      assert.deepEqual(server.saved("new-1"), [TEXT])
    },
    "lost answer, tab stays open": async ({ server, open }) => {
      const page = await open("?chat=c1"); await online(page)
      server.next = ["save-then-cut"]
      await write(page, TEXT); await send(page)
      await once(server, page)
    },
    "message cut on its way": async ({ server, open }) => {
      const page = await open("?chat=c1"); await online(page)
      server.next = ["cut"]
      await write(page, TEXT); await send(page)
      await once(server, page)
    },
    "lost answer, then the page is reloaded": async ({ server, open }) => {
      const page = await open("?chat=c1"); await online(page)
      server.next = ["hold"]
      await write(page, TEXT); await send(page)
      await until("handed over", () => server.next.length === 0)
      await page.reload()
      await once(server, page)
    },
    "Stop pressed after the connection was lost": async ({ server, open }) => {
      const page = await open("?chat=c1"); await online(page)
      server.next = ["hold"]
      await write(page, TEXT); await send(page)
      await until("handed over", () => server.next.length === 0)
      await server.down()
      await page.getByTestId("connection").filter({ hasNotText: /^connected$/ }).waitFor()
      await page.getByRole("button", { name: "Stop", exact: true }).click()
      await until("back in the box", async () => await box(page).inputValue() === TEXT)
      await server.up(); await online(page)
      await new Promise((r) => setTimeout(r, 1500))
      assert.deepEqual({ saved: server.saved("c1"), shown: await own(page), box: await box(page).inputValue() }, { saved: [], shown: [], box: TEXT })
      await page.reload(); await online(page)
      await new Promise((r) => setTimeout(r, 500))
      assert.deepEqual(server.saved("c1"), [])
      await send(page)
      await once(server, page)
    },
    "server stopped while writing": async ({ server, open }) => {
      const page = await open("?chat=c1"); await online(page)
      await write(page, "Pay invoice")
      await server.down()
      await write(page, TEXT); await send(page)
      await new Promise((r) => setTimeout(r, 500))
      assert.equal(await box(page).inputValue(), TEXT)
      await server.up()
      await online(page); await send(page)
      await once(server, page)
    },
    "server restarted during the send": async ({ server, open }) => {
      const page = await open("?chat=c1"); await online(page)
      server.next = ["hold"]
      await write(page, TEXT); await send(page)
      await until("handed over", () => server.next.length === 0)
      await server.down(); await server.up()
      await once(server, page)
    },
    "server restarted during the reply": async ({ server, open }) => {
      const page = await open("?chat=c1"); await online(page)
      server.next = ["save-then-reply-cut"]
      await write(page, TEXT); await send(page)
      await once(server, page)
    },
    "computer asleep": async ({ server, open }) => {
      const page = await open("?chat=c1"); await online(page)
      server.next = ["hold"]
      await write(page, TEXT); await send(page)
      await until("handed over", () => server.next.length === 0)
      const cdp = await page.context().newCDPSession(page)
      await cdp.send("Page.setWebLifecycleState", { state: "frozen" })
      server.cut()
      await new Promise((r) => setTimeout(r, 2000))
      await cdp.send("Page.setWebLifecycleState", { state: "active" })
      await once(server, page)
    },
    "two tabs, two chats": async ({ open }) => {
      const a = await open("?chat=c1"), b = await open("?chat=c2")
      await write(a, "for the first"); await write(b, "for the second"); await write(a, "for the first, longer")
      await new Promise((r) => setTimeout(r, 500))
      await a.reload(); await b.reload()
      await until("first", async () => await box(a).inputValue() === "for the first, longer" || await box(a).inputValue())
      await until("second", async () => await box(b).inputValue() === "for the second" || await box(b).inputValue())
    },
    "two tabs, one chat": async ({ server, open }) => {
      const a = await open("?chat=c1"), b = await open("?chat=c1")
      await online(a); await online(b)
      await write(a, TEXT)
      await until("other tab follows", async () => await box(b).inputValue() === TEXT || await box(b).inputValue())
      await send(a)
      await until("other tab is emptied", async () => await box(b).inputValue() === "" || await box(b).inputValue())
      await once(server, a)
      // The other tab shows it too, once, and so does this one for a message sent there.
      await once(server, b)
      await write(b, "And invoice 43"); await send(b)
      for (const page of [a, b]) await until("both in each tab", async () => JSON.stringify(await own(page)) === JSON.stringify([TEXT, "And invoice 43"]) || await own(page))
    },
    "browser storage full": async ({ server, open }) => {
      const page = await open("?chat=c1"); await online(page)
      await fill(page)
      await write(page, TEXT)
      assert.equal(await box(page).inputValue(), TEXT)
      await send(page)
      await once(server, page)
    },
    ...Object.fromEntries(["reopened tab", "second tab"].map((where) => [`browser storage full, same draft in a ${where}`, async ({ server, open }) => {
      const first = await open("?chat=c1"); await online(first)
      await write(first, where === "second tab" ? TEXT : ` ${TEXT} `)
      await until("stored draft", () => first.evaluate((text) => localStorage.getItem("crewship-composer")?.includes(text), TEXT))
      const days = where === "second tab" ? 29 : 1
      const original = await first.evaluate((age) => {
        const saved = JSON.parse(localStorage.getItem("crewship-composer"))
        const attempt = Object.values(saved.ids)[0]
        attempt[1] -= age * 86_400_000
        localStorage.setItem("crewship-composer", JSON.stringify(saved))
        return attempt[0]
      }, days)
      const second = where === "second tab" ? await open("?chat=c1") : null
      if (second) { await online(second); await until("shared draft", async () => await box(second).inputValue() === TEXT) }
      await fill(first)
      server.next = ["save-without-ack"]
      await send(first)
      await until("saved without confirmation", () => server.saved("c1").length === 1)
      const sent = server.messages("c1")[0].client
      assert.equal(sent === original, days === 1)
      assert.equal(await first.evaluate(() => Object.values(JSON.parse(localStorage.getItem("crewship-composer")).ids)[0][0]), sent)
      if (!second) await first.close()
      const page = second ?? await open("?chat=c1")
      await online(page)
      await until("draft still available", async () => (await box(page).inputValue()).trim() === TEXT)
      await send(page)
      await once(server, page)
      await page.reload(); await online(page)
      await once(server, page)
      // Typing the same words after confirmation starts a different message.
      await write(page, TEXT); await send(page)
      await until("deliberate second send", () => server.saved("c1").length === 2)
      assert.deepEqual(server.saved("c1"), [TEXT, TEXT])
    }])),
    ...Object.fromEntries(["available", "full"].map((space) => [`browser storage ${space}, legacy draft without an id`, async ({ server, open }) => {
      const page = await open("?chat=c1"); await online(page)
      await write(page, TEXT)
      await page.evaluate(() => {
        const saved = JSON.parse(localStorage.getItem("crewship-composer"))
        delete saved.ids
        localStorage.setItem("crewship-composer", JSON.stringify(saved))
      })
      if (space === "full") await fill(page)
      await page.reload(); await online(page)
      let asked = false
      page.once("dialog", async (dialog) => { asked = true; await dialog.dismiss() })
      await send(page)
      assert.equal(asked, space === "full")
      if (!asked) return once(server, page)
      assert.equal(await box(page).inputValue(), TEXT)
      assert.deepEqual(server.saved("c1"), [])
      page.once("dialog", (dialog) => dialog.accept())
      await send(page); await once(server, page)
    }])),
    "browser storage full after writing": async ({ server, open }) => {
      const page = await open("?chat=c1"); await online(page)
      const stored = () => page.evaluate(() => localStorage.getItem("crewship-composer") ?? "")
      await write(page, TEXT)
      await until("the box is stored", async () => (await stored()).includes(TEXT))
      await fill(page)
      server.next = ["hold"]
      await send(page)
      await until("handed over", () => server.next.length === 0)
      await until("the box is empty", async () => await box(page).inputValue() === "" || await box(page).inputValue())
      // The tab goes before the server confirms: the words are back in the box, and nothing goes out by itself.
      await page.reload(); await online(page)
      await until("back in the box", async () => await box(page).inputValue() === TEXT || await box(page).inputValue())
      await new Promise((r) => setTimeout(r, 1500))
      assert.deepEqual(server.saved("c1"), [])
      await send(page)
      await once(server, page)
      await until("no longer stored", async () => !(await stored()).includes(TEXT))
      await page.reload(); await online(page)
      await once(server, page)
    },
    "browser storage full, longer text written while waiting": async ({ server, open }) => {
      const page = await open("?chat=c1"); await online(page)
      const stored = () => page.evaluate(() => localStorage.getItem("crewship-composer") ?? "")
      const longer = "A longer message, written while the first one waits. ".repeat(3).trim()
      await write(page, TEXT)
      await until("the box is stored", async () => (await stored()).includes(TEXT))
      await fill(page)
      server.next = ["hold"]
      await send(page)
      await until("handed over", () => server.next.length === 0)
      await write(page, longer)
      // The connection ends, the message goes out again and is confirmed.
      server.cut()
      await until("saved", () => server.saved("c1").length === 1)
      await until("no longer stored", async () => !(await stored()).includes(TEXT))
      assert.equal(await box(page).inputValue(), longer)
      await page.reload(); await online(page)
      await new Promise((r) => setTimeout(r, 1000))
      assert.deepEqual({ saved: server.saved("c1"), box: await box(page).inputValue() }, { saved: [TEXT], box: "" })
    },
    "server disk full": async ({ server, open }) => {
      const page = await open("?chat=c1"); await online(page)
      server.next = ["no-space"]
      await write(page, TEXT); await send(page)
      await until("back in the box", async () => server.next.length === 0 && (await box(page).inputValue() === TEXT || await box(page).inputValue()))
      assert.deepEqual(server.saved("c1"), [])
      await send(page)
      await until("saved", () => server.saved("c1").length === 1)
      assert.deepEqual(server.saved("c1"), [TEXT])
    },
    "sign-in expired while writing": async ({ server, open }) => {
      const page = await open("?chat=c1"); await online(page)
      await write(page, TEXT)
      server.expired = true; server.cut()
      await page.waitForURL("**/login")
      server.expired = false
      await page.goto(server.url("?chat=c1")); await online(page)
      await until("still in the box", async () => await box(page).inputValue() === TEXT || await box(page).inputValue())
      await send(page)
      await once(server, page)
    },
    "sign-in expired during the send": async ({ server, open }) => {
      const page = await open("?chat=c1"); await online(page)
      server.next = ["expired"]
      await write(page, TEXT); await send(page)
      await page.waitForURL("**/login")
      server.expired = false
      await page.goto(server.url("?chat=c1"))
      await once(server, page)
    },
    "new chat: tab storage full, lost answer, reload": async ({ server, open }) => {
      const page = await open("?")
      const draft = () => page.evaluate(() => Object.entries(sessionStorage).find(([key]) => key.includes("newChatDraft"))?.[1] ?? "")
      await write(page, TEXT)
      await until("the draft is stored", async () => (await draft()).includes(TEXT))
      await page.evaluate(() => { for (let size = 1 << 20; size >= 1; size = Math.floor(size / 2)) for (let i = 0; ; i++) try { sessionStorage.setItem(`fill-${size}-${i}`, "x".repeat(size)) } catch { break } })
      server.startAnswersLost = true
      await send(page)
      await until("the first try is saved", () => server.chats.size === 1)
      await until("its key is stored", async () => /"attempt":\{/.test(await draft()) || await draft())
      await page.reload()
      await until("back in the box", async () => await box(page).inputValue() === TEXT || await box(page).inputValue())
      server.startAnswersLost = false
      await send(page)
      await until("the chat opens", async () => JSON.stringify(await own(page)) === JSON.stringify([TEXT]) || await own(page))
      assert.deepEqual([...server.chats.keys()].map((chat) => server.saved(chat)), [[TEXT]])
    },
    "new chat: storage fills while writing, lost answer, reload": async ({ server, open }) => {
      const page = await open("?")
      const draft = () => page.evaluate(() => Object.entries(sessionStorage).find(([key]) => key.includes("newChatDraft"))?.[1] ?? "")
      const long = `${TEXT} `.repeat(40).trim()
      await write(page, long.slice(0, 300))
      await until("the draft is stored", async () => (await draft()).includes(long.slice(0, 300)))
      await page.evaluate(() => { for (let size = 1 << 20; size >= 1; size = Math.floor(size / 2)) for (let i = 0; ; i++) try { sessionStorage.setItem(`fill-${size}-${i}`, "x".repeat(size)) } catch { break } })
      await write(page, long)
      server.startAnswersLost = true
      await send(page)
      await until("the first try is saved", () => server.chats.size === 1)
      await page.reload()
      await until("its beginning is back", async () => { const kept = await box(page).inputValue(); return (kept.length > 200 && kept.length < long.length && long.startsWith(kept)) || kept })
      await page.getByText("This tab had no room for your whole message.").waitFor()
      server.startAnswersLost = false
      await send(page)
      await until("the chat opens", async () => JSON.stringify(await own(page)) === JSON.stringify([long]) || await own(page))
      assert.deepEqual([...server.chats.keys()].map((chat) => server.saved(chat)), [[long]])
      assert.equal(await box(page).inputValue(), "")
    },
    "new chat: lost answer, reload, changed words": async ({ server, open }) => {
      const page = await open("")
      server.startAnswersLost = true
      await write(page, TEXT); await page.getByRole("button", { name: "Send" }).click()
      await page.getByRole("alert").first().waitFor()
      server.startAnswersLost = false
      await page.reload()
      await until("kept", async () => await box(page).inputValue() === TEXT || await box(page).inputValue())
      await write(page, `${TEXT}, please`); await page.getByRole("button", { name: "Send" }).click()
      await page.getByTestId("connection").waitFor()
      assert.equal(server.starts.size, 1)
      assert.deepEqual(server.saved("new-1"), [TEXT])
      await until("new words in the box", async () => await box(page).inputValue() === `${TEXT}, please` || await box(page).inputValue())
    },
    "Stop in one tab, the same chat opened in another": async ({ server, open }) => {
      const a = await open("?chat=c1"); await online(a)
      server.next = ["hold"]
      await write(a, TEXT); await send(a)
      await until("handed over", () => server.next.length === 0)
      await a.getByRole("button", { name: /^stop/i }).first().click()
      const b = await open("?chat=c1"); await online(b)
      // The first tab still waits for its answer: longer than it has to say so.
      await new Promise((r) => setTimeout(r, 2500))
      assert.equal(await box(b).inputValue(), "")
      await a.close()
      server.cut()
      await until("given back once nobody waits", async () => await box(b).inputValue() === TEXT || await box(b).inputValue())
      await new Promise((r) => setTimeout(r, 1500))
      assert.equal(await box(b).inputValue(), TEXT)
      assert.equal(server.messages("c1").filter((m) => m.content === TEXT).length, 0)
    },
    "server rolled back to a version without repeats": async ({ server, open }) => {
      const page = await open("?chat=c1"); await online(page)
      server.next = ["save-then-cut"]
      await write(page, TEXT)
      server.oldVersion = true
      server.messages("c1").push({ id: "m-saved", role: "user", content: TEXT, ts: new Date().toISOString(), author_user_id: "fixture-human" })
      server.next = ["cut"]
      await send(page)
      await until("handed over", () => server.next.length === 0)
      await online(page)
      await new Promise((r) => setTimeout(r, 2500))
      assert.equal(server.saved("c1").length, 1)
    },
    "two messages wait, one is refused": async ({ server, open }) => {
      const FIRST = "Pay invoice 42", SECOND = "Remind me on Monday"
      for (const [chat, refused, other] of [["c1", FIRST, SECOND], ["c2", SECOND, FIRST]]) {
        const page = await open(`?chat=${chat}`); await online(page)
        server.next = ["hold", "hold"]
        await write(page, FIRST); await send(page)
        await until("first handed over", () => server.next.length <= 1)
        await write(page, SECOND); await send(page)
        await until("second left the box", async () => await box(page).inputValue() === "" || await box(page).inputValue())
        await new Promise((r) => setTimeout(r, 500))
        server.next = []
        server.refuse = new Set([refused])
        server.cut()
        const state = async () => JSON.stringify({ saved: server.saved(chat), box: await box(page).inputValue() })
        const want = JSON.stringify({ saved: [other], box: refused })
        await until(`${refused} is back, ${other} is saved`, async () => { const s = await state(); return s === want || s })
        await new Promise((r) => setTimeout(r, 1500))
        assert.equal(await state(), want)
        server.refuse.clear()
        await page.close()
      }
    },
    "channel choice changed after a failed first message": async ({ server, open }) => {
      const page = await open("")
      await page.getByRole("radio", { name: "Channel" }).click()
      await page.getByPlaceholder("e.g. launch-planning").fill("launch")
      server.roomMessagesFail = 1
      const composer = page.getByRole("textbox", { name: "Message" })
      await composer.fill(TEXT); await page.getByRole("button", { name: "Send" }).click()
      await page.getByRole("alert").first().waitFor()
      assert.deepEqual(server.rooms.map((r) => [r.visibility, r.messages]), [["public", []]])
      await page.getByRole("radio", { name: "Private" }).click()
      assert.equal(await composer.inputValue(), TEXT)
      await page.getByRole("button", { name: "Send" }).click()
      await page.getByTestId("room").waitFor()
      assert.deepEqual(server.rooms.map((r) => [r.visibility, r.messages]), [["public", []], ["private", [TEXT]]])
      assert.equal(await page.getByTestId("room").textContent(), server.rooms[1].id)
    },
    "restricted chat: lost answer, quick second send": async ({ server, open }) => {
      const page = await open("?chat=c1&restricted=1"); await online(page)
      server.restricted = ["save-then-lost"]
      server.historyDown = true // The outage also hides that the message was saved.
      await write(page, TEXT); await send(page)
      await until("reached the server", () => server.saved("c1").length === 1)
      // The person presses Enter again and again: nothing may be in the box to send.
      for (let i = 0; i < 10; i++) { await send(page); await new Promise((r) => setTimeout(r, 100)) }
      assert.deepEqual(server.saved("c1"), [TEXT])
      server.historyDown = false
      await once(server, page)
      assert.equal(await page.getByTestId("unconfirmed-note").count(), 0)
      // One that never arrived stays on screen, and goes out only when the person sends it.
      const NEVER = "And invoice 43"
      server.restricted = ["lost"]
      await write(page, NEVER); await send(page)
      await page.getByTestId("unconfirmed-note").waitFor()
      assert.deepEqual([server.saved("c1"), await box(page).inputValue()], [[TEXT], ""])
      await page.getByRole("button", { name: "Move to message box" }).click()
      assert.equal(await box(page).inputValue(), NEVER)
      await send(page)
      await until("sent by hand, once", () => server.saved("c1").length === 2)
      await new Promise((r) => setTimeout(r, 1000))
      assert.deepEqual(server.saved("c1"), [TEXT, NEVER])
    },
  }

  const wanted = process.argv[2] ?? ""
  let failed = 0
  // Each has its own server and browser profile, so they run beside each other.
  await Promise.all(Object.entries(scenarios).filter(([name]) => name.includes(wanted)).map(async ([name, run]) => {
    const server = new Server(bundle)
    await server.up()
    server.url = (query) => `http://127.0.0.1:${server.port}/${query}`
    const context = await browser.newContext()
    context.setDefaultTimeout(15_000)
    const errors = []
    const open = async (query) => { const page = await context.newPage(); page.on("pageerror", (e) => errors.push(e.message)); await page.goto(server.url(query)); await box(page).waitFor(); return page }
    try {
      await run({ server, open })
      assert.deepEqual(errors, [])
      console.log(`ok    ${name}`)
    } catch (error) {
      failed++
      console.log(`FAIL  ${name}\n      ${error.message.split("\n").slice(0, 6).join("\n      ")}${errors.length ? `\n      page errors: ${errors.join("; ")}` : ""}`)
    } finally {
      await context.close()
      await server.down().catch(() => {})
    }
  }))
  if (failed) process.exitCode = 1
} finally {
  await browser?.close()
  await rm(output, { recursive: true, force: true })
}
