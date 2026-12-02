import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { render, screen } from "@testing-library/react"
import { beforeEach, describe, expect, it, vi } from "vitest"

const state = vi.hoisted(() => ({ fetch: vi.fn(), payer: "ready", blocking: true, role: "MEMBER" }))
vi.mock("@/hooks/use-chat", () => ({ useChat: () => ({ turns: [], sendMessage: vi.fn(), stopGeneration: vi.fn(), regenerateLastTurn: vi.fn(), editAndResend: vi.fn(), loadHistory: vi.fn(), markHistoryUnavailable: vi.fn(), markHistoryDenied: vi.fn(), resubscribeSession: vi.fn(), isStreaming: false, connectionStatus: "connected" }) }))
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
vi.mock("../../composer/chat-composer", () => ({ ChatComposer: () => <textarea aria-label="Message" /> }))
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => false }))

import { ChatPanel } from "../../chat-panel"

const agentMeta = { id: "agent", name: "Native", slug: "native", status: "IDLE", llm_model: "claude-sonnet-4-5", crew: { name: "Finance", slug: "finance", color: null }, current_user_can_chat: true }

function setup(design?: "v5", renderRightPanel?: () => React.ReactNode) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  return render(
    <QueryClientProvider client={client}>
      <ChatPanel agentId="agent" sessionId="chat1" agentName="Native" agentSlug="native" agentMeta={agentMeta as never} design={design} sessionTitle="Q3 review" renderRightPanel={renderRightPanel} />
    </QueryClientProvider>,
  )
}

beforeEach(() => {
  vi.clearAllMocks(); state.payer = "ready"; state.blocking = true; state.role = "MEMBER"
  state.fetch.mockImplementation(async (url: string) => {
    if (/\/(proposals|decisions)(\?|$)/.test(url)) return { ok: true, status: 200, json: async () => ({ contract_version: 1, reset: true, next_cursor: "", snapshot_id: "s", snapshot_complete: true, has_more: false, refs: [] }) }
    const snapshot = { scope: "configured_chat_agent", model: "m", payer: { label: "p", state: state.payer }, budgets: [], gate: { blocking: state.blocking }, constraints: [], estimate_usd: null }
    return { ok: true, status: 200, json: async () => url.includes("execution-profile") ? { mode: "trusted" } : url.includes("run-preflight") ? snapshot : { messages: [], refs: [] } }
  })
})

describe("ChatPanel design", () => {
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
    expect(await screen.findByText("Native can’t run yet · Finance has no model credential.")).toBeInTheDocument()
    expect(screen.queryByRole("link", { name: "Add credential" })).toBeNull()
    expect(screen.getByText("Ask a workspace admin to add one.")).toBeInTheDocument()
    expect(screen.queryByText(/This agent has no model credential/)).toBeNull()
  })

  it("design=v5 offers the right panel toggle only when a panel is plugged in", async () => {
    setup("v5", () => <div data-testid="panel-fixture" />)
    const toggle = await screen.findByRole("button", { name: "Show side panel" })
    toggle.click()
    expect(await screen.findByTestId("panel-fixture")).toBeInTheDocument()
  })
})
