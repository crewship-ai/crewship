import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { parseChatRunState } from "@/lib/chat-run-state"

// A run the server reports has to be stoppable whatever holds the next one:
// a spent budget or a missing login says nothing about the run already going.
// Real panel and real composer; only the socket hook is replaced.
const page = vi.hoisted(() => ({ phone: false, payer: "ready", budget: false }))
const chat = vi.hoisted(() => ({
  runState: null as unknown, turns: [] as unknown[], isStreaming: false, stopping: false, connectionStatus: "connected",
  sendMessage: vi.fn(), stopGeneration: vi.fn(), regenerateLastTurn: vi.fn(), editAndResend: vi.fn(), loadHistory: vi.fn(),
  markHistoryUnavailable: vi.fn(), markHistoryDenied: vi.fn(), resubscribeSession: vi.fn(),
}))
vi.mock("@/hooks/use-chat", () => ({ useChat: () => chat }))
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => page.phone }))
vi.mock("@/hooks/use-auth", () => ({ useSession: () => ({ data: { user: { id: "h1" } } }), useSessionSafe: () => ({ data: { user: { id: "h1" } } }) }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "w1", loading: false, workspaces: [], role: "MEMBER" }), useCurrentWorkspaceId: () => "w1" }))
vi.mock("../../right-panel", () => ({ RightPanel: () => null }))
vi.mock("../../right-rail", () => ({ RightRail: () => null }))
vi.mock("../../right-drawer", () => ({ RightDrawer: () => null }))
vi.mock("../../artifact/artifact-pane", () => ({ ArtifactPane: () => null }))
vi.mock("../../composer/slash-palette", () => ({ SlashPalette: () => null }))
vi.mock("../../composer/mention-autocomplete", () => ({ MentionAutocomplete: () => null }))
vi.mock("../../search/conversation-search", () => ({ ConversationSearch: () => null }))
vi.mock("../../export/export-dialog", () => ({ ExportDialog: () => null }))
vi.mock("sonner", () => ({ Toaster: () => null, toast: Object.assign(vi.fn(), { error: vi.fn(), warning: vi.fn(), success: vi.fn(), info: vi.fn(), dismiss: vi.fn() }) }))

import { ChatPanel } from "../../chat-panel"

const agent = { id: "agent", name: "Riley", slug: "riley", status: "IDLE", crew: { name: "Finance", slug: "finance", color: null }, current_user_can_chat: true }
const at = new Date("2026-12-02T10:00:00Z")
const question = { id: "u1", role: "user", parts: [{ id: "p1", type: "text", content: "Do it", timestamp: at }], timestamp: at, isStreaming: false }
const reply = { id: "a1", role: "assistant", parts: [{ id: "p2", type: "text", content: "First part", timestamp: at, isStreaming: true }], timestamp: at, isStreaming: true }

beforeEach(() => {
  vi.clearAllMocks()
  Object.assign(page, { phone: false, payer: "ready", budget: false })
  Object.assign(chat, { runState: null, turns: [question], isStreaming: false })
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input)
    const body = url.includes("execution-profile") ? { mode: "trusted" }
      : url.includes("run-preflight") ? { scope: "configured_chat_agent", model: "m", payer: { label: "p", state: page.payer }, gate: { blocking: false }, constraints: [], estimate_usd: null,
          budgets: page.budget ? [{ id: "b", mode: "hard", state: "exceeded", scope: "workspace", limit_usd: 1, used_usd: 2 }] : [] }
      : url.includes("/messages") ? { messages: [{ id: "u1", role: "user", content: "Do it", ts: at.toISOString() }] } : {}
    return new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json" } })
  }))
})
afterEach(() => { cleanup(); vi.unstubAllGlobals() })

type Block = "missing" | "login_expired" | "budget"
async function open(block: Block) {
  if (block === "budget") page.budget = true
  else page.payer = block
  render(<ChatPanel design="v5" agentId="agent" sessionId="chat1" agentName="Riley" agentSlug="riley" agentMeta={agent as never} />)
  // The block above the box: the preflight has been read.
  await screen.findByText(block === "budget" ? /budget/i : /can’t run yet|login|sign in/i)
}

// What internal/server/chat_run_state.go sends.
const running = { status: "running", run_id: "r", revision: 1, partial_saved: false }
const reported = {
  "parked for reconciliation": { ...running, held_reason: "needs_reconciliation", work_id: "w" },
  "going, with no end recorded": running,
  "parked, and its stop was not confirmed": { ...running, held_reason: "needs_reconciliation", work_id: "w", stop_state: "unconfirmed" },
}
const blocks: Block[] = ["missing", "login_expired", "budget"]

describe.each(blocks)("Stop while the next run is blocked (%s)", (block) => {
  describe.each([["desktop", false], ["phone", true]])("%s", (_, phone) => {
    describe.each([["open page", true], ["reloaded page", false]])("%s", (_page, streaming) => {
      it.each(Object.entries(reported))("a run %s keeps Stop, and the header agrees", async (_name, state) => {
        page.phone = phone
        chat.isStreaming = streaming
        chat.runState = parseChatRunState(state)
        await open(block)
        fireEvent.click(screen.getByRole("button", { name: "Stop" }))
        expect(chat.stopGeneration).toHaveBeenCalledOnce()
        expect(screen.getByTestId("v5-header-status")).not.toHaveTextContent("Can’t run")
        expect(screen.getByRole("textbox")).not.toHaveAttribute("placeholder", expect.stringContaining("will wait until"))
      })
    })
  })

  it("a reply that is being written keeps Stop before the server has named its run", async () => {
    chat.isStreaming = true
    chat.turns = [question, reply]
    chat.runState = { status: "running", partialSaved: false }
    await open(block)
    expect(screen.getByRole("button", { name: "Stop" })).toBeInTheDocument()
    expect(screen.getByTestId("v5-header-status")).toHaveTextContent("Working")
  })

  it.each([["no run state", null], ["run_begin only", { status: "running", partialSaved: false }]])("a run that never started stays blocked (%s)", async (_name, state) => {
    chat.isStreaming = true
    chat.runState = state
    await open(block)
    await waitFor(() => expect(screen.getByTestId("v5-header-status")).toHaveTextContent("Can’t run"))
    expect(screen.queryByRole("button", { name: "Stop" })).toBeNull()
    expect(screen.getByRole("button", { name: "Submit" })).toBeInTheDocument()
    expect(screen.getByRole("textbox")).toHaveAttribute("placeholder", "Your message will wait until Riley can run")
  })
})
