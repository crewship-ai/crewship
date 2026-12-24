import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"

// Chat v5 on the chat page: the v5 list replaces the sidebar, `?new=1` (and
// `?new=1&agent=<slug>`) shows the New chat page without creating anything,
// Send opens the started chat, and a restricted member falls back to today's
// draft-and-send path.

let searchParams = new URLSearchParams()

vi.mock("next/navigation", () => ({ useSearchParams: () => searchParams }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-1", loading: false }) }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEventSafe: () => {} }))
vi.mock("@/lib/telemetry", () => ({ emitChatEvent: vi.fn() }))

vi.mock("@/components/features/chat/conversations-sidebar", async () => {
  const actual = await vi.importActual<typeof import("@/components/features/chat/conversations-sidebar")>("@/components/features/chat/conversations-sidebar")
  return { ...actual, ConversationsSidebar: () => <div data-testid="old-sidebar" /> }
})
vi.mock("@/components/features/chat/v5/list/v5-conversation-list", () => ({
  V5ConversationList: ({ threadsLoaded, onNewSession, agents, threadStates, onRetryThreads, sessionRunning }: { threadsLoaded: boolean; onNewSession: (a: unknown) => void; agents: { slug: string }[] | null; threadStates?: Record<string, unknown>; onRetryThreads?: () => void; sessionRunning?: Record<string, boolean> }) => (
    <div data-testid="v5-list" data-loaded={String(!!threadsLoaded)} data-states={JSON.stringify(threadStates ?? {})} data-running={JSON.stringify(sessionRunning ?? {})}>
      <button type="button" onClick={() => onRetryThreads?.()}>Reload list</button>
      <button type="button" onClick={() => onNewSession(agents?.find((a) => a.slug === "morgan"))}>New session with Morgan</button>
    </div>
  ),
}))
const panelProps = vi.hoisted(() => ({ onSessionRunning: undefined as undefined | ((id: string, running: boolean | null) => void) }))
const page = vi.hoisted(() => ({ props: null as null | Record<string, unknown> }))
vi.mock("@/components/features/chat/v5/v5-new-chat-host", async () => {
  const actual = await vi.importActual<typeof import("@/components/features/chat/v5/v5-new-chat-host")>("@/components/features/chat/v5/v5-new-chat-host")
  return {
    ...actual,
    V5NewChatHost: (props: Record<string, unknown>) => {
      page.props = props
      return <div data-testid="new-chat-page" data-agent={String(props.initialAgentId ?? "")} />
    },
  }
})
vi.mock("@/components/features/chat/chat-panel", () => ({
  ChatPanel: ({ agentSlug, sessionId, draft, initialInput, autoSendInitial, design, onSessionAttention, onSessionRunning }: { agentSlug: string; sessionId: string; draft?: boolean; initialInput?: string; autoSendInitial?: boolean; design?: string; onSessionAttention?: (id: string, a: string | null) => void; onSessionRunning?: (id: string, running: boolean | null) => void }) => (
    panelProps.onSessionRunning = onSessionRunning,
    <div data-testid="chat-panel" onClick={() => onSessionAttention?.(sessionId, "Waiting for your approval")} data-agent={agentSlug} data-session={sessionId} data-draft={String(!!draft)} data-initial={initialInput ?? ""} data-autosend={String(!!autoSendInitial)} data-design={design ?? ""} />
  ),
}))

import { ChatClient } from "../chat-client"

const riley = { id: "a-riley", name: "Riley", slug: "riley", status: "IDLE", crew_id: "c1" }
const morgan = { id: "a-morgan", name: "Morgan", slug: "morgan", status: "IDLE", crew_id: "c1" }
const threads: Record<string, unknown[]> = {
  "a-riley": [{ id: "riley-1", title: "Riley's thread", status: "ACTIVE", message_count: 1, started_at: "2026-08-20T10:00:00Z", last_activity_at: "2026-08-20T10:00:00Z" }],
  "a-morgan": [],
}
const apiFetchMock = vi.fn()
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...args: unknown[]) => apiFetchMock(...args) }))
const ok = (body: unknown) => Promise.resolve({ ok: true, status: 200, headers: new Headers(), json: () => Promise.resolve(body) } as Response)

function setUrl(pathname: string, search: string) {
  Object.defineProperty(window, "location", { configurable: true, writable: true, value: { ...window.location, pathname, search } })
  searchParams = new URLSearchParams(search.replace(/^\?/, ""))
}
const listLoaded = () => waitFor(() => expect(screen.getByTestId("v5-list").getAttribute("data-loaded")).toBe("true"))

beforeEach(() => {
  page.props = null
  vi.stubGlobal("matchMedia", vi.fn(() => ({ matches: false, addEventListener: () => {}, removeEventListener: () => {} })))
  Object.defineProperty(window, "innerWidth", { value: 1280, writable: true, configurable: true })
  window.history.replaceState = vi.fn()
  window.history.pushState = vi.fn()
  apiFetchMock.mockReset()
  apiFetchMock.mockImplementation((url: string) => {
    const u = String(url)
    const m = /\/api\/v1\/agents\/([^/]+)\/chats/.exec(u)
    if (m) return ok(threads[m[1]] ?? [])
    if (/\/api\/v1\/agents\?/.test(u)) return ok([riley, morgan])
    return ok({})
  })
})
afterEach(() => vi.restoreAllMocks())

/** Anything that writes, or reads one chat: none of it may happen before Send. */
const chatRequests = () => apiFetchMock.mock.calls
  .filter(([u, init]) => /\/chats\/start/.test(String(u)) || ((init as RequestInit | undefined)?.method ?? "GET") !== "GET" || /\/chats\/[^/?]+/.test(String(u)))
  .map(([u]) => String(u))

describe("<ChatClient> under Chat v5", () => {
  it("renders the v5 list and a design=v5 panel instead of the old sidebar", async () => {
    setUrl("/chat/riley", "?session=riley-1")
    render(<ChatClient />)
    await listLoaded()
    expect(screen.queryByTestId("old-sidebar")).toBeNull()
    await waitFor(() => expect(screen.getByTestId("chat-panel").getAttribute("data-design")).toBe("v5"))
    expect(screen.getByTestId("v5-new-chat")).toBeInTheDocument()
  })

  it("?new=1 shows the New chat page and mints nothing before Send", async () => {
    setUrl("/chat", "?new=1")
    render(<ChatClient />)
    await listLoaded()
    await waitFor(() => expect(screen.getByTestId("new-chat-page")).toBeInTheDocument())
    expect(screen.queryByTestId("chat-panel")).toBeNull()
    expect(chatRequests()).toEqual([])
  })

  it("?new=1&agent=<slug> preselects that agent", async () => {
    setUrl("/chat", "?new=1&agent=morgan")
    render(<ChatClient />)
    await waitFor(() => expect(screen.getByTestId("new-chat-page").getAttribute("data-agent")).toBe("morgan"))
    expect(screen.queryByTestId("chat-panel")).toBeNull()
  })

  it("the list's New session opens the page with that agent (N8), and ⇧⌘O opens it too", async () => {
    setUrl("/chat/riley", "?session=riley-1")
    render(<ChatClient />)
    await listLoaded()
    fireEvent.click(screen.getByRole("button", { name: "New session with Morgan" }))
    expect(screen.getByTestId("new-chat-page").getAttribute("data-agent")).toBe("morgan")
    expect(window.history.pushState).toHaveBeenCalledWith(expect.objectContaining({ crewshipChatArrival: expect.any(String) }), "", "/chat?new=1&agent=morgan")
  })

  it("⇧⌘O and the header button open New chat for the agent on screen", async () => {
    setUrl("/chat/riley", "?session=riley-1")
    render(<ChatClient />)
    await screen.findByTestId("chat-panel")
    fireEvent.keyDown(window, { key: "O", shiftKey: true, metaKey: true })
    expect(screen.getByTestId("new-chat-page").getAttribute("data-agent")).toBe("riley")
  })

  it("opens the started chat as a saved thread after Send", async () => {
    setUrl("/chat", "?new=1&agent=riley")
    render(<ChatClient />)
    await waitFor(() => expect(page.props).not.toBeNull())
    act(() => { (page.props!.onStarted as (r: unknown) => void)({ chatId: "chat-new", messageId: "m1", notRun: false, sheetPageIds: [], agentId: "a-riley" }) })
    const p = await screen.findByTestId("chat-panel")
    expect(p.getAttribute("data-session")).toBe("chat-new")
    expect(p.getAttribute("data-draft")).toBe("false")
    expect(p.getAttribute("data-autosend")).toBe("false")
    expect(screen.queryByTestId("new-chat-page")).toBeNull()
  })

  it("a restricted member falls back to a draft session that sends the message", async () => {
    setUrl("/chat", "?new=1&agent=riley")
    render(<ChatClient />)
    await waitFor(() => expect(page.props).not.toBeNull())
    act(() => { (page.props!.onRestrictedMember as (d: unknown) => void)({ agentId: "a-riley", text: "Summarise Q3", files: [] }) })
    const p = await screen.findByTestId("chat-panel")
    expect(p.getAttribute("data-agent")).toBe("riley")
    expect(p.getAttribute("data-initial")).toBe("Summarise Q3")
    expect(p.getAttribute("data-autosend")).toBe("true")
  })

  it("with files picked the restricted fallback keeps the text unsent beside them (N5a)", async () => {
    setUrl("/chat", "?new=1&agent=riley")
    render(<ChatClient />)
    await waitFor(() => expect(page.props).not.toBeNull())
    act(() => { (page.props!.onRestrictedMember as (d: unknown) => void)({ agentId: "a-riley", text: "Read this", files: [new File(["a"], "notes.txt")] }) })
    const p = await screen.findByTestId("chat-panel")
    expect(p.getAttribute("data-initial")).toBe("Read this")
    expect(p.getAttribute("data-autosend")).toBe("false")
  })

  it("opens legacy deep links even when the retired query explicitly requests old chat", async () => {
    setUrl("/chat/riley", "?session=riley-1&chat_v5=0")
    render(<ChatClient />)
    await listLoaded()
    const panel = await screen.findByTestId("chat-panel")
    expect(panel).toHaveAttribute("data-session", "riley-1")
    expect(panel).toHaveAttribute("data-design", "v5")
  })

  it("the open chat's live attention overrides the list only until the next server read", async () => {
    setUrl("/chat/riley", "?session=riley-1")
    render(<ChatClient />)
    await listLoaded()
    fireEvent.click(await screen.findByTestId("chat-panel"))
    await waitFor(() => expect(screen.getByTestId("v5-list").getAttribute("data-states")).toBe(JSON.stringify({ "riley-1": { kind: "approval" } })))
    fireEvent.click(screen.getByRole("button", { name: "Reload list" }))
    await waitFor(() => expect(screen.getByTestId("v5-list").getAttribute("data-states")).toBe("{}"))
  })

  it("a left chat's row stops saying Working…: the override goes and the list is read again", async () => {
    setUrl("/chat/riley", "?session=riley-1")
    render(<ChatClient />)
    await screen.findByTestId("chat-panel")
    await listLoaded()
    const reads = () => apiFetchMock.mock.calls.filter(([u]) => /\/agents\/a-riley\/chats/.test(String(u))).length
    // A read of the list still under way replaces what the panel reported, so report until it stays.
    await waitFor(() => {
      act(() => panelProps.onSessionRunning!("riley-1", true))
      expect(screen.getByTestId("v5-list").getAttribute("data-running")).toBe(JSON.stringify({ "riley-1": true }))
    })
    const before = reads()
    act(() => panelProps.onSessionRunning!("riley-1", null))
    expect(screen.getByTestId("v5-list").getAttribute("data-running")).toBe("{}")
    await waitFor(() => expect(reads()).toBeGreaterThan(before))
  })

  it("re-reads the list now and then while another chat is working, and stops when none is", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    try {
      const saved = threads["a-morgan"]
      threads["a-morgan"] = [{ id: "morgan-1", title: "Morgan's thread", status: "ACTIVE", message_count: 1, running: true, started_at: "2026-08-20T10:00:00Z", last_activity_at: "2026-08-20T10:00:00Z" }]
      setUrl("/chat/riley", "?session=riley-1")
      render(<ChatClient />)
      await listLoaded()
      const reads = () => apiFetchMock.mock.calls.filter(([u]) => /\/agents\/a-morgan\/chats/.test(String(u))).length
      await waitFor(() => expect(reads()).toBeGreaterThan(0))
      const before = reads()
      threads["a-morgan"] = [{ id: "morgan-1", title: "Morgan's thread", status: "ACTIVE", message_count: 1, running: false, started_at: "2026-08-20T10:00:00Z", last_activity_at: "2026-08-20T10:00:00Z" }]
      await act(async () => { await vi.advanceTimersByTimeAsync(15_000) })
      await waitFor(() => expect(reads()).toBeGreaterThan(before))
      const after = reads()
      await act(async () => { await vi.advanceTimersByTimeAsync(45_000) })
      expect(reads()).toBe(after)
      threads["a-morgan"] = saved
    } finally {
      vi.useRealTimers()
    }
  })

  it("/chat/<slug>?new=1 preselects the agent in the path", async () => {
    setUrl("/chat/morgan", "?new=1")
    render(<ChatClient />)
    await waitFor(() => expect(screen.getByTestId("new-chat-page").getAttribute("data-agent")).toBe("morgan"))
    expect(page.props!.agents).toEqual(expect.arrayContaining([expect.objectContaining({ slug: "morgan" })]))
    expect(screen.queryByTestId("chat-panel")).toBeNull()
  })

  it("does not open the page before the roster is loaded", async () => {
    let release!: () => void
    apiFetchMock.mockImplementation((url: string) => {
      const u = String(url)
      if (/\/api\/v1\/agents\?/.test(u)) return new Promise((r) => { release = () => r({ ok: true, status: 200, headers: new Headers(), json: () => Promise.resolve([riley, morgan]) } as Response) })
      const m = /\/api\/v1\/agents\/([^/]+)\/chats/.exec(u)
      return ok(m ? threads[m[1]] ?? [] : {})
    })
    setUrl("/chat", "?new=1&agent=morgan")
    render(<ChatClient />)
    await act(async () => {})
    expect(screen.queryByTestId("new-chat-page")).toBeNull()
    await act(async () => { release() })
    await waitFor(() => expect(screen.getByTestId("new-chat-page").getAttribute("data-agent")).toBe("morgan"))
    expect((page.props!.agents as unknown[]).length).toBe(2)
  })
})

describe("<ChatClient> under Chat v5 · /chat on a phone", () => {
  const phone = () => {
    Object.defineProperty(window, "innerWidth", { value: 390, writable: true, configurable: true })
    vi.stubGlobal("matchMedia", vi.fn(() => ({ matches: true, addEventListener: () => {}, removeEventListener: () => {} })))
  }

  it("shows the list, not the freshest session", async () => {
    phone()
    setUrl("/chat", "")
    render(<ChatClient />)
    await listLoaded()
    await waitFor(() => expect(screen.getByTestId("chat-v5-layout").getAttribute("data-step")).toBe("list"))
    // Give the auto-open a chance to run: it must not pick a thread.
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 50)) })
    expect(screen.getByTestId("v5-step-list")).toBeInTheDocument()
    expect(screen.queryByTestId("chat-panel")).toBeNull()
    expect(window.history.replaceState).not.toHaveBeenCalledWith(expect.anything(), "", expect.stringContaining("session="))
  })

  it("opens the phone deep link with the agent name in the header and returns to the list", async () => {
    phone()
    setUrl("/chat/riley", "?session=riley-1")
    render(<ChatClient />)
    await waitFor(() => expect(screen.getByTestId("chat-panel").getAttribute("data-session")).toBe("riley-1"))
    expect(screen.getByText("Riley", { exact: true })).toBeVisible()
    fireEvent.click(screen.getByRole("button", { name: "Back to conversations" }))
    expect(screen.getByTestId("v5-step-list")).toBeVisible()
    expect(screen.queryByTestId("chat-panel")).toBeNull()
  })

  it("opens a folded list from the desktop empty state", async () => {
    apiFetchMock.mockImplementation(() => ok([]))
    setUrl("/chat", "")
    render(<ChatClient />)
    await listLoaded()
    fireEvent.click(screen.getByRole("button", { name: "Hide Conversations" }))
    expect(screen.getByText("Or start one with an agent.")).toBeVisible()
    expect(screen.queryByText("Or start one with an agent from the list on the left.")).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "Open conversation list" }))
    expect(screen.getByText("Or start one with an agent from the list on the left.")).toBeVisible()
  })

  it("opens New chat when the person has no chat of their own", async () => {
    apiFetchMock.mockImplementation((url: string) => ok(String(url).includes("/agents?") ? [morgan] : []))
    setUrl("/chat", "")
    render(<ChatClient />)
    expect(await screen.findByTestId("new-chat-page")).toBeInTheDocument()
    expect(screen.queryByTestId("chat-panel")).toBeNull()
    expect(chatRequests()).toEqual([])
  })

  it("on a desktop /chat still opens the freshest session", async () => {
    setUrl("/chat", "")
    render(<ChatClient />)
    await waitFor(() => expect(screen.getByTestId("chat-panel").getAttribute("data-session")).toBe("riley-1"))
  })
})
