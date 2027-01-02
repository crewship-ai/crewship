import React from "react"
import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, screen, waitFor, fireEvent, act } from "@testing-library/react"

// =============================================================================
// #2898 — the first send of a draft conversation used to deadlock.
//
// A draft has no `chats` row, so its execution-profile probe answers 404 and
// the profile stays "pending". Realtime is off while the profile is pending,
// so the socket never opens, the composer saw a connection that was not
// "connected", and it disabled Send — the one action that would have created
// the row and resolved the profile.
//
// The useChat stand-in below behaves like the real hook in the part that
// matters: the socket is closed while the profile is pending, opens a moment
// after the profile resolves to trusted, and restricted sends report
// connected because they are HTTP.
// =============================================================================

const access = vi.hoisted(()=>({restricted:false, user: "user-1"}))
const held = vi.hoisted(() => ({ sends: [] as { id: string; sessionId: string; content: string; onScreen: boolean }[] }))
const sendMessage = vi.fn()
const run = { active: false, dirty: false, building: false, stop: vi.fn(), enqueue: vi.fn(() => true) }
const editor = { first: { ready: true, version: "1" } as unknown, report: (_: unknown) => {} }
const resubscribeSession = vi.fn()
const socket = vi.hoisted(() => ({ outcome: "connected" as "connected" | "error" | "never", delayMs: 30 }))

vi.mock("@/hooks/use-chat", async () => {
  const React = await import("react")
  return {
    useChat: (opts: { executionProfile?: string; sessionId: string }) => {
      const [status, setStatus] = React.useState<string>("disconnected")
      const profile = opts.executionProfile
      React.useEffect(() => {
        if (profile !== "trusted") { setStatus("disconnected"); return }
        if (socket.outcome === "never") { setStatus("connecting"); return }
        setStatus("connecting")
        const t = setTimeout(() => setStatus(socket.outcome), socket.delayMs)
        return () => clearTimeout(t)
      }, [profile])
      return {
        turns: [], heldSends: held.sends, sendMessage, stopGeneration: run.stop, waitingForBuild: run.building, regenerateLastTurn: vi.fn(), editAndResend: vi.fn(),
        loadHistory: vi.fn(), markHistoryUnavailable: vi.fn(), markHistoryDenied: vi.fn(), resubscribeSession, isStreaming: run.active,
        queue: { enqueue: run.enqueue, state: { items: [] } },
        connectionStatus: profile === "restricted" ? "connected" : status,
      }
    },
  }
})
vi.mock("@/hooks/use-auth", () => ({
  useSessionSafe: () => ({ data: { user: { id: access.user } } }), useSession: () => ({ data: { user: { id: access.user } } }),
}))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws-test", role: "OWNER", loading: false, workspaces: access.restricted ? [{id:"ws-test",currentUserAccessMode:"restricted",restricted_session:true}] : [] }) }))
vi.mock("../artifact-context/sheet/sheet-side-panel", () => ({
  SheetSidePanel: ({ pageId, dirtyRef, onStatus }: { pageId: string; dirtyRef: { current: boolean }; onStatus: (value: unknown) => void }) => {
    dirtyRef.current = run.dirty
    React.useEffect(() => { editor.report = onStatus; if (editor.first) onStatus(editor.first) }, []) // eslint-disable-line react-hooks/exhaustive-deps -- one report per editor mount
    return <div data-testid="opened-sheet">{pageId}</div>
  },
}))
vi.mock("../right-panel", () => ({ RightPanel: () => null }))
vi.mock("../right-rail", () => ({ RightRail: () => null }))
vi.mock("../right-drawer", () => ({ RightDrawer: () => null }))
vi.mock("../artifact/artifact-pane", () => ({ ArtifactPane: () => null }))
vi.mock("../composer/slash-palette", () => ({ SlashPalette: () => null }))
vi.mock("../search/conversation-search", () => ({ ConversationSearch: () => null }))
vi.mock("../export/export-dialog", () => ({ ExportDialog: () => null }))
vi.mock("../composer/mention-autocomplete", () => ({ MentionAutocomplete: () => null }))
const { toastError, toastInfo, dismiss } = vi.hoisted(() => ({ toastError: vi.fn(), toastInfo: vi.fn(), dismiss: vi.fn() }))
vi.mock("sonner", () => ({ toast: { error: toastError, success: vi.fn(), info: toastInfo, dismiss, warning: vi.fn(), message: vi.fn() } }))

import { useComposerStore } from "@/stores/composer-store"
import { HELD_NOTICE_MS } from "../held-sends"
import { ChatPanel } from "../chat-panel"
import { typeFast } from "./type-fast"

const panelProps = { agentId: "agent-1", sessionId: "draft-1", agentName: "Riley", agentSlug: "riley", agentRole: "Data Analyst", askForms: null }

/** Rows that exist. A draft's profile is 404 until its create POST lands. */
let rows: Set<string>
/** The profile a created row resolves to; null means the host refuses it. */
let createdProfile: "trusted" | "restricted" | null
let createStatus: number
let creates: string[]
let holdCreate: Promise<void> | null
/** Chat-scoped card reads (entity refs, proposals, decisions) the panel made. */
let reads: string[]
let refsStatus: number

function installFetch() {
  global.fetch = vi.fn(async (url: string, init?: RequestInit) => {
    const u = String(url)
    const method = (init?.method ?? "GET").toUpperCase()
    const json = (status: number, body: unknown) => ({ ok: status < 400, status, json: async () => body }) as unknown as Response
    if (u.includes("/execution-profile")) {
      const id = decodeURIComponent(u.split("/chats/")[1].split("/")[0])
      if (!rows.has(id) || !createdProfile) return json(404, { error: "not found" })
      return json(200, { mode: createdProfile })
    }
    if (u.includes("/entity-refs")) {
      reads.push(u)
      const id = decodeURIComponent(u.split("/chats/")[1].split("/")[0])
      if (!rows.has(id)) return json(404, { error: "Chat not found" })
      if (refsStatus !== 200) return json(refsStatus, { error: "denied" })
      return json(200, { contract_version: 1, reset: true, next_cursor: "c", snapshot_id: "s", snapshot_complete: true, has_more: false, refs: [] })
    }
    if (u.includes("/proposals?") || u.includes("/decisions?")) reads.push(u)
    if (u.includes("/restricted-files") || u.includes("/project-input-options")) return json(200, { files: [], has_more: false })
    if (u.includes("/restricted-context")) return json(200, { entries: [] })
    if (u.includes("/messages")) return json(404, { error: "Chat not found" })
    if (u.includes("/participants")) return json(200, { participants: [] })
    if (u.includes("/chats") && method === "POST") {
      const body = JSON.parse(String(init?.body ?? "{}"))
      creates.push(body.session_id)
      if (holdCreate) await holdCreate
      if (createStatus >= 400) return json(createStatus, { error: "nope" })
      rows.add(body.session_id)
      return json(201, { id: body.session_id })
    }
    return json(200, [])
  }) as unknown as typeof fetch
}

async function typeAndSend(text: string) {
  const input = await screen.findByRole("textbox")
  fireEvent.change(input, { target: { value: text } })
  const submit = screen.getByRole("button", { name: /submit/i })
  await waitFor(() => expect(submit).not.toBeDisabled())
  fireEvent.click(submit)
  return { input, submit }
}

describe("ChatPanel — the first send of a draft (#2898)", () => {
  beforeEach(() => {
    run.active = run.dirty = run.building = false
    editor.first = { ready: true, version: "1" }
    access.user = "user-1"
    access.restricted=false
    vi.clearAllMocks()
    rows = new Set()
    createdProfile = "trusted"
    createStatus = 201
    creates = []
    holdCreate = null
    reads = []
    refsStatus = 200
    socket.outcome = "connected"
    socket.delayMs = 30
    installFetch()
  })

  describe("opening a workbook from the ordinary composer", () => {
    const id = "book-chat"
    const key = "user-1::ws-test::" + id
    const name = "Přehled čerpání.xlsx"
    const owner = { id, workspace_id: "ws-test", agent_id: "agent-1", created_by_caller: true }
    const check = vi.fn<() => Promise<Response>>()
    const initialize = vi.fn<() => Promise<Response>>()
    const requests: string[] = []
    const initChats: string[] = []
    const props = { ...panelProps, sessionId: id }
    const open = () => fireEvent.click(screen.getByRole("button", { name: /Open Přehled čerpání.xlsx as a Sheet/ }))
    beforeEach(() => {
      check.mockReset().mockImplementation(async () => Response.json([owner]))
      initialize.mockReset().mockImplementation(async () => Response.json({
        application_id: "gridcraft", version: "1", page_id: "pg_9", generation: "7", session_token: "b".repeat(64),
      }, { status: 201 }))
      requests.length = initChats.length = 0
      useComposerStore.getState().clearAttachments(key)
      const fallback = global.fetch
      global.fetch = vi.fn(async (url: RequestInfo | URL, init?: RequestInit) => {
        const path = String(url)
        if (path.includes("/craft/agent-access")) return Response.json({ allowed: true, max_sheets: 1 })
        if (path.includes("/documents/status")) return Response.json({ gridcraft_native: true, gridcraft_workbook: true })
        if (path.endsWith("/agents/agent-1/chats?workspace_id=ws-test&chat_id=" + id)) {
          requests.push("check")
          return check()
        }
        if (path.endsWith("/chats/" + id + "/attachments?workspace_id=ws-test") && init?.method === "POST") {
          requests.push("attach")
          const file = (init.body as FormData).get("file") as File
          return Response.json({ path: "attachments/" + id + "/" + file.name, agent_path: "/output/" + file.name })
        }
        if (path === "/api/v1/pages?workspace_id=ws-test" && init?.method === "POST") {
          requests.push("page")
          return Response.json({ id: requests.filter(r => r === "page").length === 1 ? "pg_9" : "pg_10" }, { status: 201 })
        }
        if (path.includes("%40pg_10/craft/initialize")) return Response.json({
          application_id: "gridcraft", version: "1", page_id: "pg_10", generation: "7", session_token: "c".repeat(64),
        }, { status: 201 })
        if (path.includes("%40pg_10/craft/lease/release")) return Response.json({})
        if (path === "/api/v1/pages/%40pg_9/craft/initialize?workspace_id=ws-test") {
          requests.push("initialize")
          initChats.push(new Headers(init?.headers).get("X-Craft-Chat") ?? "")
          return initialize()
        }
        if (path === "/api/v1/pages/%40pg_9/craft/lease/release?workspace_id=ws-test") {
          requests.push("release")
          return Response.json({})
        }
        return fallback(url, init)
      }) as typeof fetch
    })
    async function attach(draft = false, extra = new File(["notes"], "notes.txt"), design?: "v5") {
      if (!draft) rows.add(id)
      const view = render(<ChatPanel {...props} draft={draft} design={design} />)
      await waitFor(() => expect(screen.getByRole("textbox")).toBeEnabled())
      if (!draft) await waitFor(() => expect(reads.some(u => u.includes("/entity-refs"))).toBe(true))
      const files = [new File(["PK"], name), extra]
      fireEvent.change(view.container.querySelector('input[type="file"][multiple]')!, { target: { files } })
      await screen.findAllByRole("button", { name: /Open Přehled čerpání.xlsx as a Sheet/ })
      await waitFor(() => expect(useComposerStore.getState().attachments[key]?.map(a => a.status)).toEqual(["ready", "ready"]))
      expect(check).not.toHaveBeenCalled()
      return view
    }

    it("blocks Enter on a failed Sheet while V5 is running, then queues only an explicit plain file", async () => {
      check.mockResolvedValueOnce(Response.json([]))
      const view = await attach(false, undefined, "v5")
      open()
      await screen.findByText(/This chat is unavailable/)
      run.active = true
      view.rerender(<ChatPanel {...props} design="v5" />)
      const input = await screen.findByRole("textbox")
      fireEvent.change(input, { target: { value: "Queue later" } })
      fireEvent.keyDown(input, { key: "Enter" })
      await waitFor(() => expect(toastError).toHaveBeenCalledWith(expect.stringContaining("cannot be queued")))
      expect(run.enqueue).not.toHaveBeenCalled()
      expect(input).toHaveValue("Queue later")
      expect(useComposerStore.getState().attachments[key]).toHaveLength(2)
      fireEvent.click(screen.getByRole("button", { name: "Send as a plain file" }))
      await waitFor(() => expect(useComposerStore.getState().attachments[key][0].sheetPending).toBe(false))
      fireEvent.keyDown(input, { key: "Enter" })
      await waitFor(() => expect(run.enqueue).toHaveBeenCalledOnce())
      expect(run.enqueue).toHaveBeenCalledWith(expect.stringContaining(name))
    })

    // The owner's case: the editor beside the chat never opened and the next message waited for it without an end.
    describe("a Sheet that does not open", () => {
      const waiting = (first: unknown) => async () => {
        editor.first = first
        await attach(false, undefined, "v5")
        open()
        await screen.findByTestId("opened-sheet")
        await act(async () => { await new Promise(r => setTimeout(r, 1200)) })
        const input = screen.getByRole<HTMLTextAreaElement>("textbox")
        fireEvent.change(input, { target: { value: "Sum the third column" } })
        fireEvent.keyDown(input, { key: "Enter" })
        await waitFor(() => expect(toastInfo).toHaveBeenCalledWith(expect.stringContaining("Opening the Sheet"), expect.anything()))
        return input
      }
      const choice = () => toastError.mock.calls.find(c => String(c[0]).includes("did not open"))?.[1] as { action: { label: string; onClick(): void }; cancel: { label: string; onClick(): void } } | undefined

      it("ends the wait when the editor says it failed, and sends without the Sheet only when asked", async () => {
        const input = await waiting({ ready: false, opening: true })()
        expect(choice()).toBeUndefined()
        act(() => editor.report({ ready: false }))
        await waitFor(() => expect(choice()).toBeDefined())
        expect(sendMessage).not.toHaveBeenCalled()
        expect(input).toHaveValue("Sum the third column")
        expect(choice()!.cancel.label).toBe("Reload page")
        expect(choice()!.action.label).toBe("Send without the Sheet")
        const other = document.createElement("form")
        other.innerHTML = '<textarea data-chat-composer-input></textarea>'
        const submit = vi.fn((event: Event) => event.preventDefault())
        other.addEventListener("submit", submit)
        document.body.prepend(other)
        try {
          const send = choice()!.action.onClick
          act(() => send())
          expect(submit).not.toHaveBeenCalled()
          act(() => send())
        } finally { other.remove() }
        await waitFor(() => expect(sendMessage).toHaveBeenCalledOnce())
        const sent = JSON.stringify(sendMessage.mock.calls[0])
        expect(sent).toContain("Sum the third column")
        expect(sent).toContain("notes.txt")
        expect(sent).not.toContain("pg_9")
        expect(sent).not.toContain(name)
        await waitFor(() => expect(input).toHaveValue(""))
      })

      it("ends the wait after 20 seconds when the editor says nothing, and keeps the message", async () => {
        const input = await waiting(null)()
        const now = Date.now(), clock = vi.spyOn(Date, "now")
        try {
          clock.mockReturnValue(now + 15_000)
          await act(async () => { await new Promise(r => setTimeout(r, 300)) })
          expect(choice()).toBeUndefined()
          clock.mockReturnValue(now + 21_000)
          await waitFor(() => expect(choice()).toBeDefined())
        } finally { clock.mockRestore() }
        expect(sendMessage).not.toHaveBeenCalled()
        expect(input).toHaveValue("Sum the third column")
      })

      it("keeps the message when the Sheet opens after the choice was offered", async () => {
        const input = await waiting({ ready: false })()
        await waitFor(() => expect(choice()).toBeDefined())
        dismiss.mockClear()
        act(() => editor.report({ ready: true, version: "1" }))
        await waitFor(() => expect(dismiss).toHaveBeenCalledWith("sheet-send-choice"))
        await act(async () => { await new Promise(r => setTimeout(r, 400)) })
        expect(sendMessage).not.toHaveBeenCalled()
        expect(input).toHaveValue("Sum the third column")
      })

      it("waits for a large workbook as long as its editor says it is opening, and sends once with the Sheet", async () => {
        await waiting({ ready: false, opening: "noted" })()
        const now = Date.now(), clock = vi.spyOn(Date, "now")
        try {
          clock.mockReturnValue(now + 90_000)
          await act(async () => { await new Promise(r => setTimeout(r, 400)) })
        } finally { clock.mockRestore() }
        expect(choice()).toBeUndefined()
        expect(sendMessage).not.toHaveBeenCalled()
        act(() => editor.report({ ready: true, version: "1" }))
        await waitFor(() => expect(sendMessage).toHaveBeenCalledOnce())
        await act(async () => { await new Promise(r => setTimeout(r, 400)) })
        expect(sendMessage).toHaveBeenCalledOnce()
        expect(JSON.stringify(sendMessage.mock.calls[0])).toContain("pg_9")
        expect(choice()).toBeUndefined()
      })
    })

    it("keeps every character typed without a gap while V5 is running next to an open Sheet", async () => {
      const view = await attach(false, undefined, "v5")
      open()
      await screen.findByTestId("opened-sheet")
      run.active = true
      view.rerender(<ChatPanel {...props} design="v5" />)
      const box = () => screen.getByRole<HTMLTextAreaElement>("textbox")
      const text = "Compare the totals with the last quarter. ".repeat(5).slice(0, 200)
      expect(await typeFast(box, text)).toEqual([])
      expect(box()).toHaveValue(text)
    })

    it.each(["v5", undefined] as const)("offers Stop while the message waits for the crew's environment (design %s)", async (design) => {
      run.building = true
      useComposerStore.setState({ drafts: {} }) // the box is empty
      run.stop.mockClear()
      render(<ChatPanel {...props} design={design} />)
      fireEvent.click(await screen.findByRole("button", { name: "Stop" }))
      expect(run.stop).toHaveBeenCalledOnce()
    })

    it("keeps a message for an open Sheet while V5 is running, says so, and sends it on the next Enter after the run", async () => {
      const view = await attach(false, undefined, "v5")
      open()
      await screen.findByTestId("opened-sheet")
      run.active = true
      view.rerender(<ChatPanel {...props} design="v5" />)
      const box = () => screen.getByRole<HTMLTextAreaElement>("textbox")
      fireEvent.change(box(), { target: { value: "Fill in the first row" } })
      toastError.mockClear()
      fireEvent.keyDown(box(), { key: "Enter" })
      await waitFor(() => expect(toastError).toHaveBeenCalledWith(expect.stringContaining("cannot be queued")))
      expect(run.enqueue).not.toHaveBeenCalled()
      expect(sendMessage).not.toHaveBeenCalled()
      expect(box()).toHaveValue("Fill in the first row")
      run.active = false
      view.rerender(<ChatPanel {...props} design="v5" />)
      expect(sendMessage).not.toHaveBeenCalled()
      fireEvent.keyDown(box(), { key: "Enter" })
      await waitFor(() => expect(sendMessage).toHaveBeenCalledOnce())
      expect(sendMessage.mock.calls[0][0]).toContain("Fill in the first row")
    })

    it("does not queue an interrupted import after returning to a running V5 chat", async () => {
      check.mockResolvedValueOnce(Response.json([]))
      const view = await attach()
      open()
      await screen.findByText(/This chat is unavailable/)
      view.unmount()
      run.active = true
      render(<ChatPanel {...props} design="v5" />)
      const input = await screen.findByRole("textbox")
      await waitFor(() => expect(input).toBeEnabled())
      fireEvent.change(input, { target: { value: "Leave here" } })
      fireEvent.keyDown(input, { key: "Enter" })
      await waitFor(() => expect(toastError).toHaveBeenCalledWith(expect.stringContaining("interrupted Sheet")))
      expect(run.enqueue).not.toHaveBeenCalled()
      expect(sendMessage).not.toHaveBeenCalled()
      expect(input).toHaveValue("Leave here")
      expect(useComposerStore.getState().attachments[key]).toHaveLength(2)
    })

    it.each(["during", "after"])("removes only the workbook path when initialization finishes %s the send profile check", async timing => {
      let finish!: (response: Response) => void
      const pending = new Promise<Response>(resolve => { finish = resolve })
      const view = await attach()
      const previous = global.fetch
      const probe = vi.fn(() => pending)
      global.fetch = vi.fn((url: RequestInfo | URL, init?: RequestInit) =>
        String(url).includes("/execution-profile") ? probe() : previous(url, init)) as typeof fetch
      let complete!: () => void
      initialize.mockImplementationOnce(() => new Promise(resolve => {
        complete = () => resolve(Response.json({ application_id: "gridcraft", version: "1", page_id: "pg_9", generation: "7", session_token: "b".repeat(64) }, { status: 201 }))
      }))
      open()
      await waitFor(() => expect(initialize).toHaveBeenCalledOnce())
      await typeAndSend("Edit this")
      await waitFor(() => expect(probe).toHaveBeenCalledOnce())
      if (timing === "after") {
        await act(async () => { finish(Response.json({ mode: "trusted" })) })
        await waitFor(() => expect(toastInfo).toHaveBeenCalledWith(expect.stringContaining("Opening the Sheet"), expect.anything()))
      }
      await act(async () => { complete() })
      await waitFor(() => expect(view.getByRole("switch", { name: /Allow agent edits/ })).toBeChecked())
      if (timing === "during") await act(async () => { finish(Response.json({ mode: "trusted" })) })
      await waitFor(() => expect(sendMessage).toHaveBeenCalledOnce())
      expect(sendMessage).toHaveBeenCalledWith(expect.stringContaining("notes.txt"), { artifact_refs: [{ page_id: "pg_9", version: "1" }] })
      expect(sendMessage.mock.calls[0][0]).not.toContain(name)
    })

    it("does not retarget an earlier Send to an import started during its session check", async () => {
      await attach()
      let finish!: (response: Response) => void
      const pending = new Promise<Response>(resolve => { finish = resolve })
      const previous = global.fetch
      const probe = vi.fn(() => pending)
      global.fetch = vi.fn((url: RequestInfo | URL, init?: RequestInit) =>
        String(url).includes("/execution-profile") ? probe() : previous(url, init)) as typeof fetch
      const { input } = await typeAndSend("Review only")
      await waitFor(() => expect(probe).toHaveBeenCalledOnce())
      open()
      await waitFor(() => expect(screen.getByRole("switch", { name: /Allow agent edits/ })).toBeChecked())
      await act(async () => { finish(Response.json({ mode: "trusted" })) })
      await waitFor(() => expect(toastError).toHaveBeenCalledWith(expect.stringContaining("selected Sheet changed")))
      expect(sendMessage).not.toHaveBeenCalled()
      expect(input).toHaveValue("Review only")
      expect(useComposerStore.getState().attachments[key].map(a => a.name)).toEqual(["notes.txt"])
    })

    it("never edits the previous dirty Sheet when switching to the imported Sheet was refused", async () => {
      run.dirty = true
      const view = await attach()
      open()
      await screen.findByTestId("opened-sheet")
      await typeAndSend("First edit")
      await waitFor(() => expect(sendMessage).toHaveBeenCalledOnce())
      fireEvent.change(view.container.querySelector('input[type="file"][multiple]')!, { target: { files: [new File(["PK"], "Other.xlsx")] } })
      fireEvent.click(await screen.findByRole("button", { name: "Open Other.xlsx as a Sheet" }))
      const { input } = await typeAndSend("Second edit")
      await screen.findByText(/Other.xlsx is saved in Artifacts/)
      expect(screen.getByTestId("opened-sheet")).toHaveTextContent("pg_9")
      expect(sendMessage).toHaveBeenCalledOnce()
      expect(input).toHaveValue("Second edit")
    })

    it.each([true, false])("holds two imports for an explicit choice, including when leaving a dirty Sheet is refused (%s)", async dirty => {
      run.dirty = dirty
      await attach(false, new File(["PK"], "Other.xlsx"))
      open()
      await screen.findByTestId("opened-sheet")
      fireEvent.click(screen.getByRole("button", { name: "Open Other.xlsx as a Sheet" }))
      await waitFor(() => expect(useComposerStore.getState().attachments[key] ?? []).toHaveLength(0))
      const { input } = await typeAndSend("Edit one")
      await screen.findAllByText(/Send one Sheet at a time/)
      expect(screen.getByTestId("opened-sheet")).toHaveTextContent(dirty ? "pg_9" : "pg_10")
      expect(sendMessage).not.toHaveBeenCalled()
      expect(input).toHaveValue("Edit one")
      fireEvent.click(screen.getAllByRole("button", { name: "Leave out of message" })[dirty ? 1 : 0])
      await typeAndSend("Edit one")
      await waitFor(() => expect(sendMessage).toHaveBeenCalledWith("Edit one", { artifact_refs: [{ page_id: dirty ? "pg_9" : "pg_10", version: "1" }] }))
    })

    it("keeps the message and both uploads when a readable chat belongs to someone else", async () => {
      check.mockResolvedValueOnce(Response.json([{ ...owner, created_by_caller: false }]))
      await attach()
      open()
      const { input } = await typeAndSend("Zkontroluj prosím tabulku")
      await screen.findByText(/Only the person who started this chat/)
      expect(requests).toEqual(["attach", "attach", "check"])
      expect(creates).toEqual([])
      expect(sendMessage).not.toHaveBeenCalled()
      expect(input).toHaveValue("Zkontroluj prosím tabulku")
      expect(useComposerStore.getState().attachments[key].map(a => a.name)).toEqual([name, "notes.txt"])
      const link = screen.getByRole("link", { name: "Start a new chat" })
      expect(link).toHaveAttribute("href", "/chat?new=1&agent=agent-1&workspace_id=ws-test")
      expect(link).toHaveAttribute("target", "_blank")
      expect(link).toHaveAttribute("rel", "noopener noreferrer")
      expect(screen.getByText(/attach the workbook again in the new tab/)).toBeVisible()
      fireEvent.click(screen.getByRole("button", { name: "Send as a plain file" }))
      await waitFor(() => expect(sendMessage).toHaveBeenCalledOnce(), { timeout: 2500 })
      expect(sendMessage.mock.calls[0][0]).toContain("Zkontroluj prosím tabulku")
      expect(sendMessage.mock.calls[0][0]).toContain(name)
      expect(sendMessage.mock.calls[0][0]).toContain("notes.txt")
    })

    it("keeps a held message and both uploads if plain sending also lost access", async () => {
      check.mockResolvedValueOnce(Response.json([]))
      await attach()
      open()
      const { input } = await typeAndSend("Keep this message")
      await screen.findByText(/This chat is unavailable/)
      await waitFor(() => expect(toastError).toHaveBeenCalledWith(expect.stringContaining("The Sheet could not"), expect.anything()))
      rows.delete(id)
      fireEvent.click(screen.getByRole("button", { name: "Send as a plain file" }))
      await waitFor(() => expect(toastError).toHaveBeenCalledWith(expect.stringContaining("Couldn't start this conversation")))
      expect(input).toHaveValue("Keep this message")
      expect(useComposerStore.getState().attachments[key].map(a => a.name)).toEqual([name, "notes.txt"])
      expect(requests).toEqual(["attach", "attach", "check"])
      expect(creates).toEqual([])
      expect(sendMessage).not.toHaveBeenCalled()
    })

    it("replaces only the selected upload when two workbooks share a name and size", async () => {
      await attach(false, new File(["XX"], name))
      const [first, second] = useComposerStore.getState().attachments[key]
      expect(first.id).not.toEqual(second.id)
      fireEvent.click(screen.getAllByRole("button", { name: /Open Přehled čerpání.xlsx as a Sheet/ })[1])
      await screen.findByTestId("opened-sheet")
      expect(useComposerStore.getState().attachments[key]).toEqual([first])
    })

    it("requires a plain-file choice after returning to an interrupted Sheet", async () => {
      initialize.mockResolvedValueOnce(Response.json({ code: "chat_not_found" }, { status: 404 }))
      const view = await attach()
      open()
      await screen.findByText(/This chat is unavailable/)
      view.unmount()
      render(<ChatPanel {...props} />)
      await waitFor(() => expect(screen.getByRole("textbox")).toBeEnabled())
      expect(useComposerStore.getState().attachments[key].map(a => a.name)).toEqual([name, "notes.txt"])
      expect(useComposerStore.getState().attachments[key][0].file).toBeUndefined()
      const { input } = await typeAndSend("Keep this draft")
      await waitFor(() => expect(toastError).toHaveBeenCalledWith(expect.stringContaining("interrupted Sheet")))
      expect(sendMessage).not.toHaveBeenCalled()
      expect(input).toHaveValue("Keep this draft")
      fireEvent.click(screen.getByRole("button", { name: "Send as a plain file" }))
      expect(sendMessage).not.toHaveBeenCalled()
      await typeAndSend("Keep this draft")
      await waitFor(() => expect(sendMessage).toHaveBeenCalledOnce())
      expect(sendMessage.mock.calls[0][0]).toContain(name)
      expect(sendMessage.mock.calls[0][0]).toContain("notes.txt")
    })

    it("keeps an interrupted upload in its original chat and clears it on account change", async () => {
      let finish!: (response: Response) => void
      initialize.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
      const view = await attach()
      open()
      await waitFor(() => expect(initialize).toHaveBeenCalledOnce())
      view.rerender(<ChatPanel {...props} sessionId="other" />)
      expect(screen.queryByText(/Check Artifacts before/)).toBeNull()
      await act(async () => { finish(Response.json({ code: "chat_not_found" }, { status: 404 })) })
      view.rerender(<ChatPanel {...props} />)
      await screen.findByText(/Check Artifacts before/)
      expect(screen.queryByRole("button", { name: /Open Přehled/ })).toBeNull()
      access.user = "other"
      view.rerender(<ChatPanel {...props} />)
      expect(screen.queryByText(/Check Artifacts before/)).toBeNull()
      expect(useComposerStore.getState().attachments[key]).toBeUndefined()
      expect(sendMessage).not.toHaveBeenCalled()
    })

    it("does not restore a Sheet choice dismissed on purpose", async () => {
      check.mockResolvedValueOnce(Response.json([]))
      const view = await attach()
      open()
      await screen.findByText(/This chat is unavailable/)
      fireEvent.click(screen.getByRole("button", { name: "Dismiss " + name }))
      view.unmount()
      render(<ChatPanel {...props} />)
      await waitFor(() => expect(screen.getByRole("textbox")).toBeEnabled())
      expect(screen.queryByText(/Check Artifacts before/)).toBeNull()
      await typeAndSend("File only")
      await waitFor(() => expect(sendMessage).toHaveBeenCalledOnce())
    })

    it("confirms a newly uploaded draft without a first message and retries a transient check", async () => {
      check.mockResolvedValueOnce(new Response(null, { status: 503 }))
      await attach(true)
      open()
      await screen.findByText(/could not confirm whether you can add a Sheet/)
      expect(screen.queryByRole("link", { name: "Start a new chat" })).toBeNull()
      expect(requests).toEqual(["attach", "attach", "check"])
      open()
      await screen.findByTestId("opened-sheet")
      expect(creates).toEqual([id])
      expect(requests).toEqual(["attach", "attach", "check", "check", "page", "initialize", "release"])
      expect(initChats).toEqual([id])
      expect(useComposerStore.getState().attachments[key].map(a => a.name)).toEqual(["notes.txt"])
      expect(sendMessage).not.toHaveBeenCalled()
    })

    it("rechecks before retrying the original Page after a lost chat during initialization", async () => {
      initialize.mockResolvedValueOnce(Response.json({ code: "chat_not_found" }, { status: 404 }))
      await attach()
      open()
      await screen.findByText(/This chat is unavailable/)
      check.mockResolvedValueOnce(Response.json([]))
      open()
      await screen.findByText(/This chat is unavailable/)
      expect(screen.getByRole("link", { name: "Start a new chat" })).toBeVisible()
      open()
      await screen.findByTestId("opened-sheet")
      expect(requests).toEqual(["attach", "attach", "check", "page", "initialize", "check", "check", "initialize", "release"])
      expect(initChats).toEqual([id, id])
      expect(creates).toEqual([])
    })

    it.each(["id", "workspace_id", "agent_id", "created_by_caller"])("rejects an incorrect %s before creating a Page", async field => {
      check.mockResolvedValueOnce(Response.json([{ ...owner, [field]: "other" }]))
      await attach()
      open()
      await screen.findByText(/could not confirm whether you can add a Sheet/)
      expect(requests).toEqual(["attach", "attach", "check"])
    })

    it("does not start a held send if the agent changes during the send profile check", async () => {
      const view = await attach()
      check.mockResolvedValueOnce(Response.json([]))
      open()
      await screen.findByText(/This chat is unavailable/)
      let finish!: (response: Response) => void
      const profile = new Promise<Response>(resolve => { finish = resolve })
      const previous = global.fetch
      const probe = vi.fn(() => profile)
      global.fetch = vi.fn((url: RequestInfo | URL, init?: RequestInit) =>
        String(url).includes("/execution-profile") ? probe() : previous(url, init)) as typeof fetch
      await typeAndSend("Keep this draft")
      await waitFor(() => expect(probe).toHaveBeenCalledOnce())
      view.rerender(<ChatPanel {...props} agentId="other" />)
      await act(async () => { finish(Response.json({ mode: "trusted" })) })
      expect(sendMessage).not.toHaveBeenCalled()
      expect(toastInfo).not.toHaveBeenCalledWith(expect.stringContaining("Opening the Sheet"), expect.anything())
    })

    it.each(["sessionId", "agentId", "user"] as const)("cancels the pending check and held send when %s changes", async field => {
      let finish!: (response: Response) => void
      check.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
      const view = await attach()
      open()
      await typeAndSend("Keep this draft")
      await waitFor(() => expect(toastInfo).toHaveBeenCalledWith(expect.stringContaining("Opening the Sheet"), expect.anything()))
      if (field === "user") access.user = "other"
      view.rerender(<ChatPanel {...props} agentId={field === "agentId" ? "other" : props.agentId} sessionId={field === "sessionId" ? "other" : id} />)
      await act(async () => { finish(Response.json([owner])) })
      await waitFor(() => expect(dismiss).toHaveBeenCalledWith("sheet-send-hold"))
      expect(requests).toEqual(["attach", "attach", "check"])
      expect(sendMessage).not.toHaveBeenCalled()
    })
  })

  it("offers no send or first-session mutation for a discover-only Guest", async () => {
    access.restricted=true
    render(<ChatPanel {...panelProps} agentMeta={{id:"agent-1",slug:"riley",name:"Riley",current_user_can_chat:false}} />)
    await screen.findByText(/Ask your administrator for chat access/)
    expect(screen.queryByRole("textbox")).toBeNull()
    expect(creates).toEqual([])
    expect(sendMessage).not.toHaveBeenCalled()
    expect(screen.queryByTestId("held-sends")).toBeNull()
  })

  it.each(["desktop", "phone", "v5"] as const)("shows a message that still waits where the person may not write: %s", async (where) => {
    access.restricted = true
    vi.useFakeTimers({ shouldAdvanceTime: true })
    held.sends = [{ id: "m", sessionId: "draft-1", content: "Pay invoice 42", onScreen: false }]
    try {
      render(<ChatPanel {...panelProps} {...(where === "phone" ? { mobilePanel: "chat" as const } : where === "v5" ? { design: "v5" as const } : {})} agentMeta={{id:"agent-1",slug:"riley",name:"Riley",current_user_can_chat:false}} />)
      await screen.findByText(/Ask your administrator for chat access/)
      expect(screen.queryByTestId("held-sends")).toBeNull()
      await act(async () => { await vi.advanceTimersByTimeAsync(HELD_NOTICE_MS) })
      expect(screen.getByTestId("held-sends")).toHaveTextContent("Pay invoice 42")
    } finally {
      vi.useRealTimers()
      held.sends = []
    }
  })

  it("offers Send on a draft and sends once the row exists and the socket is open", async () => {
    render(<ChatPanel {...panelProps} />)
    const { input } = await typeAndSend("what changed yesterday?")

    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
    expect(sendMessage).toHaveBeenCalledWith("what changed yesterday?")
    expect(creates).toEqual(["draft-1"])
    expect(toastError).not.toHaveBeenCalled()
    await waitFor(() => expect((input as HTMLTextAreaElement).value).toBe(""))
  })

  it("sends a restricted first message without waiting for a socket", async () => {
    createdProfile = "restricted"
    socket.outcome = "never"
    render(<ChatPanel {...panelProps} />)
    await typeAndSend("summarise the brief")

    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
    expect(toastError).not.toHaveBeenCalled()
  })

  it("does not send when the created row resolves to no profile, and keeps the draft", async () => {
    createdProfile = null
    render(<ChatPanel {...panelProps} />)
    const { input } = await typeAndSend("hello")

    await waitFor(() => expect(toastError).toHaveBeenCalledTimes(1))
    expect(sendMessage).not.toHaveBeenCalled()
    expect((input as HTMLTextAreaElement).value).toBe("hello")
  })

  it("does not send when the create is refused", async () => {
    createStatus = 403
    render(<ChatPanel {...panelProps} />)
    await typeAndSend("hello")

    await waitFor(() => expect(toastError).toHaveBeenCalledTimes(1))
    expect(sendMessage).not.toHaveBeenCalled()
  })

  it("does not send when the socket fails to open after the profile resolves", async () => {
    socket.outcome = "error"
    render(<ChatPanel {...panelProps} />)
    const { input } = await typeAndSend("hello")

    await waitFor(() => expect(toastError).toHaveBeenCalledTimes(1))
    expect(sendMessage).not.toHaveBeenCalled()
    expect((input as HTMLTextAreaElement).value).toBe("hello")
  })

  it("sends once when Send is pressed again while the create and connection are pending", async () => {
    let release!: () => void
    holdCreate = new Promise<void>((resolve) => { release = resolve })
    render(<ChatPanel {...panelProps} />)
    const { submit } = await typeAndSend("once please")
    await waitFor(() => expect(creates).toHaveLength(1))

    fireEvent.click(submit)
    release()

    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
    expect(creates).toHaveLength(1)
  })

  it("drops the send without a toast when the user switches conversations mid-create", async () => {
    let release!: () => void
    holdCreate = new Promise<void>((resolve) => { release = resolve })
    const { rerender } = render(<ChatPanel {...panelProps} />)
    await typeAndSend("for the first chat")
    await waitFor(() => expect(creates).toHaveLength(1))

    rerender(<ChatPanel {...panelProps} sessionId="draft-2" />)
    await act(async () => { release() })

    await new Promise((r) => setTimeout(r, 100))
    expect(sendMessage).not.toHaveBeenCalled()
    expect(toastError).not.toHaveBeenCalled()
  })

  it("sends nothing while the profile probe is still in flight, and the message once after it", async () => {
    let releaseProbe!: () => void
    const probe = new Promise<void>((resolve) => { releaseProbe = resolve })
    const base = global.fetch
    global.fetch = vi.fn(async (url: string, init?: RequestInit) => {
      if (String(url).includes("/execution-profile")) await probe
      return base(url, init)
    }) as unknown as typeof fetch
    render(<ChatPanel {...panelProps} />)
    const input = await screen.findByRole("textbox")
    fireEvent.change(input, { target: { value: "too early" } })
    fireEvent.click(screen.getByRole("button", { name: /submit/i }))
    expect(await screen.findByTestId("composer-unsent")).toHaveTextContent("Connecting…")
    await new Promise((r) => setTimeout(r, 100))
    expect(creates).toHaveLength(0)
    expect(sendMessage).not.toHaveBeenCalled()

    await act(async () => { releaseProbe() })
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))
    expect(sendMessage.mock.calls[0][0]).toBe("too early")
  })

  it("verifies a trusted draft at its first send so linked issues load without a reload", async () => {
    render(<ChatPanel {...panelProps} />)
    await typeAndSend("open an issue for this")
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))

    await waitFor(() => expect(reads.some(u => u.includes("/chats/draft-1/entity-refs?"))).toBe(true))
    await waitFor(() => expect(reads.some(u => u.includes("/chats/draft-1/proposals?"))).toBe(true))
    await waitFor(() => expect(reads.some(u => u.includes("/chats/draft-1/decisions?"))).toBe(true))
    await waitFor(() => expect(screen.queryByText("Checking current access…")).toBeNull())
    expect(screen.queryByText(/^(Linked issues )?unavailable$/i)).toBeNull()
  })

  it("keeps a restricted first send away from linked issues", async () => {
    createdProfile = "restricted"
    socket.outcome = "never"
    render(<ChatPanel {...panelProps} />)
    await typeAndSend("summarise the brief")
    await waitFor(() => expect(sendMessage).toHaveBeenCalledTimes(1))

    await new Promise((r) => setTimeout(r, 50))
    expect(reads).toEqual([])
  })

})
