import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import { render, screen, cleanup, fireEvent, act } from "@testing-library/react"
import { createRef } from "react"
import type { NativeCraftHostStatus } from "@/components/features/pages/native-craft-editor-host"

let reportStatus: (status: NativeCraftHostStatus) => void = () => {}
let editorProps: { toolbar?: HTMLElement | null; historyHref?: string; placeLease?: unknown; onAvailability?: (state: string) => void } = {}
let editorOnScreen: boolean | undefined
vi.mock("@/components/features/artifacts-library/native-editor", async () => {
  const { useContext } = await import("react"), { DocumentOnScreen } = await import("../../open-document")
  return {
  ArtifactNativeEditor: (props: { onStatus?: (s: NativeCraftHostStatus) => void; toolbar?: HTMLElement | null; historyHref?: string; placeLease?: unknown; onAvailability?: (state: string) => void }) => { editorOnScreen = useContext(DocumentOnScreen); reportStatus = props.onStatus ?? (() => {}); editorProps = props; return <div data-testid="editor" /> },
} })
const sheetPage: { value: { page: { id: string; name: string } | null; accessDenied?: boolean; refetch?: () => void } } = { value: { page: { id: "pg_1", name: "Quarterly plan" }, refetch: () => {} } }
vi.mock("@/hooks/use-pages", () => ({ usePage: () => sheetPage.value }))
const confirmLeave = vi.fn()
vi.mock("../confirm-unsaved-sheet", () => ({ confirmLeaveUnsavedSheet: () => confirmLeave() }))

import { navigationAllowed } from "@/hooks/use-navigation-guard"
import { noteCraftAgentCall } from "@/lib/craft-agent-activity"
import { SheetSidePanel } from "../sheet-side-panel"

const status = (over: Partial<NativeCraftHostStatus> = {}): NativeCraftHostStatus =>
  ({ ready: true, dirty: false, canEdit: true, editing: true, holder: null, holderIsMe: false, openProposals: 0, recoveredDrafts: 0, ...over })

const renderPanel = (onClose = vi.fn(), dirtyRef = createRef<boolean>() as unknown as { current: boolean }) => {
  dirtyRef.current = false
  render(<SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} onClose={onClose} dirtyRef={dirtyRef} />)
  return { onClose, dirtyRef }
}

describe("SheetSidePanel", () => {
  beforeEach(() => { cleanup(); confirmLeave.mockReset(); vi.useFakeTimers() })
  afterEach(() => { vi.useRealTimers() })

  // Take over editing covered Expand. jsdom does not lay out, so the classes that keep them apart are pinned.
  it("keeps Close and Expand their full size and lets the editing controls wrap instead of covering them", () => {
    renderPanel()
    for (const name of ["Close Sheet", "Expand Sheet"]) expect(screen.getByRole("button", { name }).className, name).toMatch(/(^|\s)shrink-0(\s|$)/)
    expect(screen.getByTestId("sheet-panel-bar").className).toMatch(/(^|\s)flex-wrap(\s|$)/)
  })
  // At 1440 px the one bar overflowed and slid sideways, hiding Close and the name.
  it("puts close, name, state and Expand on one row and who edits with the actions on a second, never wider than the panel", () => {
    renderPanel()
    const header = screen.getByTestId("sheet-panel-header")
    expect(header.className).toMatch(/(^|\s)overflow-x-hidden(\s|$)/)
    const first = screen.getByTestId("sheet-panel-title-row"), bar = screen.getByTestId("sheet-panel-bar")
    for (const name of ["Close Sheet", "Expand Sheet"]) expect(first).toContainElement(screen.getByRole("button", { name }))
    expect(first).toContainElement(screen.getByRole("heading"))
    expect(first).toContainElement(screen.getByTestId("sheet-panel-state"))
    expect(first, "the editing controls have their own row").not.toContainElement(bar)
    expect(header).toContainElement(bar)
  })
  // During a save conflict the header said "Not saved yet", as if a save were only pending.
  it("says Conflict while a save was refused because the Sheet changed on the server", () => {
    renderPanel()
    act(() => reportStatus(status({ editing: true, dirty: true, phase: "draft", conflict: true })))
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Conflict$/)
    expect(screen.getByTestId("sheet-panel-state")).toHaveAttribute("data-tone", "warn")
  })
  // Firefox and Safari: it said "Opening the Sheet…" for as long as the panel stood there.
  it("does not say it is opening in a browser that can't run the editor", () => {
    const kept = Object.getOwnPropertyDescriptor(HTMLIFrameElement.prototype, "credentialless")!
    delete (HTMLIFrameElement.prototype as { credentialless?: unknown }).credentialless
    try {
      renderPanel()
      act(() => reportStatus(status({ ready: false, editing: false })))
      expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Can’t open in this browser$/)
      expect(screen.getByTestId("sheet-panel-state")).toHaveAttribute("data-quiet", "false")
      expect(screen.getByTestId("sheet-panel-progress")).toHaveAttribute("data-active", "false")
      // The body then asks for a retry or for https; another browser would not help.
      act(() => editorProps.onAvailability?.("error"))
      expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Access not confirmed$/)
      act(() => editorProps.onAvailability?.("enabled"))
      vi.stubGlobal("crypto", { getRandomValues: crypto.getRandomValues.bind(crypto) })
      act(() => reportStatus(status({ ready: false, editing: false })))
      expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Needs https$/)
    } finally { vi.unstubAllGlobals(); Object.defineProperty(HTMLIFrameElement.prototype, "credentialless", kept) }
  })
  // The state says in one sentence what it means, on hover and on keyboard focus.
  it("explains Viewing · version N in one sentence, on keyboard focus", () => {
    renderPanel()
    act(() => reportStatus(status({ editing: false, version: "3" })))
    const state = screen.getByTestId("sheet-panel-state")
    expect(state).toHaveTextContent(/^Viewing · version 3$/)
    act(() => state.focus())
    expect(screen.getByRole("tooltip")).toHaveTextContent("You are looking at saved version 3. Click a cell to start editing.")
  })
  it("explains Conflict in one sentence, on keyboard focus, and stays a status", () => {
    renderPanel()
    act(() => reportStatus(status({ editing: true, dirty: true, phase: "draft", conflict: true })))
    const state = screen.getByTestId("sheet-panel-state")
    expect(state).toHaveAttribute("role", "status")
    act(() => state.focus())
    expect(screen.getByRole("tooltip")).toHaveTextContent("The workbook changed meanwhile. Your edits are kept here; nothing is lost.")
  })
  // It said "Opening…" for as long as the panel stood there.
  // The server says "disabled" for both; "error" is a question that got no answer.
  it.each(["disabled", "error"])("says that a Sheet which was deleted or is no longer shared is not available, with the way back (%s)", answer => {
    const kept = sheetPage.value, onBack = vi.fn(), refetch = vi.fn()
    try {
      sheetPage.value = { page: null, accessDenied: true, refetch }
      render(<SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} onClose={vi.fn()} onBack={onBack} />)
      act(() => editorProps.onAvailability?.(answer))
      expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Not available$/)
      expect(screen.getByTestId("sheet-panel-state")).toHaveAttribute("data-quiet", "false")
      expect(screen.getByTestId("sheet-panel-progress")).toHaveAttribute("data-active", "false")
      expect(screen.getByRole("alert")).toHaveTextContent("This Sheet is not available to you.")
      fireEvent.click(screen.getByRole("button", { name: "Try again" }))
      expect(refetch).toHaveBeenCalledOnce()
      fireEvent.click(screen.getByRole("button", { name: "Back to the previous Sheet" }))
      expect(onBack).toHaveBeenCalledOnce()
    } finally { sheetPage.value = kept }
  })
  it("does not call a Sheet unavailable when only its editor is off and the page can be read", () => {
    renderPanel()
    act(() => editorProps.onAvailability?.("disabled"))
    expect(screen.queryByRole("alert")).toBeNull()
    expect(screen.queryByText(/not available to you/)).toBeNull()
    expect(screen.getByTestId("sheet-panel-state")).not.toHaveTextContent("Not available")
  })
  it("asks again once the page can be read after all", () => {
    const kept = sheetPage.value
    try {
      const panel = () => <SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} onClose={vi.fn()} />
      sheetPage.value = { page: null, accessDenied: true, refetch: vi.fn() }
      const { rerender } = render(panel())
      act(() => editorProps.onAvailability?.("disabled"))
      expect(screen.getByRole("alert")).toBeInTheDocument()
      sheetPage.value = kept
      rerender(panel())
      expect(screen.queryByRole("alert")).toBeNull()
      act(() => { editorProps.onAvailability?.("enabled"); reportStatus(status()) })
      expect(screen.getByTestId("sheet-panel-state")).not.toHaveTextContent("Not available")
    } finally { sheetPage.value = kept }
  })
  it("leaves an editor that had opened to say itself what became of its access", () => {
    const kept = sheetPage.value
    try {
      const { rerender } = render(<SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} onClose={vi.fn()} />)
      act(() => reportStatus(status()))
      sheetPage.value = { page: null, accessDenied: true, refetch: vi.fn() }
      act(() => { editorProps.onAvailability?.("disabled"); reportStatus(status({ ready: false })) })
      rerender(<SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} onClose={vi.fn()} />)
      expect(screen.queryByText(/not available to you/)).toBeNull()
    } finally { sheetPage.value = kept }
  })
  it("closes at once when nothing is unsaved", async () => {
    const { onClose } = renderPanel()
    act(() => reportStatus(status()))
    await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Close Sheet" })) })
    expect(confirmLeave).not.toHaveBeenCalled()
    expect(onClose).toHaveBeenCalled()
  })

  it("says that typing is paused while leaving keeps the Sheet locked, and no longer guards it", async () => {
    const retry = vi.fn()
    render(<SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} onClose={vi.fn()} prepareLeaveRef={{ current: vi.fn(async () => true) }} realtimeChatId="chat-1" />)
    act(() => reportStatus(status({ editing: false, typingPaused: true })))
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Saving changes\. Typing is paused\.$/)
    let left = false
    act(() => { left = navigationAllowed(retry) })
    expect(left).toBe(true)
    act(() => reportStatus(status({ editing: true })))
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Saved$/)
    act(() => { left = navigationAllowed(retry) })
    expect(left).toBe(false)
  })

  // The Sheet keeps what is typed before editing has started: every way out asks the editor first.
  it.each([true, false])("before editing has started, Close, a link and another document ask the editor first (it can leave: %s)", async leaves => {
    confirmLeave.mockResolvedValue(false)
    const prepare = vi.fn(async () => leaves), onClose = vi.fn(), dirtyRef = { current: false }, retry = vi.fn()
    render(<SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} onClose={onClose} dirtyRef={dirtyRef} prepareLeaveRef={{ current: prepare }} realtimeChatId="chat-1" />)
    act(() => reportStatus(status({ editing: false, starting: true, takesKeys: true })))
    // Another document: the chat asks this Sheet's leave routine when the ref says so.
    expect(dirtyRef.current).toBe(true)
    let left = true
    act(() => { left = navigationAllowed(retry) })
    expect(left).toBe(false)
    await act(async () => { await vi.advanceTimersByTimeAsync(200) })
    expect(prepare).toHaveBeenCalledOnce()
    expect(retry).toHaveBeenCalledTimes(leaves ? 1 : 0)
    fireEvent.click(screen.getByRole("button", { name: "Close Sheet" }))
    await act(async () => { await vi.advanceTimersByTimeAsync(200) })
    expect(prepare).toHaveBeenCalledTimes(2)
    expect(onClose).toHaveBeenCalledTimes(leaves ? 1 : 0)
    expect(confirmLeave).toHaveBeenCalledTimes(leaves ? 0 : 2)
  })

  // The guard of the Sheet that just closed refused the one that waited for it, and asked an editor that was going away.
  it.each(["saved", "left without saving"])("lets what waited for it open the moment it closes (%s), and not before", async how => {
    const saved = how === "saved"
    let answer: (left: boolean) => void = () => {}
    const leave = vi.fn(() => new Promise<boolean>(resolve => { answer = resolve })), prepareLeaveRef = { current: leave }
    const opened: boolean[] = [], late = vi.fn()
    confirmLeave.mockResolvedValue(true)
    render(<SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} realtimeChatId="chat-1" prepareLeaveRef={prepareLeaveRef}
      onClose={() => { opened.push(navigationAllowed(late)) }} />)
    act(() => reportStatus(status({ dirty: true, phase: "saving" })))
    fireEvent.click(screen.getByRole("button", { name: "Close Sheet" }))
    await act(async () => { await vi.advanceTimersByTimeAsync(200) })
    expect(leave).toHaveBeenCalledOnce()
    expect(opened).toEqual([])
    await act(async () => { answer(saved); await vi.advanceTimersByTimeAsync(200) })
    expect(opened).toEqual([true])
    expect(confirmLeave).toHaveBeenCalledTimes(saved ? 0 : 1)
    expect(leave, "an editor that is going away is not asked again").toHaveBeenCalledOnce()
  })
  // Pressed right after the Sheet closed and before it was gone from the page, Open did nothing: the guard of the
  // closed Sheet refused it, and asked an editor that was no longer there.
  it.each([["goes", true], ["stays on the page after all", false]])("lets a press open something between its close and the next paint, and guards itself again if it %s", async (_, goes) => {
    const leave = vi.fn(async () => true), prepareLeaveRef = { current: leave }, onClose = vi.fn()
    const panel = <SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} realtimeChatId="chat-1" prepareLeaveRef={prepareLeaveRef} onClose={onClose} />
    const view = render(panel)
    act(() => reportStatus(status({ dirty: true, holderIsMe: true })))
    fireEvent.click(screen.getByRole("button", { name: "Close Sheet" }))
    let allowed: boolean | undefined
    await act(async () => {
      for (let i = 0; i < 40 && !onClose.mock.calls.length; i++) await vi.advanceTimersByTimeAsync(10)
      expect(onClose).toHaveBeenCalledOnce()
      // Nothing is drawn until this act ends.
      allowed = navigationAllowed(vi.fn())
      if (goes) view.unmount()
    })
    expect(allowed).toBe(true)
    expect(leave).toHaveBeenCalledOnce()
    act(() => { allowed = navigationAllowed(vi.fn()) })
    expect(allowed).toBe(goes)
  })
  it("still asks before anything else once the person stayed", async () => {
    const leave = vi.fn(async () => false), prepareLeaveRef = { current: leave }
    confirmLeave.mockResolvedValue(false)
    render(<SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} realtimeChatId="chat-1" prepareLeaveRef={prepareLeaveRef} onClose={vi.fn()} />)
    act(() => reportStatus(status({ dirty: true })))
    fireEvent.click(screen.getByRole("button", { name: "Close Sheet" }))
    await act(async () => { await vi.advanceTimersByTimeAsync(300) })
    let allowed: boolean | undefined
    act(() => { allowed = navigationAllowed(vi.fn()) })
    expect(allowed).toBe(false)
  })
  it.each(["Close", "a link"])("puts the keyboard back into the Sheet after Keep editing, asked by %s", async by => {
    confirmLeave.mockResolvedValue(false)
    const focusEditor = vi.fn(() => "document" as const)
    const prepareLeaveRef = { current: Object.assign(async () => false, { focusEditor }) }
    render(<SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} onClose={vi.fn()} dirtyRef={{ current: false }} prepareLeaveRef={prepareLeaveRef} realtimeChatId="chat-1" />)
    act(() => reportStatus(status({ editing: true, dirty: true })))
    if (by === "Close") fireEvent.click(screen.getByRole("button", { name: "Close Sheet" }))
    else act(() => { navigationAllowed(vi.fn()) })
    await act(async () => { await vi.advanceTimersByTimeAsync(200) })
    expect(confirmLeave).toHaveBeenCalledOnce()
    expect(focusEditor).toHaveBeenCalled()
  })

  it.each([true, false])("says that the person stayed when leaving the chat was asked about, also while the Sheet is hidden (leaves: %s)", async leaves => {
    confirmLeave.mockResolvedValue(leaves)
    const onStayed = vi.fn(), retry = vi.fn()
    render(<SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden expanded={false} onExpandedChange={() => {}} onClose={vi.fn()} dirtyRef={{ current: false }} prepareLeaveRef={{ current: async () => false }} onStayed={onStayed} />)
    act(() => reportStatus(status({ dirty: true })))
    act(() => { navigationAllowed(retry) })
    await act(async () => { await vi.advanceTimersByTimeAsync(200) })
    expect(confirmLeave).toHaveBeenCalledOnce()
    expect(onStayed).toHaveBeenCalledTimes(leaves ? 0 : 1)
    expect(retry).toHaveBeenCalledTimes(leaves ? 1 : 0)
  })

  it("asks first when something is unsaved, and keeps the Sheet on a no", async () => {
    confirmLeave.mockResolvedValue(false)
    const { onClose, dirtyRef } = renderPanel()
    act(() => reportStatus(status({ dirty: true })))
    expect(dirtyRef.current).toBe(true)
    await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Close Sheet" })) })
    expect(confirmLeave).toHaveBeenCalled()
    expect(onClose).not.toHaveBeenCalled()
    confirmLeave.mockResolvedValue(true)
    await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Close Sheet" })) })
    expect(onClose).toHaveBeenCalled()
  })

  it("says that access was removed, neither opening nor only disconnected, and closes without a question", async () => {
    const { onClose } = renderPanel()
    act(() => reportStatus(status({ ready: false, editing: false, accessRemoved: true })))
    const state = screen.getByTestId("sheet-panel-state")
    expect(state).toHaveTextContent(/^Access removed$/); expect(state).toHaveAttribute("data-quiet", "false")
    expect(screen.getByTestId("sheet-panel-progress")).toHaveAttribute("data-active", "false")
    act(() => { vi.advanceTimersByTime(6000) })
    expect(state).toHaveTextContent(/^Access removed$/)
    await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Close Sheet" })) })
    expect(confirmLeave).not.toHaveBeenCalled(); expect(onClose).toHaveBeenCalled()
  })

  it("says it is opening for five seconds, then that it calculates the workbook, and stops once it is ready", () => {
    renderPanel()
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent("Opening the Sheet…")
    act(() => { vi.advanceTimersByTime(4900) })
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent("Opening the Sheet…")
    act(() => { vi.advanceTimersByTime(200) })
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent("Calculating the workbook… a large one can take a minute.")
    act(() => reportStatus(status()))
    expect(screen.getByTestId("sheet-panel-state").textContent).not.toMatch(/Opening|Calculating/)
  })

  it("shows it is working while opening, saving and while the agent changes the Sheet, in a bar that never moves the layout", () => {
    renderPanel()
    const bar = screen.getByTestId("sheet-panel-progress")
    expect(bar).toHaveAttribute("data-active", "true")
    act(() => reportStatus(status({ phase: "saved", savedVersion: "3" })))
    expect(screen.getByTestId("sheet-panel-progress")).toBe(bar)
    expect(bar).toHaveAttribute("data-active", "false")
    act(() => reportStatus(status({ phase: "saving" })))
    expect(bar).toHaveAttribute("data-active", "true")
    act(() => reportStatus(status({ holder: { kind: "agent", name: "Analyst" }, holderIsMe: false })))
    expect(bar).toHaveAttribute("data-active", "true")
  })

  it("counts a save's seconds, says after ten that a large workbook can take half a minute, and never covers the editor", () => {
    renderPanel()
    act(() => reportStatus(status({ phase: "saving" })))
    const state = () => screen.getByTestId("sheet-panel-state")
    expect(state()).toHaveTextContent(/^Saving…$/)
    act(() => { vi.advanceTimersByTime(4000) })
    expect(state()).toHaveTextContent("Saving… 4 s")
    expect(state().textContent).not.toMatch(/half a minute/)
    act(() => { vi.advanceTimersByTime(6000) })
    expect(state()).toHaveTextContent("Saving… 10 s · A large workbook can take up to half a minute to save.")
    expect(screen.getByTestId("editor")).toBeVisible()
    act(() => reportStatus(status({ phase: "saved", savedVersion: "4" })))
    expect(state()).toHaveTextContent("Saved · version 4")
    act(() => reportStatus(status({ phase: "saving" })))
    expect(state()).toHaveTextContent(/^Saving…$/)
  })

  it("says only the version while the agent holds the lock and its change is not known", () => {
    renderPanel()
    act(() => reportStatus(status({ editing: false, version: "3", holder: { kind: "agent", name: "Analyst" }, holderIsMe: false })))
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Viewing · version 3$/)
    expect(screen.getByTestId("sheet-panel-progress")).toHaveAttribute("data-active", "true")
  })

  it.each([["may not edit", { canEdit: false }], ["can no longer read", { ready: false }], ["is being asked about again", { accessAsked: true }]])("never names the cells to a person who %s", (_, over) => {
    renderPanel()
    act(() => reportStatus(status({ editing: false, version: "3", holder: { kind: "agent", name: "Analyst" } })))
    let end = () => {}
    act(() => { end = noteCraftAgentCall("pg_1", "c1", { tool: "write_range", params: { range: "Sales!B2:D9" }, agentName: "Analyst" }, "ws1") })
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent("Sales!B2:D9")
    act(() => reportStatus(status({ editing: false, version: "3", holder: { kind: "agent", name: "Analyst" }, ...over })))
    expect(screen.getByTestId("sheet-side-panel")).not.toHaveTextContent("Sales")
    act(() => end())
  })

  it("never names the cells in a panel that was only for reading from the start", () => {
    let end = () => {}
    act(() => { end = noteCraftAgentCall("pg_1", "c1", { tool: "write_range", params: { range: "Sales!B2:D9" }, agentName: "Analyst" }, "ws1") })
    renderPanel()
    act(() => reportStatus(status({ canEdit: false, editing: false, version: "3", holder: { kind: "agent", name: "Analyst" } })))
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Viewing · version 3$/)
    expect(screen.getByTestId("sheet-side-panel")).not.toHaveTextContent("Sales")
    act(() => end())
  })

  it("says which cells the agent changes while its call runs", () => {
    renderPanel()
    act(() => reportStatus(status({ editing: false, version: "3", holder: { kind: "agent", name: "Analyst" }, holderIsMe: false })))
    let end = () => {}
    act(() => { end = noteCraftAgentCall("pg_1", "c1", { tool: "write_range", params: { range: "Sales!B2:D9" }, agentName: "Analyst" }, "ws1") })
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent("Analyst is writing cells Sales!B2:D9…")
    act(() => end())
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Viewing · version 3$/)
  })

  it("stays drawn in a closed panel, so its editor can still save, and takes no focus", () => {
    render(<SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden drawn expanded={false} onExpandedChange={() => {}} onClose={() => {}} />)
    const panel = screen.getByTestId("sheet-side-panel")
    expect(panel.hasAttribute("hidden")).toBe(false)
    expect(panel).toHaveAttribute("inert"); expect(panel).toHaveAttribute("aria-hidden", "true")
    expect(Number(panel.style.opacity)).toBeGreaterThan(0); expect(Number(panel.style.opacity)).toBeLessThan(0.002); expect(panel.className).toContain("pointer-events-none absolute inset-0")
    expect(document.activeElement).toBe(document.body)
  })

  it("tells its editor that it left the screen, also when another document covers it in the open panel", () => {
    const panel = (hidden: boolean) => <SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={hidden} drawn expanded={false} onExpandedChange={() => {}} onClose={() => {}} />
    const view = render(panel(false)); expect(editorOnScreen).toBe(true)
    view.rerender(panel(true)); expect(editorOnScreen).toBe(false)
    view.rerender(panel(false)); expect(editorOnScreen).toBe(true)
  })

  it("stays mounted but hidden while another pane is shown", () => {
    render(<SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden expanded={false} onExpandedChange={() => {}} onClose={() => {}} />)
    expect(screen.getByTestId("editor")).toBeTruthy()
    expect(screen.getByTestId("sheet-side-panel").hasAttribute("hidden")).toBe(true)
  })

  it.each([
    [{ phase: "saved", savedVersion: "3" }, "Saved · version 3"], [{ phase: "saving" }, "Saving…"], [{ dirty: true }, "Not saved yet"], [{ dirty: true, notKept: true }, /^Not saved$/],
    [{ phase: "uncertain" }, "Save not confirmed"], [{ editing: false }, "Viewing"], [{ editing: false, version: "7" }, "Viewing · version 7"],
  ])("says whether the work is saved (%#), in one line that keeps its place", (over, text) => {
    renderPanel()
    act(() => reportStatus(status(over)))
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(text)
  })

  it("keeps the state line before the editor answers, so nothing moves when it does", () => {
    renderPanel()
    expect(screen.getByTestId("sheet-panel-state")).toBeInTheDocument()
  })

  it("gives the editor one bar in its header for who edits and the menu, with the way to the Sheet's history", () => {
    renderPanel()
    // One bar above the grid; history and downloads are in the editor's menu there.
    const bar = screen.getByTestId("sheet-panel-bar")
    expect(editorProps.toolbar).toBe(bar)
    expect(bar.closest("header")).not.toBeNull()
    expect(editorProps.historyHref).toContain("pg_1")
    expect(editorProps.placeLease, "no lock row above the grid").toBeUndefined()
  })

  it("names a revision only once it was saved: never while saving or before the answer", () => {
    renderPanel()
    act(() => reportStatus(status({ phase: "saving", savedVersion: "3", version: "3" })))
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent("Saving…")
    expect(screen.getByTestId("sheet-panel-state").textContent).not.toMatch(/version/)
  })

  it("says it waits for the agent after a message let it change the Sheet, until the agent takes it", () => {
    render(<SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} onClose={() => {}} agentPending />)
    act(() => reportStatus(status({ editing: false, version: "3" })))
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent("Waiting for the agent…")
    act(() => reportStatus(status({ editing: false, version: "3", holder: { kind: "agent", name: "Analyst" }, holderIsMe: false })))
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(/^Viewing · version 3$/)
  })

  it("moves the keyboard to the Sheet when it opens from a button, never away from where the person types", () => {
    const opener = document.createElement("button"); document.body.append(opener); opener.focus()
    const first = render(<SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} onClose={() => {}} opener={opener} />)
    expect(document.activeElement).toBe(screen.getByRole("heading", { level: 2 }))
    first.unmount()
    const field = document.createElement("textarea"); document.body.append(field); field.focus()
    render(<SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} onClose={() => {}} opener={opener} />)
    expect(document.activeElement).toBe(field)
    opener.remove(); field.remove()
  })

  it("takes no keyboard without an opener, as when the agent's change opened it", () => {
    const field = document.createElement("textarea"); document.body.append(field); field.focus()
    render(<SheetSidePanel workspaceId="ws1" pageId="pg_1" hidden={false} expanded={false} onExpandedChange={() => {}} onClose={() => {}} opener={null} />)
    expect(document.activeElement).toBe(field)
    field.remove()
  })
})
