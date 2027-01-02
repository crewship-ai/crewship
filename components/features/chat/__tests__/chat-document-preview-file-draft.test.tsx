import { useState, type ReactNode } from "react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"

// Reuses chat-panel-artifacts-entry fixtures. Stateful mock proves the parent
// lifetime boundary only; this is not an actual CodeMirror or browser test.
vi.mock("../virtual-conversation", () => ({ virtualChatEnabled: () => false, VirtualConversation: ({ footer }: { footer?: ReactNode }) => <>{footer}</> }))
const chat = vi.hoisted(() => ({
  turns: [{ id: "saved-turn", role: "assistant", parts: [], timestamp: new Date() }],
  sendMessage: vi.fn(), stopGeneration: vi.fn(), regenerateLastTurn: vi.fn(), editAndResend: vi.fn(),
  loadHistory: vi.fn(), markHistoryUnavailable: vi.fn(), markHistoryDenied: vi.fn(), resubscribeSession: vi.fn(),
  historyDenied: false, isStreaming: false, connectionStatus: "connected",
}))
vi.mock("@/hooks/use-chat", () => ({ useChat: () => chat }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "user-1" } } }), useSession: () => ({ data: { user: { id: "user-1" } } }) }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-test" }) }))
vi.mock("../right-rail", () => ({ RightRail: () => null }))
vi.mock("../right-drawer", () => ({ RightDrawer: ({ children }: { children: ReactNode }) => children }))
vi.mock("../right-panel", () => ({ RightPanel: function ContextDraft() {
  const [draft, setDraft] = useState("")
  return <textarea aria-label="Context draft" value={draft} onChange={event => setDraft(event.target.value)} />
} }))
vi.mock("../artifact/artifact-pane", () => ({ ArtifactPane: function FileDraft() {
  const [draft, setDraft] = useState("")
  const open = useArtifactStore(state => state.open)
  return open ? <textarea aria-label="File draft" value={draft} onChange={event => setDraft(event.target.value)} /> : null
} }))
vi.mock("../composer/slash-palette", () => ({ SlashPalette: () => null }))
vi.mock("../composer/chat-composer", () => ({ ChatComposer: () => <textarea aria-label="Composer" /> }))
vi.mock("../turn-renderer", () => ({ TurnRenderer: () => null }))
vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn(), info: vi.fn() } }))

import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { ChatPanel } from "../chat-panel"
import { useArtifactStore } from "@/stores/artifact-store"
import { useDrawerStore } from "@/stores/drawer-store"

beforeEach(() => {
  chat.historyDenied = false
  useArtifactStore.getState().closeAll()
  useDrawerStore.setState({ open: true, activeTab: "artifacts" })
  global.fetch = vi.fn((input: RequestInfo | URL) => {
    const path = String(input)
    const value = path.includes("/documents/status") ? { enabled: true }
      : path.includes("/document-results") ? { results: [{ page_id: "saved-document", type: "document", page_slug: "old-address", title: "Creation title", revision: 0, created_at: "2026-10-17T00:00:00Z", agent_id: "agent-1", agent_name: "Riley", run_id: "ended-run", on_behalf_of_user_id: "user-1" }] }
      : path.startsWith("/api/v1/pages/%40saved-document/document?") ? { page_id: "saved-document", schema: 2, rev: 7, content: { type: "doc", content: [{ type: "paragraph", attrs: { id: "saved-body" }, content: [{ type: "text", text: "Saved current body" }] }] } }
      : path.startsWith("/api/v1/pages/%40saved-document?") ? { id: "saved-document", name: "Current saved title", has_document: true }
      : path.includes("/execution-profile") ? { mode: "trusted" }
      : path.includes("/restricted-files") ? { files: [] }
      : path.includes("/messages") ? { messages: [] }
      : path.includes("/participants") ? { participants: [] } : {}
    return Promise.resolve(new Response(JSON.stringify(value)))
  }) as typeof fetch
})
afterEach(cleanup)

it.each(["File draft", "Context draft"])("retains the same unsaved %s input across saved Document open/close", async label => {
  render(<ChatPanel agentId="agent-1" agentSlug="riley" sessionId="sess-1" askForms={null} />)
  const card = await screen.findByRole("link", { name: "Open document Creation title" })
  if (label === "File draft") act(() => useArtifactStore.getState().openFile({ id: "draft-file", agentId: "agent-1", path: "draft.txt", title: "draft.txt" }))
  const input = await screen.findByRole("textbox", { name: label })
  fireEvent.change(input, { target: { value: "Unsaved work stays in this mounted child" } })
  expect(input).toHaveValue("Unsaved work stays in this mounted child")
  fireEvent.click(card)
  expect(await screen.findByRole("heading", { name: "Current saved title" })).toBeInTheDocument()
  expect(screen.getByText("Saved current body")).toBeInTheDocument()
  fireEvent.click(screen.getByRole("button", { name: "Close document preview" }))
  expect(screen.queryByRole("region", { name: "Document preview" })).not.toBeInTheDocument()
  expect(screen.getByRole("textbox", { name: label })).toBe(input)
  expect(input).toHaveValue("Unsaved work stays in this mounted child")
})


it("flag off: the saved Document link survives a refetch of the chat's results", async () => {
  // ChatPanel also reads saved Documents for the v5 cards. With the flag off
  // that read is disabled and must not share the classic cards' query: as the
  // query's last observer it would answer an invalidation with "unavailable"
  // and the link would go (e2e pr-contract "Open document …").
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const tree = () => <QueryClientProvider client={client}><ChatPanel agentId="agent-1" agentSlug="riley" sessionId="sess-1" askForms={null} /></QueryClientProvider>
  const view = render(tree())
  expect(await screen.findByRole("link", { name: "Open document Creation title" })).toBeInTheDocument()
  view.rerender(tree())
  await act(async () => { await client.invalidateQueries({ queryKey: ["document-chat-results"] }) })
  view.rerender(tree())
  expect(await screen.findByRole("link", { name: "Open document Creation title" })).toBeInTheDocument()
  expect(client.getQueryData(["document-chat-results", "ws-test", "sess-1", "user-1"])).toMatchObject({ results: [expect.objectContaining({ title: "Creation title" })] })
  client.clear()
})

it("removes cached source titles and the open saved preview immediately after source denial", async () => {
  const props = { agentId: "agent-1", agentSlug: "riley", sessionId: "sess-1", askForms: null }
  const view = render(<ChatPanel {...props} />)
  fireEvent.click(await screen.findByRole("link", { name: "Open document Creation title" }))
  expect(await screen.findByRole("heading", { name: "Current saved title" })).toBeInTheDocument()
  expect(screen.getByText("Saved current body")).toBeInTheDocument()
  chat.historyDenied = true
  view.rerender(<ChatPanel {...props} />)
  expect(screen.queryByText("Creation title")).not.toBeInTheDocument()
  expect(screen.queryByText("Current saved title")).not.toBeInTheDocument()
  expect(screen.queryByText("Saved current body")).not.toBeInTheDocument()
  expect(screen.queryByRole("region", { name: "Document preview" })).not.toBeInTheDocument()
})
