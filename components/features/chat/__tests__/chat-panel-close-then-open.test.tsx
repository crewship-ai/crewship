import type { ChatAttachment } from "@/lib/crew-files/origins"
import type { ReactNode } from "react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"

// One document closes and saves while the person opens another. The real chat panel, the real Sheet panel, the real
// document viewer and their real leave guards: only the editor's frame is a stand-in. With a stand-in for the Sheet
// panel nothing guarded the way out, and the next document that never opened went unseen.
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
vi.mock("../v5/panel/v5-right-panel", () => ({ V5RightPanel: ({ openDocument }: { openDocument?: { content?: ReactNode } | null }) => <div data-v5-document-host="">{openDocument?.content}</div> }))
vi.mock("../v5/panel/use-panel-layout", () => ({ useV5PanelLayout: () => "desktop" }))
vi.mock("@/hooks/use-documents-availability", () => ({ useDocumentsAvailability: () => ({ gridcraftWorkbook: true, wordcraftNative: true }) }))
vi.mock("@/lib/crew-files/chat-document", async original => ({ ...await original<typeof import("@/lib/crew-files/chat-document")>(), openChatDocument: async () => { lookup.asked++; await lookup.wait; return { pageId: "sheet_3" } } }))
vi.mock("@/components/features/crew-files/readable-document", () => ({ hasReadableView: () => false }))
/** The server still looks up the page of a chat file. */
const lookup = vi.hoisted(() => ({ asked: 0, wait: undefined as Promise<void> | undefined }))
const confirmLeave = vi.hoisted(() => vi.fn())
vi.mock("../artifact-context/sheet/confirm-unsaved-sheet", async original => ({ ...await original<typeof import("../artifact-context/sheet/confirm-unsaved-sheet")>(), confirmLeaveUnsavedSheet: confirmLeave }))

type Outcome = { state: "released" } | { state: "unsaved"; reason: string }
const editors = vi.hoisted(() => ({ made: 0, /** Opened without a change in it. */ clean: false, /** Opened only to read. */ readOnly: false, /** Without a leave routine, as while it still loads. */ mute: false, /** Each time an editor was asked to save and leave. */ leaves: [] as { page: string; finish: (outcome: unknown) => void }[], /** The pages that were given the keyboard. */ typing: [] as string[] }))
vi.mock("@/components/features/artifacts-library/native-editor", async () => {
  const { useEffect, useRef, useState } = await import("react")
  const { DocumentLeaveGuard } = await import("@/components/features/pages/document-leave-guard")
  type Ref = { current: unknown }
  type Props = { pageId: string; leaveRef?: Ref; prepareLeaveRef?: Ref; onStatus?: (status: unknown) => void; onStayed?: () => void; onAsk?: (unconfirmed: boolean) => Promise<boolean | null> }
  function Editor({ pageId, leaveRef, prepareLeaveRef, onStatus }: Props) {
    const [instance] = useState(() => ++editors.made), pending = useRef<Promise<Outcome> | null>(null), phase = useRef("saved")
    useEffect(() => {
      const readOnly = editors.readOnly
      const report = (now: string) => { phase.current = now; onStatus?.({ ready: true, canEdit: !readOnly, editing: !readOnly, dirty: now !== "saved", phase: now, holder: null, holderIsMe: true, openProposals: 0, recoveredDrafts: 0, version: "3" }) }
      report(editors.clean ? "saved" : "draft")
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
    return <p data-testid="editor" data-page={pageId} data-instance={instance} />
  }
  return { ArtifactNativeEditor: (props: Props) => <DocumentLeaveGuard leaveRef={props.leaveRef as never} off={Boolean(props.prepareLeaveRef)} onStayed={props.onStayed} onAsk={props.onAsk}>{guard =>
    <Editor {...props} leaveRef={guard.leaveRef} onStatus={status => { guard.onStatus(status as never); props.onStatus?.(status) }} />}</DocumentLeaveGuard> }
})

import { ConfirmHost } from "@/components/ui/confirm-host"
import { ANSWER_MS } from "@/components/features/pages/ask-editor-to-leave"
import { navigationAllowed, registerNavigationGuard } from "@/hooks/use-navigation-guard"
import { useDrawerStore } from "@/stores/drawer-store"
import { useV5PanelMemory } from "../v5/panel/panel-store"
import { ChatPanel } from "../chat-panel"
import { installMemoryStorage } from "../artifact-context/sheet/__tests__/memory-storage"

installMemoryStorage()
const json = (value: unknown) => new Response(JSON.stringify(value), { status: 200, headers: { "content-type": "application/json" } })
beforeEach(() => {
  names.of = { sheet_1: "Budget 2026", sheet_2: "Plan", sheet_3: "Budget page" }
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
const instance = () => screen.getByTestId("editor").dataset.instance
const settle = () => act(async () => { await new Promise(resolve => setTimeout(resolve, 120)) })
/** Opens it with a change in it and presses Close: it saves. */
async function closing(name: string) {
  render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
  await screen.findByText(`Open ${name}`)
  press(name)
  await waitFor(() => expect(shown()).toEqual([PAGES[name]]))
  fireEvent.click(screen.getByRole("button", { name: name === "Word" ? "Close document" : "Close Sheet" }))
  await waitFor(() => expect(editors.leaves).toHaveLength(1))
}
const finish = async (outcome: Outcome) => { await act(async () => editors.leaves[0].finish(outcome)); await settle() }

it("reopens the same Sheet on the first press after Close finishes, before the next paint", async () => {
  await closing("Sheet")
  const before = instance()
  await act(async () => {
    editors.leaves[0].finish({ state: "released" })
    // Drain the close promise chain while React still batches the removal of the panel.
    await new Promise(resolve => setTimeout(resolve, 0))
    press("Sheet")
  })
  expect.soft(editors.leaves).toHaveLength(1)
  await waitFor(() => expect(shown()).toEqual(["sheet_1"]))
  expect(instance()).not.toBe(before)
})

const PAIRS = ["Sheet", "Word"].flatMap(first => ["Sheet", "other Sheet", "chat Sheet", "Word", "other Word"].map(second => [first, second] as const))
describe.each(PAIRS)("%s closes and saves, meanwhile %s is opened", (first, second) => {
  it.each(["saved", "left without saving"])("opens it once the first one is closed (%s)", async how => {
    confirmLeave.mockResolvedValue(true)
    await closing(first)
    const before = instance()
    press(second)
    await settle()
    expect(shown(), "the first one stays until it is saved").toContain(PAGES[first])
    // Only Word opens at once, over the Sheet that is still saving; everything else waits.
    const overIt = first === "Sheet" && second.endsWith("Word")
    if (!overIt) expect(shown()).toEqual([PAGES[first]])
    await finish(how === "saved" ? { state: "released" } : { state: "unsaved", reason: "local-only" })
    await waitFor(() => expect(shown()).toEqual([PAGES[second]]))
    expect(instance()).not.toBe(before)
    expect(editors.leaves.map(leave => leave.page), "saved once, by its own Close").toEqual([PAGES[first]])
    expect(confirmLeave).toHaveBeenCalledTimes(how === "saved" ? 0 : 1)
  })

  // A Word document opens over a Sheet, which it leaves open under it.
  it("keeps the first one and its guard when it could not be saved and the person stays", async () => {
    await closing(first)
    press(second)
    await settle()
    await finish({ state: "unsaved", reason: "local-only" })
    expect(confirmLeave).toHaveBeenCalledOnce()
    expect(shown()).toContain(PAGES[first])
    if (first === "Word" || second.endsWith("Sheet")) expect(shown()).toEqual([PAGES[first]])
    let allowed: boolean | undefined
    act(() => { allowed = navigationAllowed(vi.fn()) })
    expect(allowed).toBe(false)
  })
})

it.each(["Sheet", "Word"])("another surface with unsaved work is still asked before a Sheet opens after %s", async first => {
  await closing(first)
  const other = vi.fn(() => false), unregister = registerNavigationGuard(other)
  try {
    press("other Sheet")
    await finish({ state: "released" })
    expect(other).toHaveBeenCalled()
    expect(shown()).not.toContain("sheet_2")
  } finally { unregister() }
})

// Its answer comes later, through the retry it was given: while a Word document still saves, or once the Sheet is gone.
// Not covered, and broken today: a Word document first and the answer only after it closed. The Sheet does not open then,
// and has to be asked for again. Nothing is lost.
it.each([["Sheet", "after"], ["Word", "before"]])("opens the Sheet once when another surface agrees late (%s first, %s it closed)", async (first, when) => {
  await closing(first)
  let agree: (() => void) | undefined
  const other = vi.fn((retry: () => void) => { agree = retry; return false }), unregister = registerNavigationGuard(other)
  try {
    press("other Sheet")
    if (when === "before") { await act(async () => agree!()); expect(shown()).toEqual([PAGES[first]]) }
    await finish({ state: "released" })
    if (when === "after") {
      expect(shown()).not.toContain("sheet_2")
      await act(async () => agree!())
      await settle()
    }
    await waitFor(() => expect(shown()).toEqual(["sheet_2"]))
    expect(editors.made, "one editor for each document").toBe(2)
    expect(other, "asked once").toHaveBeenCalledOnce()
    expect(editors.leaves.map(leave => leave.page), "saved once").toEqual([PAGES[first]])
    expect(confirmLeave).not.toHaveBeenCalled()
  } finally { unregister() }
})

describe("a link in the agent's reply, pressed over unsaved changes", () => {
  const follow = (to: string, init?: object) => fireEvent.click(screen.getByRole("link", { name: to }), init)
  const refused: Outcome = { state: "unsaved", reason: "local-only" }
  let asked: string[]
  async function editing(first: string) {
    const rest = global.fetch
    asked = []
    global.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const id = /\/pages\/(?:%40|@)(\w+)\?/.exec(String(input))?.[1]
      if (!id) return rest(input, init)
      asked.push(id)
      const [kind] = id.split("_")
      return Promise.resolve(kind === "unread" || kind === "gone" ? new Response("{}", { status: kind === "gone" ? 404 : 503 })
        : json({ id, slug: id, ...(kind === "sheet" ? { artifact_kind: "sheet", native_craft_application: "gridcraft" } : kind === "word" ? { native_craft_application: "wordcraft" } : { artifact_kind: "page" }) }))
    }) as typeof fetch
    render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
    await screen.findByText(`Open ${first}`)
    press(first)
    await waitFor(() => expect(shown()).toEqual([PAGES[first]]))
    await settle()
  }
  beforeEach(() => router.push.mockReset())
  it.each([["Sheet", "sheet_2"], ["Word", "word_2"]])("opens the other %s in the panel, and saves the first one once", async (first, second) => {
    await editing(first)
    follow(`/artifacts/@${second}`)
    await waitFor(() => expect(editors.leaves).toHaveLength(1))
    expect(shown(), "the first one stays until it is saved").toEqual([PAGES[first]])
    await finish({ state: "released" })
    await waitFor(() => expect(shown()).toEqual([second]))
    expect(editors.leaves.map(leave => leave.page)).toEqual([PAGES[first]])
    expect(router.push, "the chat stays").not.toHaveBeenCalled(); expect(confirmLeave).not.toHaveBeenCalled()
  })
  it.each([["Sheet", "sheet_2"], ["Word", "word_2"]])("opens the other %s in the panel also when the first one, open for editing, is saved", async (first, second) => {
    editors.clean = true
    await editing(first)
    follow(`/artifacts/@${second}`)
    for (let i = 0; i < 20 && !shown().includes(second); i++) {
      await settle()
      await act(async () => editors.leaves.splice(0).forEach(leave => leave.finish({ state: "released" })))
    }
    expect(shown()).toEqual([second])
    expect(router.push, "the chat stays").not.toHaveBeenCalled(); expect(confirmLeave).not.toHaveBeenCalled()
  })
  it("opens a Word document over the Sheet, which stays open under it", async () => {
    await editing("Sheet")
    follow("/artifacts/@word_2")
    await waitFor(() => expect(shown()).toEqual(["word_2", "sheet_1"]))
    expect(router.push).not.toHaveBeenCalled(); expect(editors.leaves).toHaveLength(0)
  })
  it.each([["another kind of page", "/artifacts/@page_1"], ["one whose kind could not be read", "/artifacts/@unread_1"], ["a page of the app", "/routines"]])("asks before it leaves the chat for %s", async (_, to) => {
    await editing("Sheet")
    follow(to)
    await waitFor(() => expect(editors.leaves).toHaveLength(1))
    expect(router.push).not.toHaveBeenCalled()
    await finish(refused)
    await waitFor(() => expect(confirmLeave).toHaveBeenCalledOnce())
    await settle()
    expect(router.push, "the person stayed").not.toHaveBeenCalled(); expect(shown()).toEqual(["sheet_1"])
    confirmLeave.mockResolvedValue(true)
    follow(to)
    await waitFor(() => expect(editors.leaves).toHaveLength(2))
    await act(async () => editors.leaves[1].finish(refused))
    await waitFor(() => expect(router.push).toHaveBeenCalledWith(to))
    expect(router.push).toHaveBeenCalledOnce()
  })
  it("says in the panel that a deleted one is not available, and keeps the unsaved Sheet", async () => {
    await editing("Sheet")
    const before = instance()
    follow("/artifacts/@gone_1")
    expect(await screen.findByText("This document is not available.")).toBeInTheDocument()
    expect(shown()).toEqual(["sheet_1"]); expect(instance()).toBe(before)
    expect(router.push).not.toHaveBeenCalled(); expect(editors.leaves).toHaveLength(0)
  })
  it.each([{ metaKey: true }, { ctrlKey: true }])("leaves a click for a new tab to the browser (%o)", async init => {
    await editing("Sheet")
    const stop = (event: Event) => event.preventDefault()
    window.addEventListener("click", stop)
    try { follow("/artifacts/@sheet_2", init); await settle() } finally { window.removeEventListener("click", stop) }
    expect(asked).not.toContain("sheet_2"); expect(editors.leaves).toHaveLength(0); expect(router.push).not.toHaveBeenCalled(); expect(shown()).toEqual(["sheet_1"])
  })
})

describe("the panel is closed while a chat file waits for the document before it", () => {
  const open = () => useDrawerStore.getState().open
  const waiting = () => screen.queryByTestId("chat-attachment-opening")
  async function switching(first: string, second = "chat Sheet") {
    render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
    await screen.findByText(`Open ${first}`)
    press(first)
    await waitFor(() => expect(shown()).toEqual([PAGES[first]]))
    await settle()
    press(second)
    await waitFor(() => expect(editors.leaves).toHaveLength(1))
    await settle()
  }
  it.each([["saved", { state: "released" }], ["refused", { state: "unsaved", reason: "local-only" }]] as const)("the Sheet before it is back in sight, also once its save ends (%s)", async (_, late) => {
    await switching("Sheet")
    expect(waiting(), "the file waits over the Sheet").not.toBeNull()
    const before = instance(), thread = screen.getByText("Open Word")
    act(() => { useDrawerStore.getState().setOpen(false); thread.focus() })
    await settle()
    expect(waiting(), "nothing is left that covers the Sheet").toBeNull()
    expect(shown()).toEqual(["sheet_1"])
    expect(open(), "the panel stays closed").toBe(false)
    expect(document.activeElement, "the keyboard stays in the chat").toBe(thread)
    await finish(late)
    expect(open()).toBe(false)
    act(() => useDrawerStore.getState().setOpen(true))
    await settle()
    expect(waiting()).toBeNull(); expect(shown()).toEqual(["sheet_1"]); expect(instance(), "the same editor").toBe(before)
    expect(confirmLeave, "nothing was asked for a switch that is off").not.toHaveBeenCalled()
  })
  it("the file over a Sheet that is being left says that typing is paused, and goes when the person stays, who types on in the Sheet", async () => {
    await switching("Sheet")
    expect(waiting()).toHaveTextContent(/^Saving changes\. Typing is paused\.$/)
    expect(waiting(), "said at once, not only to a screen reader").not.toHaveClass("sr-only")
    expect(screen.queryByText(/^Opening in/), "the person may keep the Sheet").toBeNull()
    await finish({ state: "unsaved", reason: "local-only" })
    await waitFor(() => expect(confirmLeave).toHaveBeenCalledOnce())
    await waitFor(() => expect(waiting()).toBeNull())
    expect(screen.queryByText("Saving changes. Typing is paused.")).toBeNull()
    expect(shown()).toEqual(["sheet_1"]); expect(editors.typing.at(-1)).toBe("sheet_1")
  })
  it.each([["stays", false], ["leaves", true]] as const)("the same file asked for again asks again, and opens only over a Sheet the person %s", async (_, leaves) => {
    await switching("Sheet")
    act(() => useDrawerStore.getState().setOpen(false))
    await finish({ state: "unsaved", reason: "local-only" })
    confirmLeave.mockResolvedValue(leaves)
    press("chat Sheet")
    await waitFor(() => expect(editors.leaves).toHaveLength(2))
    expect(open()).toBe(true); expect(shown(), "never over the unsaved Sheet without an answer").toEqual(["sheet_1"])
    await act(async () => editors.leaves[1].finish({ state: "unsaved", reason: "local-only" }))
    await waitFor(() => expect(confirmLeave).toHaveBeenCalledOnce())
    await waitFor(() => expect(shown()).toEqual([leaves ? "sheet_3" : "sheet_1"]))
    expect(waiting()).toBeNull()
  })
  it.each([["saved", { state: "released" }, ["word_1"]], ["refused", { state: "unsaved", reason: "local-only" }, ["word_1"]]] as const)("a Word document before it is never covered, stays, and the file does not open (%s)", async (_, late, left) => {
    await switching("Word")
    act(() => useDrawerStore.getState().setOpen(false))
    await settle()
    expect(waiting()).toBeNull(); expect(screen.queryByText("Opening…")).toBeNull(); expect(shown()).toEqual(["word_1"])
    await finish(late)
    expect(waiting()).toBeNull(); expect(screen.queryByText("Opening…")).toBeNull(); expect(shown()).toEqual(left)
  })
  it.each([["saved", { state: "released" }, []], ["refused", { state: "unsaved", reason: "local-only" }, ["sheet_1"]]] as const)("a file that waits for a Sheet already closing leaves nothing behind (%s)", async (_, late, left) => {
    await closing("Sheet")
    press("chat Sheet")
    await settle()
    act(() => useDrawerStore.getState().setOpen(false))
    await settle()
    expect(waiting()).toBeNull(); expect(screen.queryByText("Opening…")).toBeNull(); expect(shown()).toEqual(["sheet_1"]); expect(open()).toBe(false)
    await finish(late)
    expect(waiting()).toBeNull(); expect(shown(), "the file does not open by itself").toEqual(left)
  })
  const close = () => act(() => useDrawerStore.getState().setOpen(false))
  const refused: Outcome = { state: "unsaved", reason: "local-only" }
  it.each([["saved", { state: "released" }], ["refused", refused]] as [string, Outcome][])("a Word document opened right after stays, over the same Sheet, when the wait ends (%s)", async (_, late) => {
    await switching("Sheet")
    const before = instance()
    close()
    press("Word")
    await waitFor(() => expect(shown()).toEqual(["word_1", "sheet_1"]))
    await finish(late)
    expect(shown()).toEqual(["word_1", "sheet_1"]); expect(waiting()).toBeNull(); expect(open()).toBe(true)
    expect(screen.getAllByTestId("editor")[1].dataset.instance, "the Sheet kept its editor").toBe(before)
    expect(confirmLeave).not.toHaveBeenCalled()
  })
  it.each([["saved", { state: "released" }, false, "sheet_2"], ["refused, the person stays", refused, false, "sheet_1"], ["refused, the person leaves", refused, true, "sheet_2"]] as [string, Outcome, boolean, string][])("another Sheet opened right after takes the place only with a save or a yes (%s)", async (_, late, leaves, left) => {
    await switching("Sheet")
    confirmLeave.mockResolvedValue(leaves)
    close()
    press("other Sheet")
    await settle()
    expect(shown()).toEqual(["sheet_1"])
    await finish(late)
    await waitFor(() => expect(shown()).toEqual([left]))
    expect(waiting()).toBeNull()
    expect(confirmLeave).toHaveBeenCalledTimes(late === refused ? 1 : 0)
  })
  it.each([["yes", true], ["no", false]])("closed under the question, a late %s opens nothing", async (_, answer) => {
    let say!: (leaves: boolean) => void
    confirmLeave.mockReturnValue(new Promise<boolean>(resolve => { say = resolve }))
    await switching("Sheet")
    await finish(refused)
    expect(confirmLeave).toHaveBeenCalledOnce()
    close()
    await act(async () => say(answer))
    await settle()
    expect(shown()).toEqual(["sheet_1"]); expect(waiting()).toBeNull(); expect(open()).toBe(false)
  })
  it("closed under the question, the question goes with it", async () => {
    const real = await vi.importActual<typeof import("../artifact-context/sheet/confirm-unsaved-sheet")>("../artifact-context/sheet/confirm-unsaved-sheet")
    confirmLeave.mockImplementation(real.confirmLeaveUnsavedSheet)
    render(<ConfirmHost />)
    await switching("Sheet")
    await finish(refused)
    expect(await screen.findByRole("alertdialog", { name: "Leave “Budget 2026”?" })).toBeTruthy()
    close()
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull())
    await settle()
    expect(shown()).toEqual(["sheet_1"]); expect(waiting()).toBeNull(); expect(open()).toBe(false)
  })
  describe("the open question says which Sheet it means", () => {
    const unsaved = "It has changes that are not saved yet."
    const previous = "This warning is about unsaved changes in the previous Sheet.", replaces = "The Sheet you’re opening will replace it."
    async function asked(title: string, says: string) {
      const dialog = await screen.findByRole("alertdialog", { name: title })
      expect(dialog, "a screen reader is told the same").toHaveAccessibleDescription(says)
      expect(screen.getByRole("heading", { name: title })).toBeVisible(); expect(screen.getByText(says)).toBeVisible()
    }
    beforeEach(async () => {
      const real = await vi.importActual<typeof import("../artifact-context/sheet/confirm-unsaved-sheet")>("../artifact-context/sheet/confirm-unsaved-sheet")
      confirmLeave.mockImplementation(real.confirmLeaveUnsavedSheet)
      render(<ConfirmHost />)
    })
    it("with a chat file over it", async () => {
      await switching("Sheet")
      expect(waiting()).not.toBeNull()
      await finish(refused)
      await asked("Leave “Budget 2026”?", `${unsaved} “Budget.xlsx” opens instead.`)
    })
    it.each([
      ["both named", "Budget 2026", "Plan", "Leave “Budget 2026”?", "“Plan” opens instead."],
      ["the same name", "Plan", "Plan", "Leave the previous Sheet?", `${previous} ${replaces}`],
      ["the first without a name", undefined, "Plan", "Leave the previous Sheet?", `${previous} “Plan” opens instead.`],
      ["the next without a name", "Budget 2026", undefined, "Leave “Budget 2026”?", replaces],
      ["neither with a name", undefined, undefined, "Leave the previous Sheet?", `${previous} ${replaces}`],
    ])("another Sheet, %s", async (_, first, second, title, about) => {
      names.of = { sheet_1: first, sheet_2: second }
      await switching("Sheet", "other Sheet")
      await finish(refused)
      await asked(title, `${unsaved} ${about}`)
    })
    it("renamed meanwhile", async () => {
      await switching("Sheet", "other Sheet")
      names.of = { sheet_1: "Budget final", sheet_2: "Plan final" }
      act(() => useDrawerStore.getState().setActiveTab("memory")); act(() => useDrawerStore.getState().setActiveTab("artifacts"))
      await finish(refused)
      await asked("Leave “Budget final”?", `${unsaved} “Plan final” opens instead.`)
    })
    it.each([
      ["a file still looked up", "chat Sheet", "Budget 2026", "Leave “Budget 2026”?", ""],
      ["a file still looked up, called the same", "chat Sheet", "Budget.xlsx", "Leave the previous Sheet?", ` ${previous}`],
      ["a Word document", "Word", "Budget 2026", "Leave “Budget 2026”?", ""],
    ])("closing by its own Close under %s", async (_, over, name, title, about) => {
      names.of = { sheet_1: name }
      lookup.wait = new Promise<void>(() => {})
      await closing("Sheet")
      press(over)
      await waitFor(() => expect(over === "Word" ? shown() : waiting()).toEqual(over === "Word" ? ["word_1", "sheet_1"] : expect.anything()))
      await finish(refused)
      await asked(title, `${unsaved}${about}`)
    })
    it.each([["says its name", "Budget 2026", "Leave “Budget 2026”?"], ["without a name it is this Sheet", undefined, "Leave this Sheet?"]])("in sight and closing by its own Close it %s", async (_, name, title) => {
      names.of = { sheet_1: name }
      await closing("Sheet")
      await finish(refused)
      await asked(title, unsaved)
    })
  })
  it.each(["other Word", "Sheet", "chat Sheet"])("a Word document that was making room for %s can be left again later", async second => {
    await switching("Word", second)
    const before = instance()
    close()
    await finish(refused)
    expect(shown()).toEqual(["word_1"]); expect(instance(), "the same editor").toBe(before); expect(open()).toBe(false)
    expect(confirmLeave, "nothing was asked for a switch that is off").not.toHaveBeenCalled()
    press(second)
    await waitFor(() => expect(editors.leaves).toHaveLength(2))
    await act(async () => editors.leaves[1].finish({ state: "released" }))
    await waitFor(() => expect(shown()).toEqual([PAGES[second]]))
  })
  it("asked for again at once, before the first save ends", async () => {
    await switching("Word", "other Word")
    act(() => { useDrawerStore.getState().setOpen(false) })
    press("other Word")
    await waitFor(() => expect(editors.leaves).toHaveLength(1))
    await finish({ state: "released" })
    await waitFor(() => expect(shown()).toEqual(["word_2"]))
    expect(open()).toBe(true)
  })
  it("closed under the question about Word, the answer changes nothing", async () => {
    let say!: (leaves: boolean) => void
    confirmLeave.mockReturnValue(new Promise<boolean>(resolve => { say = resolve }))
    await switching("Word", "other Word")
    await finish(refused)
    expect(confirmLeave).toHaveBeenCalledOnce(); expect(confirmLeave.mock.calls[0][3]).toEqual({ leaves: "Brief" })
    close()
    expect(confirmLeave.mock.calls[0][2]).toHaveProperty("aborted", true)
    await act(async () => say(true))
    await settle()
    expect(shown()).toEqual(["word_1"]); expect(open()).toBe(false)
  })
  describe.each([["Word", "Leave “Brief”?"], ["Sheet", "Leave “Budget 2026”?"]] as const)("%s closing by its own Close, then the panel is closed", (name, title) => {
    it("closes once it is saved, and the panel stays closed", async () => {
      await closing(name)
      close()
      await finish({ state: "released" })
      expect(shown()).toEqual([]); expect(open()).toBe(false); expect(confirmLeave).not.toHaveBeenCalled()
    })
    it.each([["stays", "Keep editing"], ["leaves", "Leave without saving"]])("is shown before the question, which says its name (%s)", async (how, press) => {
      const real = await vi.importActual<typeof import("../artifact-context/sheet/confirm-unsaved-sheet")>("../artifact-context/sheet/confirm-unsaved-sheet")
      confirmLeave.mockImplementation(real.confirmLeaveUnsavedSheet)
      render(<ConfirmHost />)
      await closing(name)
      close()
      await finish(refused)
      expect(await screen.findByRole("alertdialog", { name: title })).toHaveAccessibleDescription("It has changes that are not saved yet.")
      expect(open(), "the document is in sight").toBe(true); expect(shown()).toEqual([PAGES[name]])
      fireEvent.click(screen.getByRole("button", { name: press }))
      await settle()
      expect(shown()).toEqual(how === "stays" ? [PAGES[name]] : [])
    })
    it("leaving the chat shows it before the question too", async () => {
      render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
      await screen.findByText(`Open ${name}`)
      press(name)
      await waitFor(() => expect(shown()).toEqual([PAGES[name]]))
      close()
      let inSight = false
      confirmLeave.mockImplementation(async () => { inSight = open(); return false })
      act(() => { navigationAllowed(() => {}) })
      await waitFor(() => expect(editors.leaves).toHaveLength(1))
      await finish(refused)
      expect(confirmLeave).toHaveBeenCalledOnce(); expect(inSight).toBe(true)
      expect(confirmLeave.mock.calls[0][3]).toMatchObject({ leaves: name === "Word" ? "Brief" : "Budget 2026" })
    })
  })
  // The way out is a link or Back, so the question comes from the document's leave guard, not from its Close.
  describe.each([["a link", "link"], ["Back", "history"]] as const)("leaving by %s, and the panel is closed only once the question is open", (_, way) => {
    const start = window.location.href
    let back: ReturnType<typeof vi.spyOn>
    beforeEach(() => { router.push.mockClear(); back = vi.spyOn(window.history, "back").mockImplementation(() => {}) })
    afterEach(() => { back.mockRestore(); window.history.replaceState(null, "", start); document.getElementById("way-out")?.remove() })
    const leave = () => act(() => {
      if (way === "history") { window.history.pushState(null, "", "/elsewhere"); window.dispatchEvent(new PopStateEvent("popstate")); return }
      const link = Object.assign(document.createElement("a"), { href: "/elsewhere", id: "way-out" })
      document.body.append(link); link.click()
    })
    const left = () => way === "link" ? router.push.mock.calls.length : back.mock.calls.length
    it.each([
      ["Word", undefined, "Leave this document?", "Leave without saving", 1], ["Word", undefined, "Leave this document?", "Keep editing", 0],
      ["Word", "Brief", "Leave “Brief”?", "Keep editing", 0],
      ["Sheet", undefined, "Leave this Sheet?", "Leave without saving", 1], ["Sheet", undefined, "Leave this Sheet?", "Keep editing", 0],
    ] as const)("%s called %s: %s, %s", async (which, name, title, answer, times) => {
      const real = await vi.importActual<typeof import("../artifact-context/sheet/confirm-unsaved-sheet")>("../artifact-context/sheet/confirm-unsaved-sheet")
      confirmLeave.mockImplementation(real.confirmLeaveUnsavedSheet)
      names.of = { sheet_1: undefined, [PAGES[which]]: name }
      render(<ConfirmHost />)
      render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
      await screen.findByText(`Open ${which}`)
      press(which)
      await waitFor(() => expect(shown()).toEqual([PAGES[which]])); await settle()
      leave()
      await waitFor(() => expect(editors.leaves).toHaveLength(1))
      expect(left(), "it waits for the save").toBe(0)
      await finish(refused)
      expect(await screen.findByRole("alertdialog", { name: title })).toBeTruthy(); expect(open()).toBe(true)
      close(); await settle()
      expect(screen.getByRole("alertdialog", { name: title }), "the same question").toBeTruthy()
      expect(open(), "without a name it comes back in sight").toBe(!name); expect(shown()).toEqual([PAGES[which]])
      fireEvent.click(screen.getByRole("button", { name: answer })); await settle()
      expect(left()).toBe(times); expect(confirmLeave).toHaveBeenCalledOnce()
      if (!times) { expect(open(), "the person keeps it, in sight").toBe(true); expect(shown()).toEqual([PAGES[which]]) }
    })
    it("a question withdrawn with its document leaves nowhere, whatever is answered late", async () => {
      let say!: (leaves: boolean) => void
      confirmLeave.mockReturnValue(new Promise<boolean>(resolve => { say = resolve }))
      render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
      await screen.findByText("Open Word")
      press("Word"); await waitFor(() => expect(shown()).toEqual(["word_1"])); await settle()
      leave()
      await waitFor(() => expect(editors.leaves).toHaveLength(1))
      await finish(refused)
      await waitFor(() => expect(confirmLeave).toHaveBeenCalledOnce())
      const signal = confirmLeave.mock.calls[0][2] as AbortSignal
      expect(signal.aborted).toBe(false)
      cleanup()
      expect(signal.aborted).toBe(true)
      await act(async () => say(true)); await settle()
      expect(left()).toBe(0)
    })
  })
  describe("a Word document whose save takes too long", () => {
    const limits = { ...ANSWER_MS }
    let say!: (leaves: boolean) => void
    beforeEach(() => {
      Object.assign(ANSWER_MS, { reading: 200, saving: 200, retiring: 200 })
      confirmLeave.mockReturnValue(new Promise<boolean>(resolve => { say = resolve }))
    })
    afterEach(() => { Object.assign(ANSWER_MS, limits) })
    const askedLate = () => waitFor(() => expect(confirmLeave).toHaveBeenCalledOnce())
    const answered = async (leaves: boolean) => { await act(async () => say(leaves)); await settle() }
    const withdrawn = () => (confirmLeave.mock.calls[0][2] as AbortSignal).aborted
    it.each(["other Word", "Sheet", "chat Sheet"].flatMap(second => [[second, true], [second, false]] as const))("closing for %s: the panel is closed under the question, a late answer (%s) changes nothing", async (second, leaves) => {
      await switching("Word", second)
      await askedLate()
      expect(withdrawn()).toBe(false)
      close()
      expect(withdrawn()).toBe(true)
      await answered(leaves)
      expect(shown()).toEqual(["word_1"]); expect(open()).toBe(false)
      await finish({ state: "released" })
      expect(shown(), "nor does its save that ends then").toEqual(["word_1"])
      confirmLeave.mockResolvedValue(false)
      act(() => useDrawerStore.getState().setOpen(true)); await settle()
      expect(shown(), "and nothing waits").toEqual(["word_1"])
    })
    it.each([["leaves", true, []], ["stays", false, ["word_1"]]] as [string, boolean, string[]][])("with the panel open the person %s, and what waited so long does not come", async (_, leaves, left) => {
      await switching("Word", "other Word")
      await askedLate()
      await answered(leaves)
      expect(withdrawn()).toBe(false); expect(shown()).toEqual(left)
    })
    it("its own Close is asked about to the end, also in a closed panel", async () => {
      await closing("Word")
      await askedLate()
      close()
      expect(withdrawn()).toBe(false)
      await answered(true)
      expect(shown()).toEqual([])
    })
    // The panel is closed under a question that is open already: a named one may stay without its document, one without a name not.
    it.each([
      ["Word", "Brief", "Leave “Brief”?"], ["Word", undefined, "Leave this document?"],
      ["Sheet", "Budget 2026", "Leave “Budget 2026”?"], ["Sheet", undefined, "Leave this Sheet?"],
    ] as const)("%s called %s and asked about in sight says so also in a closed panel", async (which, name, title) => {
      const real = await vi.importActual<typeof import("../artifact-context/sheet/confirm-unsaved-sheet")>("../artifact-context/sheet/confirm-unsaved-sheet")
      confirmLeave.mockImplementation(real.confirmLeaveUnsavedSheet)
      names.of = { sheet_1: undefined, [PAGES[which]]: name }
      render(<ConfirmHost />)
      await closing(which)
      await finish(refused)
      expect(await screen.findByRole("alertdialog", { name: title })).toBeTruthy(); expect(open()).toBe(true)
      close(); await settle()
      expect(screen.getByRole("alertdialog", { name: title })).toBeTruthy()
      expect(open(), "without a name it stays in sight").toBe(!name)
      expect(shown()).toEqual([PAGES[which]])
      fireEvent.click(screen.getByRole("button", { name: "Leave without saving" })); await settle()
      expect(shown()).toEqual([]); expect(confirmLeave).toHaveBeenCalledOnce()
    })
    it("one that can’t be asked to save is asked about all the same, and closing the panel takes that back", async () => {
      editors.mute = true
      render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
      await screen.findByText("Open Word")
      press("Word"); await waitFor(() => expect(shown()).toEqual(["word_1"])); await settle()
      press("other Word")
      await askedLate(); expect(editors.leaves).toHaveLength(0)
      close()
      expect(withdrawn()).toBe(true)
      await answered(true)
      expect(shown()).toEqual(["word_1"]); expect(open()).toBe(false)
      confirmLeave.mockResolvedValue(true)
      fireEvent.click(screen.getByRole("button", { name: "Close document" }))
      await waitFor(() => expect(shown(), "its own Close works after").toEqual([]))
    })
    it("the question goes with the document", async () => {
      await closing("Word")
      await askedLate()
      cleanup()
      expect(withdrawn()).toBe(true)
    })
  })
  it("a Word document that makes room over a Sheet that is closing stays once the panel is closed, whatever was picked last", async () => {
    await closing("Sheet")
    press("Word"); await waitFor(() => expect(shown()).toContain("word_1")); await settle()
    press("other Word"); await waitFor(() => expect(editors.leaves.map(leave => leave.page)).toEqual(["sheet_1", "word_1"]))
    press("other Sheet"); close()
    await act(async () => editors.leaves[1].finish(refused)); await settle()
    expect(confirmLeave).not.toHaveBeenCalled(); expect(shown()).toContain("word_1")
  })
  describe("a Sheet under a Word document, which the person keeps", () => {
    const outcomeOf = async (at: number, outcome: Outcome) => { await act(async () => editors.leaves[at].finish(outcome)); await settle() }
    const pages = () => editors.leaves.map(leave => leave.page)
    const ways: [string, () => Promise<void>][] = [
      ["its own Close", async () => { await closing("Sheet"); press("Word"); await waitFor(() => expect(shown()).toContain("word_1")) }],
      ["another Sheet", async () => {
        render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
        await screen.findByText("Open Sheet")
        press("Sheet"); await waitFor(() => expect(shown()).toEqual(["sheet_1"]))
        press("Word"); await waitFor(() => expect(shown()).toContain("word_1")); await settle()
        press("other Sheet"); await waitFor(() => expect(pages()).toEqual(["sheet_1"]))
      }],
      ["leaving the chat", async () => {
        render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
        await screen.findByText("Open Sheet")
        press("Sheet"); await waitFor(() => expect(shown()).toEqual(["sheet_1"]))
        editors.clean = true
        press("Word"); await waitFor(() => expect(shown()).toContain("word_1")); await settle()
        const leave = () => { navigationAllowed(leave) }
        act(leave)
        await waitFor(() => expect(pages()).toHaveLength(1))
        if (pages()[0] === "word_1") { await outcomeOf(0, { state: "released" }); await waitFor(() => expect(pages()).toContain("sheet_1")) }
      }],
    ]
    it.each(ways)("comes on top once Word is saved, and only then has the keyboard (%s)", async (_, asked) => {
      await asked()
      editors.typing.length = 0
      await outcomeOf(pages().indexOf("sheet_1"), refused)
      expect(confirmLeave).toHaveBeenCalledOnce()
      await waitFor(() => expect(pages().at(-1), "Word makes room").toBe("word_1"))
      expect(shown()).toContain("word_1"); expect(editors.typing, "nothing is typed under Word").not.toContain("sheet_1")
      await outcomeOf(pages().length - 1, { state: "released" })
      await waitFor(() => expect(shown()).toEqual(["sheet_1"]))
      await waitFor(() => expect(editors.typing).toContain("sheet_1"))
    })
    it.each(ways.slice(0, 2))("stays under Word when that can’t be saved and is kept too (%s)", async (_, asked) => {
      await asked()
      editors.typing.length = 0
      await outcomeOf(0, refused)
      await waitFor(() => expect(pages()).toEqual(["sheet_1", "word_1"]))
      await outcomeOf(1, refused)
      expect(confirmLeave).toHaveBeenCalledTimes(2)
      expect(shown()).toEqual(expect.arrayContaining(["sheet_1", "word_1"])); expect(editors.typing).toContain("word_1"); expect(editors.typing).not.toContain("sheet_1")
    })
    it("nothing typed in the first moments goes into the covered Sheet", async () => {
      await ways[0][1]()
      editors.typing.length = 0
      await outcomeOf(0, refused)
      await waitFor(() => expect(pages()).toEqual(["sheet_1", "word_1"]))
      for (let at = 0; at < 800; at += 40) {
        await act(async () => { await new Promise(resolve => setTimeout(resolve, 40)) })
        expect(editors.typing, `after ${at} ms`).not.toContain("sheet_1")
      }
      await outcomeOf(1, { state: "released" })
      await waitFor(() => expect(shown()).toEqual(["sheet_1"])); await waitFor(() => expect(editors.typing).toContain("sheet_1"))
    })
    it("a Word document only read gives way with the keyboard in it", async () => {
      await closing("Sheet")
      editors.clean = editors.readOnly = true
      press("Word"); await waitFor(() => expect(shown()).toContain("word_1")); await settle()
      const inWord = screen.getAllByTestId("editor").find(editor => editor.dataset.page === "word_1")!
      inWord.tabIndex = -1; inWord.focus(); expect(inWord).toHaveFocus()
      editors.typing.length = 0
      await outcomeOf(0, refused)
      if (editors.leaves.length > 1) await outcomeOf(1, { state: "released" })
      await waitFor(() => expect(shown()).toEqual(["sheet_1"]))
      expect(confirmLeave, "only about the Sheet").toHaveBeenCalledOnce()
      await waitFor(() => expect(editors.typing).toContain("sheet_1")); expect(editors.typing).not.toContain("word_1")
    })
    it("comes on top of a picture as well", async () => {
      await closing("Sheet")
      press("picture"); await waitFor(() => expect(screen.getAllByText("Photo.png").length).toBeGreaterThan(0)); await settle()
      editors.typing.length = 0
      await outcomeOf(0, refused)
      await waitFor(() => expect(screen.queryByText("Photo.png")).toBeNull())
      expect(shown()).toEqual(["sheet_1"]); await waitFor(() => expect(editors.typing).toContain("sheet_1"))
    })
    it.each([["leaves", "Leave without saving", ["sheet_1"]], ["keeps", "Keep editing", ["word_1", "sheet_1"]]])("the second question names Word and says why, and the person %s it", async (_, answer, left) => {
      const real = await vi.importActual<typeof import("../artifact-context/sheet/confirm-unsaved-sheet")>("../artifact-context/sheet/confirm-unsaved-sheet")
      confirmLeave.mockImplementation(real.confirmLeaveUnsavedSheet)
      render(<ConfirmHost />)
      await ways[0][1]()
      await outcomeOf(0, refused)
      expect(await screen.findByRole("heading", { name: "Leave “Budget 2026”?" })).toBeVisible()
      fireEvent.click(screen.getByRole("button", { name: "Keep editing" }))
      await waitFor(() => expect(pages()).toEqual(["sheet_1", "word_1"]))
      await outcomeOf(1, refused)
      expect(await screen.findByRole("heading", { name: "Leave “Brief”?" })).toBeVisible()
      expect(screen.getByText("It has changes that are not saved yet. To return to the Sheet, close this Word document first.")).toBeVisible()
      fireEvent.click(screen.getByRole("button", { name: answer }))
      await waitFor(() => expect(shown()).toEqual(left))
    })
    it.each(ways.slice(0, 2))("goes when the person leaves it, and Word is not asked for its own Close (%s)", async (how, asked) => {
      confirmLeave.mockResolvedValue(true)
      await asked()
      await outcomeOf(0, refused)
      if (how === "another Sheet") { await waitFor(() => expect(pages()).toEqual(["sheet_1", "word_1"])); await outcomeOf(1, { state: "released" }) }
      await waitFor(() => expect(shown()).toEqual([how === "another Sheet" ? "sheet_2" : "word_1"]))
      expect(confirmLeave).toHaveBeenCalledOnce()
    })
  })
  it("the question about a Sheet comes with that Sheet in sight", async () => {
    await switching("Sheet")
    close()
    await finish(refused)
    let inSight = false
    confirmLeave.mockImplementation(async () => { inSight = open(); return false })
    press("other Sheet")
    await waitFor(() => expect(editors.leaves).toHaveLength(2))
    await act(async () => editors.leaves[1].finish(refused))
    await waitFor(() => expect(confirmLeave).toHaveBeenCalledOnce())
    expect(inSight).toBe(true); expect(shown()).toEqual(["sheet_1"])
  })
  it("somebody else's guard may still refuse the Sheet opened again", async () => {
    await switching("Sheet")
    close()
    await finish(refused)
    const other = vi.fn(() => false), unregister = registerNavigationGuard(other)
    try {
      press("Sheet")
      await settle()
      expect(other).toHaveBeenCalledOnce(); expect(open()).toBe(false)
      expect(editors.leaves, "the Sheet itself was not asked").toHaveLength(1)
    } finally { unregister() }
  })
  it("the Sheet opened again from the chat opens the panel", async () => {
    await switching("Sheet")
    const before = instance()
    close()
    await finish(refused)
    expect(open()).toBe(false)
    press("Sheet")
    await waitFor(() => expect(open()).toBe(true))
    expect(shown()).toEqual(["sheet_1"]); expect(instance(), "the same editor").toBe(before); expect(waiting()).toBeNull()
    expect(editors.leaves, "nothing is left, so nothing is asked").toHaveLength(1)
  })

  describe("before the server found its page", () => {
    let found!: () => void, fails!: (reason: Error) => void
    /** The file is on top and still being looked up; what was open before it, if anything stayed, is under it. */
    async function lookingUp(first: "Sheet" | "Word") {
      const chatPanel = () => <ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />
      const view = render(chatPanel())
      await screen.findByText(`Open ${first}`)
      press(first)
      await waitFor(() => expect(shown()).toEqual([PAGES[first]]))
      await settle()
      lookup.wait = new Promise((resolve, reject) => { found = resolve; fails = reject })
      press("chat Sheet")
      if (first === "Word") {
        await waitFor(() => expect(editors.leaves).toHaveLength(1))
        expect(lookup.asked, "the file waits until the Word document is closed").toBe(0)
        await finish({ state: "released" })
      }
      await waitFor(() => expect(lookup.asked).toBe(1))
      await settle()
      return { resize: async (narrow: boolean) => { screenWidth.narrow = narrow; view.rerender(chatPanel()); await settle() } }
    }
    const late = async (end: () => void) => { await act(async () => end()); await settle() }
    it.each([["with changes", false], ["without a change", true]])("a Sheet %s is untouched and nothing is asked when the page comes late", async (_, clean) => {
      editors.clean = clean
      await lookingUp("Sheet")
      const before = instance(), thread = screen.getByText("Open Word")
      act(() => { useDrawerStore.getState().setOpen(false); thread.focus() })
      await settle()
      expect(open(), "the panel stays closed").toBe(false)
      await late(found)
      expect(editors.leaves, "the Sheet was not asked to leave").toHaveLength(0); expect(confirmLeave).not.toHaveBeenCalled()
      expect(shown()).toEqual(["sheet_1"]); expect(instance(), "the same editor").toBe(before); expect(waiting()).toBeNull()
      expect(open()).toBe(false); expect(document.activeElement, "the keyboard stays in the chat").toBe(thread)
    })
    it.each([["once it is wide again", true], ["while it is narrow", false]])("closed in a window made narrow, the page comes %s: the Sheet is not asked about", async (_, wideFirst) => {
      const { resize } = await lookingUp("Sheet")
      const before = instance()
      await resize(true)
      close()
      await settle()
      if (wideFirst) await resize(false)
      await late(found)
      if (!wideFirst) await resize(false)
      expect(editors.leaves).toHaveLength(0); expect(confirmLeave).not.toHaveBeenCalled()
      expect(shown()).toEqual(["sheet_1"]); expect(instance()).toBe(before); expect(waiting()).toBeNull(); expect(open()).toBe(false)
    })
    it("found while the panel shows another tab, it waits for the person to come back", async () => {
      await lookingUp("Sheet")
      act(() => useDrawerStore.getState().setActiveTab("memory"))
      await late(found)
      expect(editors.leaves).toHaveLength(0); expect(useDrawerStore.getState().activeTab).toBe("memory")
      act(() => useDrawerStore.getState().setActiveTab("artifacts"))
      await waitFor(() => expect(editors.leaves.map(leave => leave.page)).toEqual(["sheet_1"]))
    })
    describe("and it opened by itself in a narrow window, over the unsaved Sheet", () => {
      const both = ["sheet_3", "sheet_1"], pages = () => editors.leaves.map(leave => leave.page)
      const answer = async (at: number, outcome: Outcome) => { await act(async () => editors.leaves[at].finish(outcome)); await settle() }
      async function openedNarrow() {
        const { resize } = await lookingUp("Sheet")
        await resize(true)
        editors.clean = true
        await late(found)
        expect(shown()).toEqual(both)
        return resize
      }
      it.each([["stays", false], ["leaves", true]] as const)("it moves to the Sheet panel only once the panel is open again (%s)", async (_, leaves) => {
        const resize = await openedNarrow(), sheet = screen.getAllByTestId("editor").map(editor => editor.dataset.instance)
        close()
        await resize(false)
        expect(pages(), "neither editor was asked to leave").toEqual([]); expect(confirmLeave).not.toHaveBeenCalled()
        expect(shown()).toEqual(both); expect(screen.getAllByTestId("editor").map(editor => editor.dataset.instance)).toEqual(sheet); expect(open()).toBe(false)
        confirmLeave.mockResolvedValue(leaves)
        act(() => useDrawerStore.getState().setOpen(true))
        await waitFor(() => expect(pages()).toEqual(["sheet_3"]))
        await answer(0, { state: "released" })
        await waitFor(() => expect(pages()).toEqual(["sheet_3", "sheet_1"]))
        await answer(1, refused)
        await waitFor(() => expect(confirmLeave).toHaveBeenCalledOnce())
        await waitFor(() => expect(shown()).toEqual([leaves ? "sheet_3" : "sheet_1"]))
        expect(waiting()).toBeNull()
      })
      it("closed while it finishes for that move, it stays where it is", async () => {
        const resize = await openedNarrow()
        await resize(false)
        await waitFor(() => expect(pages()).toEqual(["sheet_3"]))
        close()
        await answer(0, { state: "released" })
        expect(pages(), "the unsaved Sheet was not asked").toEqual(["sheet_3"]); expect(confirmLeave).not.toHaveBeenCalled()
        expect(shown()).toEqual(both); expect(open()).toBe(false)
        act(() => useDrawerStore.getState().setOpen(true))
        await waitFor(() => expect(pages(), "then it moves").toEqual(["sheet_3", "sheet_3"]))
      })
      describe("and another document was to take its place while it finishes for that move", () => {
        const reopened = async () => { act(() => useDrawerStore.getState().setOpen(true)); await waitFor(() => expect(pages(), "then it moves").toEqual(["sheet_3", "sheet_3"])) }
        /** With a change that is not saved it does not move by itself, and closes only when it is asked to. */
        const stays = async () => {
          act(() => useDrawerStore.getState().setOpen(true)); await settle()
          expect(pages()).toEqual(["sheet_3"]); expect(shown()).toEqual(both)
          fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
          await waitFor(() => expect(pages()).toEqual(["sheet_3", "sheet_3"]))
          await answer(1, { state: "released" })
          await waitFor(() => expect(shown(), "nothing else opens").toEqual(["sheet_1"]))
        }
        /** The wait before it is offered to leave without waiting runs out at once. */
        const runsOut = () => { const real = globalThis.setTimeout; return vi.spyOn(globalThis, "setTimeout").mockImplementation(((run: () => void, ms?: number, ...rest: unknown[]) => real(run, ms === 12_000 ? 150 : ms, ...rest as [])) as typeof setTimeout) }
        async function replaced() {
          const resize = await openedNarrow()
          await resize(false)
          await waitFor(() => expect(pages()).toEqual(["sheet_3"]))
          press("other Word")
          await act(async () => {})
        }
        afterEach(() => { vi.restoreAllMocks() })
        it.each([["refused", refused], ["saved", { state: "released" }]] as [string, Outcome][])("the panel is closed: it stays, and nothing is asked (%s)", async (how, outcome) => {
          await replaced()
          close()
          await answer(0, outcome)
          expect(shown()).toEqual(both); expect(open()).toBe(false); expect(confirmLeave).not.toHaveBeenCalled(); expect(pages()).toEqual(["sheet_3"])
          await (how === "saved" ? reopened() : stays())
        })
        it("the panel is closed and its save takes too long: nobody is asked", async () => {
          runsOut()
          await replaced()
          close()
          await settle(); await settle()
          expect(confirmLeave).not.toHaveBeenCalled(); expect(open()).toBe(false); expect(shown()).toEqual(both)
          await answer(0, refused)
          expect(confirmLeave).not.toHaveBeenCalled(); expect(shown()).toEqual(both)
          await stays()
        })
        it.each([["leave", true], ["stay", false]])("the panel is closed under the open question: a late %s changes nothing", async (_, leaves) => {
          let say!: (leaves: boolean) => void
          confirmLeave.mockReturnValue(new Promise<boolean>(resolve => { say = resolve }))
          runsOut()
          await replaced()
          await waitFor(() => expect(confirmLeave).toHaveBeenCalledOnce())
          close()
          expect(confirmLeave.mock.calls[0][2]).toHaveProperty("aborted", true)
          await act(async () => say(leaves)); await settle()
          expect(shown()).toEqual(both); expect(open()).toBe(false)
          await answer(0, refused)
          expect(confirmLeave).toHaveBeenCalledOnce(); expect(shown()).toEqual(both)
          await stays()
        })
        it("with the panel open the other document still comes", async () => {
          await replaced()
          await answer(0, { state: "released" })
          await waitFor(() => expect(shown()).toContain("word_2")); expect(shown()).not.toContain("sheet_3")
        })
        it.each([["saved", { state: "released" }], ["refused", refused]] as [string, Outcome][])("its own Close goes on after the panel is closed (%s)", async (how, outcome) => {
          const resize = await openedNarrow()
          await resize(false)
          await waitFor(() => expect(pages()).toEqual(["sheet_3"]))
          fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
          close()
          await answer(0, outcome)
          if (how === "refused") {
            await waitFor(() => expect(pages()).toEqual(["sheet_3", "sheet_3"]))
            confirmLeave.mockResolvedValue(true)
            await answer(1, refused)
            expect(confirmLeave).toHaveBeenCalledOnce(); expect(confirmLeave.mock.calls[0][3]).toMatchObject({ leaves: "Budget.xlsx" }); expect(open()).toBe(true)
          }
          await waitFor(() => expect(shown()).not.toContain("sheet_3"))
        })
        it("its own Close stays its own when another document is picked after it", async () => {
          const resize = await openedNarrow()
          await resize(false)
          await waitFor(() => expect(pages()).toEqual(["sheet_3"]))
          fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
          press("other Word")
          await answer(0, refused)
          await waitFor(() => expect(pages()).toEqual(["sheet_3", "sheet_3"]))
          close()
          confirmLeave.mockResolvedValue(true)
          await answer(1, refused)
          expect(confirmLeave).toHaveBeenCalledOnce()
          await waitFor(() => expect(shown(), "what was picked is off").toEqual(["sheet_1"]))
        })
      })
    })
    it("a file that waited for a Word document opens nothing, and the panel stays closed", async () => {
      await lookingUp("Word")
      close()
      await late(found)
      expect(shown()).toEqual([]); expect(waiting()).toBeNull(); expect(open()).toBe(false); expect(confirmLeave).not.toHaveBeenCalled()
    })
    it("a page that cannot be found says nothing and leaves nothing", async () => {
      await lookingUp("Sheet")
      close()
      await late(() => fails(new Error("offline")))
      expect(screen.queryByText(/couldn’t be opened/)).toBeNull(); expect(waiting()).toBeNull()
      expect(shown()).toEqual(["sheet_1"]); expect(open()).toBe(false)
    })
    it.each([["stays", false], ["leaves", true]] as const)("asked for again it opens as ever, over a Sheet the person %s", async (_, leaves) => {
      await lookingUp("Sheet")
      close()
      const first = found
      lookup.wait = undefined
      confirmLeave.mockResolvedValue(leaves)
      press("chat Sheet")
      await waitFor(() => expect(editors.leaves).toHaveLength(1))
      await late(first)
      expect(open()).toBe(true); expect(shown()).toEqual(["sheet_1"])
      await finish(refused)
      await waitFor(() => expect(confirmLeave).toHaveBeenCalledOnce())
      await waitFor(() => expect(shown()).toEqual([leaves ? "sheet_3" : "sheet_1"]))
      expect(waiting()).toBeNull()
    })
    it("a Word document opened meanwhile stays when the page comes late", async () => {
      await lookingUp("Sheet")
      close()
      press("Word")
      await waitFor(() => expect(shown()).toEqual(["word_1", "sheet_1"]))
      await late(found)
      expect(shown()).toEqual(["word_1", "sheet_1"]); expect(open()).toBe(true)
      expect(editors.leaves).toHaveLength(0); expect(confirmLeave).not.toHaveBeenCalled()
    })
    it("another Sheet opened meanwhile stays when the page comes late", async () => {
      await lookingUp("Sheet")
      confirmLeave.mockResolvedValue(true)
      close()
      press("other Sheet")
      await waitFor(() => expect(editors.leaves).toHaveLength(1))
      await finish(refused)
      await waitFor(() => expect(shown()).toEqual(["sheet_2"]))
      await late(found)
      expect(shown()).toEqual(["sheet_2"]); expect(waiting()).toBeNull()
      expect(confirmLeave, "asked once, for the Sheet that was picked").toHaveBeenCalledOnce()
    })
  })
})
