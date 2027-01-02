import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, fireEvent, render as testingRender, screen, waitFor, within } from "@testing-library/react"
import { VirtuosoMockContext } from "react-virtuoso"
import type { ReactElement } from "react"
import { beforeEach, describe, expect, it, vi, onTestFinished } from "vitest"

const render = (ui: ReactElement) => testingRender(ui, {
  wrapper: ({ children }) => (
    <VirtuosoMockContext.Provider value={{ viewportHeight: 800, itemHeight: 100 }}>
      {children}
    </VirtuosoMockContext.Provider>
  ),
})

const state = vi.hoisted(() => ({ fetch: vi.fn(), payer: "ready", blocking: true, role: "MEMBER", decisions: [] as unknown[] }))
const chat = vi.hoisted(() => ({
  turns: [] as unknown[], isStreaming: false, runState: null as unknown, modelRetry: null as unknown, editAndResend: vi.fn(),
  queue: { state: { chatId: "chat1", items: [] as unknown[], paused: false, credentialWaits: [] as unknown[] }, enqueue: vi.fn(() => true), remove: vi.fn(() => true), removeForEdit: vi.fn<(_id: string, _content: string, _onReturned?: () => void) => "sent" | "offline">(() => "sent"), sendNow: vi.fn(() => true), refresh: vi.fn(() => true) },
}))
const chatOptions = vi.hoisted(() => [] as { agentId?: string | null }[])
vi.mock("@/hooks/use-chat", () => ({ useChat: (options: { agentId?: string | null }) => (chatOptions.push(options), { sendMessage: vi.fn(), stopGeneration: vi.fn(), regenerateLastTurn: vi.fn(), loadHistory: vi.fn(), markHistoryUnavailable: vi.fn(), markHistoryDenied: vi.fn(), resubscribeSession: vi.fn(), connectionStatus: "connected", ...chat }) }))
vi.mock("@/hooks/use-auth", () => ({ useSession: () => ({ data: { user: { id: "h1" } } }), useSessionSafe: () => ({ data: { user: { id: "h1" } } }) }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "w1", loading: false, workspaces: [], role: state.role }), useCurrentWorkspaceId: () => "w1" }))
vi.mock("@/lib/api-fetch", async importOriginal => ({ ...await importOriginal<typeof import("@/lib/api-fetch")>(), apiFetch: state.fetch }))
vi.mock("../../right-panel", () => ({ RightPanel: () => null }))
vi.mock("../../right-rail", () => ({ RightRail: () => null }))
vi.mock("../../right-drawer", () => ({ RightDrawer: () => null }))
vi.mock("../../artifact/artifact-pane", () => ({ ArtifactPane: () => null }))
vi.mock("../../composer/slash-palette", () => ({ SlashPalette: () => null }))
vi.mock("../../search/conversation-search", () => ({ ConversationSearch: () => null }))
vi.mock("../../export/export-dialog", () => ({ ExportDialog: () => null }))
vi.mock("../../files/restricted-files", () => ({ RestrictedFiles: () => null }))
vi.mock("../../restricted-memory", () => ({ RestrictedMemory: () => null }))
const composer = vi.hoisted(() => ({ send: null as null | ((text: string, metadata?: Record<string, unknown>) => unknown) }))
vi.mock("sonner", () => ({ Toaster: () => null, toast: Object.assign(vi.fn(), { error: vi.fn(), warning: vi.fn(), success: vi.fn(), info: vi.fn(), message: vi.fn(), dismiss: vi.fn() }) }))
vi.mock("../../composer/chat-composer", () => ({ ChatComposer: ({ isStreaming, sendMessage, contextRequest }: { isStreaming: boolean; sendMessage: (text: string, metadata?: Record<string, unknown>) => unknown; contextRequest?: { text: string } }) => { composer.send = sendMessage; return <><textarea aria-label="Message" data-context={contextRequest?.text ?? ""} /><span data-testid="composer-streaming">{String(isStreaming)}</span><AudienceLine /></> } }))
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => false }))
vi.mock("../panel/chat-panel-region", async () => {
  const { useDrawerStore } = await import("@/stores/drawer-store")
  return { V5ChatPanelRegion: ({ executionProfile, artifactDrafts, runActive }: { executionProfile: string; artifactDrafts?: string[]; runActive: boolean }) => {
    const open = useDrawerStore((s) => s.open)
    const tab = useDrawerStore((s) => s.activeTab)
    return <div data-testid="panel-region" data-profile={executionProfile} data-open={String(open)} data-tab={tab} data-drafts={(artifactDrafts ?? []).join("|")} data-run={String(runActive)} />
  } }
})

import { ChatPanel } from "../../chat-panel"
import { AttachmentAudienceNotice, useAgentCrew } from "../../composer/attachment-audience"

/** The composer above is a stand-in; this is the line the real one shows over the attachments. */
function AudienceLine() { return <AttachmentAudienceNotice agentId="agent" crew={useAgentCrew()} /> }
import { askRef } from "./card-fixtures"
import { useDrawerStore } from "@/stores/drawer-store"
import { toast } from "sonner"

const agentMeta = { id: "agent", name: "Native", slug: "native", status: "IDLE", llm_model: "claude-sonnet-4-5", crew: { name: "Finance", slug: "finance", color: null }, current_user_can_chat: true }

function setup(design?: "v5") {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  return render(
    <QueryClientProvider client={client}>
      <ChatPanel agentId="agent" sessionId="chat1" agentName="Native" agentSlug="native" agentMeta={agentMeta as never} design={design} sessionTitle="Q3 review" />
    </QueryClientProvider>,
  )
}

beforeEach(() => {
  vi.clearAllMocks(); chatOptions.length = 0; chat.turns = []; chat.isStreaming = false; chat.runState = null; chat.modelRetry = null
  chat.queue.state = { chatId: "chat1", items: [], paused: false, credentialWaits: [] }
  useDrawerStore.setState({ open: false, activeTab: "artifacts" }); state.payer = "ready"; state.blocking = true; state.role = "MEMBER"; state.decisions = []
  state.fetch.mockImplementation(async (url: string) => {
    if (/\/(proposals|decisions)(\?|$)/.test(url)) return { ok: true, status: 200, json: async () => ({ contract_version: 1, reset: true, next_cursor: "", snapshot_id: "s", snapshot_complete: true, has_more: false, refs: /\/decisions/.test(url) ? state.decisions : [] }) }
    const snapshot = { scope: "configured_chat_agent", model: "m", payer: { label: "p", state: state.payer }, budgets: [], gate: { blocking: state.blocking }, constraints: [], estimate_usd: null }
    return { ok: true, status: 200, json: async () => url.includes("execution-profile") ? { mode: "trusted" } : url.includes("run-preflight") ? snapshot : { messages: [], refs: [] } }
  })
})

describe("ChatPanel design", () => {
  it("hands the chat's agent to useChat only under v5, so the classic regenerate and edit keep the old path", async () => {
    setup()
    await screen.findByText(/wait for approval before they start/)
    expect(chatOptions.length).toBeGreaterThan(0)
    expect(chatOptions.every((o) => o.agentId == null)).toBe(true)
    chatOptions.length = 0
    setup("v5")
    await screen.findByTestId("v5-composer-footer")
    expect(chatOptions.some((o) => o.agentId === "agent")).toBe(true)
  })

  it("without design renders the classic panel, untouched by v5", async () => {
    setup()
    await screen.findByText(/wait for approval before they start/)
    expect(screen.queryByTestId("v5-chat-surface")).toBeNull()
    expect(screen.queryByTestId("v5-composer-footer")).toBeNull()
    expect(screen.queryByTestId("v5-thread-header")).toBeNull()
    expect(screen.getAllByTestId("agent-strip").length).toBeGreaterThan(0)
  })

  it("design=v5 renders the v5 surface: header, empty session, composer footer, preflight line", async () => {
    setup("v5")
    expect(screen.getByTestId("v5-chat-surface")).toBeInTheDocument()
    expect(screen.queryByTestId("agent-strip")).toBeNull()
    expect(screen.getByTestId("v5-session-title")).toHaveTextContent("Q3 review")
    expect(screen.getByTestId("v5-composer-footer")).toHaveTextContent("Native is AI and can make mistakes")
    expect(screen.getByTestId("v5-composer-footer")).toHaveTextContent(/Sonnet 4\.5/)
    expect(await screen.findByTestId("v5-approval-hold")).toBeInTheDocument()
    expect(screen.getByTestId("v5-empty-session")).toBeInTheDocument()
  })

  it("design=v5 says a missing credential once, with the member's action", async () => {
    state.payer = "missing"
    setup("v5")
    expect(await screen.findByText("Native can’t run yet")).toBeInTheDocument()
    expect(screen.queryByRole("link", { name: "Add credential" })).toBeNull()
    expect(screen.getByText("Finance has no model credential. Ask a workspace admin to add one.")).toBeInTheDocument()
    expect(screen.queryByText(/This agent has no model credential/)).toBeNull()
  })

  it("design=v5: a run held by a missing credential is said once, never as Working", async () => {
    state.payer = "missing"
    chat.isStreaming = true
    chat.turns = [{ id: "u1", role: "user", parts: [{ id: "p", type: "text", content: "co to je", timestamp: new Date() }], timestamp: new Date(), isStreaming: false }]
    setup("v5")
    expect(await screen.findByText("Native can’t run yet")).toBeInTheDocument()
    expect(screen.getByTestId("v5-header-status")).toHaveTextContent("Can’t run")
    expect(screen.queryByText("Working on it…")).toBeNull()
    // The composer keeps the server's run state (Stop, queueing).
    expect(screen.getByTestId("composer-streaming")).toHaveTextContent("true")
  })

  it("without design PANEL's region never mounts", async () => {
    setup()
    await screen.findByText(/wait for approval before they start/)
    expect(screen.queryByTestId("panel-region")).toBeNull()
  })

  it("design=v5 mounts PANEL's region once and drives it through the drawer store", async () => {
    setup("v5")
    expect(screen.getAllByTestId("panel-region")).toHaveLength(1)
    const toggle = await screen.findByRole("button", { name: "Show side panel" })
    expect(screen.getByTestId("panel-region")).toHaveAttribute("data-profile", "trusted")
    act(() => toggle.click())
    expect(useDrawerStore.getState().open).toBe(true)
    expect(screen.getByTestId("panel-region")).toHaveAttribute("data-open", "true")
    expect(screen.getByRole("button", { name: "Hide side panel" })).toHaveAttribute("aria-pressed", "true")
    expect(document.getElementById("chat-right-panel")).toBeNull()
  })

  it("design=v5 reads the queue on open and shows queued messages with the author's actions", async () => {
    chat.isStreaming = true
    chat.queue.state = { chatId: "chat1", paused: true, credentialWaits: [], items: [
      { id: "q1", chatId: "chat1", userId: "h1", content: "Also check Q2", attachments: [], position: 1, state: "paused", createdAt: new Date() },
      { id: "q2", chatId: "chat1", userId: "someone-else", content: "Theirs", attachments: [], position: 2, state: "queued", createdAt: new Date() },
    ] }
    setup("v5")
    await waitFor(() => expect(chat.queue.refresh).toHaveBeenCalled())
    expect(await screen.findByTestId("v5-queue")).toHaveTextContent("Also check Q2")
    expect(screen.getAllByRole("button", { name: /Remove queued message/ })).toHaveLength(1)
    fireEvent.click(screen.getByRole("button", { name: "Send now" }))
    expect(chat.queue.sendNow).toHaveBeenCalledWith("q1")
    fireEvent.click(screen.getByRole("button", { name: "Remove queued message: Also check Q2" }))
    expect(chat.queue.remove).toHaveBeenCalledWith("q1")
  })

  it.each(["here", "elsewhere", "not: it starts"])("design=v5 reads the chat again when a waiting message is taken back %s", async (where) => {
    // The stand-in hook makes new callbacks at every render, and each of them reads the chat again.
    const stable = { loadHistory: vi.fn(), markHistoryUnavailable: vi.fn(), markHistoryDenied: vi.fn() }
    Object.assign(chat, stable)
    onTestFinished(() => { for (const key of Object.keys(stable)) delete (chat as Record<string, unknown>)[key] })
    const text = (content: string) => [{ id: content, type: "text", content, timestamp: new Date() }]
    chat.turns = [
      { id: "m1", role: "user", parts: text("First question"), isStreaming: false, timestamp: new Date() },
      { id: "notrun-m1", role: "system", parts: text("It runs on its own."), metadata: { waiting_for_place: true }, isStreaming: false, timestamp: new Date() },
    ]
    const empty = { chatId: "chat1", paused: false, credentialWaits: [], items: [] as unknown[] }
    const waits = (state: string) => ({ ...empty, placeWaits: [{ chatId: "chat1", messageId: "m1", userId: "h1", agentId: "agent", provider: "", state, createdAt: new Date() }] }) as never
    chat.queue.state = waits("waiting")
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
    const page = () => <QueryClientProvider client={client}><ChatPanel agentId="agent" sessionId="chat1" agentName="Native" agentSlug="native" agentMeta={agentMeta as never} design="v5" sessionTitle="Q3 review" /></QueryClientProvider>
    const view = render(page())
    const remove = await screen.findByRole("button", { name: "Remove queued message: First question" })
    if (where === "here") {
      fireEvent.click(remove)
      expect(chat.queue.remove).toHaveBeenCalledWith("m1")
    }
    const reads = () => state.fetch.mock.calls.filter(([url]) => String(url).includes("/messages")).length
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 50)) })
    const before = reads()
    if (where === "not: it starts") {
      chat.queue.state = waits("starting")
      view.rerender(page())
    }
    chat.queue.state = empty
    view.rerender(page())
    if (where === "not: it starts") {
      await act(async () => { await new Promise((resolve) => setTimeout(resolve, 50)) })
      expect(reads()).toBe(before)
    } else await waitFor(() => expect(reads()).toBeGreaterThan(before))
    expect(screen.queryByTestId("v5-queue")).toBeNull()
  })

  it("design=v5 shows the live model retry with the runtime's name", async () => {
    chat.isStreaming = true
    chat.modelRetry = { runtime: "claude_code", attempt: 2, maxAttempts: 5, reason: "overloaded", status: 503 }
    setup("v5")
    expect(await screen.findByTestId("v5-model-retry")).toHaveTextContent("Claude Code can’t reach the model API (503 · overloaded). Retrying now · attempt 2 of 5")
  })

  it("design=v5 takes Stopped and the saved partial from the server's run state", async () => {
    chat.turns = [{ id: "u1", role: "user", parts: [{ id: "p", type: "text", content: "Go", timestamp: new Date() }], isStreaming: false, timestamp: new Date() }]
    chat.runState = { status: "interrupted", partialSaved: true }
    setup("v5")
    await waitFor(() => {
      expect(screen.getByText("This reply was interrupted before Native finished.")).toBeVisible()
      expect(screen.getByText("Everything above is saved.")).toBeVisible()
    })
  })

  it("design=v5 says a stopped run once, on its turn: no 'incomplete record' line for the chat (PRD kap. 7)", async () => {
    // Live on dev3: Stop leaves the run's archive incomplete, so every later read of the chat carried
    // X-Crewship-Chat-Audit-Incomplete and v5 added the classic notice under the thread for good.
    const history = { messages: [{ id: "u1", role: "user", content: "Go", ts: "2026-12-03T20:00:00Z" }, { id: "a1", role: "assistant", content: "Part", ts: "2026-12-03T20:00:05Z", metadata: { interrupted: true } }] }
    state.fetch.mockImplementation(async (url: string) => {
      if (url.includes("/messages")) return { ok: true, status: 200, headers: new Headers({ "X-Crewship-Chat-Audit-Incomplete": "true" }), json: async () => history }
      return { ok: true, status: 200, json: async () => url.includes("execution-profile") ? { mode: "trusted" } : { messages: [], refs: [] } }
    })
    chat.turns = [
      { id: "u1", role: "user", parts: [{ id: "p", type: "text", content: "Go", timestamp: new Date() }], isStreaming: false, timestamp: new Date() },
      { id: "a1", role: "assistant", parts: [{ id: "q", type: "text", content: "Part", timestamp: new Date() }], isStreaming: false, timestamp: new Date(), metadata: { interrupted: true } },
    ]
    setup("v5")
    await screen.findByTestId("v5-composer-footer")
    await waitFor(() => expect(state.fetch.mock.calls.some(([url]) => String(url).includes("/messages"))).toBe(true))
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 50)) })
    expect(screen.queryByText("A run in this conversation has an incomplete record.")).toBeNull()
  })

  it("design=v5 keeps a queued message in the composer when the socket did not take it", async () => {
    chat.isStreaming = true
    chat.queue.enqueue.mockReturnValueOnce(false)
    setup("v5")
    await screen.findByTestId("v5-composer-footer")
    await waitFor(() => expect(screen.getByTestId("composer-streaming")).toHaveTextContent("true"))
    let result: unknown
    act(() => { result = composer.send!("Also check Q2") })
    expect(chat.queue.enqueue).toHaveBeenCalledWith("Also check Q2")
    expect(result).toBe(false)
    expect(toast.error).toHaveBeenCalledWith("Not connected — your message is still here. Try again when chat reconnects.")
  })

  it("design=v5 Edit hands the queued message's text over before it is removed", async () => {
    chat.isStreaming = true
    chat.queue.state = { chatId: "chat1", paused: false, credentialWaits: [], items: [
      { id: "q1", chatId: "chat1", userId: "h1", content: "Also check Q2", attachments: [], position: 1, state: "queued", createdAt: new Date() },
      { id: "q2", chatId: "chat1", userId: "h1", content: "With a file", attachments: [{ name: "a.pdf", path: "attachments/c/a/a.pdf" }], position: 2, state: "queued", createdAt: new Date() },
      { id: "q3", chatId: "chat1", userId: "someone-else", content: "Theirs", attachments: [], position: 3, state: "queued", createdAt: new Date() },
    ] }
    setup("v5")
    expect(await screen.findAllByRole("button", { name: /^Edit queued message/ })).toHaveLength(1)
    fireEvent.click(screen.getByRole("button", { name: "Edit queued message: Also check Q2" }))
    // The hook keeps the words and puts them in this chat's box (use-chat-queue-edit.test.ts).
    expect(chat.queue.removeForEdit).toHaveBeenCalledWith("q1", "Also check Q2", expect.any(Function))
  })

  it("design=v5 Edit leaves the composer alone when the queue could not be reached", async () => {
    chat.isStreaming = true
    chat.queue.removeForEdit.mockReturnValueOnce("offline")
    chat.queue.state = { chatId: "chat1", paused: false, credentialWaits: [], items: [
      { id: "q1", chatId: "chat1", userId: "h1", content: "Also check Q2", attachments: [], position: 1, state: "queued", createdAt: new Date() },
    ] }
    setup("v5")
    fireEvent.click(await screen.findByRole("button", { name: "Edit queued message: Also check Q2" }))
    expect(toast.error).toHaveBeenLastCalledWith("Not connected — the queue is unchanged. Try again when chat reconnects.")
    expect(screen.getByRole("textbox", { name: "Message" })).toHaveAttribute("data-context", "")
  })

  it("design=v5 says so when Remove or Send now could not reach the server", async () => {
    chat.isStreaming = true
    chat.queue.remove.mockReturnValueOnce(false)
    chat.queue.sendNow.mockReturnValueOnce(false)
    chat.queue.state = { chatId: "chat1", paused: true, credentialWaits: [], items: [
      { id: "q1", chatId: "chat1", userId: "h1", content: "Also check Q2", attachments: [], position: 1, state: "paused", createdAt: new Date() },
    ] }
    setup("v5")
    fireEvent.click(await screen.findByRole("button", { name: "Remove queued message: Also check Q2" }))
    expect(toast.error).toHaveBeenLastCalledWith("Not connected — the queue is unchanged. Try again when chat reconnects.")
    vi.mocked(toast.error).mockClear()
    fireEvent.click(screen.getByRole("button", { name: "Send now" }))
    expect(toast.error).toHaveBeenLastCalledWith("Not connected — the queue is unchanged. Try again when chat reconnects.")
  })

  it("design=v5 reports the run while open and withdraws it when the chat is left", async () => {
    chat.isStreaming = true
    const running = vi.fn()
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
    const view = render(
      <QueryClientProvider client={client}>
        <ChatPanel agentId="agent" sessionId="chat1" agentName="Native" agentSlug="native" agentMeta={agentMeta as never} design="v5" sessionTitle="Q3 review" onSessionRunning={running} />
      </QueryClientProvider>,
    )
    await waitFor(() => expect(running).toHaveBeenCalledWith("chat1", true))
    view.unmount()
    expect(running).toHaveBeenLastCalledWith("chat1", null)
  })

  it("flag off never reads the queue", async () => {
    setup()
    await screen.findByText(/wait for approval before they start/)
    expect(chat.queue.refresh).not.toHaveBeenCalled()
    expect(screen.queryByTestId("v5-queue")).toBeNull()
  })

  it("design=v5 keeps a question from a run with no reply in the thread, under the person's message", async () => {
    chat.turns = [{ id: "local-1", originalMessageId: "trigger-1", role: "user", parts: [{ id: "p", type: "text", content: "Pick a source", timestamp: new Date() }], isStreaming: false, timestamp: new Date() }]
    state.decisions = [{ ...askRef(), entity: { ...askRef().entity, workspace_id: "w1" } }]
    setup("v5")
    const slot = await screen.findByTestId("v5-unanswered-cards")
    expect(await within(slot).findByTestId("v5-question-card")).toBeInTheDocument()
    expect(screen.queryByTestId("v5-stray-cards")).toBeNull()
  })

  it("design=v5 shows a decision whose run and message are not loaded after the last turn", async () => {
    chat.turns = [{ id: "u9", originalMessageId: "other", role: "user", parts: [{ id: "p", type: "text", content: "Hi", timestamp: new Date() }], isStreaming: false, timestamp: new Date() },
      { id: "a9", role: "assistant", runId: "run-9", parts: [{ id: "x", type: "text", content: "Hello", timestamp: new Date() }], isStreaming: false, timestamp: new Date() }]
    state.decisions = [{ ...askRef(), entity: { ...askRef().entity, workspace_id: "w1" } }]
    setup("v5")
    const stray = await screen.findByTestId("v5-stray-cards")
    expect(await within(stray).findByTestId("v5-question-card")).toBeInTheDocument()
  })

  it("design=v5 header keeps the avatar whole and gives the session title the rest", () => {
    setup("v5")
    expect(screen.getByTestId("v5-header-agent").className).toMatch(/\bshrink-0\b/)
    expect(screen.getByTestId("v5-session-title").closest("h1")!.parentElement!.className).toMatch(/\bbasis-0\b/)
  })

  it("design=v5 tells the list when this chat's run starts and ends, never false first", async () => {
    const onSessionRunning = vi.fn()
    const view = render(<QueryClientProvider client={new QueryClient()}><ChatPanel agentId="agent" sessionId="chat1" agentName="Native" agentSlug="native" agentMeta={agentMeta as never} design="v5" sessionTitle="Q3 review" onSessionRunning={onSessionRunning} /></QueryClientProvider>)
    await screen.findByTestId("v5-thread-header")
    expect(onSessionRunning).not.toHaveBeenCalled()
    chat.turns = [{ id: "u1", originalMessageId: "m1", role: "user", parts: [{ id: "p", type: "text", content: "Go", timestamp: new Date() }], isStreaming: false, timestamp: new Date() }]
    chat.runState = { status: "running" }
    view.rerender(<QueryClientProvider client={new QueryClient()}><ChatPanel agentId="agent" sessionId="chat1" agentName="Native" agentSlug="native" agentMeta={agentMeta as never} design="v5" sessionTitle="Q3 review" onSessionRunning={onSessionRunning} /></QueryClientProvider>)
    await waitFor(() => expect(onSessionRunning).toHaveBeenLastCalledWith("chat1", true))
    chat.runState = { status: "completed" }
    view.rerender(<QueryClientProvider client={new QueryClient()}><ChatPanel agentId="agent" sessionId="chat1" agentName="Native" agentSlug="native" agentMeta={agentMeta as never} design="v5" sessionTitle="Q3 review" onSessionRunning={onSessionRunning} /></QueryClientProvider>)
    await waitFor(() => expect(onSessionRunning).toHaveBeenLastCalledWith("chat1", false))
    expect(onSessionRunning).toHaveBeenCalledTimes(2)
  })

  it("design=v5 puts the pencil on the person's last message only and saves through editAndResend (V9)", async () => {
    const t = new Date()
    const u = (id: string, content: string) => ({ id, originalMessageId: id, role: "user", parts: [{ id: `${id}p`, type: "text", content, timestamp: t }], isStreaming: false, timestamp: t })
    const a = (id: string) => ({ id, role: "assistant", parts: [{ id: `${id}p`, type: "text", content: "Done.", timestamp: t }], isStreaming: false, timestamp: t })
    chat.turns = [u("m1", "First"), a("a1"), u("m2", "Second"), a("a2")]
    setup("v5")
    await waitFor(() => expect(screen.getAllByRole("button", { name: "Edit message" })).toHaveLength(1))
    const last = screen.getAllByTestId("v5-user-bubble").find((b) => b.textContent === "Second")!.closest("[data-role=user]") as HTMLElement
    fireEvent.click(within(last).getByRole("button", { name: "Edit message" }))
    fireEvent.change(screen.getByRole("textbox", { name: "Edited message" }), { target: { value: "Second, shorter" } })
    fireEvent.click(screen.getByRole("button", { name: "Save" }))
    expect(chat.editAndResend).toHaveBeenCalledWith("m2", "Second, shorter")
  })

  it("design=v5 offers no edit while a reply is running", async () => {
    const t = new Date()
    chat.turns = [{ id: "m1", role: "user", parts: [{ id: "p", type: "text", content: "Go", timestamp: t }], isStreaming: false, timestamp: t }]
    chat.isStreaming = true
    setup("v5")
    await screen.findByTestId("v5-user-bubble")
    expect(screen.queryByRole("button", { name: "Edit message" })).toBeNull()
  })

  it("design=v5 hands the panel what the running reply is creating, and nothing once the run ends (P6)", async () => {
    const t = new Date()
    chat.turns = [
      { id: "u1", originalMessageId: "m1", role: "user", parts: [{ id: "p", type: "text", content: "Make the Q3 report", timestamp: t }], isStreaming: false, timestamp: t },
      { id: "a1", role: "assistant", parts: [{ id: "c1", type: "tool_call", content: "artifact_create", metadata: { tool_name: "artifact_create", tool_use_id: "c1", input: { name: "Q3 report" } }, timestamp: t }], isStreaming: true, timestamp: t },
    ]
    chat.isStreaming = true
    const view = setup("v5")
    await waitFor(() => expect(screen.getByTestId("panel-region")).toHaveAttribute("data-drafts", "Q3 report"))
    expect(screen.getByTestId("panel-region")).toHaveAttribute("data-run", "true")
    chat.isStreaming = false
    chat.turns = [chat.turns[0], { ...(chat.turns[1] as object), isStreaming: false }]
    view.rerender(<QueryClientProvider client={new QueryClient()}><ChatPanel agentId="agent" sessionId="chat1" agentName="Native" agentSlug="native" agentMeta={agentMeta as never} design="v5" sessionTitle="Q3 review" /></QueryClientProvider>)
    await waitFor(() => expect(screen.getByTestId("panel-region")).toHaveAttribute("data-drafts", ""))
  })

  it("design=v5 after a reload into a running turn: working row and Stop until the run ends", async () => {
    chat.turns = [{ id: "u1", originalMessageId: "m1", role: "user", parts: [{ id: "p", type: "text", content: "Go", timestamp: new Date() }], isStreaming: false, timestamp: new Date() }]
    chat.runState = { status: "running" }
    const view = setup("v5")
    await waitFor(() => expect(screen.getByTestId("v5-working")).toBeVisible())
    expect(screen.getByTestId("composer-streaming")).toHaveTextContent("true")
    // The working row counts from the person's message, and the header says Working.
    expect(screen.getByTestId("v5-working")).toHaveTextContent(/Working on it….*\d/)
    expect(screen.getByTestId("v5-header-status")).toHaveTextContent("Working")
    chat.runState = { status: "completed" }
    view.rerender(<QueryClientProvider client={new QueryClient()}><ChatPanel agentId="agent" sessionId="chat1" agentName="Native" agentSlug="native" agentMeta={agentMeta as never} design="v5" sessionTitle="Q3 review" /></QueryClientProvider>)
    await waitFor(() => expect(screen.queryByText("Working on it…")).toBeNull())
    expect(screen.getByTestId("composer-streaming")).toHaveTextContent("false")
  })
})

describe("ChatPanel v5 · conversation unavailable (ch. 7)", () => {
  it("shows only the notice, with New chat and Back to chats, and no composer", async () => {
    const base = state.fetch.getMockImplementation()!
    state.fetch.mockImplementation(async (url: string, init?: RequestInit) => url.includes("/messages")
      ? new Response(JSON.stringify({ error: "Chat not found" }), { status: 404, headers: { "Content-Type": "application/json" } })
      : base(url, init))
    const onNew = vi.fn(), onBack = vi.fn()
    render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })}>
      <ChatPanel agentId="agent" sessionId="chat1" agentName="Native" agentSlug="native" agentMeta={agentMeta as never} design="v5" recoveryStates onNewConversation={onNew} onBackToChats={onBack} />
    </QueryClientProvider>)
    expect(await screen.findByText("This conversation isn’t available.")).toBeVisible()
    expect(screen.queryByTestId("v5-composer-footer")).toBeNull()
    expect(screen.queryByRole("textbox", { name: "Message" })).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "New chat" }))
    expect(onNew).toHaveBeenCalledTimes(1)
    fireEvent.click(screen.getByRole("button", { name: "Back to chats" }))
    expect(onBack).toHaveBeenCalledTimes(1)
  })
})

describe("who may share a file with the agent's crew", () => {
  const show = (extra: object) => render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })}>
      <ChatPanel agentId="agent" sessionId="chat1" agentName="Native" agentSlug="native" agentMeta={{ ...agentMeta, ...extra } as never} design="v5" sessionTitle="Q3 review" />
    </QueryClientProvider>,
  )
  it("offers the crew only when the server says so, and names an agent without one", async () => {
    const allowed = show({ crew_id: "c1", current_user_can_share_files: true })
    expect(await screen.findByTestId("attachment-audience")).toHaveTextContent("shared with crew Finance")
    allowed.unmount()
    for (const extra of [{ crew_id: "c1", current_user_can_share_files: false }, { crew_id: "c1" }]) {
      const view = show(extra)
      await screen.findByRole("textbox")
      expect(screen.queryByTestId("attachment-audience")).toBeNull()
      expect(screen.queryByTestId("attachment-no-crew")).toBeNull()
      view.unmount()
    }
    show({ crew_id: null, crew: null, current_user_can_share_files: false })
    expect(await screen.findByTestId("attachment-no-crew")).toBeInTheDocument()
  })
})
