import type { ChatAttachment } from "@/lib/crew-files/origins"
import type { ReactNode } from "react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"

// One document takes the place of another: what is said meanwhile, and what becomes of keys typed at nothing. The real
// chat panel, the real viewers and their real leave guards; only the editor's frame is a stand-in, and says how far it is.
const told = vi.hoisted(() => vi.fn())
const hushed = vi.hoisted(() => vi.fn())
/** The notices that are on the screen, each with an id of its own as from sonner. */
const notices = new Set<unknown>()
vi.mock("sonner", () => { const toast = Object.assign(vi.fn(), { info: told, loading: vi.fn(), dismiss: hushed, error: vi.fn(), success: vi.fn(), warning: vi.fn(), message: vi.fn(), custom: vi.fn() }); return { toast, Toaster: () => null } })
vi.mock("../virtual-conversation", () => ({ virtualChatEnabled: () => false, VirtualConversation: ({ footer }: { footer?: ReactNode }) => <>{footer}</> }))
const screenWidth = vi.hoisted(() => ({ narrow: false }))
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => screenWidth.narrow }))
const chat = vi.hoisted(() => ({
  turns: [{ id: "turn", role: "assistant", parts: [], timestamp: new Date() }],
  resendNotRun: vi.fn(), sendMessage: vi.fn(), stopGeneration: vi.fn(), regenerateLastTurn: vi.fn(), editAndResend: vi.fn(),
  loadHistory: vi.fn(), markHistoryUnavailable: vi.fn(), resubscribeSession: vi.fn(), isStreaming: false, connectionStatus: "connected",
}))
vi.mock("@/hooks/use-chat", () => ({ useChat: () => chat }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "user-1" } } }), useSession: () => ({ data: { user: { id: "user-1" } } }) }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-test", loading: false }) }))
/** Where a link goes once the person agreed to leave. */
const router = vi.hoisted(() => ({ push: vi.fn(), replace: vi.fn(), prefetch: vi.fn(), back: vi.fn(), forward: vi.fn(), refresh: vi.fn() }))
vi.mock("next/navigation", () => ({ useRouter: () => router, useSearchParams: () => new URLSearchParams(), usePathname: () => "/" }))
/** What the Sheets are called; one that is missing has no name. */
const names = vi.hoisted(() => ({ of: {} as Record<string, string | undefined> }))
vi.mock("@/hooks/use-pages", async original => ({ ...await original<typeof import("@/hooks/use-pages")>(), usePage: (_ws: string, slug: string) => ({
  page: slug.startsWith("@gone_") ? null : slug.startsWith("@word_") ? { id: slug.slice(1), name: slug.slice(1) in names.of ? names.of[slug.slice(1)] : "Brief", nativeCraftApplication: "wordcraft" } : { id: slug.slice(1), name: names.of[slug.slice(1)], artifactKind: "sheet" }, loading: false, notFound: slug.startsWith("@gone_") }) }))
vi.mock("../right-rail", () => ({ RightRail: () => null }))
vi.mock("../right-drawer", () => ({ RightDrawer: ({ children }: { children: ReactNode }) => children }))
vi.mock("../right-panel", () => ({ RightPanel: () => null }))
vi.mock("../artifact/artifact-pane", () => ({ ArtifactPane: () => null }))
vi.mock("../composer/chat-composer", () => ({ ChatComposer: () => null }))
vi.mock("../turn-renderer", () => ({ TurnRenderer: () => null }))
vi.mock("../v5/v5-chat-panel-surface", async () => {
  const { useSheetPanel } = await import("../artifact-context/sheet/sheet-panel-context")
  const { AGENT_LINKS: { a: AgentLink } } = await import("../links/agent-link")
  const file = (id: string, filename: string): ChatAttachment => ({ id, chatId: "sess-1", filename, size: 10, contentType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", createdAt: "", storage: "output", path: `attachments/${id}` })
  return { V5ChatPanelSurface: ({ onOpenDocument, rightPanel }: { onOpenDocument: (att: ChatAttachment) => void; rightPanel: ReactNode }) => {
    const panel = useSheetPanel()
    return <>{panel?.openDocument && panel.realtimeFiles && <>
      <input aria-label="Message" /><div role="menu"><button role="menuitem">Menu item</button></div>
      <button onClick={() => panel.open("sheet_1")}>Open Sheet</button>
      <button onClick={() => panel.open("sheet_2")}>Open other Sheet</button>
      <button onClick={() => onOpenDocument(file("att-3", "Budget.xlsx"))}>Open chat Sheet</button>
      <button onClick={() => onOpenDocument(file("att-4", "Photo.png"))}>Open picture</button>
      <button onClick={() => panel.openDocument?.("word_1")}>Open Word</button>
      <button onClick={() => panel.openDocument?.("word_2")}>Open other Word</button>
      {["/artifacts/@sheet_2", "/artifacts/@word_2", "/artifacts/@page_1", "/artifacts/@unread_1", "/artifacts/@gone_1", "/routines"].map(to => <AgentLink key={to} href={to}>{to}</AgentLink>)}
    </>}{rightPanel}</>
  } }
})
// The real region, which opens the panel for a document that comes; only the panel it draws is a stand-in.
vi.mock("../v5/panel/v5-right-panel", () => ({ V5RightPanel: ({ openDocument }: { openDocument?: { content?: ReactNode } | null }) => <div data-v5-document-host="">{openDocument?.content}<input aria-label="Find in the panel" /><div role="menu"><span>Panel menu</span></div></div> }))
vi.mock("../v5/panel/use-panel-layout", () => ({ useV5PanelLayout: () => "desktop" }))
vi.mock("@/hooks/use-documents-availability", () => ({ useDocumentsAvailability: () => ({ gridcraftWorkbook: true, wordcraftNative: true }) }))
vi.mock("@/lib/crew-files/chat-document", async original => ({ ...await original<typeof import("@/lib/crew-files/chat-document")>(), openChatDocument: async () => { lookup.asked++; await lookup.wait; return { pageId: "sheet_3" } } }))
/** Word opens to be read first; `version`: what was read is on screen. */
const reading = vi.hoisted(() => ({ on: false, version: (_: string) => {} }))
vi.mock("@/components/features/crew-files/readable-document", () => ({ hasReadableView: (app: string) => reading.on && app === "wordcraft",
  ReadableDocument: ({ onVersion }: { onVersion: (version: string) => void }) => { reading.version = onVersion; return <p>Read only</p> } }))
/** The server still looks up the page of a chat file. */
const lookup = vi.hoisted(() => ({ asked: 0, wait: undefined as Promise<void> | undefined }))
const confirmLeave = vi.hoisted(() => vi.fn())
vi.mock("../artifact-context/sheet/confirm-unsaved-sheet", async original => ({ ...await original<typeof import("../artifact-context/sheet/confirm-unsaved-sheet")>(), confirmLeaveUnsavedSheet: confirmLeave }))

type Outcome = { state: "released" } | { state: "unsaved"; reason: string }
const editors = vi.hoisted(() => ({ made: 0, /** Opened without a change in it. */ clean: false, /** Opened only to read. */ readOnly: false, /** Without a leave routine, as while it still loads. */ mute: false, /** Each time an editor was asked to save and leave. */ leaves: [] as { page: string; finish: (outcome: unknown) => void }[], /** The pages that were given the keyboard. */ typing: [] as string[],
  /** Pages that say nothing by themselves yet, and how to say it for them. */ slow: new Set<string>(), report: {} as Record<string, (status: object) => void>, answer: {} as Record<string, (state: string) => void> }))
vi.mock("@/components/features/artifacts-library/native-editor", async () => {
  const { useEffect, useRef, useState } = await import("react")
  const { DocumentLeaveGuard } = await import("@/components/features/pages/document-leave-guard")
  type Ref = { current: unknown }
  type Props = { pageId: string; leaveRef?: Ref; prepareLeaveRef?: Ref; onStatus?: (status: unknown) => void; onAvailability?: (state: string) => void; onStayed?: () => void; onAsk?: (unconfirmed: boolean) => Promise<boolean | null> }
  function Editor({ pageId, leaveRef, prepareLeaveRef, onStatus, onAvailability }: Props) {
    const [instance] = useState(() => ++editors.made), pending = useRef<Promise<Outcome> | null>(null), phase = useRef("saved")
    useEffect(() => {
      const readOnly = editors.readOnly
      const report = (now: string) => { phase.current = now; onStatus?.({ ready: true, canEdit: !readOnly, editing: !readOnly, dirty: now !== "saved", phase: now, holder: null, holderIsMe: true, openProposals: 0, recoveredDrafts: 0, version: "3" }) }
      editors.answer[pageId] = state => onAvailability?.(state)
      editors.report[pageId] = status => onStatus?.({ canEdit: true, editing: false, dirty: false, holder: null, holderIsMe: true, openProposals: 0, recoveredDrafts: 0, version: "3", ...status })
      if (editors.slow.has(pageId)) editors.report[pageId]({ ready: false, opening: true, canEdit: false })
      else report(editors.clean ? "saved" : "draft")
      // As the host: one leave at a time, whoever asks for it.
      const leave = () => pending.current ??= new Promise<Outcome>(resolve => {
        report("saving")
        editors.leaves.push({ page: pageId, finish: outcome => { pending.current = null; report((outcome as Outcome).state === "released" ? "saved" : "draft"); resolve(outcome as Outcome) } })
      })
      const savePhase = () => phase.current, focusEditor = () => { editors.typing.push(pageId); return "document" as const }
      if (prepareLeaveRef) prepareLeaveRef.current = Object.assign(async () => (await leave()).state === "released", { savePhase, focusEditor })
      if (leaveRef && !editors.mute) leaveRef.current = Object.assign(leave, { savePhase, focusEditor })
      return () => { if (prepareLeaveRef) prepareLeaveRef.current = null; if (leaveRef) leaveRef.current = null }
    }, []) // eslint-disable-line react-hooks/exhaustive-deps -- one opening
    return <div data-craft-surface="" data-testid="editor" data-page={pageId} data-instance={instance} tabIndex={-1} />
  }
  return { ArtifactNativeEditor: (props: Props) => <DocumentLeaveGuard leaveRef={props.leaveRef as never} off={Boolean(props.prepareLeaveRef)} onStayed={props.onStayed} onAsk={props.onAsk}>{guard =>
    <Editor {...props} leaveRef={guard.leaveRef} onStatus={status => { guard.onStatus(status as never); props.onStatus?.(status) }} />}</DocumentLeaveGuard> }
})

import { CLICK_A_CELL, HANDOVER_LOST, HANDOVER_PAUSED, refuseKey } from "@/components/features/pages/document-handover"
import { TYPING_PAUSED } from "@/components/features/pages/ask-editor-to-leave"
import { useDrawerStore } from "@/stores/drawer-store"
import { useV5PanelMemory } from "../v5/panel/panel-store"
import { ChatPanel } from "../chat-panel"
import { installMemoryStorage } from "../artifact-context/sheet/__tests__/memory-storage"

installMemoryStorage()
const json = (value: unknown) => new Response(JSON.stringify(value), { status: 200, headers: { "content-type": "application/json" } })
beforeEach(() => {
  names.of = { sheet_1: "Budget 2026", sheet_2: "Plan", sheet_3: "Budget page" }
  notices.clear(); told.mockReset().mockImplementation(() => { const id = `lost-${told.mock.calls.length}`; notices.add(id); return id }); hushed.mockReset().mockImplementation(id => { notices.delete(id) }); editors.slow.clear(); reading.on = false; editors.report = {}
  editors.made = 0; editors.leaves.length = 0; editors.typing.length = 0; lookup.wait = undefined; lookup.asked = 0; editors.clean = false; editors.readOnly = false; editors.mute = false; screenWidth.narrow = false
  confirmLeave.mockReset().mockResolvedValue(false)
  useV5PanelMemory.setState({ sessions: {} })
  useDrawerStore.setState({ open: true, activeTab: "artifacts" })
  sessionStorage.clear()
  global.fetch = vi.fn((input: RequestInfo | URL) => {
    const path = String(input)
    return Promise.resolve(json(path.includes("/craft/agent-access") ? { allowed: true, max_sheets: 1 } : path.includes("/artifact-refs") ? { refs: [] } : path.includes("/execution-profile") ? { mode: "trusted" }
      : path.includes("/messages") ? { messages: [] } : path.includes("/participants") ? { participants: [] } : {}))
  }) as typeof fetch
})
// A press ends the way back to typing, which would go on into the next test.
afterEach(() => { fireEvent.pointerDown(document.body); cleanup() })

const PAGES: Record<string, string> = { "Sheet": "sheet_1", "other Sheet": "sheet_2", "chat Sheet": "sheet_3", "Word": "word_1", "other Word": "word_2" }
const press = (name: string) => fireEvent.click(screen.getByText(`Open ${name}`))
const shown = () => screen.queryAllByTestId("editor").map(editor => editor.dataset.page)
const settle = () => act(async () => { await new Promise(resolve => setTimeout(resolve, 120)) })
const panel = (sessionId = "sess-1") => <ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId={sessionId} askForms={null} sessionKind="direct" />
const line = () => screen.queryByTestId("document-handover")?.textContent ?? ""
const longer = () => act(async () => { await new Promise(resolve => setTimeout(resolve, 450)) })
const released: Outcome = { state: "released" }, refused: Outcome = { state: "unsaved", reason: "local-only" }
const finishLast = async (outcome: Outcome) => { await act(async () => editors.leaves.at(-1)!.finish(outcome)); await settle() }
const says = async (page: string, status: object) => { await act(async () => editors.report[page](status)); await settle() }
const OPEN = { ready: true, editing: true, phase: "saved" }
/** Every element that a screen reader reads out by itself, with what it says now. */
const spoken = () => [...document.querySelectorAll("[role=status],[aria-live]")].filter(at => at.getAttribute("aria-live") !== "off" && !at.closest("[aria-hidden=true],[inert]")).map(at => at.textContent ?? "").filter(text => /paused|Opening/.test(text))
/** Opens the first document, then asks for the second one, which does not open by itself. */
async function moving(first: string, second: string) {
  const view = render(panel())
  await screen.findByText(`Open ${first}`)
  press(first)
  await waitFor(() => expect(shown()).toEqual([PAGES[first]]))
  await settle()
  editors.slow.add(PAGES[second])
  const card = screen.getByText(`Open ${second}`)
  card.focus(); fireEvent.click(card)
  if (!(first === "Sheet" && second === "Word")) await waitFor(() => expect(editors.leaves).toHaveLength(1))
  await settle()
  return { view, card }
}
/** The first one is closed by the person, and while it saves the second one is opened. */
async function closing2(first: string, second: string) {
  render(panel()); await screen.findByText(`Open ${first}`)
  press(first); await waitFor(() => expect(shown()).toEqual([PAGES[first]])); await settle()
  fireEvent.click(screen.getByRole("button", { name: first === "Word" ? "Close document" : "Close Sheet" }))
  await waitFor(() => expect(editors.leaves).toHaveLength(1))
  editors.slow.add(PAGES[second])
  const card = screen.getByText(`Open ${second}`); card.focus(); fireEvent.click(card); await settle()
  return card
}
const WAYS = [["Word", "Sheet"], ["Word", "other Word"], ["Word", "chat Sheet"], ["Sheet", "other Sheet"], ["Sheet", "chat Sheet"], ["Sheet", "Word"]] as const
const over = (first: string, second: string) => first === "Sheet" && second === "Word"

describe.each(WAYS)("%s gives way to %s", (first, second) => {
  it("one line says that typing is paused, from the lock until the next one shows its own state", async () => {
    await moving(first, second)
    if (!over(first, second)) {
      if (first === "Word" ) expect(line(), "the first one can still be typed in").toBe("")
      await says(PAGES[first], { ready: true, editing: true, dirty: true, phase: "saving", typingPaused: true })
      await longer()
      expect(line()).toBe(HANDOVER_PAUSED)
      // Given back a moment before it closes, as Word does.
      await says(PAGES[first], { ready: true, editing: false, phase: "saved" })
      expect(line(), "no gap before it closes").toBe(HANDOVER_PAUSED)
      await finishLast(released)
    } else await longer()
    await waitFor(() => expect(shown()).toContain(PAGES[second]))
    await longer()
    expect(line()).toBe(HANDOVER_PAUSED)
    expect(screen.getByTestId("document-handover")).not.toHaveClass("sr-only")
    expect(spoken(), "said once").toEqual([HANDOVER_PAUSED])
    await says(PAGES[second], OPEN)
    expect(line()).toBe(""); expect(spoken()).toEqual([]); expect(told).not.toHaveBeenCalled()
  })
  it("a quick opening shows no line, but a key typed at the card is told of once", async () => {
    const { card } = await moving(first, second)
    fireEvent.keyDown(card, { key: "a" }); fireEvent.keyDown(card, { key: "b" })
    if (!over(first, second)) await finishLast(released)
    await waitFor(() => expect(shown()).toContain(PAGES[second]))
    expect(line()).toBe(""); expect(told, "not before it can be typed in").not.toHaveBeenCalled()
    await says(PAGES[second], OPEN)
    expect(told).toHaveBeenCalledOnce(); expect(told.mock.calls[0][0]).toContain(HANDOVER_LOST)
    fireEvent.keyDown(document.body, { key: "c" }); await settle()
    expect(told, "nothing is watched afterwards").toHaveBeenCalledOnce()
  })
  it("the next one cannot be opened: the line goes, and a key typed is told of", async () => {
    await moving(first, second)
    if (!over(first, second)) await finishLast(released)
    await waitFor(() => expect(shown()).toContain(PAGES[second]))
    await longer()
    fireEvent.keyDown(document.body, { key: "a" })
    await says(PAGES[second], { ready: false })
    expect(line()).toBe(""); expect(told).toHaveBeenCalledOnce()
  })
})

describe("a change of documents ends", () => {
  it("when the person stays, and tells of a key typed at the card once", async () => {
    const { card } = await moving("Word", "Sheet")
    fireEvent.keyDown(card, { key: "a" })
    await says("word_1", { ready: true, editing: true, dirty: true, phase: "saving", typingPaused: true }); await longer()
    expect(line()).toBe(HANDOVER_PAUSED)
    await finishLast(refused)
    await waitFor(() => expect(confirmLeave).toHaveBeenCalledOnce()); await settle()
    expect(shown()).toEqual(["word_1"]); expect(line()).toBe(""); expect(told).toHaveBeenCalledOnce()
  })
  it("when the panel is closed", async () => {
    const { card } = await moving("Word", "Sheet")
    fireEvent.keyDown(card, { key: "a" })
    await says("word_1", { ready: true, editing: true, dirty: true, phase: "saving", typingPaused: true }); await longer()
    act(() => useDrawerStore.getState().setOpen(false)); await settle()
    expect(line()).toBe(""); expect(told).toHaveBeenCalledOnce()
    await finishLast(released); act(() => useDrawerStore.getState().setOpen(true)); await longer()
    expect(line()).toBe(""); expect(told).toHaveBeenCalledOnce()
  })
  it("when the panel is closed while the next one opens, and typing on the page is watched no more", async () => {
    await moving("Word", "Sheet")
    await finishLast(released)
    await waitFor(() => expect(shown()).toEqual(["sheet_1"])); await longer()
    act(() => useDrawerStore.getState().setOpen(false)); await settle()
    expect(line()).toBe("")
    fireEvent.keyDown(document.body, { key: "a" }); await says("sheet_1", OPEN)
    expect(told).not.toHaveBeenCalled()
  })
  it("when the person goes to another chat, where nothing of it is told", async () => {
    const { view, card } = await moving("Word", "Sheet")
    await finishLast(released)
    await waitFor(() => expect(shown()).toEqual(["sheet_1"])); await longer()
    fireEvent.keyDown(card, { key: "a" })
    view.rerender(panel("sess-2")); await longer()
    expect(line()).toBe(""); expect(told).not.toHaveBeenCalled()
  })
  it.each([["Word", "Sheet"], ["Sheet", "Word"]])("when no editor comes for the next one (%s, then %s)", async (first, second) => {
    await moving(first, second)
    if (first === "Word") await finishLast(released)
    await waitFor(() => expect(shown()).toContain(PAGES[second])); await longer()
    expect(line()).toBe(HANDOVER_PAUSED)
    await act(async () => editors.answer[PAGES[second]]("failed")); await settle()
    expect(line()).toBe("")
  })
  it("when a Word document that opens to be read has been read", async () => {
    reading.on = true
    render(panel()); await screen.findByText("Open Sheet")
    press("Sheet"); await waitFor(() => expect(shown()).toEqual(["sheet_1"])); await settle()
    press("Word"); await screen.findByText("Read only"); await longer()
    expect(line()).toBe(HANDOVER_PAUSED)
    await act(async () => reading.version("4")); await settle()
    expect(line()).toBe("")
  })
  it.each(["another chat", "nowhere"])("as the next one opens, and the person goes to %s before it was told", async to => {
    const { view, card } = await moving("Word", "Sheet")
    await finishLast(released)
    await waitFor(() => expect(shown()).toEqual(["sheet_1"]))
    fireEvent.keyDown(card, { key: "a" }); await settle()
    vi.useFakeTimers()
    try {
      act(() => editors.report.sheet_1(OPEN))
      if (to === "nowhere") view.unmount(); else view.rerender(panel("sess-2"))
      act(() => { vi.advanceTimersByTime(1_000) })
    } finally { vi.useRealTimers() }
    await settle(); expect(told).not.toHaveBeenCalled()
  })
  it.each(["another chat", "nowhere"])("and what was told goes when the person goes to %s", async to => {
    const { view, card } = await moving("Word", "Sheet")
    await finishLast(released)
    await waitFor(() => expect(shown()).toEqual(["sheet_1"]))
    fireEvent.keyDown(card, { key: "a" }); await says("sheet_1", OPEN)
    expect(told).toHaveBeenCalledOnce(); expect(notices.size).toBe(1)
    if (to === "nowhere") view.unmount(); else view.rerender(panel("sess-2"))
    await settle()
    expect(hushed.mock.calls.filter(([id]) => id === "lost-1")).toHaveLength(1)
    expect(told).toHaveBeenCalledOnce()
    expect(notices.size).toBe(0)
  })
  it("with a second move over before the first loss was told, and the person goes to another chat", async () => {
    const { view, card } = await moving("Word", "Sheet")
    await finishLast(released)
    await waitFor(() => expect(shown()).toEqual(["sheet_1"]))
    fireEvent.keyDown(card, { key: "a" }); await settle()
    vi.useFakeTimers()
    try {
      act(() => editors.report.sheet_1(OPEN))
      press("Word"); await act(async () => {})
      expect(shown()).toContain("word_1")
      act(() => editors.report.word_1(OPEN))
      view.rerender(panel("sess-2"))
      act(() => { vi.advanceTimersByTime(1_000) })
    } finally { vi.useRealTimers() }
    await settle(); expect(told).not.toHaveBeenCalled()
  })
  it.each(["another chat", "nowhere"])("after two losses each was told, one notice at a time, and none stays when the person goes to %s", async to => {
    const { view, card } = await moving("Word", "other Word")
    await finishLast(released)
    await waitFor(() => expect(shown()).toEqual(["word_2"]))
    fireEvent.keyDown(card, { key: "a" }); await says("word_2", OPEN)
    expect([...notices]).toEqual(["lost-1"])
    editors.slow.add("sheet_2"); const next = screen.getByText("Open other Sheet"); next.focus(); fireEvent.click(next); await settle()
    await finishLast(released)
    await waitFor(() => expect(shown()).toEqual(["sheet_2"])); next.focus()
    fireEvent.keyDown(next, { key: "b" }); await says("sheet_2", OPEN)
    expect(told).toHaveBeenCalledTimes(2); expect([...notices]).toEqual(["lost-2"])
    if (to === "nowhere") view.unmount(); else view.rerender(panel("sess-2"))
    await settle(); expect(notices.size).toBe(0); expect(told).toHaveBeenCalledTimes(2)
  })
  it("only once Word is there, however the Sheet that was left under it goes on: what was typed for over a second is told of once", async () => {
    // As with a Restore in the Sheet, which is locked, opens again and saves while Word is already asked for.
    render(panel()); await screen.findByText("Open Sheet")
    press("Sheet"); await waitFor(() => expect(shown()).toEqual(["sheet_1"])); await settle()
    await says("sheet_1", { ready: true, editing: true, dirty: true, phase: "saving", typingPaused: true })
    editors.slow.add("word_1")
    const card = screen.getByText("Open Word"); card.focus(); fireEvent.click(card)
    await waitFor(() => expect(shown()).toContain("word_1")); await longer()
    expect(line()).toBe(HANDOVER_PAUSED)
    for (const status of [{ ready: false, opening: true }, { ready: true, editing: false, phase: "saving" }, OPEN]) {
      fireEvent.keyDown(card, { key: "a" })
      await says("sheet_1", status); await longer()
      expect(line(), "the Sheet is not the one that is waited for").toBe(HANDOVER_PAUSED); expect(told).not.toHaveBeenCalled()
    }
    expect(spoken()).toEqual([HANDOVER_PAUSED])
    await says("word_1", { ready: true, editing: false, phase: "saved" })
    expect(line()).toBe(""); expect(told).toHaveBeenCalledOnce(); expect(told.mock.calls[0][0]).toContain(HANDOVER_LOST)
  })
  it("for a Sheet that was open under Word all along, as soon as it is in sight", async () => {
    render(panel()); await screen.findByText("Open Sheet")
    press("Sheet"); await waitFor(() => expect(shown()).toEqual(["sheet_1"])); await settle()
    press("Word"); await waitFor(() => expect(shown()).toContain("word_1")); await settle()
    press("Sheet"); await waitFor(() => expect(editors.leaves.at(-1)?.page).toBe("word_1"))
    await says("word_1", { ready: true, editing: true, dirty: true, phase: "saving", typingPaused: true }); await longer()
    expect(line(), "the covered Sheet is ready, but not in sight").toBe(HANDOVER_PAUSED)
    await finishLast(released)
    await waitFor(() => expect(shown()).toEqual(["sheet_1"]))
    expect(line()).toBe("")
  })
})

describe("the next document is changed again before it opened", () => {
  it.each([["opens", OPEN], ["fails", { ready: false }]])("another one after it: the one passed over %s late and ends nothing", async (_, late) => {
    await moving("Word", "other Word")
    await finishLast(released)
    await waitFor(() => expect(shown()).toEqual(["word_2"])); await longer()
    const passedOver = editors.report.word_2
    fireEvent.keyDown(document.body, { key: "a" })
    editors.slow.add("sheet_2"); press("other Sheet"); await settle()
    if (editors.leaves.length > 1) await finishLast(released)
    await waitFor(() => expect(shown()).toEqual(["sheet_2"])); await longer()
    await act(async () => passedOver(late)); await settle()
    expect(line()).toBe(HANDOVER_PAUSED); expect(told).not.toHaveBeenCalled()
    await says("sheet_2", OPEN)
    expect(line()).toBe(""); expect(told, "once for the whole way").toHaveBeenCalledOnce()
  })
  it.each([["other Sheet", "sheet_2"], ["Word", "word_1"], ["chat Sheet", "sheet_3"]])("a key typed only at the card of the last one is told of once (%s)", async (last, page) => {
    const { card } = await moving("Word", "other Word")
    await finishLast(released)
    await waitFor(() => expect(shown()).toEqual(["word_2"])); await longer()
    editors.slow.add(page)
    const next = screen.getByText(`Open ${last}`)
    next.focus(); fireEvent.click(next); await settle()
    if (editors.leaves.length > 1) await finishLast(released)
    await waitFor(() => expect(shown()).toEqual([page])); next.focus()
    fireEvent.keyDown(next, { key: "ř" }); fireEvent.keyDown(next, { key: "ř" })
    await says(page, OPEN)
    expect(told).toHaveBeenCalledOnce(); expect(card).toBeInTheDocument()
  })
  it("a key typed at the card before is still told of after another one was pressed", async () => {
    const { card } = await moving("Word", "other Word")
    fireEvent.keyDown(card, { key: "a" })
    editors.slow.add("sheet_2"); const next = screen.getByText("Open other Sheet"); next.focus(); fireEvent.click(next)
    await finishLast(released)
    await waitFor(() => expect(shown()).toEqual(["sheet_2"]))
    await says("sheet_2", OPEN)
    expect(told).toHaveBeenCalledOnce()
  })
  it("typing at a button pressed for something else is none of it, also while one Sheet waits for another to close", async () => {
    await closing2("Sheet", "other Sheet")
    screen.getByText("Menu item").focus()
    await finishLast(released)
    await waitFor(() => expect(shown()).toEqual(["sheet_2"]))
    fireEvent.keyDown(screen.getByText("Open Word"), { key: "a" }); await says("sheet_2", OPEN)
    expect(told).not.toHaveBeenCalled()
  })
  it("a Sheet that waited for the closing one still knows the card it was opened with", async () => {
    const card = await closing2("Sheet", "other Sheet")
    screen.getByText("Open Word").focus()
    await finishLast(released)
    await waitFor(() => expect(shown()).toEqual(["sheet_2"]))
    fireEvent.keyDown(card, { key: "a" }); await says("sheet_2", OPEN)
    expect(told).toHaveBeenCalledOnce()
  })
  it.each([["opens", OPEN], ["fails", { ready: false }]])("back to the first one: the one passed over %s late and ends nothing", async (_, late) => {
    await moving("Word", "other Word")
    await finishLast(released)
    await waitFor(() => expect(shown()).toEqual(["word_2"])); await longer()
    const passedOver = editors.report.word_2
    editors.slow.add("word_1"); press("Word"); await settle()
    if (editors.leaves.length > 1) await finishLast(released)
    await waitFor(() => expect(shown()).toEqual(["word_1"])); await longer()
    await act(async () => passedOver(late)); await settle()
    expect(line(), "the first one opens anew").toBe(HANDOVER_PAUSED)
    await says("word_1", OPEN)
    expect(line()).toBe("")
  })
})

describe("what counts as typed at nothing", () => {
  async function gap() {
    const { card } = await moving("Word", "Sheet")
    await finishLast(released)
    await waitFor(() => expect(shown()).toEqual(["sheet_1"])); await settle()
    return { card, heading: screen.getByRole("heading", { name: "Budget 2026" }) }
  }
  const arrives = () => says("sheet_1", OPEN)
  // The stand-in browser takes Alt for AltGr and knows no text of a composition: said here as a real one says it.
  const withAlt = (at: Element, key: string, altGraph: boolean) => {
    const event = new KeyboardEvent("keydown", { key, ctrlKey: altGraph, altKey: true, bubbles: true, cancelable: true })
    Object.defineProperty(event, "getModifierState", { value: (name: string) => altGraph && name === "AltGraph" }); fireEvent(at, event)
  }
  const composed = (at: Element, data: string) => { const event = new Event("compositionend", { bubbles: true }); Object.defineProperty(event, "data", { value: data }); fireEvent(at, event) }
  it.each<[string, (at: { card: Element; heading: Element }) => void]>([
    ["a letter on the heading", ({ heading }) => fireEvent.keyDown(heading, { key: "ř" })],
    ["a letter on the page", () => fireEvent.keyDown(document.body, { key: "5" })],
    ["a character written with AltGr", ({ heading }) => withAlt(heading, "@", true)],
    ["a finished composition", ({ heading }) => { fireEvent.keyDown(heading, { key: "Dead" }); composed(heading, "é") }],
    ["a letter in the empty place of the document", () => fireEvent.keyDown(screen.getByTestId("editor"), { key: "a" })],
  ])("%s is told of", async (_, type) => {
    type(await gap()); await arrives()
    expect(told).toHaveBeenCalledOnce()
  })
  it.each<[string, (at: { card: Element; heading: Element }) => void]>([
    ["a shortcut", ({ heading }) => { fireEvent.keyDown(heading, { key: "k", metaKey: true }); fireEvent.keyDown(heading, { key: "k", ctrlKey: true }); withAlt(heading, "k", false) }],
    ["moving with the keyboard", ({ heading, card }) => { for (const key of [" ", "Tab", "ArrowDown", "Enter", "PageDown", "Escape"]) { fireEvent.keyDown(heading, { key }); fireEvent.keyDown(card, { key }) } }],
    ["a dead key alone", ({ heading }) => fireEvent.keyDown(heading, { key: "Dead" })],
    ["a composition called off", ({ heading }) => { fireEvent.keyDown(heading, { key: "Dead" }); fireEvent.keyDown(heading, { key: "e", isComposing: true }); composed(heading, "") }],
    ["a letter written into the message", () => fireEvent.keyDown(screen.getByLabelText("Message"), { key: "a" })],
    ["a letter written into a field of the panel", () => fireEvent.keyDown(screen.getByLabelText("Find in the panel"), { key: "a" })],
    ["a letter in a menu of the panel", () => fireEvent.keyDown(screen.getByText("Panel menu"), { key: "a" })],
    ["a letter in a menu", () => fireEvent.keyDown(screen.getByText("Menu item"), { key: "a" })],
    ["a letter on a button of the panel", () => fireEvent.keyDown(screen.getByRole("button", { name: "Close Sheet" }), { key: "a" })],
    ["a letter that the page used", ({ heading }) => { const use = (event: Event) => event.preventDefault(); document.addEventListener("keydown", use); try { fireEvent.keyDown(heading, { key: "j" }) } finally { document.removeEventListener("keydown", use) } }],
    ["a shortcut that the page used in the place of the document", () => { const use = (event: Event) => event.preventDefault(); document.addEventListener("keydown", use); try { fireEvent.keyDown(screen.getByTestId("editor"), { key: "j" }) } finally { document.removeEventListener("keydown", use) } }],
    ["a key held down since before", ({ heading }) => fireEvent.keyDown(heading, { key: "a", repeat: true })],
  ])("%s is not", async (_, type) => {
    type(await gap()); await arrives()
    expect(told).not.toHaveBeenCalled()
  })
  it("a key is neither stopped nor does it move the keyboard", async () => {
    const { heading } = await gap() as { heading: HTMLElement }
    heading.focus()
    expect(fireEvent.keyDown(heading, { key: "a" }), "not prevented").toBe(true)
    expect(heading).toHaveFocus()
  })
  it("a key the locked editor took note of is told of by the editor when the person stays, and here when it is gone", async () => {
    // As the editor does for its own place.
    const take = (event: KeyboardEvent) => { if ((event.target as Element).matches("[data-page=word_1]")) refuseKey(event) }
    window.addEventListener("keydown", take, true)
    try {
      await moving("Word", "Sheet")
      fireEvent.keyDown(screen.getByTestId("editor"), { key: "a" })
      await finishLast(refused); await waitFor(() => expect(confirmLeave).toHaveBeenCalledOnce()); await settle()
      expect(told, "the editor tells of it").not.toHaveBeenCalled()
      press("Sheet"); await waitFor(() => expect(editors.leaves).toHaveLength(2)); await settle()
      fireEvent.keyDown(screen.getByTestId("editor"), { key: "a" })
      await finishLast(released); await waitFor(() => expect(shown()).toEqual(["sheet_1"]))
      await arrives()
      expect(told).toHaveBeenCalledOnce()
    } finally { window.removeEventListener("keydown", take, true) }
  })
  it("with the keyboard on the heading of a Sheet, it says to click a cell, until the keyboard goes elsewhere", async () => {
    const { heading } = await gap() as { heading: HTMLElement }
    heading.focus(); await arrives()
    expect(screen.getByTestId("document-handover-hint")).toHaveTextContent(CLICK_A_CELL)
    act(() => heading.blur())
    expect(screen.queryByTestId("document-handover-hint")).toBeNull()
  })
  it("says nothing of a cell in a Sheet that is only read", async () => {
    const { heading } = await gap() as { heading: HTMLElement }
    heading.focus(); await says("sheet_1", { ready: true, canEdit: false })
    expect(screen.queryByTestId("document-handover-hint")).toBeNull()
  })
  it("the locked document's own words are left to the one line", async () => {
    await moving("Sheet", "other Sheet")
    await says("sheet_1", { ready: true, editing: true, dirty: true, phase: "saving", typingPaused: true })
    expect(screen.getByTestId("sheet-panel-state")).toHaveTextContent(TYPING_PAUSED)
    expect(spoken()).toEqual([])
    await longer(); expect(spoken()).toEqual([HANDOVER_PAUSED])
  })
})
