import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { useEffect, useRef, useState } from "react"

// A tablet turned over the 900 px breakpoint, with the page's real layout and the real right panel around
// a document. The document must stay the same element: an editor that is mounted again loses its frame.

let searchParams = new URLSearchParams()
const router = { push: vi.fn(), replace: vi.fn(), back: vi.fn() }
vi.mock("next/navigation", () => ({ useSearchParams: () => searchParams, useRouter: () => router }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-1", loading: false }), useCurrentWorkspaceId: () => "ws-1" }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEventSafe: () => {} }))
vi.mock("@/lib/telemetry", async original => ({ ...await original<typeof import("@/lib/telemetry")>(), emitChatEvent: vi.fn() }))
vi.mock("@/components/features/chat/v5/list/v5-conversation-list", () => ({
  V5ConversationList: ({ agents, onSelectThread }: { agents: { slug: string }[] | null; onSelectThread: (agent: unknown, thread: unknown) => void }) =>
    <div data-testid="v5-list">
      {["one", "two"].map(id => <button key={id} type="button" onClick={() => onSelectThread(agents![0], { id, title: id, started_at: "2026-08-20T10:00:00Z" })}>Open {id}</button>)}
    </div>,
}))

const life = vi.hoisted(() => ({ mounts: 0, unmounts: 0, leaves: 0 }))
type Opened = { name: string; memory?: { kind: "sheet" | "page"; pageId: string } | { kind: "attachment"; attachmentId: string } }
const opened = vi.hoisted(() => ({ now: null as unknown }))

/** An editor with text it has not saved: it asks before it is left, as the Word and Sheet editors do. */
function Editor() {
  useEffect(() => {
    life.mounts++
    return () => { life.unmounts++ }
  }, [])
  useEffect(() => registerNavigationGuard(() => { life.leaves++; return false }), [])
  return <><textarea aria-label="Document" /><iframe title="Editor frame" /></>
}

/** An editor that saves when it is left, as Word and Sheet do. `leave` is its save; null: the editor above. */
const saving = vi.hoisted(() => ({ app: "Word" as "Word" | "Sheet", leave: null as null | (() => Promise<unknown>) }))
/** The document as Word opens it: inside the leave guard every Craft document has. */
function WordEditor() {
  const leaveRef = useRef<LeaveRoutine | null>(() => saving.leave!() as ReturnType<LeaveRoutine>)
  return <DocumentLeaveGuard leaveRef={leaveRef}>{({ onStatus }) => <SavingField onStatus={onStatus} />}</DocumentLeaveGuard>
}
/** The document as Sheet opens it: its real panel beside the chat, which guards leaving itself. */
function SheetEditor() {
  return <SheetSidePanel workspaceId="ws-1" pageId="p1" realtimeChatId="one" hidden={false} expanded={false} onExpandedChange={() => {}} onClose={() => {}} />
}
function SavingField({ onStatus }: { onStatus: (status: NativeCraftHostStatus) => void }) {
  useEffect(() => {
    life.mounts++
    onStatus({ ready: true, editing: true, dirty: false, phase: "saved" } as NativeCraftHostStatus)
    return () => { life.unmounts++ }
  }, []) // eslint-disable-line react-hooks/exhaustive-deps -- the first report only
  return <><textarea aria-label="Document" onChange={() => onStatus({ ready: true, editing: true, dirty: true, phase: "dirty" } as NativeCraftHostStatus)} /><iframe title="Editor frame" /></>
}
vi.mock("@/hooks/use-pages", async original => ({ ...await original<typeof import("@/hooks/use-pages")>(), usePage: () => ({ page: undefined }) }))
vi.mock("@/components/features/artifacts-library/native-editor", () => ({
  ArtifactNativeEditor: ({ onStatus, prepareLeaveRef }: { onStatus: (status: NativeCraftHostStatus) => void; prepareLeaveRef: { current: null | NativeLeave<boolean> } }) => {
    // As the real host: the panel gets only yes or no, the editor knows how its save ended, and the status comes after.
    useEffect(() => {
      let phase: string | undefined
      const report = (next: string) => { phase = next; onStatus({ ready: true, editing: true, dirty: true, phase } as NativeCraftHostStatus) }
      prepareLeaveRef.current = Object.assign(async () => {
        report("saving")
        const outcome = await saving.leave!().catch(() => ({ state: "unsaved", reason: "local-only" })) as NativeLeaveOutcome
        if (outcome.state === "unsaved") report(outcome.reason === "save-unconfirmed" ? "uncertain" : "draft")
        return nativeLeaveCloses(outcome)
      }, { savePhase: () => phase })
    }, [prepareLeaveRef]) // eslint-disable-line react-hooks/exhaustive-deps -- the panel's sink stays the same
    return <SavingField onStatus={onStatus} />
  },
}))

vi.mock("@/components/features/chat/chat-panel", () => ({
  ChatPanel: ({ sessionId, agentId, onBackToChats }: { sessionId: string; agentId: string; onBackToChats: () => void }) => {
    const [document, setDocument] = useState<Opened | null>(null)
    return <section data-testid="chat-panel" data-session={sessionId}>
      <button type="button" onClick={() => setDocument(opened.now as Opened)}>Open document</button>
      <button type="button" onClick={onBackToChats}>Back to chats</button>
      <V5ChatPanelRegion sessionId={sessionId} agentId={agentId} agentName="Riley" executionProfile="trusted" workspaceId="ws-1" viewerId="u" runActive={false}
        openDocument={document && { id: document.name, title: document.name, memory: document.memory, content: !saving.leave ? <Editor /> : saving.app === "Word" ? <WordEditor /> : <SheetEditor /> }}
        onCloseDocument={() => setDocument(null)} canRestoreDocument={false} restoreDocument={() => {}} />
    </section>
  },
}))
const apiFetchMock = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", async original => ({ ...await original<typeof import("@/lib/api-fetch")>(), apiFetch: apiFetchMock }))

import { V5ChatPanelRegion } from "@/components/features/chat/v5/panel/chat-panel-region"
import { useV5PanelMemory } from "@/components/features/chat/v5/panel/panel-store"
import { DocumentLeaveGuard, type LeaveRoutine } from "@/components/features/pages/document-leave-guard"
import { SheetSidePanel } from "@/components/features/chat/artifact-context/sheet/sheet-side-panel"
import { nativeLeaveCloses, type NativeCraftHostStatus, type NativeLeave, type NativeLeaveOutcome } from "@/components/features/pages/native-craft-editor-host"
import { ConfirmHost } from "@/components/ui/confirm-host"
import { registerNavigationGuard } from "@/hooks/use-navigation-guard"
import { useDrawerStore } from "@/stores/drawer-store"
import { ChatClient } from "../chat-client"

const DOCUMENTS: Opened[] = [
  { name: "Word from Files", memory: { kind: "attachment", attachmentId: "att-1" } },
  { name: "Sheet", memory: { kind: "sheet", pageId: "p1" } },
  { name: "PDF", memory: { kind: "page", pageId: "p2" } },
  { name: "A crew file" },
]

const queries = new Set<{ query: string; matches: boolean; listeners: Set<() => void> }>()
const matches = (query: string) => {
  const max = /max-width: ([\d.]+)px/.exec(query), min = /min-width: ([\d.]+)px/.exec(query)
  if (!max && !min || /pointer|max-height|prefers|hover/.test(query)) return false
  return (!max || window.innerWidth <= Number(max[1])) && (!min || window.innerWidth >= Number(min[1]))
}
const setWidth = (width: number) => Object.defineProperty(window, "innerWidth", { value: width, writable: true, configurable: true })
async function turnTo(width: number) {
  await act(async () => {
    setWidth(width)
    for (const entry of queries) {
      const now = matches(entry.query)
      if (now === entry.matches) continue
      entry.matches = now
      entry.listeners.forEach(listener => listener())
    }
    window.dispatchEvent(new Event("resize"))
  })
}
const ok = (body: unknown) => Promise.resolve({ ok: true, status: 200, headers: new Headers(), json: () => Promise.resolve(body) } as Response)

beforeEach(() => {
  Object.assign(life, { mounts: 0, unmounts: 0, leaves: 0 })
  saving.leave = null
  queries.clear()
  vi.stubGlobal("matchMedia", (query: string) => {
    const entry = { query, matches: matches(query), listeners: new Set<() => void>() }
    queries.add(entry)
    return { media: query, get matches() { return entry.matches }, addEventListener: (_: string, cb: () => void) => entry.listeners.add(cb), removeEventListener: (_: string, cb: () => void) => entry.listeners.delete(cb) }
  })
  Object.defineProperty(window, "location", { configurable: true, writable: true, value: { ...window.location, pathname: "/chat/riley", search: "?session=one", href: "http://localhost/chat/riley?session=one" } })
  searchParams = new URLSearchParams("session=one")
  window.history.replaceState = vi.fn()
  window.history.pushState = vi.fn()
  useV5PanelMemory.setState({ sessions: {} })
  useDrawerStore.setState({ open: true, activeTab: "files" })
  apiFetchMock.mockImplementation((url: string) => {
    if (/\/agents\/[^/]+\/chats/.test(url)) return ok(["one", "two"].map(id => ({ id, title: id, status: "ACTIVE", message_count: 1, started_at: "2026-08-20T10:00:00Z", last_activity_at: "2026-08-20T10:00:00Z" })))
    if (/\/api\/v1\/agents\?/.test(url)) return ok([{ id: "a1", name: "Riley", slug: "riley", status: "IDLE", crew_id: "c1" }])
    return ok({})
  })
})
afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.restoreAllMocks(); setWidth(1024) })

async function openAt(width: number, document: Opened) {
  setWidth(width)
  opened.now = document
  render(<><ChatClient /><ConfirmHost /></>)
  await screen.findByTestId("chat-panel")
  await act(async () => {})
  fireEvent.click(screen.getByRole("button", { name: "Open document" }))
  await waitFor(() => expect(useDrawerStore.getState().open).toBe(true))
  const field = await screen.findByLabelText<HTMLTextAreaElement>("Document")
  field.value = "typed, not saved"
  return { field, frame: screen.getByTitle("Editor frame") }
}

describe("turning a tablet with a document open in the chat", () => {
  describe.each(DOCUMENTS)("$name", document => {
    it.each([[768, 1024, 768], [1024, 768, 1024], [780, 1090, 780], [820, 1180, 820], [1180, 820, 1180]])("stays open with its unsaved text from %i to %i and back to %i px", async (...widths) => {
      const { field, frame } = await openAt(widths[0], document)
      for (const width of widths.slice(1)) {
        await turnTo(width)
        expect(useDrawerStore.getState().open).toBe(true)
        expect(screen.getByLabelText("Document")).toBe(field)
        expect(screen.getByTitle("Editor frame")).toBe(frame)
        expect(field.value).toBe("typed, not saved")
        expect(field.closest("[inert], [hidden]")).toBeNull()
      }
      // Never put away and never asked to leave, so its edit lock is not given back either.
      expect(life).toEqual({ mounts: 1, unmounts: 0, leaves: 0 })
    })
  })

  it("stays when the person had gone back to the list before turning it wide", async () => {
    setWidth(768)
    opened.now = DOCUMENTS[0]
    render(<ChatClient />)
    await screen.findByTestId("chat-panel")
    fireEvent.click(screen.getByRole("button", { name: "Back to conversations" }))
    expect(screen.queryByTestId("chat-panel")).toBeNull()
    await turnTo(1024)
    fireEvent.click(await screen.findByRole("button", { name: "Open document" }))
    const field = await screen.findByLabelText("Document")
    await turnTo(768)
    expect(screen.getByLabelText("Document")).toBe(field)
    expect(useDrawerStore.getState().open).toBe(true)
  })

  it.each([768, 1024])("still asks before another chat replaces the document (from %i px)", async width => {
    await openAt(width, { name: "A crew file" })
    await turnTo(width === 768 ? 1024 : 768)
    await turnTo(1024)
    fireEvent.click(screen.getByRole("button", { name: "Open two" }))
    expect(life.leaves).toBe(1)
    expect(screen.getByTestId("chat-panel")).toHaveAttribute("data-session", "one")
  })
})

describe("entering another chat on a tablet", () => {
  it("closes the panel over the thread, as before", async () => {
    setWidth(768)
    render(<ChatClient />)
    await screen.findByTestId("chat-panel")
    await turnTo(1024)
    act(() => useDrawerStore.getState().setOpen(true))
    fireEvent.click(screen.getByRole("button", { name: "Open two" }))
    await waitFor(() => expect(screen.getByTestId("chat-panel")).toHaveAttribute("data-session", "two"))
    expect(useDrawerStore.getState().open).toBe(false)
  })
})

describe("leaving a narrow conversation with a document open", () => {
  const QUESTION = /^Leave (this (document|Sheet)|“.+”)\?$/
  // The row over the thread on a tablet, opened there or turned to it, the top bar on a phone, and the notice of
  // a chat that is gone.
  const WAYS = [
    ["tablet", [768], "Back to conversations"],
    ["tablet turned from wide", [1024, 768], "Back to conversations"],
    ["phone", [390], "Back to conversations"],
    ["unavailable chat", [768], "Back to chats"],
  ] as const
  // As a browser does: the button takes the focus unless its mousedown is refused.
  const press = (name: string) => {
    const button = screen.getByRole("button", { name })
    if (fireEvent.mouseDown(button)) button.focus()
    fireEvent.click(button)
  }
  const list = () => screen.queryByTestId("v5-step-list")
  async function openNarrow(app: "Word" | "Sheet", widths: readonly number[], leave: () => Promise<unknown>, typed?: string) {
    Object.assign(saving, { app, leave: vi.fn(leave) })
    const opened = await openAt(widths[0], app === "Word" ? DOCUMENTS[0] : DOCUMENTS[1])
    if (typed) fireEvent.change(opened.field, { target: { value: typed } })
    for (const width of widths.slice(1)) await turnTo(width)
    opened.field.focus()
    return opened
  }

  describe.each(["Word", "Sheet"] as const)("%s", app => {
    describe.each(WAYS)("%s", (_, widths, back) => {
      it("goes without a question when the editor has nothing new", async () => {
        await openNarrow(app, widths, async () => ({ state: "released" }))
        press(back)
        await waitFor(() => expect(list()).toBeInTheDocument())
        expect(screen.queryByText(QUESTION)).toBeNull()
      })

      it("asks the editor for a key it has not reported yet, and keeps the text when that cannot be saved", async () => {
        const { field } = await openNarrow(app, widths, async () => ({ state: "unsaved", reason: "save-refused" }))
        // Typed a moment ago: the page has heard nothing of it.
        field.value = "typed 13 ms ago"
        press(back)
        expect(await screen.findAllByText(QUESTION)).toHaveLength(1)
        fireEvent.click(screen.getByRole("button", { name: "Keep editing" }))
        await waitFor(() => expect(screen.queryByText(QUESTION)).toBeNull())
        expect(list()).toBeNull()
        expect(screen.getByLabelText("Document")).toBe(field)
        expect(field.value).toBe("typed 13 ms ago")
        expect(life).toMatchObject({ mounts: 1, unmounts: 0 })
      })

      it("closing the panel over it keeps the document, and Back after that still asks the editor", async () => {
        const { field } = await openNarrow(app, widths, async () => ({ state: "unsaved", reason: "save-refused" }))
        field.value = "typed 13 ms ago"
        for (const close of [
          () => fireEvent.click(screen.getByRole("button", { name: "Close side panel" })),
          () => fireEvent.click(screen.getByTestId("v5-panel-scrim")),
          () => fireEvent.keyDown(window, { key: "Escape" }),
          () => act(() => useDrawerStore.getState().setActiveTab("work")),
          () => act(() => useDrawerStore.getState().setOpen(false)),
        ]) {
          act(() => { useDrawerStore.getState().setActiveTab("artifacts"); useDrawerStore.getState().setOpen(true) })
          close()
          expect(screen.getByLabelText("Document")).toBe(field)
          expect(life).toMatchObject({ mounts: 1, unmounts: 0 })
        }
        press(back)
        expect(await screen.findAllByText(QUESTION)).toHaveLength(1)
        fireEvent.click(screen.getByRole("button", { name: "Keep editing" }))
        await waitFor(() => expect(screen.queryByText(QUESTION)).toBeNull())
        expect(screen.getByLabelText("Document")).toBe(field)
        expect(field.value).toBe("typed 13 ms ago")
      })

      it("saves first and then goes, without a question", async () => {
        let saved = (_: unknown) => {}
        const { field } = await openNarrow(app, widths, () => new Promise(resolve => { saved = resolve }), "one more word")
        press(back)
        press(back)
        expect(screen.getByLabelText("Document")).toBe(field)
        await act(async () => saved({ state: "left" }))
        expect(list()).toBeInTheDocument()
        expect(saving.leave).toHaveBeenCalledTimes(1)
        expect(screen.queryByText(QUESTION)).toBeNull()
      })

      it("a save confirmed only after the question was never called unsaved, and the next press just goes", async () => {
        let outcome: unknown = { state: "unsaved", reason: "save-unconfirmed" }
        const { field } = await openNarrow(app, widths, async () => outcome, "one more word")
        press(back)
        expect(await screen.findByRole("button", { name: "Leave anyway" })).toBeInTheDocument()
        expect(screen.queryByRole("button", { name: "Leave without saving" })).toBeNull()
        outcome = { state: "released" }
        fireEvent.click(screen.getByRole("button", { name: "Keep editing" }))
        await waitFor(() => expect(screen.queryByText(QUESTION)).toBeNull())
        expect(screen.getByLabelText("Document")).toBe(field)
        expect(life).toMatchObject({ mounts: 1, unmounts: 0 })
        press(back)
        await waitFor(() => expect(list()).toBeInTheDocument())
        expect(screen.queryByText(QUESTION)).toBeNull()
      })

      it.each([
        ["is refused", "Leave without saving", async () => ({ state: "unsaved", reason: "save-refused" })],
        // It may still finish, so it is not called unsaved.
        ["is not confirmed", "Leave anyway", async () => ({ state: "unsaved", reason: "save-unconfirmed" })],
        ["fails", "Leave without saving", async () => { throw new Error("offline") }],
      ] as const)("asks once when the save %s, and Keep editing leaves the text in place", async (_, leaveLabel, leave) => {
        const { field, frame } = await openNarrow(app, widths, leave, "one more word")
        press(back)
        press(back)
        expect(await screen.findAllByText(QUESTION)).toHaveLength(1)
        expect(screen.getByLabelText("Document")).toBe(field)
        fireEvent.click(screen.getByRole("button", { name: "Keep editing" }))
        await waitFor(() => expect(screen.queryByText(QUESTION)).toBeNull())
        expect(list()).toBeNull()
        expect(screen.getByLabelText("Document")).toBe(field)
        expect(screen.getByTitle("Editor frame")).toBe(frame)
        expect(field.value).toBe("one more word")
        expect(field.closest("[inert], [hidden]")).toBeNull()
        // The notice of a chat that is gone has a plain button, which gets the keyboard back itself.
        const focused = back === "Back to chats" ? screen.getByRole("button", { name: back }) : field
        await waitFor(() => expect(document.activeElement).toBe(focused))
        expect(life).toMatchObject({ mounts: 1, unmounts: 0 })

        // The answer was about that press only: the next one asks again, and leaves on a clear yes.
        press(back)
        fireEvent.click(await screen.findByRole("button", { name: leaveLabel }))
        await waitFor(() => expect(list()).toBeInTheDocument())
        await waitFor(() => expect(life.unmounts).toBe(1))
      })
    })
  })
})
