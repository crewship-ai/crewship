import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen, within } from "@testing-library/react"

vi.mock("@/components/ui/agent-avatar", () => ({ AgentAvatar: () => <span data-testid="avatar" /> }))
vi.mock("@/lib/api-fetch", async (importOriginal) => ({ ...(await importOriginal<typeof import("@/lib/api-fetch")>()), apiFetch: vi.fn(() => new Promise(() => {})) }))
vi.mock("next/navigation", () => ({ useRouter: () => ({ push: vi.fn(), replace: vi.fn() }), useSearchParams: () => new URLSearchParams(), usePathname: () => "/chat" }))

const select = vi.fn()
const rooms = [
  { id: "r-dm", title: "Dana", created_by: "u1", kind: "group", is_direct: true, direct_user_name: "Dana Novak", direct_user_id: "u2", access_scope: "participants", last_sequence: 3, unread_count: 2 },
  { id: "r-launch", title: "launch", created_by: "u1", kind: "channel", is_direct: false, access_scope: "workspace", last_sequence: 1, unread_count: 0 },
]
let chatContext: unknown = null
vi.mock("@/components/features/conversations/unified-chat", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/components/features/conversations/unified-chat")>()),
  useUnifiedConversations: () => chatContext,
}))

import { V5ConversationList, type V5ConversationListProps } from "../list/v5-conversation-list"
import { rememberedSpaceKey } from "../list/use-remembered-space"
import type { ChatTreeAgent, ChatTreeThread } from "@/components/features/chat/chat-tree-data"

const NOW = Date.parse("2026-12-02T18:00:00")
const atlas = { id: "a-atlas", name: "Atlas", slug: "atlas", status: "RUNNING", crew: { name: "Ops" } } as ChatTreeAgent & { crew: { name: string } }
const nova = { id: "a-nova", name: "Nova", slug: "nova", status: "IDLE" } as ChatTreeAgent
const t = (id: string, title: string, at: string, extra: Partial<ChatTreeThread> = {}) => ({ id, title, started_at: at, last_activity_at: at, ...extra }) as ChatTreeThread
const threads: Record<string, ChatTreeThread[]> = {
  "a-atlas": [
    t("t-live", "Quarterly numbers", "2026-12-02T17:50:00"),
    t("t-ask", "Vendor contract", "2026-12-02T09:00:00"),
    t("t-int", "Migration plan", "2026-11-30T10:00:00"),
    t("t-routine", "Nightly digest", "2026-11-12T06:00:00", { origin: "ROUTINE" }),
    t("t-approve", "Refund request", "2026-12-01T12:00:00", { unread_count: 1 }),
  ],
  "a-nova": [t("n-1", "Hello Nova", "2026-12-01T08:00:00")],
}

function renderList(props: Partial<V5ConversationListProps> = {}) {
  const onSelectThread = vi.fn()
  const onStartConversation = vi.fn()
  const view = render(<V5ConversationList agents={[atlas, nova]} threadsByAgent={threads} threadsLoaded scope="direct" onScopeChange={() => {}} onSelectThread={onSelectThread} onStartConversation={onStartConversation} now={NOW} {...props} />)
  return { ...view, onSelectThread, onStartConversation }
}

/** Harbor 4: the places live on the panel's root level ("‹ Chat"). */
function toRoot() {
  const agentBack = screen.queryByRole("button", { name: "Back to Agents" })
  if (agentBack) fireEvent.click(agentBack)
  fireEvent.click(screen.getByRole("button", { name: "Back to Chat" }))
}
function openPlace(name: RegExp) {
  toRoot()
  fireEvent.click(screen.getByRole("tab", { name }))
}
const level = () => screen.getByRole("heading", { level: 2 })

// vitest.setup.ts stubs localStorage with bare mocks; give this file a store that keeps values.
const store = new Map<string, string>()
beforeEach(() => {
  store.clear()
  vi.mocked(localStorage.getItem).mockImplementation((k: string) => store.get(k) ?? null)
  vi.mocked(localStorage.setItem).mockImplementation((k: string, v: string) => { store.set(k, String(v)) })
  select.mockReset()
  chatContext = { workspaceId: "ws1", userId: "u1", selectedId: null, select, list: { data: { pages: [{ conversations: rooms }] }, isPending: false, error: null, hasNextPage: false, refetch: vi.fn(), fetchNextPage: vi.fn() } }
})
afterEach(() => { vi.useRealTimers() })

describe("V5ConversationList · spaces (L1)", () => {
  it("opens on the remembered place's list; the root lists Channels · People · Agents with unread counts", () => {
    const { unmount } = renderList()
    expect(level()).toHaveTextContent("Agents")
    toRoot()
    expect(level()).toHaveTextContent("Chat")
    const tabs = within(screen.getByRole("tablist", { name: "Chat spaces" })).getAllByRole("tab")
    expect(tabs.map((tab) => tab.textContent?.replace(/\s+/g, " ").trim())).toEqual(["Channels", "People2 unread", "Agents1 working"])

    fireEvent.click(screen.getByRole("tab", { name: /People/ }))
    expect(level()).toHaveTextContent("People")
    expect(screen.getByText("Dana Novak")).toBeInTheDocument()
    expect(localStorage.getItem(rememberedSpaceKey("ws1", "u1"))).toBe("people")
    unmount()

    renderList()
    expect(level()).toHaveTextContent("People")
  })

  it("the root shows what is working now and what needs you, each opening its chat", () => {
    const { onSelectThread } = renderList({ threadStates: { "t-ask": { kind: "asks" } } })
    toRoot()
    expect(screen.getByRole("region", { name: "Working now" })).toHaveTextContent("Quarterly numbers")
    const needs = screen.getByRole("region", { name: "Needs you" })
    expect(needs).toHaveTextContent("Vendor contract")
    fireEvent.click(within(needs).getByRole("button", { name: /Vendor contract/ }))
    expect(onSelectThread).toHaveBeenCalledWith(expect.objectContaining({ id: "a-atlas" }), expect.objectContaining({ id: "t-ask" }))
  })

  it("the root's Needs you shows five and an All › for the rest", () => {
    const many = Array.from({ length: 7 }, (_, i) => t(`q-${i}`, `Question ${i}`, `2026-12-02T0${i}:00:00`))
    renderList({ threadsByAgent: { "a-atlas": many }, threadStates: Object.fromEntries(many.map((x) => [x.id, { kind: "asks" as const }])) })
    toRoot()
    const needs = screen.getByRole("region", { name: "Needs you" })
    expect(within(needs).getAllByRole("button", { name: /Question/ })).toHaveLength(5)
    fireEvent.click(within(needs).getByRole("button", { name: /^All/ }))
    expect(within(screen.getByRole("region", { name: "Needs you" })).getAllByRole("button", { name: /Question/ })).toHaveLength(7)
  })

  it("reports a path whose crumbs lead back to their levels", () => {
    const onPathChange = vi.fn()
    renderList({ onPathChange })
    expect(onPathChange).toHaveBeenLastCalledWith([expect.objectContaining({ label: "Agents" })])
    fireEvent.click(screen.getByRole("button", { name: /^Atlas/ }))
    const path = onPathChange.mock.lastCall![0] as { label: string; onClick?: () => void }[]
    expect(path.map((c) => c.label)).toEqual(["Agents", "Atlas"])
    act(() => path[0].onClick!())
    expect(level()).toHaveTextContent("Agents")
    expect(screen.getByRole("button", { name: /^Nova/ })).toBeInTheDocument()
  })

  it("falls back to Agents when storage throws", () => {
    store.set(rememberedSpaceKey("ws1", "u1"), "people")
    vi.mocked(localStorage.getItem).mockImplementation(() => { throw new Error("blocked") })
    renderList()
    expect(level()).toHaveTextContent("Agents")
  })

  it("opens a channel in today's room thread (L6)", () => {
    const onUnifiedSelect = vi.fn()
    renderList({ onUnifiedSelect })
    openPlace(/Channels/)
    fireEvent.click(screen.getByRole("button", { name: /^launch/ }))
    expect(select).toHaveBeenCalledWith("r-launch")
    expect(onUnifiedSelect).toHaveBeenCalled()
  })

  it("marks a private channel with a lock and says so; a public one has none (N4)", () => {
    const board = { id: "r-board", title: "board", created_by: "u1", kind: "channel", visibility: "private", is_direct: false, access_scope: "participants", last_sequence: 1, unread_count: 0 }
    ;(chatContext as { list: { data: { pages: { conversations: unknown[] }[] } } }).list.data.pages[0].conversations = [...rooms, board]
    renderList()
    openPlace(/Channels/)
    const priv = screen.getByRole("button", { name: /^board/ })
    expect(within(priv).getByTestId("private-channel-lock")).toBeInTheDocument()
    expect(priv).toHaveTextContent("Private channel")
    const pub = screen.getByRole("button", { name: /^launch/ })
    expect(within(pub).queryByTestId("private-channel-lock")).toBeNull()
    expect(pub).toHaveTextContent("Workspace channel")
  })
})

describe("V5ConversationList · back to all agents and held runs (owner, 3 Dec)", () => {
  it("the way back is the level header's ‹, and Esc or Alt+← from the list does the same", () => {
    renderList()
    fireEvent.click(screen.getByRole("button", { name: /^Atlas/ }))
    expect(level()).toHaveTextContent("Atlas")
    expect(screen.getByRole("button", { name: "Back to Agents" })).toBeInTheDocument()
    // Esc in the search clears the text first; with nothing typed it goes back.
    const search = screen.getByRole("textbox", { name: /Search Atlas/ })
    fireEvent.change(search, { target: { value: "quar" } })
    fireEvent.keyDown(search, { key: "Escape" })
    expect(screen.getByTestId("focused-agent")).toBeInTheDocument()
    fireEvent.keyDown(screen.getByRole("textbox", { name: /Search Atlas/ }), { key: "Escape" })
    expect(screen.queryByTestId("focused-agent")).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: /^Atlas/ }))
    fireEvent.keyDown(screen.getByRole("button", { name: "New session with Atlas" }), { key: "ArrowLeft", altKey: true })
    expect(screen.queryByTestId("focused-agent")).not.toBeInTheDocument()
    // Esc in the open Filter panel closes the panel and stays on the level; Alt+← in a text field moves the caret.
    fireEvent.click(screen.getByRole("button", { name: /^Atlas/ }))
    fireEvent.keyDown(screen.getByRole("textbox", { name: /Search Atlas/ }), { key: "ArrowLeft", altKey: true })
    expect(screen.getByTestId("focused-agent")).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: /Filter/ }))
    const panel = screen.getByRole("group", { name: "Filter chats" })
    fireEvent.keyDown(within(panel).getAllByRole("button")[0], { key: "Escape" })
    expect(screen.getByTestId("focused-agent")).toBeInTheDocument()
    fireEvent.keyDown(screen.getByRole("textbox", { name: /Search Atlas/ }), { key: "Escape" })
    expect(screen.queryByTestId("focused-agent")).not.toBeInTheDocument()
    // From a place's list, Esc goes up to the root.
    fireEvent.keyDown(screen.getByRole("button", { name: /^Nova/ }), { key: "Escape" })
    expect(level()).toHaveTextContent("Chat")
  })

  it("the server's held state (?states=1) wins over running, and a held agent is not counted as working", () => {
    const held = { ...threads, "a-atlas": threads["a-atlas"].map((t) => t.id === "t-live" ? { ...t, running: true, held: "missing_credential" } : t) }
    renderList({ threadsByAgent: held })
    toRoot()
    const tabs = within(screen.getByRole("tablist", { name: "Chat spaces" })).getAllByRole("tab")
    expect(tabs[2].textContent).not.toContain("working")
    fireEvent.click(tabs[2])
    fireEvent.click(screen.getByRole("button", { name: /^Atlas, Can't run/ }))
    expect(screen.getByTestId("focused-agent-status")).toHaveTextContent("Can't run · no model credential")
    expect(screen.getAllByTestId("session-subtitle")[0]).toHaveTextContent("Can't run · no model credential")
    expect(screen.queryByRole("img", { name: "Working" })).toBeNull()
  })

  it("a held run shows why on the row and the card, with no working pulse", () => {
    renderList({ threadStates: { "t-live": { kind: "held", reason: "missing_credential" } } })
    expect(screen.getByRole("button", { name: /^Atlas, Can't run/ })).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: /^Atlas/ }))
    expect(screen.getByTestId("focused-agent-status")).toHaveTextContent("Can't run · no model credential")
    expect(screen.getAllByTestId("session-subtitle")[0]).toHaveTextContent("Can't run · no model credential")
    expect(screen.queryByRole("img", { name: "Working" })).toBeNull()
  })
})

describe("V5ConversationList · a fresh agent's draft session", () => {
  it("shows the draft row alone, without the empty-state line", () => {
    renderList({ threadsByAgent: { ...threads, "a-nova": [] }, draftConversation: { agent: nova } as never })
    expect(level()).toHaveTextContent("Nova")
    expect(screen.getByText("Starts when you send")).toBeInTheDocument()
    expect(screen.queryByText("No sessions yet. Start one above.")).toBeNull()
  })
})

describe("V5ConversationList · focused agent (L2–L5)", () => {
  it("focuses an agent, shows its card and status subtitles, and goes back to all agents", () => {
    const onNewSession = vi.fn()
    renderList({
      onNewSession,
      threadStates: { "t-ask": { kind: "asks" }, "t-approve": { kind: "approval" }, "t-int": { kind: "interrupted", at: "2026-11-30T10:00:00" } },
    })
    expect(screen.getByRole("button", { name: /^Atlas, Working…/ })).toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: /^Atlas/ }))

    expect(level()).toHaveTextContent("Atlas")
    expect(screen.getByTestId("focused-agent-status")).toHaveTextContent("Working on “Quarterly numbers”")
    const subtitles = screen.getAllByTestId("session-subtitle").map((el) => el.textContent)
    expect(subtitles).toEqual(["Working…", "Asks you a question", "Waiting for your approval", "Interrupted · Mon", "Nov 12 · from a routine"])
    expect(screen.getByRole("img", { name: "Working" })).toHaveClass("agent-active-dot")
    expect(screen.getByRole("img", { name: "New reply" })).toBeInTheDocument()

    fireEvent.click(screen.getByRole("button", { name: "New session with Atlas" }))
    expect(onNewSession).toHaveBeenCalledWith(expect.objectContaining({ id: "a-atlas" }))

    fireEvent.click(screen.getByRole("button", { name: "Back to Agents" }))
    expect(screen.queryByTestId("focused-agent")).not.toBeInTheDocument()
    expect(screen.getByRole("button", { name: /^Nova/ })).toBeInTheDocument()
  })

  it("shows only the date when the server gives no state", () => {
    renderList()
    fireEvent.click(screen.getByRole("button", { name: /^Atlas/ }))
    expect(screen.getAllByTestId("session-subtitle").map((el) => el.textContent)).toEqual(["Working…", "Today", "Yesterday", "Mon", "Nov 12 · from a routine"])
  })

  it("searches only the focused agent's sessions", () => {
    renderList()
    fireEvent.click(screen.getByRole("button", { name: /^Atlas/ }))
    fireEvent.change(screen.getByRole("textbox", { name: "Search Atlas’s sessions" }), { target: { value: "vendor" } })
    expect(screen.getByRole("button", { name: /Vendor contract/ })).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: /Quarterly numbers/ })).not.toBeInTheDocument()
    expect(screen.queryByText("Hello Nova")).not.toBeInTheDocument()
  })

  it("focuses the agent of the open session and selects a session", () => {
    const { onSelectThread } = renderList({ activeThreadId: "n-1" })
    expect(level()).toHaveTextContent("Nova")
    expect(screen.getByRole("button", { name: /Hello Nova/ })).toHaveAttribute("aria-current", "page")
    fireEvent.click(screen.getByRole("button", { name: /Hello Nova/ }))
    expect(onSelectThread).toHaveBeenCalledWith(expect.objectContaining({ id: "a-nova" }), expect.objectContaining({ id: "n-1" }))
  })

  it("keeps Favorites", () => {
    renderList()
    fireEvent.click(screen.getByRole("button", { name: "Pin Nova" }))
    expect(screen.getByText("Favorites")).toBeInTheDocument()
    expect(screen.getByRole("button", { name: "Unpin Nova" })).toHaveAttribute("aria-pressed", "true")
  })
})

describe("V5ConversationList · server states (L3, ?states=1)", () => {
  it("subtitles from the server's per-session states without a host prop", () => {
    const fromServer: Record<string, ChatTreeThread[]> = {
      "a-atlas": [
        t("s-run", "Quarterly numbers", "2026-12-02T17:50:00", { running: true }),
        t("s-ask", "Vendor contract", "2026-12-02T09:00:00", { running: false, pending_ask: true }),
        t("s-approve", "Refund request", "2026-12-01T12:00:00", { running: false, pending_approval: true, pending_ask: true }),
        t("s-int", "Migration plan", "2026-11-30T10:00:00", { running: false, interrupted_at: "2026-11-30T10:05:00" }),
        t("s-plain", "Old notes", "2026-11-12T06:00:00", { running: false }),
      ],
    }
    renderList({ agents: [{ ...atlas, status: "IDLE" } as ChatTreeAgent], threadsByAgent: fromServer })
    fireEvent.click(screen.getByRole("button", { name: /^Atlas/ }))
    expect(screen.getAllByTestId("session-subtitle").map((el) => el.textContent)).toEqual(["Working…", "Asks you a question", "Waiting for your approval", "Interrupted · Mon", "Nov 12"])
  })

  it("trusts the server's running over the agent's status", () => {
    const fromServer: Record<string, ChatTreeThread[]> = {
      "a-atlas": [
        t("s-new", "Newest", "2026-12-02T17:50:00", { running: false }),
        t("s-older", "Older but working", "2026-12-02T10:00:00", { running: true }),
      ],
    }
    renderList({ threadsByAgent: fromServer })
    fireEvent.click(screen.getByRole("button", { name: /^Atlas/ }))
    expect(screen.getAllByTestId("session-subtitle").map((el) => el.textContent)).toEqual(["Today", "Working…"])
  })

  it("the open chat's live run says Working… over a stale server read, and its end takes it away", () => {
    const threads = { "a-atlas": [
      t("s-run", "Overdue loans", "2026-12-02T17:50:00", { running: false }),
      t("s-done", "Earlier", "2026-12-02T10:00:00", { running: true }),
    ] }
    renderList({ threadsByAgent: threads, sessionRunning: { "s-run": true, "s-done": false } })
    fireEvent.click(screen.getByRole("button", { name: /^Atlas/ }))
    expect(screen.getAllByTestId("session-subtitle").map((el) => el.textContent)).toEqual(["Working…", "Today"])
  })

  it("lets a host prop override the server", () => {
    renderList({ threadsByAgent: { "a-atlas": [t("s-x", "Thing", "2026-12-02T09:00:00", { running: false, pending_ask: true })] }, threadStates: { "s-x": { kind: "approval" } } })
    fireEvent.click(screen.getByRole("button", { name: /^Atlas/ }))
    expect(screen.getByTestId("session-subtitle")).toHaveTextContent("Waiting for your approval")
  })

  it("a host null clears a stale ask or approval but never an interruption", () => {
    renderList({ threadsByAgent: { "a-atlas": [
      t("s-ask", "Thing", "2026-12-02T09:00:00", { running: false, pending_ask: true }),
      t("s-int", "Other", "2026-12-01T09:00:00", { running: false, interrupted_at: "2026-12-01T09:30:00" }),
    ] }, threadStates: { "s-ask": null, "s-int": null } })
    fireEvent.click(screen.getByRole("button", { name: /^Atlas/ }))
    const subtitles = screen.getAllByTestId("session-subtitle").map((el) => el.textContent)
    expect(subtitles).not.toContain("Asks you a question")
    expect(subtitles.some((text) => /Interrupted/.test(text ?? ""))).toBe(true)
  })
})

describe("V5ConversationList · fold and phone (L7)", () => {
  it("collapses to a rail with an expand button", () => {
    const onToggleCollapse = vi.fn()
    renderList({ collapsed: true, onToggleCollapse })
    expect(screen.queryByRole("tablist")).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Show conversations" }))
    expect(onToggleCollapse).toHaveBeenCalled()
  })

  it("on phone renders 44px rows and hands the session to the host's detail step", () => {
    const { onSelectThread } = renderList({ layout: "phone", collapsed: true })
    // The fold does not apply on phone: the list is its own step.
    expect(level()).toHaveTextContent("Agents")
    fireEvent.click(screen.getByRole("button", { name: /^Nova/ }))
    const row = screen.getByRole("button", { name: /Hello Nova/ })
    expect(row.className).toContain("min-h-[44px]")
    fireEvent.click(row)
    expect(onSelectThread).toHaveBeenCalledTimes(1)
  })
})

describe("V5ConversationList · all chats search key", () => {
  const platform = Object.getOwnPropertyDescriptor(navigator, "platform")
  afterEach(() => { if (platform) Object.defineProperty(navigator, "platform", platform); else delete (navigator as { platform?: string }).platform })
  const onPlatform = (value: string) => Object.defineProperty(navigator, "platform", { configurable: true, get: () => value })

  it("prints ⌘⇧F on a Mac", () => {
    onPlatform("MacIntel")
    renderList()
    const button = screen.getByRole("button", { name: "Search all chats" })
    expect(button).toHaveAttribute("title", "Search all chats (⌘⇧F)")
    expect(button).toHaveAttribute("aria-keyshortcuts", "Meta+Shift+F")
  })

  it("prints Ctrl+Shift+F elsewhere", () => {
    onPlatform("Win32")
    renderList()
    const button = screen.getByRole("button", { name: "Search all chats" })
    expect(button).toHaveAttribute("title", "Search all chats (Ctrl+Shift+F)")
    expect(button).toHaveAttribute("aria-keyshortcuts", "Control+Shift+F")
  })
})

describe("V5ConversationList · sessions count while searching", () => {
  it("shows how many of the agent's sessions match, and the total again when the search is cleared", () => {
    renderList()
    fireEvent.click(screen.getByRole("button", { name: /^Atlas/ }))
    expect(screen.queryByTestId("sessions-count")).toBeNull()
    const search = screen.getByRole("textbox", { name: "Search Atlas’s sessions" })
    fireEvent.change(search, { target: { value: "vendor" } })
    expect(screen.getByTestId("sessions-count")).toHaveTextContent("1 of 5")
    fireEvent.change(search, { target: { value: "zzz" } })
    expect(screen.getByTestId("sessions-count")).toHaveTextContent("0 of 5")
    fireEvent.change(search, { target: { value: "" } })
    expect(screen.queryByTestId("sessions-count")).toBeNull()
    expect(screen.getByText("Sessions").parentElement).toHaveTextContent("5")
  })
})
