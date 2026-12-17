import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { beforeEach, describe, expect, it, vi } from "vitest"
import type { MutableRefObject } from "react"
import type { NativeCraftHostStatus, NativeLeaveOutcome } from "@/components/features/pages/native-craft-editor-host"

const m = vi.hoisted(() => ({
  leave: vi.fn<() => Promise<NativeLeaveOutcome>>(),
  confirm: vi.fn<() => Promise<boolean>>(),
  status: undefined as ((status: NativeCraftHostStatus) => void) | undefined,
  saved: undefined as ((version: string) => void) | undefined,
}))
vi.mock("@/hooks/use-documents-availability", () => ({ useDocumentsAvailability: () => ({ isLoading: false, isError: false, gridcraftWorkbook: true, wordcraftNative: true, craftFiles: {} }) }))
vi.mock("@/lib/crew-files/chat-document", async importOriginal => ({ ...await importOriginal<typeof import("@/lib/crew-files/chat-document")>(), openChatDocument: vi.fn(async () => ({ pageId: "page-1" })) }))
vi.mock("@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet", () => ({ confirmLeaveUnsavedSheet: m.confirm }))
vi.mock("@/components/features/chat/files/authenticated-download", () => ({ AuthenticatedDownload: (p: { children: React.ReactNode }) => <a>{p.children}</a> }))
// The editor stands in for the host: it fills the leave routine as NativeCraftEditorHost does.
vi.mock("@/components/features/artifacts-library/native-editor", () => ({
  ArtifactNativeEditor: (p: { leaveRef?: MutableRefObject<(() => Promise<NativeLeaveOutcome>) | null>; onStatus?: (status: NativeCraftHostStatus) => void; onSaved?: (version: string) => void }) => {
    if (p.leaveRef) p.leaveRef.current = m.leave
    m.status = p.onStatus
    m.saved = p.onSaved
    return <div data-testid="native-editor" />
  },
}))

import { ChatAttachmentOpen } from "../chat-attachment-open"
import { CHAT_ATTACHMENTS_CHANGED } from "@/lib/crew-files/live-events"

const att = { id: "att-1", chatId: "chat-1", filename: "Budget.xlsx", size: 10, contentType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", createdAt: "2026-12-17T10:00:00Z", storage: "blob", path: "" }
const editing: NativeCraftHostStatus = { ready: true, phase: "saved", dirty: false, canEdit: true, editing: true, holder: null, holderIsMe: true, openProposals: 0, recoveredDrafts: 0 } as NativeCraftHostStatus

async function opened(onClose = vi.fn()) {
  render(<ChatAttachmentOpen att={att} workspaceId="w" agentId="a" onClose={onClose} />)
  await screen.findByTestId("native-editor")
  return onClose
}

describe("the back arrow of a chat-opened Craft document", () => {
  beforeEach(() => { m.leave.mockReset(); m.confirm.mockReset(); m.status = undefined })

  it("runs the editor's leave routine (save, confirm, release) and closes only after it finished", async () => {
    let finish!: (outcome: NativeLeaveOutcome) => void
    m.leave.mockImplementation(() => new Promise(resolve => { finish = resolve }))
    const onClose = await opened()
    const back = screen.getByRole("button", { name: "Back to files" })
    fireEvent.click(back)
    await waitFor(() => expect(m.leave).toHaveBeenCalledOnce())
    expect(onClose).not.toHaveBeenCalled()
    expect(back).toBeDisabled()
    await act(async () => finish({ state: "released" }))
    await waitFor(() => expect(onClose).toHaveBeenCalledOnce())
    expect(m.confirm).not.toHaveBeenCalled()
  })

  it("tells this chat's Files panel at once when a save is confirmed", async () => {
    const heard = vi.fn()
    const listen = (e: Event) => heard((e as CustomEvent<{ chatId?: string }>).detail?.chatId)
    window.addEventListener(CHAT_ATTACHMENTS_CHANGED, listen)
    try {
      await opened()
      expect(heard).not.toHaveBeenCalled()
      act(() => m.saved?.("2"))
      expect(heard).toHaveBeenCalledWith("chat-1")
    } finally { window.removeEventListener(CHAT_ATTACHMENTS_CHANGED, listen) }
  })

  it("S5: closes after a confirmed save whose release was not confirmed, without asking", async () => {
    m.leave.mockResolvedValue({ state: "release-unconfirmed" })
    const onClose = await opened()
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    await waitFor(() => expect(onClose).toHaveBeenCalledOnce())
    expect(m.confirm).not.toHaveBeenCalled()
  })

  it("stays with Try again when the save was not confirmed, unless the person chooses to leave anyway", async () => {
    m.leave.mockResolvedValue({ state: "unsaved", reason: "save-unconfirmed" })
    m.confirm.mockResolvedValue(false)
    const onClose = await opened()
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    await waitFor(() => expect(m.confirm).toHaveBeenCalledOnce())
    expect(onClose).not.toHaveBeenCalled()
    expect(screen.getByTestId("chat-attachment-kept")).toHaveTextContent("not confirmed as saved")
    // Try again runs the leave routine again; this time it saves and releases.
    m.leave.mockResolvedValue({ state: "released" })
    fireEvent.click(screen.getByRole("button", { name: "Try again" }))
    await waitFor(() => expect(onClose).toHaveBeenCalledOnce())
    expect(m.confirm).toHaveBeenCalledOnce()
  })

  it("leaves a change that is only in this browser only after an explicit yes", async () => {
    m.leave.mockResolvedValue({ state: "unsaved", reason: "local-only" })
    m.confirm.mockResolvedValue(true)
    const onClose = await opened()
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    await waitFor(() => expect(onClose).toHaveBeenCalledOnce())
    expect(m.confirm).toHaveBeenCalledOnce()
  })

  it("never closes on a failed leave because the last status looked clean", async () => {
    m.leave.mockResolvedValue({ state: "unsaved", reason: "save-unconfirmed" })
    m.confirm.mockResolvedValue(false)
    const onClose = await opened()
    act(() => m.status?.(editing))
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    await waitFor(() => expect(m.confirm).toHaveBeenCalledOnce())
    expect(onClose).not.toHaveBeenCalled()
  })

  it("stays without asking while an access change could not finish", async () => {
    m.leave.mockResolvedValue({ state: "busy" })
    const onClose = await opened()
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    expect(await screen.findByTestId("chat-attachment-kept")).toHaveTextContent("Still finishing")
    expect(onClose).not.toHaveBeenCalled()
    expect(m.confirm).not.toHaveBeenCalled()
  })
})
