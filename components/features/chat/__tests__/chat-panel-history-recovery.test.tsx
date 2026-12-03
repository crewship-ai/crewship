import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, screen, waitFor } from "@testing-library/react"

// Chat recovery (PRD 6.0 O1) at the panel boundary: a failed history read is
// never an empty chat, and a 404 is "not available", not "start a chat".

const chatStub = {
  turns: [] as unknown[],
  sendMessage: vi.fn(),
  stopGeneration: vi.fn(),
  regenerateLastTurn: vi.fn(),
  editAndResend: vi.fn(),
  loadHistory: vi.fn(),
  markHistoryUnavailable: vi.fn(), markHistoryDenied: vi.fn(),
  resubscribeSession: vi.fn(),
  isStreaming: false,
  connectionStatus: "connected",
}

vi.mock("@/hooks/use-chat", () => ({ useChat: () => chatStub }))
vi.mock("@/hooks/use-auth", () => ({
  useSessionSafe: () => ({ data: { user: { id: "user-1" } } }), useSession: () => ({ data: { user: { id: "user-1" } } }),
}))
vi.mock("@/hooks/use-workspace", () => ({
  useWorkspace: () => ({ workspaceId: "ws-test", loading: false }),
}))
vi.mock("../right-panel", () => ({ RightPanel: () => null }))
vi.mock("../right-rail", () => ({ RightRail: () => null }))
vi.mock("../right-drawer", () => ({ RightDrawer: () => null }))
vi.mock("../artifact/artifact-pane", () => ({ ArtifactPane: () => null }))
vi.mock("../composer/slash-palette", () => ({ SlashPalette: () => null }))
vi.mock("../search/conversation-search", () => ({ ConversationSearch: () => null }))
vi.mock("../export/export-dialog", () => ({ ExportDialog: () => null }))
vi.mock("../composer/mention-autocomplete", () => ({ MentionAutocomplete: () => null }))
vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn(), info: vi.fn() } }))
// No real backoff between retries in this file.
vi.mock("@/hooks/use-chat-history", async (original) => {
  const actual = await original<typeof import("@/hooks/use-chat-history")>()
  return { ...actual, loadChatHistory: (req: Parameters<typeof actual.loadChatHistory>[0]) => actual.loadChatHistory({ ...req, backoffMs: () => 0 }) }
})

import { ChatPanel } from "../chat-panel"

let history: () => Response
beforeEach(() => {
  vi.clearAllMocks()
  chatStub.turns = []
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input)
    if (url.includes("/execution-profile")) return new Response(JSON.stringify({ mode: "trusted" }), { status: 200 })
    if (url.includes("/messages")) return history()
    return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } })
  }))
})

const panel = (recoveryStates: boolean) => <ChatPanel agentId="agent-1" sessionId="chat-1" agentName="Riley" agentSlug="riley" recoveryStates={recoveryStates} onBackToChats={vi.fn()} />
const readError = () => new Response(JSON.stringify({ error: "Couldn't load this conversation", code: "chat_history_unavailable", request_id: "req_1" }), { status: 500 })

describe("chat panel history recovery", () => {
  it("shows the load error on a fresh mount and never loads an empty history", async () => {
    history = readError
    render(panel(true))
    expect(await screen.findByText("Couldn’t load this conversation.")).toBeVisible()
    expect(screen.getByText("Your messages are safe.")).toBeVisible()
    expect(chatStub.markHistoryUnavailable).toHaveBeenCalled()
    expect(chatStub.loadHistory).not.toHaveBeenCalled()
    expect(screen.queryByText("Start a conversation")).toBeNull()
  })

  it("keeps the transcript on screen when a reload fails", async () => {
    history = readError
    chatStub.turns = [{ id: "u1", role: "user", parts: [{ id: "p", type: "text", content: "Kept question", timestamp: new Date() }], isStreaming: false, timestamp: new Date() }]
    render(panel(true))
    await waitFor(() => expect(chatStub.markHistoryUnavailable).toHaveBeenCalled())
    expect(chatStub.loadHistory).not.toHaveBeenCalled()
    expect(screen.queryByText("Couldn’t load this conversation.")).toBeNull()
  })

  it("shows the unavailable state for a 404", async () => {
    history = () => new Response(JSON.stringify({ error: "Chat not found" }), { status: 404 })
    render(panel(true))
    expect(await screen.findByText("This conversation isn’t available.")).toBeVisible()
    expect(screen.getByRole("button", { name: "Back to chats" })).toBeVisible()
  })

  it("keeps the old screens with the recovery states off", async () => {
    history = readError
    render(panel(false))
    await waitFor(() => expect(chatStub.markHistoryUnavailable).toHaveBeenCalled())
    expect(screen.queryByText("Couldn’t load this conversation.")).toBeNull()
  })

  it("passes revision and run state with the loaded history", async () => {
    history = () => new Response(JSON.stringify({ messages: [{ id: "m1", role: "user", content: "hi", ts: "2026-12-02T10:00:00Z" }], revision: 7, run_state: { status: "running", revision: 7 } }), { status: 200 })
    render(panel(true))
    await waitFor(() => expect(chatStub.loadHistory).toHaveBeenCalled())
    expect(chatStub.loadHistory.mock.calls.at(-1)?.[1]).toMatchObject({ revision: 7, runState: { status: "running", revision: 7 } })
  })
})
