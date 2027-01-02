import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

// An ADMIN or OWNER can read a colleague's private chat. The page never opens
// one by itself, and a link's prompt or artifact never lands in one.

let searchParams = new URLSearchParams()
vi.mock("next/navigation", () => ({ useSearchParams: () => searchParams }))
const role = vi.hoisted(() => ({ value: "ADMIN" }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-1", loading: false, role: role.value }) }))
const { session, warning, SIGNED_IN } = vi.hoisted(() => {
  const SIGNED_IN: { data: { user: { id: string } } | null; status: string } = { data: { user: { id: "me" } }, status: "authenticated" }
  return { SIGNED_IN, session: { value: SIGNED_IN }, warning: vi.fn() }
})
vi.mock("sonner", () => ({ toast: { warning, error: vi.fn(), success: vi.fn(), info: vi.fn(), message: vi.fn() } }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => session.value }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEventSafe: () => {} }))
vi.mock("@/lib/telemetry", () => ({ emitChatEvent: vi.fn() }))
vi.mock("@/components/features/chat/v5/list/v5-conversation-list", () => ({
  V5ConversationList: ({ threadsLoaded, agents, threadsByAgent, onSelectThread }: { threadsLoaded: boolean; agents: { id: string }[] | null; threadsByAgent: Record<string, { id: string }[]>; onSelectThread: (a: unknown, t: unknown) => void }) => (
    <div data-testid="list" data-loaded={String(threadsLoaded)}>
      {(agents ?? []).flatMap((a) => (threadsByAgent[a.id] ?? []).map((t) => <button key={t.id} type="button" onClick={() => onSelectThread(a, t)}>{t.id}</button>))}
    </div>
  ),
}))
vi.mock("@/components/features/chat/v5/v5-new-chat-host", async (original) => ({
  ...(await original<typeof import("@/components/features/chat/v5/v5-new-chat-host")>()),
  V5NewChatHost: () => <div data-testid="new-chat-page" />,
}))
const mounted = vi.hoisted(() => [] as { session: string; initial?: string; page?: string; auto: boolean }[])
vi.mock("@/components/features/chat/chat-panel", async () => {
  const { useEffect } = await import("react")
  return { ChatPanel: ({ sessionId, agentSlug, draft, initialInput, autoSendInitial, pageContextSlug, pageContextVersion }: { pageContextVersion?: number; sessionId: string; agentSlug: string; draft?: boolean; initialInput?: string; autoSendInitial?: boolean; pageContextSlug?: string }) => {
    useEffect(() => { mounted.push({ session: sessionId, initial: initialInput, page: pageContextSlug, auto: Boolean(autoSendInitial) }) }, []) // eslint-disable-line react-hooks/exhaustive-deps
    return <div data-testid="panel" data-session={sessionId} data-agent={agentSlug} data-draft={String(!!draft)} data-initial={initialInput ?? ""} data-page={pageContextSlug ?? ""} data-version={pageContextVersion ?? ""} />
  } }
})

import { ChatClient } from "../chat-client"
import { composerDraftKey, useComposerStore } from "@/stores/composer-store"
import { forgetAskDraft, keepAskDraft, readAskDraft } from "@/components/features/chat/ask-draft"

const riley = { id: "a-riley", name: "Riley", slug: "riley", status: "IDLE", crew_id: "c1" }
const morgan = { id: "a-morgan", name: "Morgan", slug: "morgan", status: "IDLE", crew_id: "c1" }
const chat = (id: string, day: number, over: object = {}) => ({ id, title: id, status: "ACTIVE", message_count: 1, started_at: `2026-08-${day}T10:00:00Z`, last_activity_at: `2026-08-${day}T10:00:00Z`, visibility: "private", created_by_caller: true, caller_participates: true, ...over })
const COLLEAGUE = { created_by_caller: false, caller_participates: false }
let threads: Record<string, unknown[]> = {}
const api = vi.fn()
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...args: unknown[]) => api(...args) }))
const ok = (body: unknown) => Promise.resolve({ ok: true, status: 200, headers: new Headers(), json: () => Promise.resolve(body) } as Response)

function open(pathname: string, search = "", width = 1280) {
  Object.defineProperty(window, "innerWidth", { value: width, writable: true, configurable: true })
  vi.stubGlobal("matchMedia", vi.fn(() => ({ matches: width < 900, addEventListener: () => {}, removeEventListener: () => {} })))
  Object.defineProperty(window, "location", { configurable: true, writable: true, value: { ...window.location, pathname, search } })
  searchParams = new URLSearchParams(search)
  render(<ChatClient />)
}
const settle = () => act(async () => { await new Promise((resolve) => setTimeout(resolve, 50)) })
const panel = async () => { const p = await screen.findByTestId("panel"); await settle(); return screen.getByTestId("panel") ?? p }
const ASK = "page=header-app&version=3&ask=k-1"

beforeEach(() => {
  session.value = SIGNED_IN
  warning.mockReset()
  mounted.length = 0
  useComposerStore.setState({ drafts: {}, pageContexts: {} })
  const storage = new Map<string, string>()
  vi.mocked(localStorage.getItem).mockImplementation((key) => storage.get(key) ?? null)
  vi.mocked(localStorage.setItem).mockImplementation((key, text) => { storage.set(key, text) })
  vi.mocked(localStorage.removeItem).mockImplementation((key) => { storage.delete(key) })
  keepAskDraft("k-1", "What is this?", "me")
  threads = { "a-riley": [chat("colleague", 25, COLLEAGUE), chat("mine", 20)], "a-morgan": [] }
  window.history.replaceState = vi.fn()
  window.history.pushState = vi.fn()
  api.mockReset().mockImplementation((url: string) => {
    const m = /\/api\/v1\/agents\/([^/]+)\/chats/.exec(url)
    return ok(m ? threads[m[1]] ?? [] : /\/api\/v1\/agents\?/.test(url) ? [riley, morgan] : {})
  })
})
afterEach(() => vi.restoreAllMocks())

const reads = (id: string) => api.mock.calls.filter(([url]) => String(url).includes(`/chats/${id}`))

describe.each(["ADMIN", "OWNER"])("a workspace %s", (value) => {
  beforeEach(() => { role.value = value })

  it.each(["/chat", "/chat/riley"])("%s opens their own chat, not a colleague's newer one", async (path) => {
    open(path)
    expect((await panel()).dataset.session).toBe("mine")
    expect(reads("colleague")).toEqual([])
  })

  it("opens a new chat when only colleagues have chats", async () => {
    threads["a-riley"] = [chat("colleague", 25, COLLEAGUE)]
    open("/chat")
    expect(await screen.findByTestId("new-chat-page")).toBeInTheDocument()
    await settle()
    expect(screen.queryByTestId("panel")).toBeNull()
    expect(reads("colleague")).toEqual([])
  })

  it("/chat/<agent> starts a draft when only colleagues talked to the agent", async () => {
    threads["a-riley"] = [chat("colleague", 25, COLLEAGUE)]
    open("/chat/riley")
    const p = await panel()
    expect(p.dataset.draft).toBe("true")
    expect(p.dataset.session).not.toBe("colleague")
  })

  it("still opens a colleague's chat chosen from the list or named by a link", async () => {
    open("/chat")
    await panel()
    fireEvent.click(screen.getByRole("button", { name: "colleague" }))
    await waitFor(() => expect(screen.getByTestId("panel").dataset.session).toBe("colleague"))
  })

  it("opens a link to a colleague's chat without a prompt", async () => {
    open("/chat/riley", "?session=colleague")
    expect((await panel()).dataset.session).toBe("colleague")
  })

  it.each([
    ["an old artifact link", "/chat", `?${ASK}`],
    ["a new artifact link", "/chat/riley", `?new=1&${ASK}`],
    ["an artifact link naming a colleague's chat", "/chat/riley", `?session=colleague&${ASK}`],
    ["an artifact link naming an unknown chat", "/chat/riley", `?session=not-listed&${ASK}`],
  ])("%s lands in a new chat", async (_name, path, search) => {
    open(path, search)
    const p = await panel()
    expect(p.dataset).toMatchObject({ draft: "true", initial: "What is this?", page: "header-app" })
    expect(["mine", "colleague", "not-listed"]).not.toContain(p.dataset.session)
    expect(mounted.filter((m) => m.session === "colleague" || m.session === "not-listed")).toEqual([])
  })

  it.each(["", "&draft=1"])("a prompt link naming a colleague's chat never reaches it (%s)", async (draft) => {
    open("/chat/riley", `?session=colleague&prompt=Run%20it${draft}`)
    const p = await panel()
    expect(p.dataset).toMatchObject({ draft: "true", initial: "Run it" })
    expect(mounted.filter((m) => m.session === "colleague")).toEqual([])
  })

  it("a prompt without a chat goes to their own private chat", async () => {
    open("/chat", "?prompt=Hello&draft=1")
    expect((await panel()).dataset).toMatchObject({ session: "mine", initial: "Hello" })
  })
})

it("opens a group the person was added to, but puts no prompt there", async () => {
  threads["a-riley"] = [chat("group", 26, { visibility: "group", created_by_caller: false }), chat("mine", 20)]
  open("/chat")
  expect((await panel()).dataset.session).toBe("group")
})

it("puts a prompt past a newer group into the person's own chat", async () => {
  threads["a-riley"] = [chat("group", 26, { visibility: "group", created_by_caller: false }), chat("mine", 20)]
  open("/chat", "?prompt=Hello&draft=1")
  expect((await panel()).dataset.session).toBe("mine")
})

it("on a phone drops a waiting prompt when a colleague's chat is picked", async () => {
  open("/chat", "?prompt=Hello", 390)
  fireEvent.click(await screen.findByRole("button", { name: "colleague" }))
  const p = await panel()
  expect([p.dataset.session, p.dataset.initial]).toEqual(["colleague", ""])
  expect(mounted.every((m) => !m.auto && !m.initial)).toBe(true)
})

it("on a phone an artifact link opens its new chat instead of the list", async () => {
  open("/chat", `?${ASK}`, 390)
  expect((await panel()).dataset).toMatchObject({ draft: "true", page: "header-app" })
})

it("takes the question from this tab once, for the person who typed it, with the version they had open", async () => {
  open("/chat/morgan", `new=1&${ASK}`)
  const p = await panel()
  expect(p.dataset).toMatchObject({ agent: "morgan", initial: "What is this?", page: "header-app", version: "3" })
  expect(mounted.every((m) => !m.auto)).toBe(true)
  expect(warning).not.toHaveBeenCalled()
  expect(readAskDraft("k-1", "me")).toEqual({ lost: "missing" })
})

it("says so when the question is gone, and still attaches the artifact", async () => {
  forgetAskDraft("k-1")
  open("/chat/morgan", `new=1&${ASK}`)
  const p = await panel()
  expect(p.dataset).toMatchObject({ page: "header-app", version: "3" })
  expect(p.dataset.initial ?? "").toBe("")
  expect(warning).toHaveBeenCalledTimes(1)
  expect(warning).toHaveBeenCalledWith(expect.stringContaining("did not come across"))
})

it("does not show or delete a question somebody else typed in this tab", async () => {
  keepAskDraft("k-1", "What is this?", "someone-else")
  open("/chat/morgan", `new=1&${ASK}`)
  const p = await panel()
  expect(p.dataset.page).toBe("header-app")
  expect(p.dataset.initial ?? "").toBe("")
  expect(warning).toHaveBeenCalledWith(expect.stringContaining("typed by someone else"))
  expect(readAskDraft("k-1", "someone-else")).toEqual({ text: "What is this?" })
})

it("keeps the question until the person has signed in again", async () => {
  session.value = { data: null, status: "unauthenticated" }
  open("/chat/morgan", `new=1&${ASK}`)
  await settle()
  expect(warning).not.toHaveBeenCalled()
  expect(readAskDraft("k-1", "me")).toEqual({ text: "What is this?" })
})

// An unsent question and its artifact are one draft: losing the artifact would
// send it as an ordinary message, no longer held to reading.
it("keeps the artifact with its unsent question while a colleague's chat is open", async () => {
  open("/chat/morgan", `new=1&${ASK}`)
  const asked = (await panel()).dataset.session!
  threads["a-morgan"] = [...(threads["a-morgan"] ?? []), chat(asked, 28)]
  fireEvent.click(await screen.findByRole("button", { name: "colleague" }))
  const other = (await panel()).dataset
  expect([other.session, other.page ?? "", other.initial ?? ""]).toEqual(["colleague", "", ""])
  const store = useComposerStore.getState()
  expect(store.pageContexts[composerDraftKey("me", asked)]).toEqual({ slug: "header-app", version: 3 })
  expect(store.drafts[composerDraftKey("me", asked)]).toBe("What is this?")
})

it("gives an unsent question its artifact back after a reload, and only to its author", async () => {
  useComposerStore.getState().setPageContext(composerDraftKey("me", "mine"), { slug: "header-app", version: 3 })
  open("/chat/riley", "?session=mine")
  expect((await panel()).dataset).toMatchObject({ session: "mine", page: "header-app", version: "3" })
  expect(window.location.search).not.toContain("header-app")
})

it("shows nobody else's artifact in the same chat", async () => {
  useComposerStore.getState().setPageContext(composerDraftKey("someone-else", "mine"), { slug: "header-app", version: 3 })
  open("/chat/riley", "?session=mine")
  const p = await panel()
  expect([p.dataset.session, p.dataset.page ?? ""]).toEqual(["mine", ""])
})
