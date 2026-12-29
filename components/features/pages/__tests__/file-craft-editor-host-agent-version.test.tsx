import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import type { MutableRefObject } from "react"
import type { NativeCraftHostStatus, NativeLeaveOutcome } from "../native-craft-editor-host"

// An agent saved a version of an open Craft file document (FigCraft here, lease hand-off): a viewing editor opens it,
// an editor that holds the lease or has the person's changes keeps them.
const m = vi.hoisted(() => ({ client: undefined as unknown as Record<string, ReturnType<typeof vi.fn>>, confirmStop: vi.fn<() => Promise<boolean>>() }))
vi.mock("@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet", () => ({ confirmStopEditingUnsaved: m.confirmStop, confirmTakeOverUnsaved: async () => false }))
vi.mock("@/lib/mooring/native-document-client", () => ({ createNativeDocumentClient: () => m.client }))
vi.mock("@/lib/mooring/channel", () => ({ verifyEditorHello: () => "accept" }))
vi.mock("@/lib/mooring/craft-apps", () => ({
  craftApp: () => ({ format: "file", label: "FigCraft" }),
  craftFileKind: () => ({ extension: "figcraft", mediaType: "application/vnd.figcraft" }),
}))
vi.mock("../native-craft-editor-host", () => ({ nativeCraftFrameURL: vi.fn(() => "https://editor.test/b/x/index.html") }))
vi.mock("../workbook-editor-host", () => ({
  editorFrameSupported: () => true,
  createEditorFrame: () => {
    // A stand-in element: the test environment loads no frame pages.
    const frame = document.createElement("div")
    frame.dataset.frame = ""
    Object.defineProperty(frame, "contentWindow", { value: { postMessage: vi.fn() } })
    return frame
  },
}))

import { nativeCraftFrameURL } from "../native-craft-editor-host"
import { NativeSaveError } from "@/lib/mooring/single-editor-save"
import { FileCraftEditorHost } from "../file-craft-editor-host"
import { publishAgentVersion } from "@/lib/mooring/native-agent-version"
import { publishCraftAgentVersion, routeCraftAgentStreamEvent } from "@/lib/mooring/craft-agent-tools"

const lease = (mine: boolean) => ({ can_edit: true, mine, can_write: mine, generation: mine ? "5" : null, holder: mine ? { display_name: "Me", kind: "human" } : null })
let port: { onmessage: ((event: { data: unknown }) => void) | null; postMessage: ReturnType<typeof vi.fn>; start: () => void; close: () => void }
let windowMessage: ((event: unknown) => void) | undefined

beforeEach(() => {
  m.client = {
    open: vi.fn(async () => ({ applicationId: "figcraft", sessionId: "s1" })),
    read: vi.fn(async () => ({ version: "1", bytes: new Uint8Array([48]), fileFormat: "figcraft", editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })),
    lease: vi.fn(async () => lease(true)),
    leaseAction: vi.fn(async () => lease(false)),
    events: vi.fn(() => new Promise(() => {})),
    reauthorize: vi.fn(async () => ({})),
    save: vi.fn(async () => ({ version: "2" })),
    close: vi.fn(),
    releaseOnExit: vi.fn(() => true),
  }
  m.confirmStop.mockReset()
  port = { onmessage: null, postMessage: vi.fn(), start: () => {}, close: () => {} }
  vi.stubGlobal("MessageChannel", class { port1 = port; port2 = {} })
  const add = window.addEventListener.bind(window)
  vi.spyOn(window, "addEventListener").mockImplementation(((type: string, fn: (event: unknown) => void, options?: unknown) => {
    if (type === "message") windowMessage = fn
    else add(type, fn as EventListener, options as AddEventListenerOptions)
  }) as typeof window.addEventListener)
})
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals() })

async function mounted(mine = true) {
  const statuses: NativeCraftHostStatus[] = []
  const leaveRef: MutableRefObject<(() => Promise<NativeLeaveOutcome>) | null> = { current: null }
  const view = render(<FileCraftEditorHost workspaceId="w" pageId="p" humanId="h" applicationId="figcraft" onStatus={s => statuses.push(s)} leaveRef={leaveRef} />)
  const frame = await waitFor(() => { const f = view.container.querySelector<HTMLElement & { contentWindow: unknown }>("[data-frame]"); expect(f).not.toBeNull(); return f! })
  act(() => windowMessage!({ source: frame.contentWindow, origin: "null", data: { type: "figcraft:hello" } }))
  const send = (data: Record<string, unknown>) => act(() => port.onmessage!({ data: { protocol: 1, ...data } }))
  send({ type: "ready" })
  await waitFor(() => expect(statuses.at(-1)).toMatchObject({ ready: true, holderIsMe: mine, editing: mine, dirty: false, version: "1" }))
  return { statuses, leaveRef, send }
}

const opens = () => port.postMessage.mock.calls.map(c => c[0] as Record<string, unknown>).filter(x => x.type === "open")

describe("an agent's version of an open FigCraft document", () => {
  it("is opened by a viewing editor, with the new version", async () => {
    m.client.lease = vi.fn(async () => ({ can_edit: true, mine: false, can_write: false, generation: null, holder: { display_name: "Agent", kind: "agent" } }))
    const { statuses, send } = await mounted(false)
    const first = document.querySelector("[data-frame]")
    expect(opens()).toHaveLength(1)
    m.client.read.mockResolvedValueOnce({ version: "2", bytes: new Uint8Array([49]), fileFormat: "figcraft", editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })
    act(() => publishAgentVersion({ pageId: "p", version: "2" }))
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ version: "1", savedVersion: "2", editing: false }))
    // The app opens each document it is given as another one, so the version goes to a fresh editor instance,
    // which asks for it with its own ready and gets exactly one open.
    const second = await waitFor(() => { const f = document.querySelector<HTMLElement & { contentWindow: unknown }>("[data-frame]:last-child"); expect(f).not.toBe(first); return f! })
    expect(opens()).toHaveLength(1)
    act(() => windowMessage!({ source: second.contentWindow, origin: "null", data: { type: "figcraft:hello" } }))
    send({ type: "ready" })
    expect(opens()).toHaveLength(2)
    expect(new Uint8Array(opens().at(-1)!.bytes as ArrayBuffer)).toEqual(new Uint8Array([49]))
    // The same or an older version again changes nothing.
    act(() => publishAgentVersion({ pageId: "p", version: "2" }))
    act(() => publishAgentVersion({ pageId: "other", version: "9" }))
    expect(m.client.read).toHaveBeenCalledTimes(2)
  })

  const v = (version: string, size = 1) => ({ version, bytes: new Uint8Array(size).fill(49), fileFormat: "figcraft", editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })
  const all = () => [...document.querySelectorAll<HTMLElement & { contentWindow: unknown }>("[data-frame]")]
  const viewing = () => { m.client.lease = vi.fn(async () => lease(false)); return mounted(false) }

  it("leaves the shown version in view, without input, until the app took the new one", async () => {
    const { send, statuses } = await viewing()
    const [first] = all()
    m.client.read.mockResolvedValue(v("2"))
    act(() => publishAgentVersion({ pageId: "p", version: "2" }))
    await waitFor(() => expect(all()).toHaveLength(2))
    const second = all()[1]
    expect(first.style.opacity).toBe("")
    expect(first.hasAttribute("inert")).toBe(true)
    expect(second.style.opacity).toBe("0")
    act(() => windowMessage!({ source: second.contentWindow, origin: "null", data: { type: "figcraft:hello" } }))
    send({ type: "ready" })
    send({ type: "opened", requestId: "another" })
    await new Promise(resolve => setTimeout(resolve, 350))
    expect(first.isConnected).toBe(true)
    expect(statuses.some(s => s.version === "2")).toBe(false)
    send({ type: "opened", requestId: opens().at(-1)!.requestId })
    await waitFor(() => expect(all()).toEqual([second]))
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ version: "2", savedVersion: "2" }))
    expect(second.style.opacity).toBe("")
    expect(second.hasAttribute("inert")).toBe(false)
    // Said below the document: a row above it would push it down.
    expect(screen.getByTestId("agent-line")).toHaveTextContent("Showing the agent's version 2")
    expect(screen.queryByTestId("craft-agent-version-note")).toBeNull()
  })

  it("never moves the shown editor in the document, which would load it again", async () => {
    const { send } = await viewing()
    const [first] = all()
    const taken: Node[] = []
    const watch = new MutationObserver(changes => changes.forEach(change => taken.push(...change.removedNodes)))
    watch.observe(first.parentElement!, { childList: true })
    m.client.read.mockResolvedValue(v("2"))
    act(() => publishAgentVersion({ pageId: "p", version: "2" }))
    await waitFor(() => expect(all()).toHaveLength(2))
    await Promise.resolve()
    expect(all()[0]).toBe(first)
    expect(taken).toEqual([])
    act(() => windowMessage!({ source: all()[1].contentWindow, origin: "null", data: { type: "figcraft:hello" } }))
    send({ type: "ready" })
    send({ type: "opened", requestId: opens().at(-1)!.requestId })
    await waitFor(() => expect(taken).toEqual([first]))
    watch.disconnect()
  })

  it("never reports the agent's version if the replacement frame cannot mount", async () => {
    const { statuses } = await viewing()
    vi.mocked(nativeCraftFrameURL).mockReturnValueOnce(null)
    m.client.read.mockResolvedValue(v("2"))
    act(() => publishAgentVersion({ pageId: "p", version: "2" }))
    await screen.findByText(/editor could not be reopened/)
    expect(statuses.at(-1)).toMatchObject({ ready: false, savedVersion: "2" })
    expect(statuses.some(s => s.version === "2")).toBe(false)
  })

  it("takes both away when access ends while the new version opens", async () => {
    m.client.events = vi.fn((_signal: unknown, on: (event: string) => void) => { end = () => on("session_retired"); return new Promise(() => {}) })
    let end = () => {}
    await viewing()
    m.client.read.mockResolvedValue(v("2"))
    act(() => publishAgentVersion({ pageId: "p", version: "2" }))
    await waitFor(() => expect(all()).toHaveLength(2))
    act(() => end())
    expect(all()).toHaveLength(0)
  })

  it("says what the agent changed until that version is in view", async () => {
    const { send } = await viewing()
    m.client.read.mockResolvedValue(v("2"))
    act(() => publishCraftAgentVersion({ type: "craft.agent_version", app: "figcraft", pageId: "p", version: "2", baseVersion: "1", mode: "lease_handoff", tool: "component.create", changes: [], agentId: "a", runId: "r" }))
    await waitFor(() => expect(all()).toHaveLength(2))
    expect(screen.getByTestId("agent-working")).toHaveTextContent("The agent created a component. Opening the new version…")
    // Below the document, never over it.
    expect(screen.getByTestId("agent-line")).toContainElement(screen.getByTestId("agent-working"))
    expect(screen.getByTestId("file-craft-stage")).not.toContainElement(screen.getByTestId("agent-working"))
    act(() => windowMessage!({ source: all()[1].contentWindow, origin: "null", data: { type: "figcraft:hello" } }))
    send({ type: "ready" })
    send({ type: "opened", requestId: opens().at(-1)!.requestId })
    await waitFor(() => expect(all()).toHaveLength(1))
    // Then what it did, in the same place, for as long as nothing else happens here.
    expect(screen.getByTestId("agent-working")).toHaveTextContent(/^The agent created a component\.$/)
    expect(screen.queryByTestId("craft-agent-version-note")).toBeNull()
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 4_300)) })
    expect(screen.getByTestId("agent-working")).toHaveTextContent(/^The agent created a component\.$/)
  }, 15_000)

  const saved = (version: string, tool: string) => act(() => publishCraftAgentVersion({ type: "craft.agent_version", app: "figcraft", pageId: "p", version, baseVersion: String(Number(version) - 1), mode: "lease_handoff", tool, changes: [], agentId: "a", runId: "r" }))
  const draw = async (send: (data: Record<string, unknown>) => void) => {
    const before = opens().length
    act(() => windowMessage!({ source: all().at(-1)!.contentWindow, origin: "null", data: { type: "figcraft:hello" } }))
    send({ type: "ready" })
    expect(opens()).toHaveLength(before + 1)
    send({ type: "opened", requestId: opens().at(-1)!.requestId })
    await waitFor(() => expect(all()).toHaveLength(1))
  }

  it("does not credit the agent with a version nobody said was its own", async () => {
    const { send } = await viewing()
    // Somebody else saved version 3 before the agent's version 2 was read.
    m.client.read.mockResolvedValue(v("3"))
    saved("2", "component.create")
    await waitFor(() => expect(all()).toHaveLength(2))
    await draw(send)
    expect(screen.queryByText("Showing the agent's version 3")).toBeNull()
    expect(screen.getByTestId("agent-line")).toHaveTextContent("Showing version 3")
    expect(screen.getByTestId("agent-line")).not.toHaveTextContent(/The agent|earlier change/)
  })

  it("counts only the agent's own versions among the earlier ones", async () => {
    const { send } = await viewing()
    m.client.read.mockResolvedValue(v("4"))
    // Nobody said who saved version 3.
    saved("2", "node.create"); saved("4", "component.create")
    await waitFor(() => expect(all()).toHaveLength(2))
    await draw(send)
    await waitFor(() => expect(screen.getByTestId("agent-working")).toHaveTextContent(/^The agent created a component\. 1 earlier change is shown too\.$/), { timeout: 6_000 })
  }, 15_000)

  it("counts the changes that came into view together with the newest one", async () => {
    const { send } = await viewing()
    m.client.read.mockResolvedValue(v("4"))
    // An old result of a reloaded chat is no change of what is shown.
    saved("1", "edit.delete")
    saved("2", "node.create"); saved("3", "text.set"); saved("4", "component.create")
    // The same version comes from the stream and from the chat.
    saved("4", "component.create")
    await waitFor(() => expect(all()).toHaveLength(2))
    await draw(send)
    await waitFor(() => expect(screen.getByTestId("agent-working")).toHaveTextContent(/^The agent created a component\. 2 earlier changes are shown too\.$/), { timeout: 6_000 })
  }, 15_000)

  it("waits for the person's unsaved work, then says what came, until they edit again", async () => {
    const { send, statuses } = await mounted(true)
    send({ type: "dirty", dirty: true })
    m.client.read.mockResolvedValue(v("2"))
    saved("2", "component.create")
    expect(all()).toHaveLength(1)
    expect(m.client.read).toHaveBeenCalledOnce()
    expect(statuses.at(-1)).toMatchObject({ dirty: true, version: "1" })
    expect(screen.queryByTestId("agent-working")).toBeNull()
    expect(screen.getByTestId("craft-agent-version-note")).toHaveTextContent("opens here after your changes are saved")
    // Undone in the app: nothing of theirs is left to lose.
    send({ type: "dirty", dirty: false })
    await waitFor(() => expect(all()).toHaveLength(2))
    await draw(send)
    expect(screen.queryByTestId("craft-agent-version-note")).toBeNull()
    expect(screen.getByTestId("agent-working")).toHaveTextContent("The agent created a component.")
    send({ type: "dirty", dirty: true })
    expect(screen.queryByTestId("agent-working")).toBeNull()
  })

  it("opens versions saved right after another once, as the newest one", async () => {
    await viewing()
    m.client.read.mockResolvedValue(v("2"))
    act(() => publishAgentVersion({ pageId: "p", version: "2" }))
    await waitFor(() => expect(all()).toHaveLength(2))
    const second = all()[1]
    for (const next of ["3", "4", "5"]) { m.client.read.mockResolvedValue(v(next)); act(() => publishAgentVersion({ pageId: "p", version: next })) }
    await new Promise(resolve => setTimeout(resolve, 100))
    expect(m.client.read).toHaveBeenCalledTimes(2)
    expect(all()[1]).toBe(second)
    await waitFor(() => expect(m.client.read).toHaveBeenCalledTimes(3), { timeout: 4000 })
    await waitFor(() => expect(screen.getByTestId("file-craft-editor")).toHaveAttribute("data-version", "5"))
    await new Promise(resolve => setTimeout(resolve, 100))
    expect(m.client.read).toHaveBeenCalledTimes(3)
    expect(all()).toHaveLength(2)
  })

  it("closes a large file before its next version opens", async () => {
    m.client.read.mockResolvedValue(v("1", 9 * 1024 * 1024))
    const { statuses } = await viewing()
    const [first] = all()
    m.client.read.mockResolvedValue(v("2"))
    act(() => publishAgentVersion({ pageId: "p", version: "2" }))
    await waitFor(() => expect(all()[0]).not.toBe(first))
    expect(all()).toHaveLength(1)
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ version: undefined, savedVersion: "2" }))
  })

  it("never replaces the person's editor", async () => {
    const { statuses, send } = await mounted(true)
    send({ type: "dirty", dirty: true })
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ dirty: true }))
    act(() => publishAgentVersion({ pageId: "p", version: "2" }))
    expect(m.client.read).toHaveBeenCalledOnce()
    expect(opens()).toHaveLength(1)
    expect(statuses.at(-1)).toMatchObject({ dirty: true, version: "1" })
  })
})

describe("an agent that asks for the open document", () => {
  // The server announces one request twice: on the document's stream and in the lease.
  const waits = (generation: string, run = "run1") => act(() => { routeCraftAgentStreamEvent("p", "agent_waiting_for_lease", { type: "craft.agent_waiting_for_lease", page_id: "p", agent_id: "a1", agent_name: "Alex", run_id: run, generation, until: new Date(Date.now() + 15_000).toISOString() }) })
  const held = (generation: string, run?: string) => ({ ...lease(true), generation, handoff_requested_by: run ? [{ kind: "agent", request_id: `agent:${run}`, display_name: "Alex" }] : [] })
  const byAgent = { can_edit: true, mine: false, can_write: false, generation: null, holder: { display_name: "Alex", kind: "agent" } }
  const free = { can_edit: true, mine: false, can_write: false, generation: null, holder: null }
  let leaseEvent: () => Promise<void>
  beforeEach(() => {
    m.client.events = vi.fn((_signal: unknown, on: (event: string) => void) => { leaseEvent = () => act(async () => { on("lease") }); return new Promise(() => {}) })
  })
  const asks = (action: string) => m.client.leaseAction.mock.calls.filter(c => c[0] === action).length

  it("keeps the dirty file if the transfer reply is incomplete and the lease is still mine", async () => {
    const { send, statuses } = await mounted()
    send({ type: "dirty", dirty: true })
    m.confirmStop.mockResolvedValue(true)
    m.client.leaseAction.mockResolvedValueOnce({})
    const before = opens().length
    fireEvent.click(screen.getByRole("button", { name: "Stop editing" }))
    await screen.findByText("Stopping editing could not be confirmed. Your changes are still here.")
    expect(statuses.at(-1)).toMatchObject({ editing: true, dirty: true })
    expect(opens()).toHaveLength(before)
    expect(asks("release")).toBe(1)
  })

  it("does not count a new generation as a transfer to the agent", async () => {
    const { statuses } = await mounted()
    m.client.leaseAction.mockResolvedValueOnce(held("7"))
    waits("5")
    await screen.findByText("You have editing access again.")
    expect(statuses.at(-1)).toMatchObject({ editing: true, holderIsMe: true })
    m.client.lease.mockResolvedValue(free)
    await leaseEvent()
    await act(async () => { publishAgentVersion({ pageId: "p", version: "2" }) })
    expect(asks("acquire")).toBe(0)
  })

  it("explains when custody changes during transfer confirmation", async () => {
    const { statuses } = await mounted()
    let finish!: (value: unknown) => void
    const pending = new Promise(resolve => { finish = resolve })
    m.client.leaseAction.mockRejectedValueOnce(new TypeError("network"))
    m.client.lease.mockClear().mockReturnValueOnce(pending).mockResolvedValue({ ...byAgent, can_edit: false })
    waits("5")
    await waitFor(() => expect(m.client.lease).toHaveBeenCalledOnce())
    await leaseEvent()
    await act(async () => finish(held("5")))
    await screen.findByText("Editing access changed while the handover was being checked.")
    expect(statuses.at(-1)).toMatchObject({ editing: false, holderIsMe: false })
    expect(asks("release")).toBe(1)
  })

  it.each(["handoff", "release"])("checks custody after a lost file transfer reply (%s)", async action => {
    const { statuses } = await mounted()
    m.client.leaseAction.mockImplementationOnce(async () => {
      m.client.lease.mockResolvedValue(byAgent)
      throw new TypeError("network")
    })
    if (action === "handoff") {
      m.client.lease.mockResolvedValue(held("5", "run1"))
      await leaseEvent()
    } else {
      fireEvent.click(await screen.findByRole("button", { name: "Stop editing" }))
    }
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ editing: false, holderIsMe: false }))
    expect(asks(action)).toBe(1)
    expect(m.client.save).not.toHaveBeenCalled()
  })

  it("does not repeat a failed automatic handover while the same editor still holds the lease", async () => {
    await mounted()
    m.client.leaseAction.mockRejectedValueOnce(new TypeError("network"))
    waits("5")
    await screen.findByRole("button", { name: "Keep editing" })
    expect(asks("release")).toBe(1)
    expect(screen.getByRole("button", { name: "Keep editing" })).toBeEnabled()
  })

  it("is answered once with Keep editing, although the request comes from two places", async () => {
    m.client.lease = vi.fn(async () => held("5"))
    const { send } = await mounted()
    send({ type: "dirty", dirty: true })
    waits("5")
    m.client.lease.mockResolvedValue(held("5", "run1"))
    await leaseEvent()
    fireEvent.click(await screen.findByRole("button", { name: "Keep editing" }))
    expect(screen.queryByRole("button", { name: "Keep editing" })).toBeNull()
    await leaseEvent()
    expect(screen.queryByRole("button", { name: "Keep editing" })).toBeNull()
    expect(asks("release") + asks("handoff")).toBe(0)
  })

  it("gets the document for each of its edits in one run", async () => {
    m.client.lease = vi.fn(async () => held("5"))
    await mounted()
    for (let edit = 0; edit < 4; edit++) {
      const generation = String(5 + edit * 2)
      m.client.leaseAction.mockImplementation(async (action: string) => action === "acquire" ? held(String(7 + edit * 2)) : free)
      m.client.read.mockResolvedValue({ version: String(edit + 2), bytes: new Uint8Array([49]), fileFormat: "figcraft", editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })
      waits(generation)
      await waitFor(() => expect(asks("release") + asks("handoff")).toBe(edit + 1))
      await act(async () => { publishAgentVersion({ pageId: "p", version: String(edit + 2) }) })
      await waitFor(() => expect(asks("acquire")).toBe(edit + 1))
    }
  })

  it("gives the document back after a long edit, once it lets go of it", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    try {
      m.client.lease = vi.fn(async () => held("5"))
      const { statuses } = await mounted()
      m.client.leaseAction.mockImplementation(async (action: string) => { if (action === "acquire") throw Error("busy"); return free })
      waits("5")
      await waitFor(() => expect(asks("release")).toBe(1))
      // Free for a moment: the agent has not taken it yet, so the editor must not.
      m.client.lease.mockResolvedValue(free)
      await leaseEvent()
      expect(asks("acquire")).toBe(0)
      m.client.lease.mockResolvedValue(byAgent)
      await leaseEvent()
      await act(async () => { await vi.advanceTimersByTimeAsync(20_100) })
      expect(asks("acquire")).toBe(1)
      expect(statuses.at(-1)).toMatchObject({ holderIsMe: false })
      m.client.leaseAction.mockImplementation(async () => held("9"))
      m.client.lease.mockResolvedValue(free)
      await leaseEvent()
      await waitFor(() => expect(statuses.at(-1)).toMatchObject({ holderIsMe: true, editing: true }))
    } finally { vi.useRealTimers() }
  })

  it("does not take the document from another person who took over meanwhile", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    try {
      m.client.lease = vi.fn(async () => held("5"))
      await mounted()
      m.client.leaseAction.mockImplementation(async (action: string) => { if (action === "acquire") throw Error("busy"); return free })
      waits("5")
      await waitFor(() => expect(asks("release")).toBe(1))
      m.client.lease.mockResolvedValue({ ...byAgent, holder: { display_name: "Eva", kind: "human" } })
      await leaseEvent()
      m.client.lease.mockResolvedValue(free)
      await leaseEvent()
      await act(async () => { await vi.advanceTimersByTimeAsync(20_100) })
      expect(asks("acquire")).toBe(0)
    } finally { vi.useRealTimers() }
  })
})

describe("the version history of a file document", () => {
  const entry = (version: string, current = false) => ({ version, createdAt: "2026-12-23T10:00:00Z", author: { actorId: "user:1", kind: "human", displayName: "Me" }, current })
  const doc = (version: string, byte: number) => ({ version, bytes: new Uint8Array([byte]), fileFormat: "figcraft", editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })
  beforeEach(() => {
    m.client.versions = vi.fn(async () => ({ currentVersion: "2", versions: [entry("2", true), entry("1")], truncated: false }))
    m.client.version = vi.fn(async () => doc("1", 49))
    m.client.restore = vi.fn(async () => ({ version: "3" }))
    m.client.read.mockResolvedValue(doc("2", 50))
  })
  const open = async (mine = true) => {
    if (!mine) m.client.lease = vi.fn(async () => lease(false))
    const statuses: NativeCraftHostStatus[] = [], saved = vi.fn()
    const view = render(<FileCraftEditorHost workspaceId="w" pageId="p" humanId="h" applicationId="figcraft" fileName="Poster" onSaved={saved} onStatus={s => statuses.push(s)} />)
    const frame = await waitFor(() => { const f = view.container.querySelector<HTMLElement & { contentWindow: unknown }>("[data-frame]"); expect(f).not.toBeNull(); return f! })
    act(() => windowMessage!({ source: frame.contentWindow, origin: "null", data: { type: "figcraft:hello" } }))
    const send = (data: Record<string, unknown>) => act(() => port.onmessage!({ data: { protocol: 1, ...data } }))
    send({ type: "ready" })
    fireEvent.click(await screen.findByRole("button", { name: /Version history/ }))
    return { statuses, saved, send }
  }

  it("brings an old version back as a new one and opens it", async () => {
    const { statuses, saved } = await open()
    const first = document.querySelector("[data-frame]")
    m.client.read.mockResolvedValue(doc("3", 49))
    fireEvent.click(screen.getByRole("button", { name: "Restore" }))
    fireEvent.click(screen.getByRole("button", { name: "Restore as a new version" }))
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ version: "2", savedVersion: "3", editing: true, dirty: false }))
    expect(m.client.restore).toHaveBeenCalledWith({ workspaceId: "w", pageId: "p", applicationId: "figcraft", enginePin: "pin", sessionId: "s1", generation: "5", baseVersion: "2", targetVersion: "1" }, expect.anything())
    expect(document.querySelector("[data-frame]:last-child")).not.toBe(first)
    expect(saved).toHaveBeenCalledWith("3")
    expect(screen.getByTestId("craft-agent-version-note")).toHaveTextContent("Version 1 is restored as version 3.")
  })

  it("is not offered over changes the app has not saved, nor to a viewer", async () => {
    const { send } = await open()
    send({ type: "dirty", dirty: true })
    expect(screen.getByRole("button", { name: "Restore" })).toBeDisabled()
    expect(screen.getByText("Save your changes in the app before you restore a version.")).toBeVisible()
    cleanup()
    await open(false)
    expect(screen.getByRole("button", { name: "Restore" })).toBeDisabled()
    expect(m.client.restore).not.toHaveBeenCalled()
  })

  it("keeps the document and says so when the server refuses", async () => {
    const { statuses } = await open()
    m.client.restore.mockRejectedValue(new NativeSaveError("conflict"))
    fireEvent.click(screen.getByRole("button", { name: "Restore" }))
    fireEvent.click(screen.getByRole("button", { name: "Restore as a new version" }))
    await waitFor(() => expect(screen.getByTestId("craft-agent-version-note")).toHaveTextContent("Version 1 was not restored. Nothing changed."))
    expect(statuses.at(-1)).toMatchObject({ version: "2", editing: true })
    expect(port.postMessage.mock.calls.map(c => c[0]).filter(x => x.type === "set-access").at(-1)).toMatchObject({ readOnly: false })
  })

  it("does not claim that nothing changed when the restore got no answer, and reads the versions again", async () => {
    await open()
    const listed = m.client.versions.mock.calls.length
    m.client.restore.mockRejectedValue(Error("native_restore_unconfirmed"))
    fireEvent.click(screen.getByRole("button", { name: "Restore" }))
    fireEvent.click(screen.getByRole("button", { name: "Restore as a new version" }))
    await waitFor(() => expect(screen.getByTestId("craft-agent-version-note").textContent).toBe("Crewship couldn't confirm that version 1 was restored. Check Version history before you try again."))
    await waitFor(() => expect(m.client.versions.mock.calls.length).toBeGreaterThan(listed))
  })

  it("downloads any version", async () => {
    URL.createObjectURL = vi.fn(() => "blob:x"); URL.revokeObjectURL = vi.fn()
    const names: string[] = []
    vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (this: HTMLAnchorElement) { names.push(this.download) })
    await open(false)
    fireEvent.click(screen.getByRole("button", { name: "Download version 1" }))
    await waitFor(() => expect(names).toEqual(["Poster (version 1).figcraft"]))
  })
})
