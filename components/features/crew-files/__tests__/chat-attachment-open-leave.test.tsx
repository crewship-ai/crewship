import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { beforeEach, describe, expect, it, vi } from "vitest"
import type { MutableRefObject } from "react"
import type { NativeCraftHostStatus } from "@/components/features/pages/native-craft-editor-host"

const m = vi.hoisted(() => ({
  leave: vi.fn<() => Promise<boolean>>(),
  confirm: vi.fn<() => Promise<boolean>>(),
  status: undefined as ((status: NativeCraftHostStatus) => void) | undefined,
}))
vi.mock("@/hooks/use-documents-availability", () => ({ useDocumentsAvailability: () => ({ isLoading: false, isError: false, gridcraftWorkbook: true, wordcraftNative: true, craftFiles: {} }) }))
vi.mock("@/lib/crew-files/chat-document", async importOriginal => ({ ...await importOriginal<typeof import("@/lib/crew-files/chat-document")>(), openChatDocument: vi.fn(async () => ({ pageId: "page-1" })) }))
vi.mock("@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet", () => ({ confirmLeaveUnsavedSheet: m.confirm }))
vi.mock("@/components/features/chat/files/authenticated-download", () => ({ AuthenticatedDownload: (p: { children: React.ReactNode }) => <a>{p.children}</a> }))
// The editor stands in for the host: it fills the leave routine as NativeCraftEditorHost does.
vi.mock("@/components/features/artifacts-library/native-editor", () => ({
  ArtifactNativeEditor: (p: { prepareLeaveRef?: MutableRefObject<(() => Promise<boolean>) | null>; onStatus?: (status: NativeCraftHostStatus) => void }) => {
    if (p.prepareLeaveRef) p.prepareLeaveRef.current = m.leave
    m.status = p.onStatus
    return <div data-testid="native-editor" />
  },
}))

import { ChatAttachmentOpen } from "../chat-attachment-open"

const att = { id: "att-1", chatId: "chat-1", filename: "Budget.xlsx", size: 10, contentType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", createdAt: "2026-12-17T10:00:00Z" }
const editing: NativeCraftHostStatus = { ready: true, phase: "saved", dirty: false, canEdit: true, editing: true, holder: null, holderIsMe: true, openProposals: 0, recoveredDrafts: 0 } as NativeCraftHostStatus

async function opened(onClose = vi.fn()) {
  render(<ChatAttachmentOpen att={att} workspaceId="w" agentId="a" onClose={onClose} />)
  await screen.findByTestId("native-editor")
  return onClose
}

describe("the back arrow of a chat-opened Craft document", () => {
  beforeEach(() => { m.leave.mockReset(); m.confirm.mockReset(); m.status = undefined })

  it("runs the editor's leave routine (save, confirm, release) and closes only after it finished", async () => {
    let finish!: (left: boolean) => void
    m.leave.mockImplementation(() => new Promise(resolve => { finish = resolve }))
    const onClose = await opened()
    const back = screen.getByRole("button", { name: "Back to files" })
    fireEvent.click(back)
    await waitFor(() => expect(m.leave).toHaveBeenCalledOnce())
    expect(onClose).not.toHaveBeenCalled()
    expect(back).toBeDisabled()
    await act(async () => finish(true))
    await waitFor(() => expect(onClose).toHaveBeenCalledOnce())
    expect(m.confirm).not.toHaveBeenCalled()
  })

  it("stays when the save was not confirmed, unless the person chooses to leave anyway", async () => {
    m.leave.mockResolvedValue(false)
    m.confirm.mockResolvedValue(false)
    const onClose = await opened()
    act(() => m.status?.({ ...editing, phase: "draft", dirty: true }))
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    await waitFor(() => expect(m.confirm).toHaveBeenCalledOnce())
    expect(onClose).not.toHaveBeenCalled()
    m.confirm.mockResolvedValue(true)
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    await waitFor(() => expect(onClose).toHaveBeenCalledOnce())
  })

  it("closes without asking when the leave failed with nothing unsaved", async () => {
    m.leave.mockResolvedValue(false)
    const onClose = await opened()
    act(() => m.status?.(editing))
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    await waitFor(() => expect(onClose).toHaveBeenCalledOnce())
    expect(m.confirm).not.toHaveBeenCalled()
  })
})
