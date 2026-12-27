import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import type { MutableRefObject } from "react"
import type { NativeCraftHostStatus, NativeLeaveOutcome } from "@/components/features/pages/native-craft-editor-host"

const m = vi.hoisted(() => ({
  leave: vi.fn<(kept?: () => void, staying?: AbortSignal) => Promise<NativeLeaveOutcome>>(),
  focusEditor: vi.fn(),
  confirm: vi.fn<() => Promise<boolean>>(),
  // One per editor, as the editor itself fills it: a new one for each test.
  routine: undefined as (((kept?: () => void, staying?: AbortSignal) => Promise<NativeLeaveOutcome>) & { focusEditor: () => unknown }) | undefined,
  status: undefined as ((status: NativeCraftHostStatus) => void) | undefined,
  saved: undefined as ((version: string) => void) | undefined,
  fileName: undefined as string | undefined,
}))
vi.mock("@/hooks/use-documents-availability", () => ({ useDocumentsAvailability: () => ({ isLoading: false, isError: false, gridcraftWorkbook: true, wordcraftNative: true, craftFiles: { cadcraft: true } }) }))
vi.mock("@/lib/crew-files/chat-document", async importOriginal => ({ ...await importOriginal<typeof import("@/lib/crew-files/chat-document")>(), openChatDocument: vi.fn(async () => ({ pageId: "page-1" })) }))
vi.mock("@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet", () => ({ confirmLeaveUnsavedSheet: m.confirm }))
vi.mock("@/components/features/chat/files/authenticated-download", () => ({ AuthenticatedDownload: (p: { children: React.ReactNode; "aria-label"?: string }) => <a aria-label={p["aria-label"]}>{p.children}</a> }))
// The editor stands in for the host: it fills the leave routine as NativeCraftEditorHost does.
vi.mock("@/components/features/artifacts-library/native-editor", () => ({
  ArtifactNativeEditor: (p: { fileName?: string; leaveRef?: MutableRefObject<(() => Promise<NativeLeaveOutcome>) | null>; onStatus?: (status: NativeCraftHostStatus) => void; onSaved?: (version: string) => void }) => {
    if (p.leaveRef) p.leaveRef.current = m.routine!
    m.status = p.onStatus
    m.saved = p.onSaved
    m.fileName = p.fileName
    return <div data-testid="native-editor" />
  },
}))

vi.mock("@/hooks/use-pages", () => ({ usePage: () => ({ page: { id: "page-1", name: "Site plan", nativeCraftApplication: "cadcraft" }, loading: false, notFound: false }) }))
// These are about the editor; the view a file opens in first has its own tests.
vi.mock("../readable-document", () => ({ hasReadableView: () => false, ReadableDocument: () => null }))

import { ChatAttachmentOpen, ChatPageDocument } from "../chat-attachment-open"
import { ANSWER_MS } from "@/components/features/pages/ask-editor-to-leave"
import { CHAT_ATTACHMENTS_CHANGED } from "@/lib/crew-files/live-events"

beforeEach(() => { m.focusEditor.mockReturnValue("document"); m.routine = Object.assign((kept?: () => void, staying?: AbortSignal) => m.leave(kept, staying), { focusEditor: () => m.focusEditor() }) })
// Whoever stayed gets the keyboard back for a moment yet: ended here as in the app, before the page of this file is gone.
afterEach(() => { fireEvent.pointerDown(document.body) })

const att = { id: "att-1", chatId: "chat-1", filename: "Budget.xlsx", size: 10, contentType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", createdAt: "2026-12-17T10:00:00Z", storage: "blob", path: "" }
const editing: NativeCraftHostStatus = { ready: true, phase: "saved", dirty: false, canEdit: true, editing: true, holder: null, holderIsMe: true, openProposals: 0, recoveredDrafts: 0 } as NativeCraftHostStatus

async function opened(onClose = vi.fn(), file = att) {
  render(<ChatAttachmentOpen att={file} workspaceId="w" agentId="a" onClose={onClose} />)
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

  it("closes a document the agent made the same way, and shows its place in Artifacts", async () => {
    const onClose = vi.fn()
    m.leave.mockResolvedValue({ state: "released" })
    render(<ChatPageDocument pageId="page-1" chatId="chat-1" workspaceId="w" agentId="a" onClose={onClose} />)
    expect(screen.getByRole("heading", { name: "Site plan" })).toBeInTheDocument()
    expect(screen.getByRole("link", { name: "Open in Artifacts" })).toHaveAttribute("href", expect.stringContaining("page-1"))
    expect(screen.queryByRole("button", { name: "Share as artifact" })).toBeNull()
    act(() => m.status?.({ ...editing, dirty: true }))
    expect(screen.getByTestId("chat-attachment-craft")).toHaveAttribute("data-dirty", "true")
    fireEvent.click(screen.getByRole("button", { name: "Close document" }))
    await waitFor(() => expect(onClose).toHaveBeenCalledOnce())
  })

  it("lets a document the agent made take the whole width and give it back", () => {
    const onExpandedChange = vi.fn()
    const page = (expanded: boolean) => <ChatPageDocument pageId="page-1" chatId="chat-1" workspaceId="w" agentId="a" onClose={() => {}} expanded={expanded} onExpandedChange={onExpandedChange} />
    const { rerender } = render(page(true))
    fireEvent.click(screen.getByRole("button", { name: "Show chat alongside" }))
    expect(onExpandedChange).toHaveBeenLastCalledWith(false)
    rerender(page(false))
    fireEvent.click(screen.getByRole("button", { name: "Expand" }))
    expect(onExpandedChange).toHaveBeenLastCalledWith(true)
  })

  it("names a file application's downloads after the chat file, and leaves a Sheet its own name", async () => {
    await opened(vi.fn(), { ...att, filename: "Floor plan.dxf", contentType: "image/vnd.dxf" })
    expect(m.fileName).toBe("Floor plan.dxf")
    cleanup()
    await opened()
    expect(m.fileName).toBeUndefined()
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

  describe("a save that never ends", () => {
    afterEach(() => { vi.useRealTimers() })
    const saving = { ...editing, phase: "saving", dirty: true } as NativeCraftHostStatus
    const close = () => screen.getByRole("button", { name: "Back to files" })
    async function closing(settle: (resolve: (outcome: NativeLeaveOutcome) => void, reject: (cause: Error) => void) => void) {
      const onClose = vi.fn(), onLeaving = vi.fn(), onCancelNext = vi.fn(), onStayed = vi.fn()
      let staying: AbortSignal | undefined, answer!: () => void
      m.leave.mockImplementation((_kept, signal) => { staying = signal; return new Promise((resolve, reject) => { answer = () => settle(resolve, reject) }) })
      m.focusEditor.mockReset().mockReturnValue("document")
      render(<ChatAttachmentOpen att={att} workspaceId="w" agentId="a" onClose={onClose} onLeaving={onLeaving} opensNext onCancelNext={onCancelNext} onStayed={onStayed} />)
      await screen.findByTestId("native-editor")
      const editor = screen.getByTestId("native-editor")
      act(() => m.status?.(saving))
      vi.useFakeTimers()
      fireEvent.click(close())
      await act(async () => { await vi.advanceTimersByTimeAsync(ANSWER_MS.saving - 1_000) })
      expect(staying!.aborted).toBe(false)
      expect(m.confirm).not.toHaveBeenCalled()
      return { onClose, onLeaving, onCancelNext, onStayed, editor, staying: () => staying!, late: () => act(async () => { answer(); await vi.advanceTimersByTimeAsync(1_000) }) }
    }

    it.each([
      ["is confirmed", (resolve: (outcome: NativeLeaveOutcome) => void) => resolve({ state: "released" })],
      ["is refused", (resolve: (outcome: NativeLeaveOutcome) => void) => resolve({ state: "unsaved", reason: "save-refused" })],
      ["fails", (_: unknown, reject: (cause: Error) => void) => reject(new Error("network"))],
    ] as const)("gives the document back to the person who stays, and closes nothing when it %s late", async (_, settle) => {
      const at = await closing(settle)
      m.confirm.mockResolvedValue(false)
      await act(async () => { await vi.advanceTimersByTimeAsync(3_000) })
      expect(m.confirm).toHaveBeenCalledOnce()
      // It may still be saved, so it is not called unsaved.
      expect(m.confirm).toHaveBeenLastCalledWith("Sheet", true, expect.any(AbortSignal), { leaves: "Budget.xlsx" })
      // The editor is told, so it can be typed in again; what waited to open is off, and the keyboard goes back.
      expect(at.staying().aborted).toBe(true)
      expect(at.onCancelNext.mock.calls, "only late, not taken back").toEqual([[true]])
      expect(at.onLeaving.mock.calls).toEqual([[true], [false]])
      expect(at.onStayed).toHaveBeenCalledOnce()
      expect(m.focusEditor).toHaveBeenCalled()
      expect(close()).toBeEnabled()
      await at.late()
      expect(at.onClose).not.toHaveBeenCalled()
      expect(screen.getByTestId("native-editor")).toBe(at.editor)
      expect(m.confirm).toHaveBeenCalledOnce()
    })

    it("closes for the person who leaves anyway, also later while the editor is still busy with it", async () => {
      const at = await closing(() => {})
      m.confirm.mockResolvedValue(false)
      await act(async () => { await vi.advanceTimersByTimeAsync(3_000) })
      m.leave.mockResolvedValue({ state: "busy" }); m.confirm.mockResolvedValue(true)
      fireEvent.click(close())
      await act(async () => { await vi.advanceTimersByTimeAsync(1_000) })
      expect(m.confirm).toHaveBeenCalledTimes(2)
      expect(m.confirm).toHaveBeenLastCalledWith("Sheet", true, expect.any(AbortSignal), { leaves: "Budget.xlsx" })
      expect(at.onClose).toHaveBeenCalledOnce()
    })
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

  it("drops the kept notice once a later save is confirmed with nothing unsaved", async () => {
    m.leave.mockResolvedValue({ state: "unsaved", reason: "save-unconfirmed" })
    m.confirm.mockResolvedValue(false)
    await opened()
    act(() => m.status?.({ ...editing, phase: "uncertain", dirty: true, savedVersion: "2" }))
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    expect(await screen.findByTestId("chat-attachment-kept")).toHaveTextContent("not confirmed as saved")
    // Still dirty: the notice stays.
    act(() => m.status?.({ ...editing, phase: "saving", dirty: true, savedVersion: "2" }))
    expect(screen.getByTestId("chat-attachment-kept")).toBeInTheDocument()
    act(() => m.status?.({ ...editing, phase: "saved", dirty: false, savedVersion: "3" }))
    expect(screen.queryByTestId("chat-attachment-kept")).toBeNull()
  })

  it("leaves the only Try again to the editor while the editor offers one", async () => {
    m.leave.mockResolvedValue({ state: "unsaved", reason: "save-unconfirmed" })
    m.confirm.mockResolvedValue(false)
    const onClose = await opened()
    act(() => m.status?.({ ...editing, phase: "draft", dirty: true, offersRetry: true }))
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    await waitFor(() => expect(m.confirm).toHaveBeenCalledOnce())
    expect(onClose).not.toHaveBeenCalled()
    expect(screen.queryByRole("button", { name: "Try again" })).toBeNull()
    // The editor has nothing to offer once the outcome is unknown: this notice speaks again.
    act(() => m.status?.({ ...editing, phase: "uncertain", dirty: true }))
    expect(screen.getByTestId("chat-attachment-kept")).toHaveTextContent("not confirmed as saved")
    expect(screen.getAllByRole("button", { name: "Try again" })).toHaveLength(1)
  })

  it("says Not saved when the editor refused the change, not that it is unconfirmed", async () => {
    m.leave.mockResolvedValue({ state: "unsaved", reason: "save-refused" })
    m.confirm.mockResolvedValue(false)
    const onClose = await opened()
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    await waitFor(() => expect(m.confirm).toHaveBeenCalledOnce())
    const kept = screen.getByTestId("chat-attachment-kept")
    expect(kept).toHaveTextContent(/^Not saved: /)
    expect(kept).not.toHaveTextContent("not confirmed")
    expect(onClose).not.toHaveBeenCalled()
  })

  it("offers the original upload as soon as a first save is confirmed, without reopening", async () => {
    await opened()
    expect(screen.queryByLabelText(/Download the original upload/)).toBeNull()
    act(() => m.saved?.("2"))
    expect(screen.getByLabelText("Download the original upload of Budget.xlsx")).toBeInTheDocument()
  })

  it("leaves a change that is only in this browser only after an explicit yes", async () => {
    m.leave.mockResolvedValue({ state: "unsaved", reason: "local-only" })
    m.confirm.mockResolvedValue(true)
    const onClose = await opened()
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    await waitFor(() => expect(onClose).toHaveBeenCalledOnce())
    expect(m.confirm).toHaveBeenCalledOnce()
  })

  it.each([
    ["with a copy in this browser", {}, "Some changes are only in this browser."],
    ["refused a copy too", { notKept: true }, "this browser has no copy of your last changes. Leaving loses them."],
    ["has no room for a copy", { noCopy: true }, "this browser has no copy of your last changes. Leaving loses them."],
  ])("says where a change the server refused still is: %s", async (_, copy, text) => {
    m.leave.mockResolvedValue({ state: "unsaved", reason: "local-only" })
    m.confirm.mockResolvedValue(false)
    const onClose = await opened()
    act(() => m.status?.({ ...editing, phase: "draft", dirty: true, ...copy }))
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    await waitFor(() => expect(screen.getByTestId("chat-attachment-kept")).toHaveTextContent(text))
    if (Object.keys(copy).length) expect(screen.getByTestId("chat-attachment-kept")).not.toHaveTextContent("only in this browser")
    expect(m.confirm).toHaveBeenLastCalledWith("Sheet", false, expect.any(AbortSignal), { leaves: "Budget.xlsx" })
    expect(onClose).not.toHaveBeenCalled()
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

  // A Craft file application (CAD, FigCraft, PDF) can't be asked to save: its leave routine keeps changes not saved
  // in the app, and Back asks before they are lost (owner decision: the same rules for every Craft editor).
  const drawing = { ...att, id: "att-2", filename: "Plan.dxf", contentType: "image/vnd.dxf" }

  it("keeps a CAD drawing with changes not saved in the app open, saying how to keep them, unless the person leaves anyway", async () => {
    m.leave.mockResolvedValue({ state: "unsaved", reason: "not-saved-in-app" })
    m.confirm.mockResolvedValue(false)
    const onClose = await opened(vi.fn(), drawing)
    act(() => m.status?.({ ...editing, dirty: true }))
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    await waitFor(() => expect(m.confirm).toHaveBeenCalledWith("document", false, expect.any(AbortSignal), { leaves: "Plan.dxf" }))
    expect(m.leave).toHaveBeenCalledOnce()
    expect(onClose).not.toHaveBeenCalled()
    expect(screen.getByTestId("chat-attachment-kept")).toHaveTextContent("Save in CAD to keep them")
    // Saved in the app afterwards: the notice no longer contradicts the bar's Saved.
    act(() => m.status?.({ ...editing, phase: "saved", dirty: false, savedVersion: "2" }))
    expect(screen.queryByTestId("chat-attachment-kept")).toBeNull()
    m.confirm.mockResolvedValue(true)
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    await waitFor(() => expect(onClose).toHaveBeenCalledOnce())
  })

  it("closes a saved CAD drawing once its lease went back, without asking", async () => {
    m.leave.mockResolvedValue({ state: "released" })
    const onClose = await opened(vi.fn(), drawing)
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    await waitFor(() => expect(onClose).toHaveBeenCalledOnce())
    expect(m.confirm).not.toHaveBeenCalled()
  })
})
