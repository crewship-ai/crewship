import React from "react"
import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import fixture from "@/internal/api/testdata/chat-entity-refs/page.json"

// The issue detail is code-split behind next/dynamic: the chat panel does not
// import it until an issue card is opened, and then mounts it once loaded.
const issuePanelModule = vi.hoisted(() => ({ loads: 0 }))
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => false }))
const chat = vi.hoisted(() => ({
  turns: [{ id: "trigger-message", role: "user", parts: [{ type: "text", content: "Plan the work" }], timestamp: new Date(), isStreaming: false },
    { id: "reply", role: "assistant", runId: "entity-run", parts: [{ type: "text", content: "Created an issue" }], timestamp: new Date(), isStreaming: false }],
  sendMessage: vi.fn(), stopGeneration: vi.fn(), regenerateLastTurn: vi.fn(), editAndResend: vi.fn(),
  loadHistory: vi.fn(), markHistoryUnavailable: vi.fn(), markHistoryDenied: vi.fn(), resubscribeSession: vi.fn(), isStreaming: false, connectionStatus: "connected",
}))
vi.mock("@/hooks/use-chat", () => ({ useChat: () => chat }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "viewer" } } }), useSession: () => ({ data: { user: { id: "viewer" } } }) }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "test-workspace-id", loading: false, workspaces: [] }) }))
vi.mock("../right-rail", () => ({ RightRail: () => null }))
vi.mock("../right-drawer", () => ({ RightDrawer: ({ children }: { children: React.ReactNode }) => children }))
vi.mock("../right-panel-tabs/agent-work-tab", () => ({ AgentWorkTab: () => <p>Canonical Work</p> }))
vi.mock("../right-panel-tabs/agent-artifacts-tab", () => ({ AgentArtifactsTab: () => null }))
vi.mock("../right-panel-tabs/preferences-tab", () => ({ PreferencesTab: () => <p>Canonical Memory</p> }))
vi.mock("../artifact/artifact-pane", () => ({ ArtifactPane: () => null }))
vi.mock("../composer/slash-palette", () => ({ SlashPalette: () => null }))
vi.mock("../composer/chat-composer", () => ({ ChatComposer: () => null }))
vi.mock("../turn-renderer", () => ({ TurnRenderer: ({ entityCards }: { entityCards: React.ReactNode }) => <div>{entityCards}</div> }))
vi.mock("../issue-entity-card", () => ({
  IssueEntityCard: ({ reference, onOpen }: { reference: { entity: { identifier: string } }; onOpen: (ref: unknown) => void }) =>
    <button type="button" onClick={() => onOpen(reference)}>Open {reference.entity.identifier}</button>,
}))
vi.mock("../chat-issue-panel", () => {
  issuePanelModule.loads += 1
  return { ChatIssuePanel: ({ target }: { target: { identifier: string } }) => <section aria-label="Issue detail stub">{target.identifier}</section> }
})
vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn(), info: vi.fn() } }))

import { ChatPanel } from "../chat-panel"
import { useDrawerStore } from "@/stores/drawer-store"

const refs = { ...fixture, snapshot_complete: true, has_more: false, refs: fixture.refs.slice(0, 1) }
beforeEach(() => {
  useDrawerStore.setState({ open: true, activeTab: "work" })
  vi.stubGlobal("fetch", vi.fn(async (url: string) => {
    const path = String(url)
    let body: unknown = []
    if (path.includes("/execution-profile")) body = { mode: "trusted" }
    else if (path.includes("/messages")) body = { messages: [] }
    else if (path.includes("/participants")) body = { participants: [] }
    else if (path.includes("/restricted-files")) body = { files: [] }
    else if (path.includes("/restricted-context")) body = { entries: [] }
    else if (path.includes("/entity-refs?")) body = refs
    else if (path.includes("/decisions?") || path.includes("/proposals?")) body = { contract_version: 1, reset: true, snapshot_id: "empty", next_cursor: "next", snapshot_complete: true, has_more: false, refs: [] }
    return new Response(JSON.stringify(body), { status: 200 })
  }))
})
afterEach(() => { cleanup(); vi.unstubAllGlobals(); sessionStorage.clear() })

it("loads the issue detail on demand when an issue card is opened", async () => {
  const client = new QueryClient()
  render(<QueryClientProvider client={client}><ChatPanel agentId="entity-agent" agentSlug="jamie" sessionId="chat" agentName="Jamie" askForms={null} /></QueryClientProvider>)
  expect(screen.queryByRole("region", { name: "Issue detail stub" })).toBeNull()
  const open = await screen.findByRole("button", { name: "Open ENG-1" })
  expect(issuePanelModule.loads).toBe(0)
  fireEvent.click(open)
  // While the chunk loads, a live region says so in text (an aria-label on a status is often not read).
  expect(screen.getByText("Loading issue").closest("[role=status]")).not.toBeNull()
  expect(await screen.findByRole("region", { name: "Issue detail stub" })).toHaveTextContent("ENG-1")
  expect(issuePanelModule.loads).toBe(1)
})
