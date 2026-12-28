import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, screen, cleanup, fireEvent, act, waitFor } from "@testing-library/react"
import type { NativeCraftHostStatus } from "@/components/features/pages/native-craft-editor-host"
import { CHAT_ATTACHMENTS_CHANGED } from "@/lib/crew-files/live-events"

const m = vi.hoisted(() => ({ report: (() => {}) as (status: NativeCraftHostStatus) => void, props: {} as Record<string, unknown>, share: vi.fn() }))
vi.mock("@/components/features/artifacts-library/native-editor", () => ({
  ArtifactNativeEditor: (props: { onStatus?: (s: NativeCraftHostStatus) => void } & Record<string, unknown>) => { m.report = props.onStatus ?? (() => {}); m.props = props; return <div data-testid="editor" /> },
}))
vi.mock("@/hooks/use-pages", () => ({ usePage: () => ({ page: undefined }) }))
const ask = vi.hoisted(() => ({ confirm: vi.fn<(what?: string, unconfirmed?: boolean) => Promise<boolean>>(), share: vi.fn<(message: string) => Promise<boolean>>(), guard: undefined as undefined | (() => Promise<boolean>), guarded: false }))
vi.mock("../confirm-unsaved-sheet", () => ({ confirmLeaveUnsavedSheet: (what?: string, unconfirmed?: boolean) => ask.confirm(what, unconfirmed), confirmShareUncalculated: ask.share }))
// Leaving the chat goes through the navigation guard: what it is asked is kept here.
vi.mock("@/hooks/use-unsaved-navigation-guard", () => ({ useUnsavedNavigationGuard: (enabled: boolean, _message: string, prepare?: () => Promise<boolean>) => { ask.guarded = enabled; ask.guard = prepare } }))
vi.mock("@/lib/crew-files/chat-document", async importOriginal => ({ ...await importOriginal<typeof import("@/lib/crew-files/chat-document")>(), shareChatDocument: m.share }))

import { SheetSidePanel } from "../sheet-side-panel"

const status = (over: Partial<NativeCraftHostStatus> = {}): NativeCraftHostStatus =>
  ({ ready: true, dirty: false, canEdit: true, editing: true, holder: null, holderIsMe: false, openProposals: 0, recoveredDrafts: 0, phase: "saved", savedVersion: "4", ...over })
const file = { chatId: "chat-1", attachmentId: "att-1", filename: "Budget.xlsx", agentId: "agent-1" }

function renderPanel(navigate = vi.fn(), onClose = vi.fn()) {
  render(<SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} onClose={onClose}
    realtimeChatId="chat-1" chatFile={file} agentName="Riley" navigate={navigate} />)
  return navigate
}
/** The host's leave routine (save now, true once confirmed), as the editor fills it. */
function hostLeave(saved: boolean | Promise<boolean>) {
  const leave = vi.fn(() => Promise.resolve(saved));
  (m.props.prepareLeaveRef as { current: unknown }).current = leave
  return leave
}

describe("a realtime Sheet opened from the chat's Files (P2a)", () => {
  beforeEach(() => { cleanup(); m.share.mockReset(); ask.confirm.mockReset(); ask.guard = undefined })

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

  it("gives the editor the attachment's own name, and calls the Sheet by it", () => {
    renderPanel()
    expect(m.props.fileName).toBe("Budget.xlsx")
    expect(screen.getByRole("heading")).toHaveTextContent(/^Budget\.xlsx$/)
  })

  it("says Not saved yet while an edit waits for the autosave, and Saving… only while a save is on its way", () => {
    renderPanel()
    act(() => m.report(status({ dirty: true, phase: "dirty", savedVersion: undefined })))
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Not saved yet$/)
    act(() => m.report(status({ dirty: true, phase: "saving", savedVersion: undefined })))
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Saving…$/)
  })

  it("says Not saved while this browser refuses to keep the work, also between two edits", () => {
    renderPanel()
    act(() => m.report(status({ dirty: true, phase: "dirty", savedVersion: undefined, notKept: true })))
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Not saved$/)
  })

  it("keeps the badge short while there is no copy in this browser, and says why in its hint and to a screen reader", async () => {
    renderPanel()
    const why = "This browser has no room for a copy. Keep this page open until your changes are saved.", reader = screen.getByTestId("sheet-panel-no-copy")
    expect(reader).toBeEmptyDOMElement()
    act(() => m.report(status({ dirty: true, phase: "dirty", savedVersion: undefined, noCopy: true })))
    const badge = screen.getByTestId("sheet-panel-state")
    expect(badge).toHaveTextContent(/^Not saved yet$/)
    expect(screen.getByTestId("sheet-panel-no-copy"), "the same element, so its change is announced").toBe(reader)
    expect(reader).toHaveAttribute("role", "status")
    expect(reader).toHaveTextContent(why)
    act(() => badge.focus())
    expect(await screen.findByRole("tooltip")).toHaveTextContent(why)
    act(() => m.report(status()))
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Saved$/)
    expect(reader).toBeEmptyDOMElement()
  })

  it("says Opening… while it is read but its editing is still starting, never a passing Read only (J)", () => {
    vi.useFakeTimers()
    try {
      renderPanel()
      act(() => m.report(status({ editing: false, phase: undefined, savedVersion: undefined, starting: true })))
      expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Opening…$/)
      act(() => m.report(status()))
      expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Saved$/)
      // A start that never finishes says what the Sheet is after a while.
      act(() => m.report(status({ editing: false, phase: undefined, savedVersion: undefined, starting: true })))
      act(() => { vi.advanceTimersByTime(5000) })
      expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Read only$/)
    } finally { vi.useRealTimers() }
  })

  it("keeps the progress line active while the agent runs a turn that was given this Sheet", () => {
    cleanup()
    render(<SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} onClose={() => {}}
      realtimeChatId="chat-1" chatFile={file} agentName="Riley" agentRunning />)
    expect(screen.getByTestId("sheet-panel-progress")).toHaveAttribute("data-active", "true")
  })

  it("says what a lost network means for the change, as the host words it", () => {
    renderPanel()
    // At once, also in a Sheet nothing was changed in: typing has stopped already.
    act(() => m.report(status({ ready: false, editing: false, dirty: false, offlineText: "Offline. Typing is paused." })))
    const paused = screen.getByTestId("sheet-panel-state")
    expect(paused).toHaveTextContent(/^Offline\. Typing is paused\.$/); expect(paused).toHaveAttribute("data-quiet", "false")
    expect(paused, "the editor reads it out itself").not.toHaveAttribute("role", "status")
    act(() => m.report(status({ ready: false, editing: false, dirty: true, offlineText: "Offline · your changes are kept in this browser" })))
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Offline · your changes are kept in this browser$/)
    expect(screen.getByTestId("sheet-panel-state")).toHaveAttribute("data-tone", "warn")
  })

  it("Close inside the autosave wait saves at once and closes once the save is confirmed, without asking", async () => {
    const onClose = vi.fn()
    renderPanel(vi.fn(), onClose)
    act(() => m.report(status({ dirty: true, phase: "dirty" })))
    let confirm!: (saved: boolean) => void
    const leave = hostLeave(new Promise<boolean>(resolve => { confirm = resolve }))
    fireEvent.click(screen.getByRole("button", { name: "Close Sheet" }))
    await waitFor(() => expect(leave).toHaveBeenCalledOnce())
    expect(screen.getByRole("button", { name: "Close Sheet" })).toBeDisabled()
    expect(onClose).not.toHaveBeenCalled()
    await act(async () => { confirm(true) })
    await waitFor(() => expect(onClose).toHaveBeenCalledOnce())
    expect(ask.confirm).not.toHaveBeenCalled()
  })

  it("says when closing begins, and takes Close again only while something waits to open", async () => {
    const onClose = vi.fn(), onClosing = vi.fn(), onCancelNext = vi.fn()
    const panel = (opensNext: boolean) => <SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} onClose={onClose}
      onClosing={onClosing} opensNext={opensNext} onCancelNext={onCancelNext} realtimeChatId="chat-1" chatFile={file} agentName="Riley" />
    const { rerender } = render(panel(false))
    act(() => m.report(status({ dirty: true, phase: "dirty" })))
    let confirm!: (saved: boolean) => void
    hostLeave(new Promise<boolean>(resolve => { confirm = resolve }))
    fireEvent.click(screen.getByRole("button", { name: "Close Sheet" }))
    expect(onClosing.mock.calls).toEqual([[true]])
    rerender(panel(true))
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Opening…$/)
    fireEvent.click(screen.getByRole("button", { name: "Close Sheet" }))
    expect(onCancelNext).toHaveBeenCalledOnce()
    rerender(panel(false))
    expect(screen.getByRole("button", { name: "Close Sheet" })).toBeDisabled()
    await act(async () => { confirm(true) })
    await waitFor(() => expect(onClose).toHaveBeenCalledOnce())
    expect(onClosing).toHaveBeenCalledOnce()
  })

  it("says that the person stayed after all", async () => {
    const onClosing = vi.fn(), onClose = vi.fn()
    render(<SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} onClose={onClose} onClosing={onClosing} realtimeChatId="chat-1" chatFile={file} agentName="Riley" />)
    act(() => m.report(status({ dirty: true, phase: "draft" })))
    hostLeave(false)
    ask.confirm.mockResolvedValueOnce(false)
    fireEvent.click(screen.getByRole("button", { name: "Close Sheet" }))
    await waitFor(() => expect(onClosing.mock.calls).toEqual([[true], [false]]))
    expect(onClose).not.toHaveBeenCalled()
  })

  it("Close asks an editor that reported no change: it saves the last key, or the person is asked", async () => {
    const onClose = vi.fn()
    renderPanel(vi.fn(), onClose)
    act(() => m.report(status()))
    const refused = hostLeave(false)
    ask.confirm.mockResolvedValue(false)
    await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Close Sheet" })) })
    await waitFor(() => expect(ask.confirm).toHaveBeenCalledOnce())
    expect(refused).toHaveBeenCalledOnce()
    expect(onClose).not.toHaveBeenCalled()
    const saves = hostLeave(true)
    await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Close Sheet" })) })
    await waitFor(() => expect(onClose).toHaveBeenCalledOnce())
    expect(saves).toHaveBeenCalledOnce()
    expect(ask.confirm).toHaveBeenCalledOnce()
  })

  it("Close with a change that can't be saved asks Leave without saving or Keep editing", async () => {
    const onClose = vi.fn()
    renderPanel(vi.fn(), onClose)
    act(() => m.report(status({ dirty: true, phase: "draft" })))
    hostLeave(false)
    ask.confirm.mockResolvedValueOnce(false)
    fireEvent.click(screen.getByRole("button", { name: "Close Sheet" }))
    await waitFor(() => expect(ask.confirm).toHaveBeenCalledOnce())
    expect(onClose).not.toHaveBeenCalled()
    ask.confirm.mockResolvedValueOnce(true)
    fireEvent.click(screen.getByRole("button", { name: "Close Sheet" }))
    await waitFor(() => expect(onClose).toHaveBeenCalledOnce())
  })

  it.each(["Close", "leaving the chat"])("%s: a save that never ends is not called unsaved, and its late end closes nothing", async way => {
    const onClose = vi.fn(), leaves = vi.fn()
    let staying: AbortSignal | undefined, finish!: (saved: boolean) => void
    renderPanel(vi.fn(), onClose)
    act(() => m.report(status({ dirty: true, phase: "saving" })));
    (m.props.prepareLeaveRef as { current: unknown }).current = (_kept: unknown, signal: AbortSignal) => { staying = signal; return new Promise<boolean>(resolve => { finish = resolve }) }
    ask.confirm.mockResolvedValue(false)
    vi.useFakeTimers()
    try {
      if (way === "Close") fireEvent.click(screen.getByRole("button", { name: "Close Sheet" }))
      else act(() => { void ask.guard!().then(leaves) })
      await act(async () => { await vi.advanceTimersByTimeAsync(89_000) })
      expect(ask.confirm).not.toHaveBeenCalled()
      await act(async () => { await vi.advanceTimersByTimeAsync(3_000) })
      expect(ask.confirm.mock.calls).toEqual([["Sheet", true]])
      expect(staying!.aborted).toBe(true)
      await act(async () => { finish(true); await vi.advanceTimersByTimeAsync(1_000) })
      expect(onClose).not.toHaveBeenCalled()
      expect(leaves.mock.calls).toEqual(way === "Close" ? [] : [[false]])
    } finally { vi.useRealTimers() }
  })

  it.each([["saving", true], ["uncertain", true], ["draft", false]] as const)("Close of an editor that can't be asked goes by what it last said of its save (%s)", async (phase, unconfirmed) => {
    renderPanel()
    act(() => m.report(status({ dirty: true, phase })))
    ask.confirm.mockResolvedValue(false)
    fireEvent.click(screen.getByRole("button", { name: "Close Sheet" }))
    await waitFor(() => expect(ask.confirm).toHaveBeenCalledWith("Sheet", unconfirmed))
  })

  it("leaving the chat with a change not saved yet saves it first, and asks only when it can't be saved", async () => {
    renderPanel()
    act(() => m.report(status({ dirty: true, phase: "dirty" })))
    expect(ask.guarded).toBe(true)
    const leave = hostLeave(true)
    await expect(ask.guard!()).resolves.toBe(true)
    expect(leave).toHaveBeenCalledOnce()
    expect(ask.confirm).not.toHaveBeenCalled()
    hostLeave(false)
    ask.confirm.mockResolvedValueOnce(false)
    await expect(ask.guard!()).resolves.toBe(false)
    expect(ask.confirm).toHaveBeenCalledOnce()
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
    expect(m.share).toHaveBeenCalledWith({ workspaceId: "ws1", agentId: "agent-1", chatId: "chat-1", attachmentId: "att-1", confirm: ask.share })
  })
})
