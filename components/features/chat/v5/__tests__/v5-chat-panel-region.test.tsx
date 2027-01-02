import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react"
import type { ReactNode } from "react"

vi.mock("../../virtual-conversation", () => ({ virtualChatEnabled: () => false, VirtualConversation: () => null }))
const chatStub = vi.hoisted(() => ({
  turns: [] as unknown[], sendMessage: vi.fn(), stopGeneration: vi.fn(),
  regenerateLastTurn: vi.fn(), editAndResend: vi.fn(), loadHistory: vi.fn(),
  markHistoryUnavailable: vi.fn(), markHistoryDenied: vi.fn(), resubscribeSession: vi.fn(),
  isStreaming: false, connectionStatus: "connected",
}))
vi.mock("@/hooks/use-chat", () => ({ useChat: () => chatStub }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "user-1" } } }), useSession: () => ({ data: { user: { id: "user-1" } } }) }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-test" }) }))
vi.mock("../../right-rail", () => ({ RightRail: () => <nav data-testid="old-rail" /> }))
vi.mock("../../right-drawer", () => ({ RightDrawer: ({ children }: { children: ReactNode }) => children }))
vi.mock("../../right-panel", () => ({ RightPanel: () => <div data-testid="old-drawer-panel" /> }))
vi.mock("../../artifact/artifact-pane", async () => {
  const { useArtifactStore } = await import("@/stores/artifact-store")
  return { ArtifactPane: () => useArtifactStore(state => state.open) ? <aside data-testid="artifact-pane"><button aria-label="Back to artifacts" onClick={() => useArtifactStore.getState().setOpen(false)}>Back</button></aside> : null }
})
vi.mock("../../composer/slash-palette", () => ({ SlashPalette: () => null }))
vi.mock("../../composer/chat-composer", () => ({ ChatComposer: () => <textarea aria-label="Draft message" /> }))
vi.mock("../thread/v5-turn", () => ({ V5Turn: ({ onFileClick }: { onFileClick?: (path: string) => void }) => <button onClick={() => onFileClick?.("reports/result.pdf")}>Preview generated PDF</button> }))
vi.mock("../panel/tabs/artifacts-tab", () => ({ V5ArtifactsTab: () => <p>v5 artifacts</p> }))
vi.mock("../panel/tabs/work-tab", () => ({ V5WorkTab: () => <p>v5 work</p> }))
vi.mock("../panel/tabs/memory-tab", () => ({ V5MemoryTab: () => <p>v5 memory</p> }))
vi.mock("../panel/tabs/files-tab", () => ({ V5FilesTab: () => <p>v5 files</p> }))
vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn(), info: vi.fn() } }))

import { ChatPanel } from "../../chat-panel"
import { useDrawerStore } from "@/stores/drawer-store"
import { useArtifactStore } from "@/stores/artifact-store"

const props = { agentId: "agent-1", agentSlug: "riley", sessionId: "sess-1", askForms: null }
function profile(mode: "trusted" | "restricted") {
  global.fetch = vi.fn((url: string) => Promise.resolve({ ok: true, status: 200, json: async () => String(url).includes("/execution-profile") ? { mode } : String(url).includes("/messages") ? { messages: [] } : String(url).includes("/participants") ? { participants: [] } : String(url).includes("/restricted-files") ? { files: [] } : {} })) as unknown as typeof fetch
}

beforeEach(() => {
  chatStub.turns = [{ id: "turn-1", role: "assistant", parts: [], timestamp: new Date() }]
  useDrawerStore.setState({ open: false, activeTab: "artifacts" })
  useArtifactStore.getState().closeAll()
  profile("trusted")
})
afterEach(cleanup)

describe("ChatPanel right side under design v5", () => {
  it("renders the v5 rail and panel instead of the drawer, rail and split", async () => {
    render(<ChatPanel {...props} design="v5" />)
    expect(await screen.findByTestId("v5-rail-artifacts")).toBeTruthy()
    expect(screen.queryByTestId("old-rail")).toBeNull()
    expect(screen.queryByTestId("old-drawer-panel")).toBeNull()
    expect(document.getElementById("chat-right-panel")).toBeNull()
    fireEvent.click(screen.getByTestId("v5-rail-memory"))
    expect(useDrawerStore.getState()).toMatchObject({ open: true, activeTab: "memory" })
    expect(screen.getByText("v5 memory")).toBeTruthy()
  })

  it("opens a file from the thread inside the one panel, on Artifacts, and Escape closes it through the viewer", async () => {
    useDrawerStore.setState({ open: false, activeTab: "work" })
    render(<ChatPanel {...props} design="v5" />)
    await screen.findByTestId("v5-rail-artifacts")
    fireEvent.click(screen.getByRole("button", { name: "Preview generated PDF" }))
    const host = await screen.findByTestId("v5-document-host")
    expect(within(host).getByTestId("artifact-pane")).toBeTruthy()
    expect(useDrawerStore.getState()).toMatchObject({ open: true, activeTab: "artifacts" })
    fireEvent.keyDown(within(host).getByRole("button", { name: "Back to artifacts" }), { key: "Escape" })
    expect(useArtifactStore.getState().open).toBe(false)
  })

  it("has no panel in a restricted chat", async () => {
    profile("restricted")
    render(<ChatPanel {...props} design="v5" />)
    await screen.findByRole("button", { name: "Preview generated PDF" })
    await new Promise(resolve => setTimeout(resolve, 20))
    expect(screen.queryByTestId("v5-rail-artifacts")).toBeNull()
    expect(screen.queryByTestId("old-rail")).toBeNull()
  })

  describe("entering a chat over the thread (phone, tablet)", () => {
    const setWidth = (width: number) => Object.defineProperty(window, "innerWidth", { configurable: true, value: width })
    afterEach(() => setWidth(1024))

    it("shows the thread first on a phone even though the panel was left open on a desktop, and opens it only on request", async () => {
      setWidth(390)
      useDrawerStore.setState({ open: true, activeTab: "artifacts" })
      render(<ChatPanel {...props} design="v5" />)
      await screen.findByRole("button", { name: "Preview generated PDF" })
      await new Promise(resolve => setTimeout(resolve, 20))
      expect(useDrawerStore.getState().open).toBe(false)
      expect(screen.getByTestId("v5-right-panel").hidden).toBe(true)
      expect(screen.queryByTestId("v5-panel-scrim")).toBeNull()
      expect(document.activeElement?.getAttribute("aria-label")).not.toBe("Close side panel")
      act(() => { useDrawerStore.getState().setOpen(true) })
      expect(screen.getByTestId("v5-right-panel").hidden).toBe(false)
      expect(screen.getByTestId("v5-panel-scrim")).toBeTruthy()
    })

    it("does not open the overlay on load on a tablet either; the rail opens it", async () => {
      setWidth(1024)
      useDrawerStore.setState({ open: true, activeTab: "work" })
      render(<ChatPanel {...props} design="v5" />)
      await screen.findByTestId("v5-rail-artifacts")
      expect(useDrawerStore.getState().open).toBe(false)
      expect(screen.getByTestId("v5-right-panel").hidden).toBe(true)
      fireEvent.click(screen.getByTestId("v5-rail-memory"))
      expect(useDrawerStore.getState()).toMatchObject({ open: true, activeTab: "memory" })
      expect(screen.getByTestId("v5-right-panel").hidden).toBe(false)
    })

    it("keeps the panel open on entry on a desktop", async () => {
      setWidth(1440)
      useDrawerStore.setState({ open: true, activeTab: "artifacts" })
      render(<ChatPanel {...props} design="v5" />)
      await screen.findByTestId("v5-rail-artifacts")
      expect(useDrawerStore.getState().open).toBe(true)
      expect(screen.getByTestId("v5-right-panel").hidden).toBe(false)
    })
  })

  it("keeps today's drawer and rail without the design prop", async () => {
    render(<ChatPanel {...props} />)
    expect(await screen.findByTestId("old-rail")).toBeTruthy()
    expect(screen.queryByTestId("v5-rail-artifacts")).toBeNull()
  })
})
