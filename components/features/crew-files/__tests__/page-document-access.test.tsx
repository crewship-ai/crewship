// A Word document beside the chat while its page is asked about again and refused. The real frame, page read,
// availability and editor host run against a scripted server; the editor's own port and the journal are scripted.
import { webcrypto } from "node:crypto"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from "vitest"
import type { NativeEditorPortOptions } from "@/lib/mooring/native-editor-port"

const m = vi.hoisted(() => ({ server: undefined as unknown as (input: string, init?: RequestInit) => Promise<Response>, port: vi.fn(), journal: vi.fn(), human: "human" }))
vi.mock("@/lib/api-fetch", async () => {
  const { observeServer } = await vi.importActual<typeof import("@/lib/server-back")>("@/lib/server-back")
  return { ...await vi.importActual<typeof import("@/lib/api-fetch")>("@/lib/api-fetch"), apiFetch: (input: string, init?: RequestInit) => observeServer(() => m.server(input, init), init?.signal ?? undefined), tryRefresh: async () => "ok", AUTH_EVENT: "unit-auth-retired" }
})
vi.mock("@/lib/server-base", async () => ({ ...await vi.importActual("@/lib/server-base"), getAuthMode: () => "bearer" }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ status: "authenticated", data: { user: { id: m.human } } }), useIsInstanceAdmin: () => false }))
vi.mock("@/lib/mooring/native-editor-port", async () => ({ ...await vi.importActual("@/lib/mooring/native-editor-port"), createNativeEditorPort: m.port }))
vi.mock("@/lib/mooring/native-draft", async () => ({ ...await vi.importActual("@/lib/mooring/native-draft"), openNativeDraftJournal: m.journal, peekNativeRecovery: async () => [] }))
vi.mock("@/lib/artifact-drafts", async () => ({ ...await vi.importActual("@/lib/artifact-drafts"), captureLocalDraftPage: async () => ({ local: [], artifacts: [], documents: [] }), purgeLocalDraftPage: async () => {} }))
vi.mock("@/components/features/pages/native-early-open", () => ({ startEarlyOpen: () => undefined }))
vi.mock("@/components/features/pages/native-craft-agent-start", () => ({ NativeCraftAgentStart: () => null }))
vi.mock("@/components/features/pages/native-craft-agent-task-status", () => ({ NativeCraftAgentTaskStatus: () => null }))
vi.mock("@/components/features/pages/native-craft-version-history", () => ({ NativeCraftVersionHistory: () => null }))
vi.mock("@/components/features/pages/workbook-editor-host", () => ({ editorFrameSupported: () => true, createEditorFrame: (doc: Document, src: string, onLoad: () => void) => { const frame = doc.createElement("iframe"); frame.srcdoc = ""; frame.src = src; queueMicrotask(onLoad); return frame } }))

import { ChatPageDocument } from "../chat-attachment-open"

const realTimeout = globalThis.setTimeout
const encoder = new TextEncoder(), bundle = "b".repeat(64)
const json = (value: unknown, status = 200) => new Response(JSON.stringify(value), { status, headers: { "X-Crewship-Server-Version": "1.0" } })
const free = () => ({ can_edit: true, holder: null, mine: false, generation: null, can_write: false, acquired_at: null, expires_at: null, handoff_requested_by: [] })
const own = () => ({ can_edit: true, holder: { actor_id: "user:human", display_name: "Pavel", kind: "human" }, mine: true, generation: "7", can_write: true, acquired_at: new Date().toISOString(), expires_at: new Date(Date.now() + 15_000).toISOString(), handoff_requested_by: [] })

/** Nobody edits until this person takes the document over, and nobody again once it is given back. */
let held: boolean
const lease = () => held ? own() : free()

let options: NativeEditorPortOptions[], ports: { setReadOnly: Mock<(value: boolean) => Promise<boolean>> }[], client: QueryClient, application: string
/** What the page answers, and the same refusal everywhere else once the access is really gone. */
let page: number, gone: boolean
/** Changes, exports and saves in the order they came, said when a save is missing. */
let flow: string[]
const path = () => flow.join(" → ") || "nothing"
let saves: string[], pages: number, bodies: number
let events: ReadableStreamDefaultController<Uint8Array> | undefined

beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: false })
  vi.stubGlobal("crypto", webcrypto)
  // Saves go through the scripted server, not the test browser's own XMLHttpRequest upload.
  vi.stubGlobal("XMLHttpRequest", undefined)
  options = []; ports = []; held = false; flow = []; saves = []; page = 200; gone = false; pages = 0; bodies = 0; application = "wordcraft"; m.human = "human"; events = undefined
  client = new QueryClient()
  m.journal.mockResolvedValue({ persist: vi.fn().mockResolvedValue(undefined), confirm: vi.fn().mockResolvedValue(undefined), recovery: vi.fn().mockResolvedValue([]), discardRecovered: vi.fn().mockResolvedValue(undefined), onRetire: vi.fn(() => () => {}), close: vi.fn().mockResolvedValue(undefined), revokeRead: vi.fn().mockResolvedValue(undefined), eraseOwnRow: vi.fn().mockResolvedValue(undefined) })
  m.port.mockImplementation((given: NativeEditorPortOptions) => {
    options.push(given); queueMicrotask(() => given.onReady?.("qualified"))
    const holds = () => ({ bytes: encoder.encode(options.length && typed ? JSON.stringify({ body: [typed] }) : '{"body":[]}'), editorRevision: typed || "initial", documentId: "doc" })
    const port = { loaded: vi.fn(), handleWindowMessage: vi.fn(), bootstrap: vi.fn(async () => holds()), snapshot: vi.fn(async () => { flow.push("export"); return holds() }), validate: vi.fn().mockResolvedValue(undefined), ack: vi.fn().mockResolvedValue(true), saveFailed: vi.fn(), setReadOnly: vi.fn(async (value: boolean) => value), close: vi.fn() }
    ports.push(port)
    return port
  })
  m.server = async (input, init) => {
    const url = String(input)
    if (/\/pages\/%40p\?/.test(url)) { pages++; return page === 200 ? json({ id: "p", slug: "brief", name: "Brief", native_craft_application: application }) : json({ error: "refused" }, page) }
    if (gone) return url.includes("/draft-key") ? json({ error: "current Page read access is required", code: "draft_read_revoked" }, 403) : url.includes("craft/availability") ? json({ enabled: false, can_edit: false, preview_enabled: false }) : json({ error: "native Craft access denied" }, 403)
    if (url.includes("craft/availability")) return json({ enabled: true, can_edit: true, preview_enabled: true, application, applications: { [application]: "open" } })
    if (url.includes("/draft-key")) return json({ readable: true })
    if (url.includes("sessions/reauthorize")) return json({ renewed: false })
    if (url.includes("craft/sessions")) return json({ session_token: "a".repeat(64), session_id: "session", application_id: "wordcraft", page_id: "p" }, 201)
    if (url.includes("craft/lease/acquire")) held = true
    if (url.includes("craft/lease/release")) held = false
    if (url.includes("craft/lease")) return json(lease())
    if (url.includes("craft/proposals")) return json({ proposals: [] })
    if (url.includes("craft/events")) return new Response(new ReadableStream<Uint8Array>({ start(controller) { events = controller } }), { headers: { "Content-Type": "text/event-stream" } })
    if (/craft\/document\/(?!versions)/.test(url)) {
      const request = JSON.parse(String(init?.body)) as { baseVersion: string; contentHash: string; bytes: string }
      flow.push(url.replace(/.*craft\/document\/([^?]*).*/, "$1")); saves.push(atob(request.bytes))
      await holdSave
      return json({ ...request, bytes: undefined, version: String(BigInt(request.baseVersion) + 1n), candidateHash: request.contentHash, durability: "node", issuedBy: "crewship", phase: "committed" })
    }
    if (url.includes("craft/document")) { bodies++; return json({ version: "1", bytes: btoa('{"body":[]}'), applicationId: "wordcraft", enginePin: "a".repeat(64), editorBundle: bundle, editorURL: `https://editor.example/b/${bundle}/index.html`, quota: { usedBytes: "1", limitBytes: "100", warning: false, retention: "all" } }) }
    // The view of a drawing is on its way for as long as the test runs.
    if (application !== "wordcraft") return new Promise<Response>((_, reject) => init?.signal?.addEventListener("abort", () => reject(init.signal!.reason), { once: true }))
    return json({})
  }
  typed = ""; holdSave = undefined
})
afterEach(() => { cleanup(); closed.mockClear(); client.clear(); vi.useRealTimers(); vi.unstubAllGlobals(); vi.clearAllMocks() })

let typed = ""
/** The server is slow to answer a save. */
let holdSave: Promise<void> | undefined
const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
async function settle(ready: () => boolean, rounds = 300) { for (let i = 0; i < rounds && !ready(); i++) { await advance(20); await new Promise(resolve => realTimeout(resolve, 3)) } }
const frame = () => document.querySelector("iframe")
const seen = () => { const editor = frame(); return Boolean(editor && editor.style.visibility !== "hidden" && editor.style.opacity !== "0") }
const type = (text = "typed") => act(() => { typed = text; flow.push("change"); options.at(-1)!.onChanged(text, "doc") })
const closed = vi.fn()
/** The person takes the closing back, as when they close the panel over it. */
let takenBack = new AbortController()
const tree = () => <QueryClientProvider client={client}><ChatPageDocument pageId="p" chatId="c" workspaceId="w" agentId="a" onClose={closed} onLeaving={leaving => leaving ? (takenBack = new AbortController()).signal : undefined} /></QueryClientProvider>
/** The page is asked about again, as after a reconnection, and its answer has arrived. */
async function askedAgain(answer: number) {
  page = answer
  const before = pages
  await act(async () => { void client.invalidateQueries() })
  await settle(() => pages > before); await advance(50)
  expect(pages).toBeGreaterThan(before)
}
async function editing() {
  const view = render(tree())
  await settle(() => Boolean(events)); await advance(50)
  await act(async () => events!.enqueue(encoder.encode(`event: lease\ndata: ${JSON.stringify(lease())}\n\n`)))
  await advance(50)
  act(() => screen.getByRole("button", { name: /^(Take over editing|Edit)$/ }).click())
  // Word opens a second editor to edit in; the one it was read in stays on screen, locked, until that one is ready.
  const writable = () => ports.length === 2 && ports[1].setReadOnly.mock.calls.some(([readOnly]) => readOnly === false) && document.querySelectorAll("iframe").length === 1 && !frame()!.hasAttribute("inert")
  await settle(() => writable() && seen() && Boolean(screen.queryByRole("button", { name: /^(Stop editing|Done)$/ }))); await advance(50)
  expect(writable(), "the editor takes typing").toBe(true); expect(seen()).toBe(true)
  return view
}

it("keeps the editor and its unsaved text over a page refused for a moment, and saves it exactly once", async () => {
  await editing()
  const editor = frame()
  type()
  expect(saves).toEqual([])
  await askedAgain(401)
  expect(screen.queryByText(/no longer have access/), "a sign-in that is renewed takes nothing away").toBeNull()
  expect(screen.queryByText("This document is not available.")).toBeNull()
  expect(frame()).toBe(editor)
  await askedAgain(200)
  expect(frame()).toBe(editor); expect(seen()).toBe(true)
  await settle(() => saves.length > 0); await advance(30_000)
  expect(saves, path()).toEqual(['{"body":["typed"]}'])
  expect(options, "no other editor").toHaveLength(2)
})

it.each([403, 404])("leaves it to the open editor to say what became of the access after %i, and reads nothing more", async answer => {
  await editing()
  type()
  gone = true
  const read = bodies
  await askedAgain(answer)
  expect(screen.queryByText("This document is not available.")).toBeNull()
  expect(screen.getByTestId("chat-attachment-craft")).toBeInTheDocument()
  expect(screen.getByRole("button", { name: "Close document" })).toBeEnabled()
  await advance(60_000); await settle(() => !seen())
  expect(seen(), "what may no longer be read is hidden").toBe(false)
  expect(screen.getByText("You no longer have access to this document.")).toBeInTheDocument()
  expect(screen.getByText(/Your latest changes were not saved\.|We couldn’t confirm whether your latest changes were saved\./)).toBeInTheDocument()
  expect(bodies).toBe(read); expect(saves).toEqual([]); expect(options, "no other editor").toHaveLength(2)
})

it.each([401, 403, 404])("does not keep a document that was only being opened after %i", async answer => {
  page = answer
  render(tree())
  await settle(() => Boolean(screen.queryByText("This document is not available.")))
  expect(screen.getByText("This document is not available.")).toBeInTheDocument()
  expect(frame()).toBeNull()
})

it.each([403, 404])("does not keep a document that is only read after %i", async answer => {
  application = "cadcraft"
  render(tree())
  await settle(() => screen.queryByTestId("chat-attachment-craft")?.getAttribute("data-view") === "reading")
  expect(screen.getByTestId("chat-attachment-craft")).toHaveAttribute("data-view", "reading")
  await askedAgain(answer)
  expect(screen.queryByTestId("chat-attachment-craft")).toBeNull()
  expect(screen.getByText("This document is not available.")).toBeInTheDocument()
})

it("keeps nothing of it for another person", async () => {
  const view = await editing()
  page = 403
  m.human = "other"
  view.rerender(tree())
  await settle(() => Boolean(screen.queryByText("This document is not available.")))
  expect(screen.queryByText("Brief")).toBeNull(); expect(frame()).toBeNull()
})

describe("a Word document in sight while it is being left", () => {
  const PAUSED = "Saving changes. Typing is paused."
  const says = () => screen.queryAllByTitle(PAUSED).length > 0
  const leave = () => act(() => screen.getByRole("button", { name: "Close document" }).click())
  let answer = () => {}
  /** It was typed in, Close was pressed, and the server has not answered the save yet. */
  async function leaving() {
    await editing()
    expect(says()).toBe(false)
    holdSave = new Promise<void>(resolve => { answer = resolve })
    type("first")
    leave()
    await settle(() => saves.length > 0)
    expect(saves, path()).toEqual(['{"body":["first"]}'])
  }
  it("says that typing is paused, and no longer once the person stays: what they type next is saved", async () => {
    await leaving()
    expect(frame()).toHaveAttribute("inert"); expect(says()).toBe(true)
    const at = frame()!.parentElement!
    at.focus(); fireEvent.keyDown(at, { key: "x" })
    act(() => takenBack.abort())
    await settle(() => !frame()!.hasAttribute("inert"))
    expect(frame()).not.toHaveAttribute("inert"); expect(says()).toBe(false)
    expect(screen.getByText(/^What you typed was not entered\./)).toBeInTheDocument()
    expect(closed).not.toHaveBeenCalled()
    type("first, second")
    holdSave = undefined
    await act(async () => answer())
    await settle(() => saves.length > 1); await advance(2_000)
    expect(saves, path()).toEqual(['{"body":["first"]}', '{"body":["first, second"]}'])
    expect(says()).toBe(false); expect(options, "the same editor").toHaveLength(2)
  })
  it("stops saying it when it could be left and stays on screen all the same", async () => {
    await leaving()
    expect(says()).toBe(true)
    await act(async () => answer())
    await settle(() => closed.mock.calls.length > 0)
    expect(closed).toHaveBeenCalledOnce(); expect(says(), "until then it is locked").toBe(true)
    await advance(2_500)
    expect(says()).toBe(false)
  })
})
