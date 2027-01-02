import type { ChatAttachment } from "@/lib/crew-files/origins"
import type { ReactNode } from "react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"

// Letting the agent change the open Sheet, through the real ChatPanel and its own send.
vi.mock("../virtual-conversation", () => ({ virtualChatEnabled: () => false, VirtualConversation: ({ footer }: { footer?: ReactNode }) => <>{footer}</> }))
const chat = vi.hoisted(() => ({
  turns: [{ id: "saved-turn", role: "assistant", parts: [], timestamp: new Date() }],
  onSendRefused: undefined as undefined | ((reason: string) => void),
  resendNotRun: vi.fn(), sendMessage: vi.fn(), stopGeneration: vi.fn(), regenerateLastTurn: vi.fn(), editAndResend: vi.fn(),
  loadHistory: vi.fn(), markHistoryUnavailable: vi.fn(), resubscribeSession: vi.fn(),
  isStreaming: false, connectionStatus: "connected",
}))
const toast = vi.hoisted(() => ({ error: vi.fn(), loading: vi.fn(), dismiss: vi.fn(), success: vi.fn(), info: vi.fn() }))
const refs = vi.hoisted(() => ({ value: { refs: [] } as Record<string, unknown> }))
const access = vi.hoisted(() => ({ value: { allowed: true, max_sheets: 1 } as Record<string, unknown> }))
const extra = vi.hoisted(() => ({ metadata: undefined as Record<string, unknown> | undefined }))
const phone = vi.hoisted(() => ({ value: false }))
vi.mock("@/hooks/use-mobile", () => ({ useIsMobile: () => phone.value }))
vi.mock("@/hooks/use-chat", () => ({ useChat: (options: { onSendRefused: (reason: string) => void }) => {
  chat.onSendRefused = options.onSendRefused
  return chat
} }))
const viewer = vi.hoisted(() => ({ id: "user-1" }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: viewer.id } } }), useSession: () => ({ data: { user: { id: viewer.id } } }) }))
/** Until the list of workspaces is known, nobody may write: `canChat` is off. */
const workspaces = vi.hoisted(() => ({ loading: false }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-test", loading: workspaces.loading }) }))
vi.mock("@/hooks/use-pages", async () => ({ ...await vi.importActual("@/hooks/use-pages"), usePage: (_ws: string, slug: string) => ({ page: slug.startsWith("@word_") ? { id: slug.slice(1), name: "Brief", nativeCraftApplication: "wordcraft" } : { id: "pg_1", name: "Quarterly plan", artifactKind: "sheet" }, loading: false, notFound: false }) }))
vi.mock("../right-rail", () => ({ RightRail: () => null }))
vi.mock("../right-drawer", () => ({ RightDrawer: ({ children }: { children: ReactNode }) => children }))
vi.mock("../right-panel", () => ({ RightPanel: () => null }))
vi.mock("../artifact/artifact-pane", () => ({ ArtifactPane: () => null }))
vi.mock("../composer/slash-palette", () => ({ SlashPalette: () => null }))
const lateDraft = vi.hoisted(() => ({ clear: vi.fn(), enabled: false }))
const intake = vi.hoisted(() => ({ take: null as null | ((files: File[]) => File[]) }))
vi.mock("../artifact-context/sheet/sheet-from-file", () => ({ SheetFromFileRow: ({ file }: { file: File }) => <p data-testid="sheet-offer">{file.name}</p> }))
vi.mock("../composer/chat-composer", async () => {
  const { useSheetIntake } = await import("../artifact-context/sheet/sheet-intake")
  return { ChatComposer: ({ sendMessage, documentDraftRef }: { documentDraftRef: { current: (() => () => boolean) | null }; sendMessage: (text: string, metadata?: Record<string, unknown>) => unknown }) => {
    documentDraftRef.current = lateDraft.enabled ? () => lateDraft.clear : null
    intake.take = useSheetIntake()
    return <button type="button" onClick={() => void (extra.metadata ? sendMessage("Update it", extra.metadata) : sendMessage("Update it"))}>Send message</button>
  } }
})
const editor = vi.hoisted(() => ({ /** Editors made so far. */ made: 0, report: false, handBack: null as null | (() => Promise<{ state: string; reason?: string }>), status: undefined as undefined | ((s: unknown) => void), /** Still opening: says no version yet. */ silent: false, dirty: false, prepareLeave: null as (() => Promise<boolean>) | null }))
// What the editor reports once it opened: version 3, shown to a reader.
const opened = { ready: true, dirty: false, canEdit: true, editing: false, holder: null, holderIsMe: false, openProposals: 0, recoveredDrafts: 0, version: "3" }
vi.mock("../artifact-context/sheet/sheet-side-panel", async () => {
  const { useEffect, useRef, useState } = await import("react")
  const { useUnsavedNavigationGuard } = await import("@/hooks/use-unsaved-navigation-guard")
  const { useReportOpenDocument } = await import("../artifact-context/open-document")
  const refused = async () => false
  return { SheetSidePanel: ({ pageId, hidden, drawn, realtimeChatId, onClose, dirtyRef, prepareLeaveRef, handBackRef, onStatus, onStayed, onClosing, opensNext, onCancelNext }: { onClosing?: (closing: boolean) => void; opensNext?: boolean; onCancelNext?: () => void; onStayed?: () => void; pageId: string; hidden: boolean; drawn?: boolean; realtimeChatId?: string; onClose: () => void; dirtyRef?: { current: boolean }; prepareLeaveRef?: { current: unknown }; handBackRef?: { current: unknown }; onStatus?: (s: unknown) => void }) => {
    useReportOpenDocument(realtimeChatId, hidden || !editor.report ? null : { page_id: pageId, format: "xlsx", version: 3, view: "viewing" }, "Quarterly plan")
    if (dirtyRef) dirtyRef.current = editor.dirty
    // Like the editor itself: gone with it.
    useEffect(() => { if (!prepareLeaveRef) return; prepareLeaveRef.current = editor.prepareLeave; return () => { prepareLeaveRef.current = null } })
    if (handBackRef) handBackRef.current = editor.handBack
    editor.status = onStatus
    const [instance] = useState(() => ++editor.made)
    // Like the real panel: while it closes nothing leaves past it, and it lets go once it agreed. See chat-panel-close-then-open.
    const [leaving, setLeaving] = useState(false), closed = useRef(false)
    useUnsavedNavigationGuard(leaving, "", refused, { done: closed })
    const begins = (now: boolean) => { setLeaving(now); onClosing?.(now) }
    const close = () => { closed.current = true; try { onClose() } finally { closed.current = false } }
    useEffect(() => { if (!editor.silent) onStatus?.({ ready: true, dirty: false, canEdit: true, editing: false, holder: null, holderIsMe: false, openProposals: 0, recoveredDrafts: 0, version: "3" }) }, []) // eslint-disable-line react-hooks/exhaustive-deps -- once, as the editor opens
    return <div data-testid="sheet-editor" data-page-id={pageId} data-instance={instance} data-opens-next={Boolean(opensNext)} data-drawn={!hidden || Boolean(drawn)}><button onClick={() => begins(true)}>Closing begins</button><button onClick={() => begins(false)}>Stay while closing</button><button onClick={onCancelNext}>Close pressed again</button><button onClick={close}>Close test Sheet</button><button onClick={onStayed}>Stay in the Sheet</button><span data-testid="sheet-panel-state" data-dirty={editor.dirty} /></div>
  } }
})
vi.mock("../turn-renderer", async () => {
  const { useSheetPanel } = await import("../artifact-context/sheet/sheet-panel-context")
  return { TurnRenderer: () => { const panel = useSheetPanel(); return panel ? <><button type="button" onClick={() => panel.open("pg_1")}>Open Sheet</button><button type="button" onClick={() => panel.open("pg_2")}>Open second workbook</button><button type="button" onClick={() => panel.noteChanged("pg_2")}>Agent made a workbook</button></> : null } }
})
vi.mock("../v5/v5-chat-panel-surface", async () => {
  const { useSheetPanel } = await import("../artifact-context/sheet/sheet-panel-context")
  return { V5ChatPanelSurface: ({ composer, aboveComposer, rightPanel, onOpenDocument, sendAgain, cards, threadFooter }: { threadFooter?: ReactNode; cards?: { onOpenDocument?: (target: unknown, opener: HTMLElement) => void }; sendAgain?: { label?: string; run: () => void }; onOpenDocument: (att: ChatAttachment) => void; composer: ReactNode; aboveComposer: ReactNode; rightPanel: ReactNode }) => {
    const panel = useSheetPanel()
    return <><button onClick={() => onOpenDocument({ id: "att-2", chatId: "sess-1", filename: "Budget.xlsx", size: 10, contentType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", createdAt: "", storage: "output", path: "attachments/att-2" })}>Open the workbook at any width</button>
    {panel?.openDocument && <>
      <button onClick={() => panel.open("pg_1")}>Open Sheet</button>
      <button onClick={() => panel.open("pg_2")}>Open second workbook</button>
      <button onClick={() => panel.open("pg_3")}>Open third workbook</button>
      {panel.realtimeFiles && <button onClick={() => onOpenDocument({ id: "att-2", chatId: "sess-1", filename: "Budget.xlsx", size: 10, contentType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", createdAt: "", storage: "output", path: "attachments/att-2" })}>Open file B</button>}
      <button onClick={() => onOpenDocument({ id: "att-3", chatId: "sess-1", filename: "Brief.docx", size: 10, contentType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document", createdAt: "", storage: "output", path: "attachments/att-3" })}>Open attachment</button>
      <button onClick={() => panel.noteDocument?.("pg_2")}>Agent saved Brief</button>
      <button onClick={() => panel.openDocument?.("word_2")}>Open Word</button>
      <button onClick={() => panel.openDocument?.("word_3")}>Open other Word</button>
      <button onClick={event => cards?.onOpenDocument?.({ workspaceId: "ws-test", pageId: "doc_9", type: "document", mode: "latest" }, event.currentTarget)}>Open document card</button>
      <button onClick={() => panel.noteProject?.("app-1")}>Agent made an App</button>
    </>}{sendAgain && <button onClick={sendAgain.run}>{sendAgain.label || "Send again"}</button>}{linkedItems.on && threadFooter}{aboveComposer}{composer}{rightPanel}</>
  } }
})
vi.mock("../v5/panel/chat-panel-region", async original => {
  const { useV5SessionMemory } = await original<typeof import("../v5/panel/chat-panel-region")>()
  const { v5PanelMemoryKey } = await import("../v5/panel/panel-store")
  return { V5ChatPanelRegion: (props: import("../v5/panel/chat-panel-region").V5ChatPanelRegionProps) => {
    const { workspaceId, agentId, sessionId } = props
    useV5SessionMemory({ sessionKey: v5PanelMemoryKey({ userId: props.viewerId, workspaceId, agentId, sessionId }), document: props.openDocument, canRestore: props.canRestoreDocument, restoreDocument: props.restoreDocument })
    return <div data-v5-document-host="" data-testid="document-host" data-can-restore={props.canRestoreDocument}>{props.openDocument?.content}</div>
  } }
})
vi.mock("@/hooks/use-documents-availability", () => ({ useDocumentsAvailability: () => ({ gridcraftWorkbook: true, wordcraftNative: true, ...(saved.on ? { data: true } : {}) }) }))
const saved = vi.hoisted(() => ({ on: false }))
/** Artifacts linked to the conversation, which open in the same place as the document. */
const linkedItems = vi.hoisted(() => ({ on: false }))
vi.mock("../artifact-context/use-artifact-context-enabled", async original => {
  const real = await original<typeof import("../artifact-context/use-artifact-context-enabled")>()
  return { ...real, useArtifactContextEnabled: () => { const enabled = real.useArtifactContextEnabled(); return linkedItems.on || enabled } }
})
vi.mock("../artifact-context/artifact-context-cards", () => ({ ArtifactContextCards: ({ onOpen }: { onOpen: (target: unknown, title: string, opener: HTMLElement | null) => void }) =>
  <button onClick={event => onOpen({ workspaceId: "ws-test", pageId: "linked_1", type: "document", mode: "latest" }, "Linked", event.currentTarget)}>Open linked artifact</button> }))
vi.mock("../artifact-context/linked-artifact-panel", () => ({ LinkedArtifactPanel: () => <p>Linked artifact is open</p> }))
vi.mock("../artifacts/saved-document-panel", () => ({ SavedDocumentPanel: ({ target }: { target: unknown }) => target ? <p data-testid="saved-document">Saved document</p> : null }))
vi.mock("@/components/features/artifacts-library/kinds/chat-artifact-panel", () => ({ ChatArtifactPanel: () => <p>App is open</p> }))
/** Each reading of the chat's files, which a remembered attachment waits for. */
const lists = vi.hoisted(() => [] as Promise<unknown>[])
vi.mock("@/lib/crew-files/origins", async original => {
  const real = await original<typeof import("@/lib/crew-files/origins")>()
  return { ...real, listChatAttachments: (...args: Parameters<typeof real.listChatAttachments>) => {
    const list = real.listChatAttachments(...args)
    lists.push(list)
    return list
  } }
})
vi.mock("@/lib/crew-files/chat-document", async original => ({
  ...await original<typeof import("@/lib/crew-files/chat-document")>(), openChatDocument: async () => ({ pageId: "pg_2" }),
}))
const word = vi.hoisted(() => ({ leave: vi.fn(), confirm: vi.fn(), dirty: true, /** What else the editor says of itself. */ says: {} as Record<string, unknown> }))
vi.mock("../artifact-context/sheet/confirm-unsaved-sheet", async original => ({
  ...await original<typeof import("../artifact-context/sheet/confirm-unsaved-sheet")>(), confirmLeaveUnsavedSheet: word.confirm,
}))
vi.mock("@/components/features/crew-files/readable-document", () => ({ hasReadableView: () => false }))
vi.mock("@/components/features/artifacts-library/native-editor", async () => {
  const { useEffect } = await import("react")
  const { DocumentLeaveGuard } = await import("@/components/features/pages/document-leave-guard")
  const Editor = ({ leaveRef, onStatus, onStayed }: { onStayed?: () => void; leaveRef: { current: unknown }; onStatus: (value: unknown) => void }) => {
    useEffect(() => {
      leaveRef.current = word.leave
      onStatus({ ...opened, version: "5", dirty: word.dirty, ...word.says })
    }, []) // eslint-disable-line react-hooks/exhaustive-deps -- one opening
    return <p>Word is open<button onClick={onStayed}>Stay in Word</button></p>
  }
  // In the guard every Craft document has.
  return { ArtifactNativeEditor: ({ leaveRef, onStatus, onStayed }: { onStayed?: () => void; leaveRef: { current: never }; onStatus: (value: unknown) => void }) =>
    <DocumentLeaveGuard leaveRef={leaveRef} onStayed={onStayed}>{guard => <Editor leaveRef={guard.leaveRef} onStayed={onStayed} onStatus={value => { guard.onStatus(value as never); onStatus(value) }} />}</DocumentLeaveGuard> }
})
vi.mock("sonner", () => ({ toast }))

import { useV5PanelMemory, v5PanelMemoryKey } from "../v5/panel/panel-store"
import { useDrawerStore } from "@/stores/drawer-store"
import { useArtifactStore } from "@/stores/artifact-store"
import { ChatPanel } from "../chat-panel"
import { installMemoryStorage } from "../artifact-context/sheet/__tests__/memory-storage"

installMemoryStorage()

const memoryOf = (userId: string) => v5PanelMemoryKey({ userId, workspaceId: "ws-test", agentId: "agent-1", sessionId: "sess-1" })!
const KEY = memoryOf("user-1")

const json = (value: unknown) => new Response(JSON.stringify(value), { status: 200, headers: { "content-type": "application/json" } })
beforeEach(() => {
  lists.length = 0
  viewer.id = "user-1"
  word.dirty = true
  word.says = {}
  saved.on = false
  linkedItems.on = false
  word.leave.mockReset().mockResolvedValue({ state: "released" })
  word.confirm.mockReset().mockResolvedValue(false)
  useV5PanelMemory.setState({ sessions: {} })
  useDrawerStore.setState({ open: true, activeTab: "artifacts" })
  sessionStorage.clear()
  extra.metadata = undefined
  access.value = { allowed: true, max_sheets: 1 }
  refs.value = { refs: [] }
  phone.value = false
  workspaces.loading = false
  editor.report = false
  editor.handBack = null
  editor.silent = false
  editor.dirty = false
  editor.prepareLeave = null
  chat.sendMessage.mockReset()
  chat.sendMessage.mockReturnValue(true)
  toast.error.mockReset()
  toast.info.mockReset()
  global.fetch = vi.fn((input: RequestInfo | URL) => {
    const path = String(input)
    if (path.includes("/craft/agent-access")) return Promise.resolve(json(access.value))
    if (path.includes("/artifact-refs")) return Promise.resolve(json(refs.value))
    return Promise.resolve(json(path.includes("/execution-profile") ? { mode: "trusted" } : path.includes("/messages") ? { messages: [] } : path.includes("/participants") ? { participants: [] } : {}))
  }) as typeof fetch
})
afterEach(() => { cleanup(); fireEvent.pointerDown(document.body) })

const openSheet = async () => {
  render(<ChatPanel agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
  fireEvent.click(await screen.findByRole("button", { name: "Open Sheet" }))
  const toggle = await screen.findByRole("switch", { name: /Allow agent edits/ })
  // Usable once the server answered and the editor said which version it shows.
  await waitFor(() => expect(toggle).toBeEnabled())
  return toggle
}
const send = () => fireEvent.click(screen.getByRole("button", { name: "Send message" }))

it.each(["visible", "close", "memory", "work"] as const)("restores only visible Sheet context after remount (%s)", async action => {
  editor.report = true
  const mount = () => render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
  const first = mount()
  fireEvent.click(await screen.findByText("Open Sheet"))
  await waitFor(() => expect(screen.getByRole("switch")).toBeChecked())
  expect(useV5PanelMemory.getState().sessions[KEY].document).toEqual({ kind: "sheet", pageId: "pg_1" })
  if (action !== "visible") act(() => useDrawerStore.setState(action === "close" ? { open: false } : { activeTab: action }))
  first.unmount()
  useDrawerStore.setState({ open: true, activeTab: "artifacts" })
  mount()
  await screen.findByText("Open Sheet")
  if (action === "visible") {
    await waitFor(() => expect(screen.getByRole("switch")).toBeChecked())
    expect(screen.getByTestId("sheet-editor")).toBeVisible()
    send()
    await waitFor(() => expect(chat.sendMessage.mock.calls[0]?.[1]).toEqual({
      artifact_refs: [{ page_id: "pg_1", version: "3" }],
      open_document: { page_id: "pg_1", format: "xlsx", version: 3, view: "viewing" },
    }))
    return
  }
  expect(screen.queryByTestId("sheet-editor")).toBeNull()
  send()
  expect(chat.sendMessage.mock.calls[0][1]).toBeUndefined()
})

it("forgets a restored Sheet when the person closes its editor", async () => {
  useV5PanelMemory.getState().remember(KEY, { tab: "artifacts", document: { kind: "sheet", pageId: "pg_1" } })
  render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
  fireEvent.click(await screen.findByText("Close test Sheet"))
  expect(useV5PanelMemory.getState().sessions[KEY].document).toBeNull()
  send()
  expect(chat.sendMessage).toHaveBeenCalledWith("Update it")
})

it.each([403, 404])("sends no document when the restored Sheet cannot be opened (%s)", async status => {
  editor.silent = true
  useV5PanelMemory.getState().remember(KEY, { tab: "artifacts", document: { kind: "sheet", pageId: "pg_1" } })
  const fetch = global.fetch
  global.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => String(input).includes("/craft/agent-access")
    ? Promise.resolve(new Response(null, { status })) : fetch(input, init)) as typeof fetch
  render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
  await screen.findByText(/Whether the agent may change this Sheet could not be checked/)
  send()
  await waitFor(() => expect(chat.sendMessage).toHaveBeenCalledWith("Update it"))
})

it("waits for the restored editor to display a version before sending it", async () => {
  editor.silent = true
  useV5PanelMemory.getState().remember(KEY, { tab: "artifacts", document: { kind: "sheet", pageId: "pg_1" } })
  render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
  await screen.findByRole("switch")
  send()
  expect(chat.sendMessage).not.toHaveBeenCalled()
  act(() => editor.status?.(opened))
  await waitFor(() => expect(chat.sendMessage).toHaveBeenCalledWith("Update it", { artifact_refs: [{ page_id: "pg_1", version: "3" }] }))
})

it.each(["close", "memory"] as const)("leaves a hidden Sheet mounted and offers it for only one read-only message (%s)", async action => {
  editor.report = true
  render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
  fireEvent.click(await screen.findByRole("button", { name: "Open Sheet" }))
  await waitFor(() => expect(screen.getByRole("switch", { name: /Allow agent edits/ })).toBeChecked())
  const mounted = screen.getByTestId("sheet-editor")
  act(() => useDrawerStore.setState(action === "close" ? { open: false } : { activeTab: "memory" }))
  send()
  await waitFor(() => expect(chat.sendMessage).toHaveBeenCalledTimes(1))
  expect(chat.sendMessage.mock.calls[0][1]).toBeUndefined()
  expect(mounted).toBeInTheDocument()
  // Its editor saves only while the browser draws it.
  expect(mounted).toHaveAttribute("data-drawn", "true")
  fireEvent.click(await screen.findByRole("button", { name: /^Attach Quarterly plan/ }))
  chat.sendMessage.mockReturnValueOnce(false)
  send()
  expect(await screen.findByRole("button", { name: /^Remove Quarterly plan/ })).toBeInTheDocument()
  send()
  await waitFor(() => expect(chat.sendMessage).toHaveBeenCalledTimes(3))
  expect(chat.sendMessage.mock.calls[2][1]).toEqual({ open_document: { page_id: "pg_1", format: "xlsx", version: 3, view: "viewing" } })
  send()
  await waitFor(() => expect(chat.sendMessage).toHaveBeenCalledTimes(4))
  expect(chat.sendMessage.mock.calls[3][1]).toBeUndefined()
})

describe("a document that is not a Sheet, after the chat was left and entered again", () => {
  const mount = () => render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
  const files = [{ id: "att-3", filename: "Brief.docx", size_bytes: 10, content_type: "", created_at: "", storage: "output", path: "attachments/att-3" }]
  const listed = (rows: unknown[]) => {
    const fetch = global.fetch
    global.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => String(input).includes("/chats/sess-1/attachments?") ? Promise.resolve(json(rows)) : fetch(input, init)) as typeof fetch
  }
  /** The chat may bring its document back, and what it asked for (the first `asked` readings) has been answered and used. */
  const broughtBack = async (asked = lists.length) => {
    await waitFor(() => expect(screen.getByTestId("document-host")).toHaveAttribute("data-can-restore", "true"))
    await act(async () => { await Promise.allSettled(lists.slice(0, asked)) })
  }
  /** Not even a document that is still opening. */
  const nothingOpen = () => expect(screen.getByTestId("document-host")).toBeEmptyDOMElement()
  const kinds = [["Open Word", "Close document"], ["Open attachment", "Back to files"]] as const

  it.each(kinds)("%s: opens again", async open => {
    listed(files)
    const first = mount()
    fireEvent.click(await screen.findByText(open))
    await screen.findByText("Word is open")
    first.unmount()
    mount()
    expect(await screen.findByText("Word is open")).toBeInTheDocument()
  })

  it.each(kinds)("%s: closed by the person, it stays closed and is not offered, even when the agent changes it", async (open, close) => {
    listed(files)
    const first = mount()
    fireEvent.click(await screen.findByText(open))
    await screen.findByText("Word is open")
    fireEvent.click(screen.getByRole("button", { name: close }))
    await waitFor(() => expect(screen.queryByText("Word is open")).toBeNull())
    expect(screen.queryByRole("button", { name: /^Attach (Brief|Document)/ })).toBeNull()
    first.unmount()
    mount()
    // The attachment's page is pg_2, the one the agent saves here.
    if (open === "Open attachment") fireEvent.click(await screen.findByText("Agent saved Brief"))
    await screen.findByText("Open Word")
    await broughtBack()
    nothingOpen()
    expect(screen.queryByText("Open document result")).toBeNull()
  })

  it.each(kinds)("%s: another person in the same browser gets neither what was open nor what was closed", async (open, close) => {
    listed(files)
    const first = mount()
    fireEvent.click(await screen.findByText(open))
    await screen.findByText("Word is open")
    first.unmount()

    viewer.id = "user-2"
    const second = mount()
    await screen.findByText("Open Word")
    await broughtBack()
    nothingOpen()
    fireEvent.click(screen.getByText(open))
    await screen.findByText("Word is open")
    fireEvent.click(screen.getByRole("button", { name: close }))
    await waitFor(() => expect(screen.queryByText("Word is open")).toBeNull())
    second.unmount()

    // What the second person closed is still open for the first one.
    viewer.id = "user-1"
    mount()
    expect(await screen.findByText("Word is open")).toBeInTheDocument()
  })

  /** The list of chat files answers only when told to. */
  const held = () => {
    const fetch = global.fetch
    const answers: (() => void)[] = []
    global.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => String(input).includes("/chats/sess-1/attachments?")
      ? new Promise<Response>(resolve => { answers.push(() => resolve(json(files))) }) : fetch(input, init)) as typeof fetch
    return answers
  }
  const panel = () => <ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />

  it("drops an answer asked for by the person before, and leaves the next one's document alone", async () => {
    const answers = held()
    useV5PanelMemory.getState().remember(KEY, { tab: "artifacts", document: { kind: "attachment", attachmentId: "att-3" } })
    const view = render(panel())
    await waitFor(() => expect(answers.length).toBeGreaterThan(0))
    const asked = answers.length
    viewer.id = "user-2"
    view.rerender(panel())
    fireEvent.click(await screen.findByText("Open Word"))
    const editor = await screen.findByText("Word is open")
    answers.slice(0, asked).forEach(answer => answer())
    await broughtBack(asked)
    expect(editor).toBeInTheDocument()
    expect(useV5PanelMemory.getState().sessions[memoryOf("user-2")].document).toEqual({ kind: "page", pageId: "word_2" })
  })

  it("takes only the answer of the present visit when the person before comes back", async () => {
    const answers = held()
    useV5PanelMemory.getState().remember(KEY, { tab: "artifacts", document: { kind: "attachment", attachmentId: "att-3" } })
    const view = render(panel())
    await waitFor(() => expect(answers.length).toBeGreaterThan(0))
    const asked = answers.length
    viewer.id = "user-2"
    view.rerender(panel())
    viewer.id = "user-1"
    view.rerender(panel())
    await waitFor(() => expect(answers.length).toBeGreaterThan(asked))
    answers.slice(0, asked).forEach(answer => answer())
    await broughtBack(asked)
    nothingOpen()
    answers.slice(asked).forEach(answer => answer())
    expect(await screen.findByText("Word is open")).toBeInTheDocument()
  })

  it("stays closed when the person closes the panel while the document is being brought back", async () => {
    const answers = held()
    useV5PanelMemory.getState().remember(KEY, { tab: "artifacts", document: { kind: "attachment", attachmentId: "att-3" } })
    render(panel())
    await waitFor(() => expect(answers.length).toBeGreaterThan(0))
    act(() => useDrawerStore.getState().setOpen(false))
    answers.forEach(answer => answer())
    await broughtBack()
    nothingOpen()
    expect(useDrawerStore.getState().open).toBe(false)
  })

  it("does not open a chat file that is no longer there", async () => {
    listed([])
    useV5PanelMemory.getState().remember(KEY, { tab: "artifacts", document: { kind: "attachment", attachmentId: "att-3" } })
    mount()
    await waitFor(() => expect(vi.mocked(global.fetch).mock.calls.some(([url]) => String(url).includes("/attachments?"))).toBe(true))
    await broughtBack()
    nothingOpen()
  })
})

it("recognizes an attachment by its resolved page even after manual close", async () => {
  render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
  fireEvent.click(await screen.findByText("Open attachment"))
  const editor = await screen.findByText("Word is open")
  const update = screen.getByText("Agent saved Brief")
  fireEvent.click(update)
  expect(editor).toBeInTheDocument()
  expect(screen.queryByText("Open document result")).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
  await waitFor(() => expect(editor).not.toBeInTheDocument())
  fireEvent.click(update)
  expect(screen.queryByRole("button", { name: "Close document" })).toBeNull()
})

describe("Keep editing, after leaving the chat was asked about", () => {
  const start = async () => {
    render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
    fireEvent.click(await screen.findByRole("button", { name: "Open Sheet" }))
    await screen.findByTestId("sheet-editor")
  }
  it.each(["closed panel", "Work", "Memory"])("shows the Sheet again from behind: %s", async where => {
    await start()
    act(() => useDrawerStore.setState(where === "closed panel" ? { open: false } : { activeTab: where === "Work" ? "work" : "memory" }))
    fireEvent.click(screen.getByRole("button", { name: "Stay in the Sheet" }))
    expect(useDrawerStore.getState()).toMatchObject({ open: true, activeTab: "artifacts" })
  })
  it("shows the Sheet the question was about, not the document lying over it", async () => {
    word.dirty = false
    await start()
    fireEvent.click(screen.getByRole("button", { name: "Open Word" }))
    await screen.findByText("Word is open")
    fireEvent.click(screen.getByRole("button", { name: "Stay in the Sheet" }))
    await waitFor(() => expect(screen.queryByText("Word is open")).toBeNull())
    expect(screen.getByTestId("sheet-editor")).toBeInTheDocument()
  })
  it("shows the Word document over the Sheet when the question was about it", async () => {
    await start()
    fireEvent.click(screen.getByRole("button", { name: "Open Word" }))
    await screen.findByText("Word is open")
    act(() => useDrawerStore.setState({ open: false }))
    fireEvent.click(screen.getByRole("button", { name: "Stay in Word" }))
    expect(useDrawerStore.getState()).toMatchObject({ open: true, activeTab: "artifacts" })
    expect(screen.getByText("Word is open")).toBeInTheDocument()
  })
})

it.each([["a document", ["Open Word"], "Word is open"], ["a document card", ["Open document card"], "Saved document"], ["an App", ["Agent made an App", "Open App result"], "App is open"]] as const)("keeps a Sheet covered by %s drawn, so its editor can still save", async (_, press, shown) => {
  saved.on = true
  render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
  fireEvent.click(await screen.findByRole("button", { name: "Open Sheet" }))
  const sheet = await screen.findByTestId("sheet-editor")
  for (const name of press) fireEvent.click(await screen.findByText(name))
  await screen.findByText(shown)
  expect(screen.getByTestId("sheet-editor")).toBe(sheet)
  expect(sheet).toHaveAttribute("data-drawn", "true")
  expect(sheet.closest(".hidden, [hidden]")).toBeNull()
})
it("keeps a covered Sheet mounted without sending its edit consent with a Word message", async () => {
  render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
  fireEvent.click(await screen.findByRole("button", { name: "Open Sheet" }))
  await waitFor(() => expect(screen.getByRole("switch", { name: /Allow agent edits/ })).toBeChecked())
  const sheet = screen.getByTestId("sheet-editor")
  fireEvent.click(screen.getByRole("button", { name: "Open Word" }))
  await screen.findByText("Word is open")
  expect(sheet).toBeInTheDocument()
  send()
  await waitFor(() => expect(chat.sendMessage).toHaveBeenCalled())
  expect(chat.sendMessage.mock.calls[0][1]).toEqual({
    open_document: { page_id: "word_2", version: 5, format: "docx", view: "viewing" },
  })
})

it.each(["saved", "refused", "another document"])("hands a workbook to a dirty Sheet panel after preparation: %s", async outcome => {
  let finish!: (saved: boolean) => void
  const prepare = vi.fn(() => new Promise<boolean>(resolve => { finish = resolve }))
  editor.dirty = true
  editor.prepareLeave = prepare
  render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
  fireEvent.click(await screen.findByRole("button", { name: "Open Sheet" }))
  const first = await screen.findByTestId("sheet-editor")
  fireEvent.click(await screen.findByRole("button", { name: "Open file B" }))
  await waitFor(() => expect(prepare).toHaveBeenCalledOnce())
  expect(first).toHaveAttribute("data-page-id", "pg_1")
  if (outcome === "another document") {
    fireEvent.click(screen.getByRole("button", { name: "Open Word" }))
    await screen.findByText("Word is open")
  }
  await act(async () => finish(outcome !== "refused"))
  expect(screen.queryByTestId("chat-attachment-opening")).toBeNull()
  if (outcome === "saved") {
    expect(screen.getByTestId("sheet-editor")).toHaveAttribute("data-page-id", "pg_2")
  } else {
    expect(first).toBeInTheDocument()
    expect(first).toHaveAttribute("data-page-id", "pg_1")
    if (outcome === "another document") expect(screen.getByText("Word is open")).toBeVisible()
    else {
      expect(word.confirm).toHaveBeenCalledOnce()
      expect(screen.getByTestId("sheet-panel-state")).toHaveAttribute("data-dirty", "true")
    }
  }
})

async function coverDetachedSheet() {
  render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
  fireEvent.click(await screen.findByRole("button", { name: "Open Sheet" }))
  fireEvent.click(await screen.findByRole("button", { name: "Remove Quarterly plan from this message" }))
  fireEvent.click(screen.getByRole("button", { name: "Open Word" }))
  await screen.findByText("Word is open")
}

it("opens the same Sheet only after Word finishes saving", async () => {
  await coverDetachedSheet()
  let saved!: () => void
  word.leave.mockImplementationOnce(() => new Promise(resolve => { saved = () => resolve({ state: "released" }) }))
  fireEvent.click(screen.getByRole("button", { name: "Open Sheet" }))
  expect(word.leave).toHaveBeenCalledOnce()
  expect(screen.getByText("Word is open")).toBeVisible()
  expect(screen.queryByRole("group", { name: "Sheet for this message" })).toBeNull()
  await act(async () => saved())
  expect(screen.queryByText("Word is open")).toBeNull()
  expect(await screen.findByRole("group", { name: "Sheet for this message" })).toBeVisible()
})

it.each([false, true])("keeps the Sheet detached on uncover (refused switch: %s)", async refused => {
  await coverDetachedSheet()
  if (refused) {
    word.leave.mockResolvedValueOnce({ state: "unsaved", reason: "local-only" })
    fireEvent.click(screen.getByRole("button", { name: "Open Sheet" }))
    await waitFor(() => expect(word.confirm).toHaveBeenCalled())
    expect(screen.getByText("Word is open")).toBeVisible()
  }
  fireEvent.click(screen.getByRole("button", { name: "Close document" }))
  await waitFor(() => expect(screen.queryByText("Word is open")).toBeNull())
  expect(screen.getByTestId("sheet-editor")).toBeVisible()
  expect(screen.queryByRole("group", { name: "Sheet for this message" })).toBeNull()
  send()
  expect(chat.sendMessage).toHaveBeenCalledWith("Update it")
})

it("defaults to the visible Sheet version and lets the person turn agent edits off", async () => {
  const toggle = await openSheet()
  expect(toggle).toBeChecked()
  send()
  expect(chat.sendMessage).toHaveBeenLastCalledWith("Update it", { artifact_refs: [{ page_id: "pg_1", version: "3" }] })
  fireEvent.click(toggle)
  send()
  expect(chat.sendMessage).toHaveBeenLastCalledWith("Update it")
  expect(toggle).not.toBeChecked()
})

it("asks for a fresh Allow after refusal and waits until the editor shows the current version", async () => {
  access.value = { allowed: true, head_version: "3" }
  const toggle = await openSheet()
  send()
  expect(chat.sendMessage).toHaveBeenCalledTimes(1)
  access.value = { allowed: true, head_version: "4" }
  act(() => chat.onSendRefused?.("consent_stale"))
  expect(toggle).not.toBeChecked()
  expect(screen.getByText(/Turn Allow agent edits on again/)).toBeVisible()
  send()
  expect(chat.sendMessage).toHaveBeenCalledTimes(1)
  expect(toggle).toBeDisabled()

  act(() => editor.status?.({ ...opened, version: "4" }))
  await waitFor(() => expect(toggle).toBeEnabled())
  fireEvent.click(toggle)
  send()
  expect(chat.sendMessage).toHaveBeenLastCalledWith("Update it", { artifact_refs: [{ page_id: "pg_1", version: "4" }] })
  expect(screen.queryByText(/Turn Allow agent edits on again/)).toBeNull()
})

it("offers the new Sheet instead of replacing a saved Sheet", async () => {
  await openSheet()
  fireEvent.click(screen.getByRole("button", { name: "Agent made a workbook" }))
  expect(screen.getByTestId("sheet-editor")).toHaveAttribute("data-page-id", "pg_1")
  fireEvent.click(await screen.findByRole("button", { name: "Open Sheet result" }))
  expect(screen.getByTestId("sheet-editor")).toHaveAttribute("data-page-id", "pg_2")
})

it("keeps the original Sheet after unsaved work is saved", async () => {
  await openSheet()
  editor.dirty = true
  act(() => editor.status?.({ ...opened, dirty: true, editing: true }))
  await waitFor(() => expect(screen.getByTestId("sheet-panel-state")).toHaveAttribute("data-dirty", "true"))
  const save = vi.fn(() => Promise.resolve(true))
  editor.prepareLeave = save
  fireEvent.click(screen.getByRole("button", { name: "Agent made a workbook" }))
  await act(async () => { await new Promise(resolve => setTimeout(resolve, 50)) })
  expect(screen.getByTestId("sheet-editor")).toHaveAttribute("data-page-id", "pg_1")
  editor.dirty = false
  act(() => editor.status?.({ ...opened, version: "4", editing: true }))
  await act(async () => { await new Promise(resolve => setTimeout(resolve, 1700)) })
  expect(screen.getByTestId("sheet-editor")).toHaveAttribute("data-page-id", "pg_1")
})

it("keeps the choice when the message did not go", async () => {
  chat.sendMessage.mockReturnValue(false)
  await openSheet()
  send()
  expect(screen.getByRole("switch")).toBeChecked()
})

it("never drops the choice silently: a message that carries something else is held and says why", async () => {
  await openSheet()
  extra.metadata = { document_create_intent: { name: "x" } }
  send()
  expect(chat.sendMessage).not.toHaveBeenCalled()
  expect(toast.error).toHaveBeenCalledWith(expect.stringContaining("cannot also let the agent change the Sheet"))
})

it("removed from the message, the Sheet stays open and is not sent", async () => {
  await openSheet()
  fireEvent.click(screen.getByRole("button", { name: "Remove Quarterly plan from this message" }))
  expect(screen.queryByRole("switch")).toBeNull()
  expect(screen.getByTestId("sheet-editor")).toBeInTheDocument()
  send()
  expect(chat.sendMessage).toHaveBeenCalledWith("Update it")
})

it("offers an added workbook as a Sheet and still attaches it; an ordinary file is left alone", async () => {
  render(<ChatPanel agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
  await screen.findByRole("button", { name: "Open Sheet" })
  const book = new File(["x"], "Budget.xlsx"), text = new File(["x"], "notes.txt")
  let attach: File[] | undefined
  act(() => { attach = intake.take?.([book, text]) })
  expect(attach).toEqual([book, text])
  expect(await screen.findByTestId("sheet-offer")).toHaveTextContent("Budget.xlsx")
})

it("binds consent to the visible version without handing editing back while a local draft is pending", async () => {
  editor.handBack = vi.fn(async () => ({ state: "kept", reason: "unsaved" }))
  expect(await openSheet()).toBeChecked()
  act(() => editor.status?.({ ...opened, dirty: true, editing: true, holderIsMe: true }))
  send()
  expect(chat.sendMessage).toHaveBeenCalledWith("Update it", { artifact_refs: [{ page_id: "pg_1", version: "3" }] })
  expect(editor.handBack).not.toHaveBeenCalled()
})

it("finds a Sheet opened here again after a reload", async () => {
  const first = render(<ChatPanel agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
  fireEvent.click(await screen.findByRole("button", { name: "Open Sheet" }))
  await screen.findByTestId("sheet-editor")
  first.unmount()
  render(<ChatPanel agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
  const links = await screen.findByRole("region", { name: "Sheets in this conversation" })
  fireEvent.click(within(links).getByRole("button", { name: "Open Quarterly plan" }))
  expect(await screen.findByTestId("sheet-editor")).toBeInTheDocument()
})

it("asks the server about this Sheet in this chat, and offers no choice it would refuse", async () => {
  access.value = { allowed: false, reason: "not_attached", detail: "not_in_personal_space", message: "Only a Sheet in your own private space.", max_sheets: 1 }
  render(<ChatPanel agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
  fireEvent.click(await screen.findByRole("button", { name: "Open Sheet" }))
  expect(await screen.findByText("Only a Sheet in your own private space.")).toBeInTheDocument()
  expect(screen.queryByRole("switch")).toBeNull()
  expect(vi.mocked(global.fetch).mock.calls.some(([url]) => String(url).includes("/api/v1/pages/%40pg_1/craft/agent-access?workspace_id=ws-test&chat_id=sess-1"))).toBe(true)
  send()
  expect(chat.sendMessage).toHaveBeenCalledWith("Update it")
})

it("binds the next message to the latest visible committed version", async () => {
  expect(await openSheet()).toBeChecked()
  act(() => editor.status?.({ ...opened, version: "4" }))
  send()
  expect(chat.sendMessage).toHaveBeenCalledWith("Update it", { artifact_refs: [{ page_id: "pg_1", version: "4" }] })
})

it("lists the Sheets the server says messages in this conversation carried, in any browser", async () => {
  refs.value = { refs: [
    { message_id: "m1", page_id: "pg_1", slug: "plan", name: "Quarterly plan", application: "gridcraft", created_at: "2026-11-25T10:00:00Z" },
    { message_id: "m2", page_id: "pg_doc", slug: "memo", name: "Memo", application: "wordcraft", created_at: "2026-11-25T10:01:00Z" },
  ] }
  render(<ChatPanel agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
  const links = await screen.findByRole("region", { name: "Sheets in this conversation" })
  expect(within(links).getAllByRole("listitem")).toHaveLength(1)
  expect(vi.mocked(global.fetch).mock.calls.some(([url]) => String(url).includes("/api/v1/chats/sess-1/artifact-refs?"))).toBe(true)
  fireEvent.click(within(links).getByRole("button", { name: "Open Quarterly plan" }))
  expect(await screen.findByTestId("sheet-editor")).toBeInTheDocument()
})

describe("on a phone, where no Sheet is open beside the chat", () => {
  const listed = { refs: [{ message_id: "m1", page_id: "pg_1", slug: "plan", name: "Quarterly plan", application: "gridcraft", created_at: "2026-11-25T10:00:00Z" }] }
  const seen = { allowed: true, max_sheets: 1, head_version: "12", saved_at: "2026-11-25T09:30:00Z", saved_by_name: "Dana" }
  const choose = async () => {
    phone.value = true; refs.value = listed; access.value = seen
    render(<ChatPanel agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
    const links = await screen.findByRole("region", { name: "Sheets in this conversation" })
    fireEvent.click(within(links).getByRole("button", { name: "Use Quarterly plan with the next message" }))
    const toggle = await screen.findByRole("switch", { name: /Allow agent edits/ })
    await waitFor(() => expect(toggle).toBeEnabled())
    return toggle
  }

  it("names the version the leave is for, who saved it and when, and offers to view it first", async () => {
    const toggle = await choose()
    expect(toggle).toBeChecked()
    const chip = screen.getByRole("group", { name: "Sheet for this message" })
    expect(chip).toHaveTextContent(/Version 12, saved .* by Dana/)
    expect(within(chip).getByRole("link", { name: "View it first" }).getAttribute("href")).toContain("pg_1")
  })

  it("lets a phone user explicitly pick the same Sheet after removing it", async () => {
    await choose()
    fireEvent.click(screen.getByRole("button", { name: "Remove Quarterly plan from this message" }))
    fireEvent.click(screen.getByRole("button", { name: "Use Quarterly plan with the next message" }))
    await waitFor(() => expect(screen.getByRole("switch")).toBeEnabled())
    expect(screen.getByRole("switch")).not.toBeChecked()
    fireEvent.click(screen.getByRole("switch"))
    send()
    await waitFor(() => expect(chat.sendMessage).toHaveBeenCalledWith("Update it", { artifact_refs: [{ page_id: "pg_1", version: "12" }] }, true))
  })

  it("keeps a failed phone pick and consumes it on the first accepted message", async () => {
    await choose()
    chat.sendMessage.mockReturnValueOnce(false)
    send()
    expect(screen.getByRole("group", { name: "Sheet for this message" })).toBeVisible()
    send()
    await waitFor(() => expect(chat.sendMessage).toHaveBeenCalledTimes(2))
    expect(chat.sendMessage.mock.calls[1][1]).toEqual({ artifact_refs: [{ page_id: "pg_1", version: "12" }] })
    expect(screen.queryByRole("group", { name: "Sheet for this message" })).toBeNull()
    send()
    expect(chat.sendMessage.mock.calls[2][1]).toBeUndefined()
  })

  it("keeps a newer selection of the same Sheet when the earlier receipt arrives", async () => {
    await choose()
    let finish!: (ok: boolean) => void
    chat.sendMessage.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    send()
    fireEvent.click(screen.getByRole("button", { name: "Remove Quarterly plan from this message" }))
    fireEvent.click(screen.getByRole("button", { name: "Use Quarterly plan with the next message" }))
    await act(async () => finish(true))
    expect(screen.getByRole("group", { name: "Sheet for this message" })).toBeVisible()
  })

  it.each(["unchanged", "new text", "new selection", "no receipt"])("protects the mobile draft after timeout: %s", async mode => {
    lateDraft.enabled = true
    lateDraft.clear.mockReset().mockReturnValue(mode !== "new text")
    try {
      await choose()
      chat.sendMessage.mockReturnValueOnce(Promise.resolve(false))
      await act(async () => send())
      const late = chat.sendMessage.mock.calls[0][2]
      expect(late).toBeTypeOf("function")
      if (mode === "new selection") {
        fireEvent.click(screen.getByRole("button", { name: "Remove Quarterly plan from this message" }))
        fireEvent.click(screen.getByRole("button", { name: "Use Quarterly plan with the next message" }))
      }
      if (mode !== "no receipt") act(() => late())
      expect(lateDraft.clear).toHaveBeenCalledTimes(mode === "unchanged" || mode === "new text" ? 1 : 0)
      expect(Boolean(screen.queryByRole("group", { name: "Sheet for this message" }))).toBe(mode !== "unchanged")
    } finally { lateDraft.enabled = false }
  })

  it("keeps a phone choice as read-only context when edits are off", async () => {
    const toggle = await choose()
    fireEvent.click(toggle)
    send()
    expect(chat.sendMessage.mock.calls[0][1]).toEqual({ open_document: { page_id: "pg_1", format: "xlsx", version: 12, view: "viewing" } })
  })

  const staleSheetNote = () => ({ id: "notrun-m1", role: "system", parts: [], timestamp: new Date(), metadata: { reason: "consent_stale", artifact_refs: [{ page_id: "pg_1", version: "2" }] } })

  it.each([true, false])("spends a reviewed mobile Sheet only on accepted Send again (%s)", async accepted => {
    phone.value = true; refs.value = listed; access.value = seen
    chat.turns.push(staleSheetNote())
    let finish!: (ok: boolean) => void
    chat.resendNotRun.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    const fetch = global.fetch
    let verify!: (response: Response) => void
    const profile = new Promise<Response>(resolve => { verify = resolve })
    global.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) =>
      String(input).includes("/execution-profile") ? profile : fetch(input, init)) as typeof global.fetch
    try {
      render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
      expect(screen.queryByRole("button", { name: "Review Sheet" })).toBeNull()
      await act(async () => verify(json({ mode: "trusted" })))
      fireEvent.click(await screen.findByRole("button", { name: "Review Sheet" }))
      const toggle = await screen.findByRole("switch")
      await waitFor(() => expect(toggle).toBeEnabled())
      fireEvent.click(toggle)
      fireEvent.click(await screen.findByText("Send again"))
      expect(screen.getByRole("group", { name: "Sheet for this message" })).toBeVisible()
      await act(async () => finish(accepted))
      expect(Boolean(screen.queryByRole("group", { name: "Sheet for this message" }))).toBe(!accepted)
      if (accepted) { send(); expect(chat.sendMessage.mock.calls[0][1]).toBeUndefined() }
    } finally { global.fetch = fetch; chat.turns.pop() }
  })

  it.each(["503", "network"])("retries a failed profile check (%s) before offering Sheet review", async failure => {
    phone.value = true; refs.value = listed; access.value = seen
    chat.turns.push(staleSheetNote())
    const fetch = global.fetch
    let checks = 0
    let verify!: (response: Response) => void
    const profile = new Promise<Response>(resolve => { verify = resolve })
    global.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (!String(input).includes("/execution-profile")) return fetch(input, init)
      if (++checks > 1) return profile
      if (failure === "network") throw new TypeError("offline")
      return new Response(null, { status: 503 })
    }) as typeof global.fetch
    try {
      render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
      const review = () => screen.queryByRole("button", { name: "Review Sheet" })
      expect(await screen.findByText("We couldn’t check your access.")).toBeVisible()
      expect(review()).toBeNull()
      fireEvent.click(screen.getByRole("button", { name: "Try again" }))
      await waitFor(() => expect(checks).toBe(2))
      expect(review()).toBeNull()
      expect(screen.queryByRole("switch")).toBeNull()
      await act(async () => verify(json({ mode: "trusted" })))
      fireEvent.click(await screen.findByRole("button", { name: "Review Sheet" }))
      expect(await screen.findByRole("switch", { name: /Allow agent edits/ })).toBeVisible()
      expect(screen.queryByText("We couldn’t check your access.")).toBeNull()
    } finally { global.fetch = fetch; chat.turns.pop() }
  })

  it("sends the version shown", async () => {
    await choose()
    send()
    await waitFor(() => expect(chat.sendMessage).toHaveBeenCalledWith("Update it", { artifact_refs: [{ page_id: "pg_1", version: "12" }] }, true))
  })

  it("offers no choice before the server named a version", async () => {
    phone.value = true; refs.value = listed; access.value = { allowed: true, max_sheets: 1 }
    render(<ChatPanel agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
    fireEvent.click(within(await screen.findByRole("region", { name: "Sheets in this conversation" })).getByRole("button", { name: "Use Quarterly plan with the next message" }))
    const toggle = await screen.findByRole("switch", { name: /Allow agent edits/ })
    expect(toggle).toBeDisabled()
    send()
    expect(chat.sendMessage).not.toHaveBeenCalled()
  })
})

// A client starts like this: a new chat, then the workbook. The draft has no row until something creates it.
describe("in a new chat that has not sent anything yet", () => {
  const draft = () => render(<ChatPanel agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" draft askForms={null} sessionKind="direct" />)
  const answer = (create: number, mode = "trusted") => {
    const calls: string[] = []
    global.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const path = String(input)
      calls.push(`${init?.method ?? "GET"} ${path}`)
      if (path.includes("/agents/agent-1/chats") && init?.method === "POST") return Promise.resolve(new Response("{}", { status: create, headers: { "content-type": "application/json" } }))
      if (path.includes("/execution-profile")) return Promise.resolve(json({ mode }))
      if (path.includes("/craft/agent-access")) return Promise.resolve(json(access.value))
      if (path.includes("/artifact-refs")) return Promise.resolve(json(refs.value))
      return Promise.resolve(json(path.includes("/messages") ? { messages: [] } : path.includes("/participants") ? { participants: [] } : {}))
    }) as typeof fetch
    return calls
  }
  const book = () => new File(["x"], "Budget.xlsx")
  beforeEach(() => { intake.take = null })

  it("offers an added workbook as a Sheet once the server created the conversation and confirmed it, and still attaches it", async () => {
    const calls = answer(201)
    draft()
    await waitFor(() => expect(intake.take).not.toBeNull())
    const file = book()
    let attach: File[] | undefined
    act(() => { attach = intake.take?.([file]) })
    expect(attach).toEqual([file])
    expect(await screen.findByTestId("sheet-offer")).toHaveTextContent("Budget.xlsx")
    const created = calls.findIndex(c => c.startsWith("POST") && c.includes("/agents/agent-1/chats")), profile = calls.findIndex(c => c.includes("/execution-profile"))
    expect(created).toBeGreaterThanOrEqual(0)
    expect(profile).toBeGreaterThan(created)
  })

  it("then lets the person allow the agent to change the Sheet opened from it", async () => {
    answer(201)
    draft()
    await waitFor(() => expect(intake.take).not.toBeNull())
    expect(screen.queryByRole("button", { name: "Open Sheet" })).toBeNull()
    act(() => { intake.take?.([book()]) })
    fireEvent.click(await screen.findByRole("button", { name: "Open Sheet" }))
    const toggle = await screen.findByRole("switch", { name: /Allow agent edits/ })
    await waitFor(() => expect(toggle).toBeEnabled())
    expect(toggle).toBeChecked()
  })

  it.each([["refused", 403, "trusted"], ["not found", 404, "trusted"], ["restricted", 201, "restricted"]])("offers nothing when the server %s the conversation", async (_name, create, mode) => {
    answer(create, mode)
    draft()
    await waitFor(() => expect(intake.take).not.toBeNull())
    act(() => { intake.take?.([book()]) })
    await new Promise(resolve => setTimeout(resolve, 50))
    expect(screen.queryByTestId("sheet-offer")).toBeNull()
    expect(screen.queryByRole("switch")).toBeNull()
  })
})

// The person presses Send while the Sheet exists but its editor is still
// opening. The message waits for the version the editor actually displays.
describe("sent while the Sheet's editor is still opening", () => {
  const openingSheet = async () => {
    editor.silent = true
    render(<ChatPanel agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
    fireEvent.click(await screen.findByRole("button", { name: "Open Sheet" }))
    await screen.findByRole("switch", { name: /Allow agent edits/ })
  }
  it("waits for the displayed version even if the server already named a different head", async () => {
    access.value = { allowed: true, default_allowed: true, max_sheets: 1, head_version: "1" }
    await openingSheet()
    send()
    expect(chat.sendMessage).not.toHaveBeenCalled()
    act(() => editor.status?.(opened))
    await waitFor(() => expect(chat.sendMessage).toHaveBeenCalledWith("Update it", { artifact_refs: [{ page_id: "pg_1", version: "3" }] }))
  })
  it("cancels the held send if another Sheet opens before the version arrives", async () => {
    await openingSheet()
    send()
    editor.silent = false
    fireEvent.click(screen.getByRole("button", { name: "Open second workbook" }))
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith(expect.stringContaining("selected Sheet changed")))
    expect(chat.sendMessage).not.toHaveBeenCalled()
  })
  it("waits while no version is known yet, then goes with the one the editor shows", async () => {
    access.value = { allowed: true, default_allowed: true, max_sheets: 1 }
    await openingSheet()
    send()
    await new Promise(r => setTimeout(r, 1500))
    expect(chat.sendMessage, "nothing goes without the Sheet").not.toHaveBeenCalled()
    act(() => { editor.status?.(opened) })
    await waitFor(() => expect(chat.sendMessage).toHaveBeenCalledWith("Update it", { artifact_refs: [{ page_id: "pg_1", version: "3" }] }))
  })
})

it("keeps a dirty Sheet mounted until its draft is protected before opening another", async () => {
  let finishCapture!: (kept: boolean) => void
  const capture = vi.fn(() => new Promise<boolean>(resolve => { finishCapture = resolve }))
  editor.dirty = true
  editor.prepareLeave = capture
  await openSheet()
  const shown = () => screen.getByTestId("sheet-editor")
  const openSecond = () => fireEvent.click(screen.getByRole("button", { name: "Open second workbook" }))
  openSecond()
  // The last key may still be on its way from the editor: it is asked a moment later.
  await waitFor(() => expect(capture).toHaveBeenCalledTimes(1))
  expect(shown()).toHaveAttribute("data-page-id", "pg_1")
  await act(async () => { finishCapture(false) })
  expect(shown()).toHaveAttribute("data-page-id", "pg_1")
  // The editor answered in time that it could not save: that is known.
  expect(word.confirm.mock.calls).toEqual([["Sheet", false, expect.any(AbortSignal), expect.objectContaining({ opens: expect.any(String) })]])
  openSecond()
  await waitFor(() => expect(capture).toHaveBeenCalledTimes(2))
  await act(async () => { finishCapture(true) })
  expect(shown()).toHaveAttribute("data-page-id", "pg_2")
})

describe("another Sheet opened while the changed one it replaces is still saving", () => {
  let finish!: (saved: boolean) => void
  let staying: AbortSignal | undefined
  const save = vi.fn((_kept?: () => void, signal?: AbortSignal) => { staying = signal; return new Promise<boolean>(resolve => { finish = resolve }) })
  const press = (name: string) => fireEvent.click(screen.getByRole("button", { name }))
  const shown = () => screen.getByTestId("sheet-editor").getAttribute("data-page-id")
  beforeEach(async () => {
    save.mockClear()
    editor.dirty = true
    editor.prepareLeave = save
    render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
    fireEvent.click(await screen.findByRole("button", { name: "Open Sheet" }))
    await screen.findByTestId("sheet-editor")
  })

  it("opens the last one asked for, never the one before it", async () => {
    const made = editor.made
    press("Open second workbook")
    await waitFor(() => expect(save).toHaveBeenCalledOnce())
    press("Open third workbook")
    expect(staying!.aborted).toBe(false)
    await act(async () => { finish(true) })
    await waitFor(() => expect(shown()).toBe("pg_3"))
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 300)) })
    expect(shown()).toBe("pg_3")
    // One save, no question, and the second workbook never got an editor.
    expect(save).toHaveBeenCalledOnce()
    expect(word.confirm).not.toHaveBeenCalled()
    expect(editor.made).toBe(made + 1)
  })

  it("asks once when it can't be saved, and then opens the last one", async () => {
    press("Open second workbook")
    await waitFor(() => expect(save).toHaveBeenCalledOnce())
    press("Open third workbook")
    word.confirm.mockResolvedValue(true)
    await act(async () => { finish(false) })
    await waitFor(() => expect(shown()).toBe("pg_3"))
    expect(word.confirm).toHaveBeenCalledOnce()
  })

  it.each(["opening the first one again", "closing the panel", "opening a Word document over it"])("tells the editor that the person stays, and opens nothing, after %s", async way => {
    press("Open second workbook")
    await waitFor(() => expect(save).toHaveBeenCalledOnce())
    if (way === "closing the panel") act(() => useDrawerStore.setState({ open: false }))
    else if (way === "opening the first one again") press("Open Sheet")
    else press("Open Word")
    // At once, not when the save ends: until then the Sheet is locked.
    expect(staying!.aborted).toBe(true)
    await act(async () => { finish(true) })
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 300)) })
    expect(shown()).toBe("pg_1")
    expect(word.confirm).not.toHaveBeenCalled()
    if (way === "closing the panel") expect(useDrawerStore.getState().open).toBe(false)
  })

  it("asks nothing any more once the chat is left", async () => {
    vi.useFakeTimers()
    try {
      press("Open second workbook")
      await act(async () => { await vi.advanceTimersByTimeAsync(2_000) })
      expect(save).toHaveBeenCalledOnce()
      cleanup()
      await vi.advanceTimersByTimeAsync(100_000)
      expect(word.confirm).not.toHaveBeenCalled()
    } finally { vi.useRealTimers() }
  })
})

it.each([["is confirmed", true], ["is refused", false]])("gives a Sheet back whose save never ends when another is opened over it, and opens nothing when it %s late", async (_, saved) => {
  let finish!: (saved: boolean) => void, staying: AbortSignal | undefined
  const focusEditor = vi.fn(() => "document")
  const prepare = vi.fn((_kept?: () => void, signal?: AbortSignal) => { staying = signal; return new Promise<boolean>(resolve => { finish = resolve }) })
  editor.dirty = true
  editor.prepareLeave = Object.assign(prepare, { focusEditor })
  await openSheet()
  const sheet = screen.getByTestId("sheet-editor"), openSecond = () => fireEvent.click(screen.getByRole("button", { name: "Open second workbook" }))
  vi.useFakeTimers()
  try {
    openSecond()
    await act(async () => { await vi.advanceTimersByTimeAsync(100_000) })
    // It may still be saved, so it is not called unsaved; the editor is told that the person stays.
    expect(word.confirm.mock.calls).toEqual([["Sheet", true, expect.any(AbortSignal), expect.objectContaining({ opens: expect.any(String) })]])
    expect(staying!.aborted).toBe(true)
    expect(focusEditor).toHaveBeenCalled()
    await act(async () => { finish(saved); await vi.advanceTimersByTimeAsync(1_000) })
    expect(screen.getByTestId("sheet-editor")).toBe(sheet)
    expect(sheet).toHaveAttribute("data-page-id", "pg_1")
    expect(word.confirm).toHaveBeenCalledOnce()
    // Whoever leaves anyway gets the other Sheet.
    word.confirm.mockResolvedValue(true)
    openSecond()
    await act(async () => { await vi.advanceTimersByTimeAsync(100_000) })
    expect(screen.getByTestId("sheet-editor")).toHaveAttribute("data-page-id", "pg_2")
  } finally { vi.useRealTimers() }
})

it("opens the drawer when the person opens the same Sheet again", async () => {
  render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
  fireEvent.click(await screen.findByText("Open Sheet"))
  await screen.findByTestId("sheet-editor")
  act(() => useDrawerStore.setState({ open: false, activeTab: "work" }))
  fireEvent.click(screen.getByText("Open Sheet"))
  await waitFor(() => expect(useDrawerStore.getState()).toMatchObject({ open: true, activeTab: "artifacts" }))
})

describe("something else opened over a document with unsaved changes", () => {
  const openWord = async () => {
    saved.on = true
    linkedItems.on = true
    render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
    fireEvent.click(await screen.findByText("Open Word"))
    await screen.findByText("Word is open")
  }
  const ways = [
    ["a document's card", async () => { fireEvent.click(screen.getByText("Open document card")) }, () => screen.queryByTestId("saved-document")],
    ["a linked artifact", async () => { fireEvent.click(await screen.findByText("Open linked artifact")) }, () => screen.queryByText("Linked artifact is open")],
    ["Open App result", async () => { fireEvent.click(screen.getByText("Agent made an App")); fireEvent.click(await screen.findByText("Open App result")) }, () => screen.queryByText("App is open")],
  ] as const

  it.each(ways)("%s: opens only after the changes are saved", async (_, press, shown) => {
    await openWord()
    let finish!: () => void
    word.leave.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve({ state: "released" }) }))
    act(() => useDrawerStore.setState({ open: false }))
    await press()
    expect(word.leave).toHaveBeenCalledOnce()
    expect(screen.getByText("Word is open")).toBeInTheDocument()
    expect(shown()).toBeNull()
    expect(useDrawerStore.getState().open).toBe(true)
    await act(async () => finish())
    expect(screen.queryByText("Word is open")).toBeNull()
    expect(shown()).toBeInTheDocument()
  })

  it.each(ways)("%s: the document stays with the reason when they can't be saved", async (_, press, shown) => {
    await openWord()
    word.leave.mockResolvedValue({ state: "unsaved", reason: "local-only" })
    await press()
    expect(await screen.findByTestId("chat-attachment-kept")).toHaveTextContent("Some changes are only in this browser. The document stays open.")
    expect(screen.getByText("Word is open")).toBeVisible()
    // Closed later by the person, it is just closed: what was refused does not open by itself.
    word.leave.mockResolvedValue({ state: "released" })
    fireEvent.click(screen.getByRole("button", { name: "Close document" }))
    await waitFor(() => expect(screen.queryByText("Word is open")).toBeNull())
    expect(shown()).toBeNull()
  })

  it.each(ways)("%s: replaces a document without unsaved changes at once", async (_, press, shown) => {
    word.dirty = false
    word.leave.mockImplementation(() => new Promise(() => {}))
    await openWord()
    await press()
    expect(shown()).toBeInTheDocument()
    expect(screen.queryByText("Word is open")).toBeNull()
    expect(word.leave).not.toHaveBeenCalled()
  })

  // Word takes keys from the moment it is unlocked, a while before the page shows Editing and hears of the first change.
  it.each([
    ...ways.map(way => ["was just unlocked and does not say Editing yet", { takesKeys: true }, ...way] as const),
    ...ways.map(way => ["can be typed in and has reported nothing", { editing: true }, ...way] as const),
    ...ways.map(way => ["is being read out for the last time", { retiring: true }, ...way] as const),
  ])("a document that %s (%o) is asked first by %s", async (_, says, _way, press, shown) => {
    word.dirty = false
    word.says = says
    await openWord()
    let finish!: () => void
    word.leave.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve({ state: "released" }) }))
    await press()
    await waitFor(() => expect(word.leave).toHaveBeenCalledOnce())
    expect(screen.getByText("Word is open")).toBeInTheDocument()
    expect(shown()).toBeNull()
    await act(async () => finish())
    await waitFor(() => expect(shown()).toBeInTheDocument())
    expect(screen.queryByText("Word is open")).toBeNull()
  })

  it("a file of the agent opened from anywhere: waits for the save too, and never unmounts what can't be saved", async () => {
    await openWord()
    word.leave.mockResolvedValueOnce({ state: "unsaved", reason: "save-unconfirmed" })
    const file = (id: string) => act(async () => useArtifactStore.getState().openFile({ id, agentId: "agent-1", path: id, title: id }))
    await file("a.txt")
    expect(await screen.findByTestId("chat-attachment-kept")).toHaveTextContent("not confirmed as saved")
    expect(screen.getByText("Word is open")).toBeVisible()
    act(() => useArtifactStore.setState({ open: false }))
    await waitFor(() => expect(screen.queryByText("Word is open")).toBeNull())
    expect(word.leave).toHaveBeenCalledTimes(2)
  })

  it("opens the last of two things asked for while the save runs", async () => {
    await openWord()
    let finish!: () => void
    word.leave.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve({ state: "released" }) }))
    await ways[0][1]()
    await ways[1][1]()
    await act(async () => finish())
    expect(ways[1][2]()).toBeInTheDocument()
    expect(ways[0][2]()).toBeNull()
  })
})

describe("a workbook of the chat open while the width of the window changes", () => {
  const tree = () => <ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />
  const openNarrow = async () => {
    phone.value = true
    const view = render(tree())
    // The panel knows this conversation is the person's own before anything is opened.
    await waitFor(() => expect(global.fetch).toHaveBeenCalledWith(expect.stringContaining("/execution-profile"), expect.anything()))
    fireEvent.click(await screen.findByText("Open the workbook at any width"))
    const editor = await screen.findByText("Word is open")
    return { editor, narrow: (value: boolean) => act(async () => { phone.value = value; view.rerender(tree()) }) }
  }

  it("keeps its editor and its unsaved changes, however often it turns", async () => {
    const { editor, narrow } = await openNarrow()
    for (const value of [false, true, false, true]) {
      await narrow(value)
      // The same element, so the same opening: nothing was taken down in between.
      expect(screen.getByText("Word is open")).toBe(editor)
      expect(screen.getByTestId("chat-attachment-craft")).toHaveAttribute("data-dirty", "true")
    }
    expect(word.leave).not.toHaveBeenCalled()
    expect(word.confirm).not.toHaveBeenCalled()
    expect(screen.queryByTestId("sheet-editor")).toBeNull()
  })

  it("moves beside the chat in a wide window once its editor has saved", async () => {
    word.dirty = false
    let finish!: () => void
    word.leave.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve({ state: "released" }) }))
    const { editor, narrow } = await openNarrow()
    await narrow(false)
    await waitFor(() => expect(word.leave).toHaveBeenCalledOnce())
    expect(screen.getByText("Word is open")).toBe(editor)
    await act(async () => finish())
    expect(await screen.findByTestId("sheet-editor")).toHaveAttribute("data-page-id", "pg_2")
    expect(screen.queryByText("Word is open")).toBeNull()
    await narrow(true)
    expect(screen.getByTestId("sheet-editor")).toHaveAttribute("data-page-id", "pg_2")
  })

  it("only leaves once when the panel comes back before the move finishes", async () => {
    word.dirty = false
    let finish!: () => void
    word.leave.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve({ state: "released" }) }))
    const { narrow } = await openNarrow()
    await narrow(false)
    await waitFor(() => expect(word.leave).toHaveBeenCalledOnce())
    await narrow(true)
    await narrow(false)
    expect(screen.queryByTestId("sheet-editor")).toBeNull()
    await act(async () => finish())
    expect(word.leave).toHaveBeenCalledOnce()
    // The one move ends in the Sheet panel, and the editor it came from is gone.
    expect(await screen.findByTestId("sheet-editor")).toHaveAttribute("data-page-id", "pg_2")
    expect(screen.queryByText("Word is open")).toBeNull()
  })

  it.each([["saves", { state: "released" }], ["can't save", { state: "unsaved", reason: "local-only" }]])("opens another file asked for while it is moving, when it %s", async (_, outcome) => {
    word.dirty = false
    word.confirm.mockResolvedValue(true)
    let finish!: () => void
    word.leave.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve(outcome) }))
    const { narrow } = await openNarrow()
    await narrow(false)
    await waitFor(() => expect(word.leave).toHaveBeenCalledOnce())
    fireEvent.click(await screen.findByText("Open attachment"))
    await act(async () => finish())
    expect(await screen.findByRole("region", { name: "Brief.docx in Word" })).toBeInTheDocument()
    expect(screen.queryByTestId("sheet-editor")).toBeNull()
  })

  it("drops the file asked for when the person stays after the wait, so the next Back only closes", async () => {
    word.dirty = false
    word.confirm.mockResolvedValue(false)
    let finish!: () => void
    word.leave.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve({ state: "released" }) }))
    const { narrow } = await openNarrow()
    await narrow(false)
    await waitFor(() => expect(word.leave).toHaveBeenCalledOnce())
    vi.useFakeTimers()
    try {
      fireEvent.click(screen.getByText("Open attachment"))
      await act(async () => { await vi.advanceTimersByTimeAsync(12_000) })
    } finally { vi.useRealTimers() }
    expect(word.confirm).toHaveBeenCalledOnce()
    // The move ends in a narrow window, so a fresh editor opens here.
    await narrow(true)
    await act(async () => finish())
    word.leave.mockResolvedValue({ state: "released" })
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    await waitFor(() => expect(screen.queryByTestId("chat-attachment-craft")).toBeNull())
    expect(screen.queryByRole("region", { name: "Brief.docx in Word" })).toBeNull()
  })

  it("drops the file asked for when the person keeps editing unsaved work", async () => {
    word.confirm.mockResolvedValue(false)
    word.leave.mockResolvedValueOnce({ state: "unsaved", reason: "local-only" })
    const { narrow } = await openNarrow()
    // Unsaved work, so it stays here in the wide window too.
    await narrow(false)
    fireEvent.click(await screen.findByText("Open attachment"))
    await waitFor(() => expect(word.confirm).toHaveBeenCalledOnce())
    word.leave.mockResolvedValue({ state: "released" })
    await waitFor(() => expect(screen.getByRole("button", { name: "Back to files" })).toBeEnabled())
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    await waitFor(() => expect(screen.queryByRole("region", { name: "Budget.xlsx in Sheet" })).toBeNull())
    expect(screen.queryByRole("region", { name: "Brief.docx in Word" })).toBeNull()
  })

  it("keeps its unsaved changes when the right to write goes and comes back in a wide window", async () => {
    const { editor, narrow } = await openNarrow()
    workspaces.loading = true
    await narrow(false)
    expect(screen.queryByText("Open file B")).toBeNull()
    workspaces.loading = false
    await narrow(false)
    // The Sheet panel beside the chat takes the chat's workbooks again.
    expect(await screen.findByText("Open file B")).toBeInTheDocument()
    expect(screen.getByText("Word is open")).toBe(editor)
    expect(word.leave).not.toHaveBeenCalled()
    expect(screen.queryByTestId("sheet-editor")).toBeNull()
  })
})

describe("a document opened over another one, when the server can't say which applications are on", () => {
  it.each([["without", false], ["with", true]])("stays, %s unsaved changes, also once the answer is back", async (_, dirty) => {
    word.dirty = dirty
    saved.on = true
    const tree = () => <ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />
    const view = render(tree())
    fireEvent.click(await screen.findByText("Open document card"))
    expect(await screen.findByTestId("saved-document")).toBeInTheDocument()
    fireEvent.click(screen.getByText("Open Word"))
    const editor = await screen.findByText("Word is open")
    for (const on of [false, true]) {
      saved.on = on
      await act(async () => view.rerender(tree()))
      expect(screen.getByText("Word is open")).toBe(editor)
    }
    expect(word.leave).not.toHaveBeenCalled()
  })
})

describe("something opened while the Sheet is still closing", () => {
  const editorOf = () => screen.getByTestId("sheet-editor")
  const press = (name: string) => fireEvent.click(screen.getByText(name))
  async function closing() {
    render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
    fireEvent.click(await screen.findByText("Open Sheet"))
    await screen.findByTestId("sheet-editor")
    const made = editor.made
    press("Closing begins")
    return made
  }

  it("opens the same Sheet again once it closed, in a fresh editor", async () => {
    const made = await closing()
    press("Open Sheet")
    expect(editor.made).toBe(made)
    expect(editorOf()).toHaveAttribute("data-opens-next", "true")
    press("Close test Sheet")
    expect(editorOf()).toHaveAttribute("data-page-id", "pg_1")
    expect(editorOf()).toHaveAttribute("data-opens-next", "false")
    expect(editor.made).toBe(made + 1)
    // It is an ordinary open Sheet again: closing it closes it.
    press("Closing begins"); press("Close test Sheet")
    expect(screen.queryByTestId("sheet-editor")).toBeNull()
  })

  it("opens another Sheet once this one closed, and the late close does not take it away", async () => {
    await closing()
    press("Open second workbook")
    expect(editorOf()).toHaveAttribute("data-page-id", "pg_1")
    press("Close test Sheet")
    expect(editorOf()).toHaveAttribute("data-page-id", "pg_2")
  })

  it("opens the last one asked for", async () => {
    await closing()
    press("Open second workbook"); press("Open Sheet")
    press("Close test Sheet")
    expect(editorOf()).toHaveAttribute("data-page-id", "pg_1")
  })

  it("opens nothing once the person stayed, also when the Sheet is closed later", async () => {
    const made = await closing()
    press("Open Sheet"); press("Stay while closing")
    expect(editorOf()).toHaveAttribute("data-opens-next", "false")
    expect(editor.made).toBe(made)
    press("Closing begins"); press("Close test Sheet")
    expect(screen.queryByTestId("sheet-editor")).toBeNull()
  })

  it("opens nothing after Close was pressed again", async () => {
    await closing()
    press("Open Sheet"); press("Close pressed again"); press("Close test Sheet")
    expect(screen.queryByTestId("sheet-editor")).toBeNull()
  })

  it("does not open a panel the person closed meanwhile", async () => {
    await closing()
    press("Open Sheet")
    act(() => useDrawerStore.getState().setOpen(false))
    press("Close test Sheet")
    expect(screen.queryByTestId("sheet-editor")).toBeNull()
    expect(useDrawerStore.getState().open).toBe(false)
  })

  it("leaves a Word document opened meanwhile, and not under a Sheet that waited before it", async () => {
    await closing()
    press("Open Sheet"); press("Open Word")
    expect(await screen.findByText("Word is open")).toBeInTheDocument()
    press("Close test Sheet")
    await act(async () => {})
    expect(screen.queryByTestId("sheet-editor")).toBeNull()
    expect(screen.getByText("Word is open")).toBeInTheDocument()
    expect(word.leave).not.toHaveBeenCalled()
  })

  it("a close that ends after the person left the chat opens nothing in the next one", async () => {
    const view = (chatId: string) => <ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId={chatId} askForms={null} sessionKind="direct" />
    const { rerender } = render(view("sess-1"))
    fireEvent.click(await screen.findByText("Open Sheet"))
    await screen.findByTestId("sheet-editor")
    press("Closing begins"); press("Open Sheet")
    const late = screen.getByText("Close test Sheet")
    const props = Object.entries(late).find(([key]) => key.startsWith("__reactProps"))![1] as { onClick: () => void }
    rerender(view("sess-2"))
    fireEvent.click(await screen.findByText("Open second workbook"))
    await waitFor(() => expect(editorOf()).toHaveAttribute("data-page-id", "pg_2"))
    act(() => props.onClick())
    expect(editorOf()).toHaveAttribute("data-page-id", "pg_2")
  })
})

describe("a Word document that is still closing", () => {
  async function closing() {
    let finish!: (outcome: { state: string; reason?: string }) => void
    word.leave.mockImplementation(() => new Promise(resolve => { finish = resolve }))
    render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
    fireEvent.click(await screen.findByText("Open Word"))
    await screen.findByText("Word is open")
    fireEvent.click(screen.getByRole("button", { name: "Close document" }))
    await waitFor(() => expect(word.leave).toHaveBeenCalledOnce())
    return (outcome: { state: string; reason?: string }) => act(async () => finish(outcome))
  }

  it("opens again in a fresh editor", async () => {
    const finish = await closing(), before = screen.getByText("Word is open")
    fireEvent.click(screen.getByText("Open Word"))
    expect(screen.getByText("Opening…")).toBeInTheDocument()
    await finish({ state: "released" })
    const after = await screen.findByText("Word is open")
    expect(after).not.toBe(before)
    expect(screen.getByRole("button", { name: "Close document" })).toBeEnabled()
  })

  it.each(["Open Word", "Open Sheet"])("opens nothing into a panel the person closed meanwhile (%s)", async name => {
    const finish = await closing()
    fireEvent.click(screen.getByText(name))
    act(() => useDrawerStore.getState().setOpen(false))
    await finish({ state: "released" })
    await waitFor(() => expect(screen.queryByText("Word is open")).toBeNull())
    expect(useDrawerStore.getState().open).toBe(false)
  })

  it.each([["Open Sheet", "Open other Word"], ["Open other Word", "Open Sheet"]])("opens only the last one asked for (%s, then %s)", async (first, last) => {
    const finish = await closing()
    fireEvent.click(screen.getByText(first)); fireEvent.click(screen.getByText(last))
    await finish({ state: "released" })
    if (last === "Open Sheet") {
      expect(await screen.findByTestId("sheet-editor")).toHaveAttribute("data-page-id", "pg_1")
      expect(screen.queryByText("Word is open")).toBeNull()
    } else {
      await waitFor(() => expect(document.querySelector('[data-testid="chat-attachment-craft"]')).toHaveAttribute("data-page", "word_3"))
      expect(screen.queryByTestId("sheet-editor")).toBeNull()
    }
  })

  it("counts what was opened over a Sheet and over Word as one: the last wins, whichever closes first", async () => {
    let finish!: (outcome: { state: string }) => void
    word.leave.mockImplementation(() => new Promise(resolve => { finish = resolve }))
    render(<ChatPanel design="v5" agentId="agent-1" agentSlug="riley" agentName="Riley" sessionId="sess-1" askForms={null} sessionKind="direct" />)
    fireEvent.click(await screen.findByText("Open Sheet"))
    await screen.findByTestId("sheet-editor")
    fireEvent.click(screen.getByText("Closing begins"))
    fireEvent.click(screen.getByText("Open Word"))
    await screen.findByText("Word is open")
    fireEvent.click(screen.getByRole("button", { name: "Close document" }))
    await waitFor(() => expect(word.leave).toHaveBeenCalledOnce())
    fireEvent.click(screen.getByText("Open Sheet")); fireEvent.click(screen.getByText("Open other Word"))
    fireEvent.click(screen.getByText("Close test Sheet"))
    await act(async () => finish({ state: "released" }))
    await waitFor(() => expect(document.querySelector('[data-testid="chat-attachment-craft"]')).toHaveAttribute("data-page", "word_3"))
    expect(screen.queryByTestId("sheet-editor")).toBeNull()
  })

  it("opens nothing after a save that never ended, and leaves the document to the person", async () => {
    // Before Close is pressed: the wait it starts is counted in this clock too.
    vi.useFakeTimers({ shouldAdvanceTime: true })
    let finish!: Awaited<ReturnType<typeof closing>>, before!: HTMLElement
    try {
      finish = await closing(); before = screen.getByText("Word is open")
      fireEvent.click(screen.getByText("Open Sheet"))
      await act(async () => { await vi.advanceTimersByTimeAsync(100_000) })
      expect(word.confirm).toHaveBeenCalledOnce()
      expect(screen.queryByText("Opening…")).toBeNull()
      expect(screen.getByRole("button", { name: "Close document" })).toBeEnabled()
    } finally { vi.useRealTimers() }
    await finish({ state: "released" })
    expect(screen.getByText("Word is open")).toBe(before)
    expect(screen.queryByTestId("sheet-editor")).toBeNull()
  })

  it("lets a Sheet opened meanwhile take its place", async () => {
    const finish = await closing()
    fireEvent.click(screen.getByText("Open Sheet"))
    await finish({ state: "released" })
    expect(await screen.findByTestId("sheet-editor")).toHaveAttribute("data-page-id", "pg_1")
    expect(screen.queryByText("Word is open")).toBeNull()
  })

  it.each(["Open Word", "Open Sheet"])("only closes when Close is pressed again (%s)", async name => {
    const finish = await closing()
    fireEvent.click(screen.getByText(name))
    fireEvent.click(screen.getByRole("button", { name: "Close document" }))
    await finish({ state: "released" })
    await waitFor(() => expect(screen.queryByText("Word is open")).toBeNull())
    expect(screen.queryByTestId("sheet-editor")).toBeNull()
  })

  it.each(["Open Word", "Open Sheet"])("stays, and forgets what was opened, when the person stays (%s)", async name => {
    const finish = await closing(), before = screen.getByText("Word is open")
    fireEvent.click(screen.getByText(name))
    await finish({ state: "unsaved", reason: "save-unconfirmed" })
    await waitFor(() => expect(word.confirm).toHaveBeenCalledOnce())
    expect(screen.getByText("Word is open")).toBe(before)
    word.leave.mockResolvedValue({ state: "released" })
    fireEvent.click(screen.getByRole("button", { name: "Close document" }))
    await waitFor(() => expect(screen.queryByText("Word is open")).toBeNull())
    expect(screen.queryByTestId("sheet-editor")).toBeNull()
  })
})
