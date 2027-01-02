import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { UnifiedChatProvider } from "../unified-chat"
import { LegacyConversationRedirect } from "../legacy-conversation-redirect"
import { CreateConversation } from "../workspace-conversations"
import { ChatClient } from "@/app/(dashboard)/chat/chat-client"
import { useArtifactStore } from "@/stores/artifact-store"

const fixtures = vi.hoisted(() => {
  const agent = { id: "agent", name: "Ava", slug: "ava", status: "IDLE", crew_id: "crew-1" }
  return { workspaceId: "ws", userId: "alice", agent, tree: { agents: [agent], roster: [agent], threadsLoaded: true, threadErrors: {}, threadsByAgent: { agent: [{ id: "legacy", title: "Ava history", started_at: "2026-09-01T12:00:00Z", message_count: 1 }] }, retryThreads: vi.fn(), retryRoster: vi.fn(), loadAllFor: vi.fn(), totalsByAgent: {}, kindCounts: null }, api: vi.fn() }
})
let params = new URLSearchParams()
vi.mock("next/navigation", () => ({ useSearchParams: () => params }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: fixtures.workspaceId, loading: false }) }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: fixtures.userId } } }) }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEventSafe: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: fixtures.api }))
vi.mock("@/lib/telemetry", () => ({ emitChatEvent: vi.fn() }))
vi.mock("@/components/features/chat/chat-tree-data", async (original) => ({ ...await original<typeof import("@/components/features/chat/chat-tree-data")>(), useChatCompactLayout: () => false, useChatTreeData: () => fixtures.tree }))
vi.mock("@/components/ui/agent-avatar", () => ({ AgentAvatar: () => <span /> }))
vi.mock("@/components/features/chat/chat-panel", () => ({ ChatPanel: ({ agentSlug, sessionId }: { agentSlug: string; sessionId: string }) => <div data-testid="agent-panel">{agentSlug}:{sessionId}</div> }))
const room = { id: "room", title: "Alice · Bob", kind: "group", is_direct: true, access_scope: "participants", created_by: "alice", last_sequence: 0, unread_count: 0 }
function wrap(children: React.ReactNode) {
  return <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>{children}</QueryClientProvider>
}
beforeEach(() => {
  fixtures.workspaceId = "ws"
  fixtures.userId = "alice"
  fixtures.tree.agents = fixtures.tree.roster = [fixtures.agent]
  fixtures.tree.threadErrors = {}
  fixtures.tree.threadsByAgent.agent = [{ id: "legacy", title: "Ava history", started_at: "2026-09-01T12:00:00Z", message_count: 1 }]
  sessionStorage.clear()
  const storage = new Map<string, string>()
  vi.mocked(localStorage.getItem).mockImplementation((key) => storage.get(key) ?? null)
  vi.mocked(localStorage.setItem).mockImplementation((key, value) => { storage.set(key, value) })
  useArtifactStore.getState().closeAll()
  window.history.replaceState(null, "", "/chat/ava?conversation=room&workspace_id=ws")
  params = new URLSearchParams(window.location.search)
  Element.prototype.scrollIntoView = vi.fn()
  fixtures.api.mockReset()
  fixtures.api.mockImplementation(async (url: string, options?: RequestInit) => {
    if (options?.method === "PUT" || url.includes("/read")) return new Response(null, { status: 204 })
    if (url.includes("/messages")) return Response.json({ messages: [], has_more: false })
    if (url.includes("/conversations/room?")) return Response.json(room)
    if (url.includes("/members")) return Response.json([])
    return Response.json({ conversations: [room], next_offset: null })
  })
})
// Harbor 4: the places are on the panel's root level ("‹ Chat"); a deeper
// level goes up first.
const chooseSpace = (name: "Agents" | "People" | "Channels") => {
  const agentBack = screen.queryByRole("button", { name: "Back to Agents" })
  if (agentBack) fireEvent.click(agentBack)
  const chatBack = screen.queryByRole("button", { name: "Back to Chat" })
  if (chatBack) fireEvent.click(chatBack)
  fireEvent.click(screen.getByRole("tab", { name: new RegExp(`^${name}`) }))
}
const openAva = () => fireEvent.click(screen.getByRole("button", { name: /^Ava(?:,|$)/ }))
const avaHistory = () => screen.getByRole("button", { name: /^Ava history/ })
const openBob = async () => {
  chooseSpace("People")
  fireEvent.click(await screen.findByRole("button", { name: /Alice · Bob Direct message/ }))
}
const writes = () => fixtures.api.mock.calls.filter(([, options]) => options?.method === "POST")

describe("unified Chat v5", () => {
  it("opens a new composer from the shared Chat sub-bar and creates nothing before Send", async () => {
    render(wrap(<UnifiedChatProvider><ChatClient /></UnifiedChatProvider>))
    expect(await screen.findByRole("heading", { name: "Chat" })).toBeVisible()
    fireEvent.click(screen.getByRole("button", { name: "New chat" }))
    expect(await screen.findByRole("textbox", { name: "Message" })).toBeVisible()
    expect(writes()).toHaveLength(0)
  })

  it("folds the list for focused artifact reading and restores its previous state", async () => {
    render(wrap(<UnifiedChatProvider><ChatClient /></UnifiedChatProvider>))
    await screen.findByRole("textbox", { name: "Message Alice · Bob" })
    act(() => { useArtifactStore.getState().openFile({ id: "agent:report.pdf", agentId: "agent", path: "report.pdf", title: "report.pdf" }); useArtifactStore.getState().setFocus(true) })
    expect(screen.getByRole("button", { name: "Show Conversations" })).toBeVisible()
    act(() => useArtifactStore.getState().setFocus(false))
    expect(screen.getByRole("button", { name: "Hide Conversations" })).toBeVisible()
  })

  it("changes agent session filters without a global Activity shortcut", async () => {
    render(wrap(<UnifiedChatProvider><ChatClient /></UnifiedChatProvider>))
    await screen.findByRole("textbox", { name: "Message Alice · Bob" })
    chooseSpace("Agents")
    openAva()
    expect(screen.queryByRole("link", { name: "Activity" })).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Filter" }))
    expect(screen.getByRole("button", { name: "Direct conversations" })).toHaveAttribute("aria-pressed", "true")
    fireEvent.click(screen.getByRole("button", { name: "Unread" }))
    expect(screen.getByText("No matching sessions.")).toBeVisible()
    fireEvent.click(screen.getByRole("button", { name: "Unread" }))
    expect(avaHistory()).toBeVisible()
  })

  it("narrows agents across crews without hiding rooms or leaving the open thread", async () => {
    const ben = { ...fixtures.agent, id: "agent-2", name: "Ben", slug: "ben", crew_id: "crew-2" }
    fixtures.tree.agents = fixtures.tree.roster = [fixtures.agent, ben]
    const api = fixtures.api.getMockImplementation()!
    fixtures.api.mockImplementation((url: string, options?: RequestInit) => url.startsWith("/api/v1/crews?")
      ? Promise.resolve(Response.json([{ id: "crew-1", name: "Copy site", icon: "briefcase", color: "blue" }, { id: "crew-2", name: "Support", icon: "users", color: "green" }]))
      : api(url, options))
    render(wrap(<UnifiedChatProvider><ChatClient /></UnifiedChatProvider>))
    await screen.findByRole("textbox", { name: "Message Alice · Bob" })
    chooseSpace("Agents")
    fireEvent.click(screen.getByRole("button", { name: "Filter" }))
    const picker = await screen.findByRole("combobox", { name: "Filter agents by crew" })
    fireEvent.click(picker)
    const crew = await screen.findByRole("option", { name: /Copy site/ })
    expect(crew.querySelector("svg")).not.toBeNull()
    fireEvent.click(crew)
    expect(screen.getByRole("button", { name: /^Ava(?:,|$)/ })).toBeVisible()
    expect(screen.queryByRole("button", { name: /^Ben(?:,|$)/ })).not.toBeInTheDocument()
    fireEvent.click(picker)
    fireEvent.click(await screen.findByRole("option", { name: /All crews/ }))
    expect(screen.getByRole("button", { name: /^Ben(?:,|$)/ })).toBeVisible()
    expect(screen.getByRole("textbox", { name: "Message Alice · Bob" })).toBeVisible()
  })

  it("pins rooms and agents once, persists favorites and scopes them to the account", async () => {
    const view = render(wrap(<UnifiedChatProvider><ChatClient /></UnifiedChatProvider>))
    await screen.findByRole("textbox", { name: "Message Alice · Bob" })
    chooseSpace("People")
    fireEvent.click(await screen.findByRole("button", { name: "Pin Alice · Bob" }))
    expect(screen.getByText("Favorites", { exact: true })).toBeVisible()
    expect(screen.getAllByRole("button", { name: /Alice · Bob Direct message/ })).toHaveLength(1)
    expect(screen.getByRole("button", { name: "Unpin Alice · Bob" })).toHaveAttribute("aria-pressed", "true")
    chooseSpace("Agents")
    fireEvent.click(screen.getByRole("button", { name: "Pin Ava" }))
    expect(screen.getByText("Favorites", { exact: true })).toHaveClass("text-muted-foreground-soft")
    expect(screen.getByRole("button", { name: "Unpin Ava" })).toHaveAttribute("aria-pressed", "true")
    expect(screen.getAllByRole("button", { name: /^Ava(?:,|$)/ })).toHaveLength(1)
    view.unmount()
    const restored = render(wrap(<UnifiedChatProvider><ChatClient /></UnifiedChatProvider>))
    chooseSpace("Agents")
    expect(await screen.findByRole("button", { name: "Unpin Ava" })).toBeVisible()
    restored.unmount()
    fixtures.userId = "bob"
    render(wrap(<UnifiedChatProvider><ChatClient /></UnifiedChatProvider>))
    chooseSpace("Agents")
    expect(await screen.findByRole("button", { name: "Pin Ava" })).toBeVisible()
    expect(screen.queryByText("Favorites", { exact: true })).not.toBeInTheDocument()
  })

  it("retains classic favorites for the same workspace and account on the first V5 visit", async () => {
    localStorage.setItem(`${JSON.stringify(["chat-sidebar", "ws", "alice"])}:favorites:v1`, JSON.stringify(["agent:agent"]))
    const view = render(wrap(<UnifiedChatProvider><ChatClient /></UnifiedChatProvider>))
    chooseSpace("Agents")
    fireEvent.click(await screen.findByRole("button", { name: "Unpin Ava" }))
    view.unmount()
    render(wrap(<UnifiedChatProvider><ChatClient /></UnifiedChatProvider>))
    chooseSpace("Agents")
    expect(await screen.findByRole("button", { name: "Pin Ava" })).toHaveAttribute("aria-pressed", "false")
  })

  it("searches channels within their space without navigating or changing other spaces", async () => {
    const teamRoom = { ...room, id: "team-room", title: "Design updates", kind: "channel", is_direct: false }
    const otherRoom = { ...teamRoom, id: "other-room", title: "Engineering" }
    const api = fixtures.api.getMockImplementation()!
    fixtures.api.mockImplementation((url: string, options?: RequestInit) => /\/conversations\?/.test(url)
      ? Promise.resolve(Response.json({ conversations: [room, teamRoom, otherRoom], next_offset: null }))
      : api(url, options))
    render(wrap(<UnifiedChatProvider><ChatClient /></UnifiedChatProvider>))
    await screen.findByRole("textbox", { name: "Message Alice · Bob" })
    const before = window.location.href
    chooseSpace("Channels")
    expect(await screen.findByRole("button", { name: /Design updates Workspace channel/ })).toBeVisible()
    fireEvent.change(screen.getByRole("textbox", { name: "Search chats" }), { target: { value: "Design" } })
    expect(screen.getByRole("button", { name: /Design updates Workspace channel/ })).toBeVisible()
    expect(screen.queryByRole("button", { name: /Engineering Workspace channel/ })).not.toBeInTheDocument()
    chooseSpace("People")
    expect(screen.getByRole("button", { name: /Alice · Bob Direct message/ })).toBeVisible()
    expect(window.location.href).toBe(before)
  })

  it("gives a human deep link precedence without creating an agent session", async () => {
    render(wrap(<UnifiedChatProvider><ChatClient /></UnifiedChatProvider>))
    await screen.findByRole("textbox", { name: "Message Alice · Bob" })
    chooseSpace("Agents")
    expect(screen.getByRole("button", { name: /^Ava(?:,|$)/ })).toBeVisible()
    expect(screen.queryByTestId("agent-panel")).not.toBeInTheDocument()
    expect(writes()).toHaveLength(0)
  })

  it("opening a room from New chat drops new=1 and keeps the workspace", async () => {
    window.history.replaceState(null, "", "/chat?new=1&workspace_id=ws")
    params = new URLSearchParams(window.location.search)
    render(wrap(<UnifiedChatProvider><ChatClient /></UnifiedChatProvider>))
    await screen.findByRole("textbox", { name: "Message" })
    await openBob()
    await screen.findByRole("textbox", { name: "Message Alice · Bob" })
    const q = new URLSearchParams(window.location.search)
    expect(q.get("conversation")).toBe("room")
    expect(q.has("new")).toBe(false)
    expect(q.get("workspace_id")).toBe("ws")
  })

  it("switches human→agent→human in place and preserves the human draft through history", async () => {
    render(wrap(<UnifiedChatProvider><ChatClient /></UnifiedChatProvider>))
    const composer = await screen.findByRole("textbox", { name: "Message Alice · Bob" })
    fireEvent.change(composer, { target: { value: "Draft for Bob" } })
    chooseSpace("Agents")
    openAva()
    fireEvent.click(avaHistory())
    expect(await screen.findByTestId("agent-panel")).toHaveTextContent("ava:legacy")
    expect(window.location.pathname).toBe("/chat/ava")
    expect(new URLSearchParams(window.location.search).has("conversation")).toBe(false)
    await openBob()
    expect(window.location.pathname).toBe("/chat")
    expect(new URLSearchParams(window.location.search).get("workspace_id")).toBe("ws")
    expect(await screen.findByRole("textbox", { name: "Message Alice · Bob" })).toHaveValue("Draft for Bob")
    window.history.back()
    await screen.findByTestId("agent-panel")
    window.history.forward()
    expect(await screen.findByRole("textbox", { name: "Message Alice · Bob" })).toHaveValue("Draft for Bob")
  })

  it("keeps agent history and an explicit new session separate until Send", async () => {
    render(wrap(<UnifiedChatProvider><ChatClient /></UnifiedChatProvider>))
    await screen.findByRole("textbox", { name: "Message Alice · Bob" })
    chooseSpace("Agents")
    expect(screen.queryByText("Ava history")).not.toBeInTheDocument()
    openAva()
    fireEvent.click(avaHistory())
    expect(await screen.findByTestId("agent-panel")).toHaveTextContent("ava:legacy")
    fireEvent.click(screen.getByRole("button", { name: "New session with Ava" }))
    expect(await screen.findByRole("textbox", { name: "Message" })).toBeVisible()
    expect(new URLSearchParams(window.location.search).get("agent")).toBe("ava")
    expect(new URLSearchParams(window.location.search).has("session")).toBe(false)
    expect(screen.queryByTestId("agent-panel")).not.toBeInTheDocument()
    expect(avaHistory()).toBeVisible()
    expect(writes()).toHaveLength(0)
  })

  it("keeps unavailable history distinct from an empty history or a new chat", async () => {
    fixtures.tree.threadErrors = { agent: "503" }
    fixtures.tree.threadsByAgent.agent = []
    render(wrap(<UnifiedChatProvider><ChatClient /></UnifiedChatProvider>))
    await screen.findByRole("textbox", { name: "Message Alice · Bob" })
    chooseSpace("Agents")
    openAva()
    expect(screen.queryByTestId("agent-panel")).not.toBeInTheDocument()
    expect(screen.getByRole("alert")).toHaveTextContent("Sessions unavailable")
    expect(screen.queryByText(/No sessions yet/)).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "New session with Ava" }))
    expect(await screen.findByRole("textbox", { name: "Message" })).toBeVisible()
    expect(writes()).toHaveLength(0)
  })

  it("reveals the selected session in its agent space on a deep link", async () => {
    window.history.replaceState(null, "", "/chat/ava?session=legacy")
    params = new URLSearchParams(window.location.search)
    render(wrap(<UnifiedChatProvider><ChatClient /></UnifiedChatProvider>))
    await screen.findByTestId("agent-panel")
    // Harbor 4: the list opens on the Agents level, so the row is already there.
    expect(avaHistory()).toHaveAttribute("aria-current", "page")
  })

  it("does not navigate or submit twice when a group creation is dismissed in flight", async () => {
    const onCreated = vi.fn()
    let finish!: (response: Response) => void
    fixtures.api.mockImplementation(async (_url: string, options?: RequestInit) => options?.method === "POST" ? new Promise<Response>((resolve) => { finish = resolve }) : Response.json([]))
    const view = render(wrap(<CreateConversation workspaceId="ws" userId="alice" initialKind="channel" onCreated={onCreated} />))
    fireEvent.change(screen.getByRole("textbox", { name: "Name" }), { target: { value: "Engineering" } })
    const form = screen.getByRole("button", { name: "Create conversation" }).closest("form")!
    fireEvent.submit(form)
    fireEvent.submit(form)
    expect(fixtures.api.mock.calls.filter(([, options]) => options?.method === "POST")).toHaveLength(1)
    view.unmount()
    finish(Response.json(room))
    await waitFor(() => expect(onCreated).not.toHaveBeenCalled())
  })
  it("redirects legacy links into Chat while preserving conversation and workspace scope", () => {
    window.history.replaceState(null, "", "/conversations?conversation=room&workspace_id=ws#message")
    const replace = vi.spyOn(window.location, "replace").mockImplementation(() => {})
    render(<LegacyConversationRedirect />)
    expect(replace).toHaveBeenCalledWith("/chat?conversation=room&workspace_id=ws#message")
    replace.mockRestore()
  })

})
