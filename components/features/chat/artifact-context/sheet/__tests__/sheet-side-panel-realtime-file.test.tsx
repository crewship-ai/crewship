import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, screen, cleanup, fireEvent, act, waitFor } from "@testing-library/react"
import type { NativeCraftHostStatus } from "@/components/features/pages/native-craft-editor-host"
import { CHAT_ATTACHMENTS_CHANGED } from "@/lib/crew-files/live-events"

const m = vi.hoisted(() => ({ report: (() => {}) as (status: NativeCraftHostStatus) => void, props: {} as Record<string, unknown>, share: vi.fn() }))
vi.mock("@/components/features/artifacts-library/native-editor", () => ({
  ArtifactNativeEditor: (props: { onStatus?: (s: NativeCraftHostStatus) => void } & Record<string, unknown>) => { m.report = props.onStatus ?? (() => {}); m.props = props; return <div data-testid="editor" /> },
}))
vi.mock("@/hooks/use-pages", () => ({ usePage: () => ({ page: undefined }) }))
vi.mock("../confirm-unsaved-sheet", () => ({ confirmLeaveUnsavedSheet: vi.fn() }))
vi.mock("@/lib/crew-files/chat-document", async importOriginal => ({ ...await importOriginal<typeof import("@/lib/crew-files/chat-document")>(), shareChatDocument: m.share }))

import { SheetSidePanel } from "../sheet-side-panel"

const status = (over: Partial<NativeCraftHostStatus> = {}): NativeCraftHostStatus =>
  ({ ready: true, dirty: false, canEdit: true, editing: true, holder: null, holderIsMe: false, openProposals: 0, recoveredDrafts: 0, phase: "saved", savedVersion: "4", ...over })
const file = { chatId: "chat-1", attachmentId: "att-1", filename: "Budget.xlsx", agentId: "agent-1" }

function renderPanel(navigate = vi.fn()) {
  render(<SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} onClose={() => {}}
    realtimeChatId="chat-1" chatFile={file} agentName="Riley" navigate={navigate} />)
  return navigate
}

describe("a realtime Sheet opened from the chat's Files (P2a)", () => {
  beforeEach(() => { cleanup(); m.share.mockReset() })

  it("is the realtime Sheet of this chat, names the agent for the conflict notice and the file when the page has no name", () => {
    renderPanel()
    expect(m.props.realtimeChatId).toBe("chat-1")
    expect(m.props.agentName).toBe("Riley")
    expect(screen.getByRole("heading")).toHaveTextContent("Budget.xlsx")
  })

  it("says Conflict, never Saved, while cells the agent also changed wait for Compare", () => {
    renderPanel()
    act(() => m.report(status()))
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Saved$/)
    act(() => m.report(status({ agentConflicts: 1 })))
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Conflict$/)
    expect(screen.getByTestId("sheet-panel-state")).toHaveAttribute("data-tone", "warn")
  })

  it("says Not saved when keeping the person's copy failed and the editor stayed unsaved", () => {
    renderPanel()
    act(() => m.report(status({ dirty: true, phase: "draft", conflict: true })))
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Not saved$/)
  })

  it("tells this chat's Files of each confirmed save", () => {
    const heard = vi.fn()
    const listen = (e: Event) => heard((e as CustomEvent<{ chatId?: string }>).detail?.chatId)
    window.addEventListener(CHAT_ATTACHMENTS_CHANGED, listen)
    try {
      renderPanel()
      act(() => m.report(status({ savedVersion: "5" })))
      expect(heard).toHaveBeenCalledWith("chat-1")
    } finally { window.removeEventListener(CHAT_ATTACHMENTS_CHANGED, listen) }
  })

  it("keeps Share as artifact of the chat file", async () => {
    m.share.mockResolvedValue({ pageId: "pg_9" })
    const navigate = renderPanel()
    fireEvent.click(screen.getByRole("button", { name: /Share as artifact/ }))
    await waitFor(() => expect(navigate).toHaveBeenCalledOnce())
    expect(m.share).toHaveBeenCalledWith({ workspaceId: "ws1", agentId: "agent-1", chatId: "chat-1", attachmentId: "att-1" })
  })
})
