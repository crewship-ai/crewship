import type { ChatAttachment } from "@/lib/crew-files/origins"
import type { ReactNode } from "react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"

// One document closes and saves while the person opens another. The real chat panel, the real Sheet panel, the real
// document viewer and their real leave guards: only the editor's frame is a stand-in. With a stand-in for the Sheet
// panel nothing guarded the way out, and the next document that never opened went unseen.
vi.mock("../virtual-conversation", () => ({ virtualChatEnabled: () => false, VirtualConversation: ({ footer }: { footer?: ReactNode }) => <>{footer}</> }))
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => false }))
const chat = vi.hoisted(() => ({
  turns: [{ id: "turn", role: "assistant", parts: [], timestamp: new Date() }],
  resendNotRun: vi.fn(), sendMessage: vi.fn(), stopGeneration: vi.fn(), regenerateLastTurn: vi.fn(), editAndResend: vi.fn(),
  loadHistory: vi.fn(), markHistoryUnavailable: vi.fn(), resubscribeSession: vi.fn(), isStreaming: false, connectionStatus: "connected",
}))
vi.mock("@/hooks/use-chat", () => ({ useChat: () => chat }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "user-1" } } }), useSession: () => ({ data: { user: { id: "user-1" } } }) }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-test", loading: false }) }))
vi.mock("@/hooks/use-pages", async original => ({ ...await original<typeof import("@/hooks/use-pages")>(), usePage: (_ws: string, slug: string) => ({
  page: slug.startsWith("@word_") ? { id: slug.slice(1), name: "Brief", nativeCraftApplication: "wordcraft" } : { id: slug.slice(1), name: "Plan", artifactKind: "sheet" }, loading: false, notFound: false }) }))
vi.mock("../right-rail", () => ({ RightRail: () => null }))
vi.mock("../right-drawer", () => ({ RightDrawer: ({ children }: { children: ReactNode }) => children }))
vi.mock("../right-panel", () => ({ RightPanel: () => null }))
vi.mock("../artifact/artifact-pane", () => ({ ArtifactPane: () => null }))
vi.mock("../composer/chat-composer", () => ({ ChatComposer: () => null }))
vi.mock("../turn-renderer", () => ({ TurnRenderer: () => null }))
vi.mock("../v5/v5-chat-panel-surface", async () => {
  const { useSheetPanel } = await import("../artifact-context/sheet/sheet-panel-context")
  const file = (id: string, filename: string): ChatAttachment => ({ id, chatId: "sess-1", filename, size: 10, contentType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", createdAt: "", storage: "output", path: `attachments/${id}` })
  return { V5ChatPanelSurface: ({ onOpenDocument, rightPanel }: { onOpenDocument: (att: ChatAttachment) => void; rightPanel: ReactNode }) => {
    const panel = useSheetPanel()
    return <>{panel?.openDocument && panel.realtimeFiles && <>
      <button onClick={() => panel.open("sheet_1")}>Open Sheet</button>
      <button onClick={() => panel.open("sheet_2")}>Open other Sheet</button>
      <button onClick={() => onOpenDocument(file("att-3", "Budget.xlsx"))}>Open chat Sheet</button>
      <button onClick={() => panel.openDocument?.("word_1")}>Open Word</button>
      <button onClick={() => panel.openDocument?.("word_2")}>Open other Word</button>
    </>}{rightPanel}</>
  } }
})
vi.mock("../v5/panel/chat-panel-region", () => ({ V5ChatPanelRegion: ({ openDocument }: { openDocument?: { content?: ReactNode } | null }) => <div data-v5-document-host="">{openDocument?.content}</div> }))
vi.mock("@/hooks/use-documents-availability", () => ({ useDocumentsAvailability: () => ({ gridcraftWorkbook: true, wordcraftNative: true }) }))
vi.mock("@/lib/crew-files/chat-document", async original => ({ ...await original<typeof import("@/lib/crew-files/chat-document")>(), openChatDocument: async () => ({ pageId: "sheet_3" }) }))
vi.mock("@/components/features/crew-files/readable-document", () => ({ hasReadableView: () => false }))
const confirmLeave = vi.hoisted(() => vi.fn())
vi.mock("../artifact-context/sheet/confirm-unsaved-sheet", async original => ({ ...await original<typeof import("../artifact-context/sheet/confirm-unsaved-sheet")>(), confirmLeaveUnsavedSheet: confirmLeave }))

type Outcome = { state: "released" } | { state: "unsaved"; reason: string }
const editors = vi.hoisted(() => ({ made: 0, /** Each time an editor was asked to save and leave. */ leaves: [] as { page: string; finish: (outcome: unknown) => void }[] }))
vi.mock("@/components/features/artifacts-library/native-editor", async () => {
  const { useEffect, useRef, useState } = await import("react")
  const { DocumentLeaveGuard } = await import("@/components/features/pages/document-leave-guard")
  type Ref = { current: unknown }
  type Props = { pageId: string; leaveRef?: Ref; prepareLeaveRef?: Ref; onStatus?: (status: unknown) => void; onStayed?: () => void }
  function Editor({ pageId, leaveRef, prepareLeaveRef, onStatus }: Props) {
    const [instance] = useState(() => ++editors.made), pending = useRef<Promise<Outcome> | null>(null), phase = useRef("saved")
    useEffect(() => {
      const report = (now: string) => { phase.current = now; onStatus?.({ ready: true, canEdit: true, editing: true, dirty: now !== "saved", phase: now, holder: null, holderIsMe: true, openProposals: 0, recoveredDrafts: 0, version: "3" }) }
      report("draft")
      // As the host: one leave at a time, whoever asks for it.
      const leave = () => pending.current ??= new Promise<Outcome>(resolve => {
        report("saving")
        editors.leaves.push({ page: pageId, finish: outcome => { pending.current = null; report((outcome as Outcome).state === "released" ? "saved" : "draft"); resolve(outcome as Outcome) } })
      })
      const savePhase = () => phase.current
      if (prepareLeaveRef) prepareLeaveRef.current = Object.assign(async () => (await leave()).state === "released", { savePhase })
      if (leaveRef) leaveRef.current = Object.assign(leave, { savePhase })
      return () => { if (prepareLeaveRef) prepareLeaveRef.current = null; if (leaveRef) leaveRef.current = null }
    }, []) // eslint-disable-line react-hooks/exhaustive-deps -- one opening
    return <p data-testid="editor" data-page={pageId} data-instance={instance} />
  }
  return { ArtifactNativeEditor: (props: Props) => <DocumentLeaveGuard leaveRef={props.leaveRef as never} off={Boolean(props.prepareLeaveRef)} onStayed={props.onStayed}>{guard =>
    <Editor {...props} leaveRef={guard.leaveRef} onStatus={status => { guard.onStatus(status as never); props.onStatus?.(status) }} />}</DocumentLeaveGuard> }
})

import { navigationAllowed, registerNavigationGuard } from "@/hooks/use-navigation-guard"
import { useDrawerStore } from "@/stores/drawer-store"
import { useV5PanelMemory } from "../v5/panel/panel-store"
import { ChatPanel } from "../chat-panel"
import { installMemoryStorage } from "../artifact-context/sheet/__tests__/memory-storage"

installMemoryStorage()
const json = (value: unknown) => new Response(JSON.stringify(value), { status: 200, headers: { "content-type": "application/json" } })
beforeEach(() => {
  editors.made = 0; editors.leaves.length = 0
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
afterEach(() => { cleanup() })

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
