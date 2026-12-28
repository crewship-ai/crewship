import { createHash, webcrypto } from "node:crypto"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import type { MutableRefObject } from "react"
import type { NativeCraftHostStatus, NativeLeaveOutcome } from "../native-craft-editor-host"

// A Craft file application (CAD here) reports its save and lock state and answers Back the way Sheet and Word
// do: nothing unsaved in the app leaves the editor without the person's choice.
const m = vi.hoisted(() => ({ client: undefined as unknown as Record<string, ReturnType<typeof vi.fn>>, firstSave: undefined as undefined | { description: string; lost: string; blank: string }, confirmStop: vi.fn<() => Promise<boolean>>(), confirmTake: vi.fn<(version: string) => Promise<boolean>>(),
  read: vi.fn<() => Promise<"revoked" | "readable" | "unknown">>() }))
vi.mock("@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet", () => ({ confirmStopEditingUnsaved: m.confirmStop, confirmTakeOverUnsaved: m.confirmTake }))
vi.mock("@/lib/mooring/native-document-client", () => ({ createNativeDocumentClient: () => m.client, NativeMetadataTransportError: class extends Error {} }))
vi.mock("@/lib/local-draft-seal", () => ({ nativeDraftRead: m.read }))
vi.mock("@/lib/api-fetch", async original => ({ ...await original<object>(), tryRefresh: async () => "ok" }))
vi.mock("@/lib/mooring/channel", () => ({ verifyEditorHello: () => "accept" }))
vi.mock("@/lib/mooring/craft-apps", () => ({
  craftApp: () => ({ format: "file", label: "CAD", firstSave: m.firstSave }),
  craftFileKind: () => ({ extension: "dxf", mediaType: "image/vnd.dxf" }),
}))
vi.mock("../native-craft-editor-host", () => ({ nativeCraftFrameURL: () => "https://editor.test/b/x/index.html" }))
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

import { FileCraftEditorHost } from "../file-craft-editor-host"
import { routeCraftAgentStreamEvent } from "@/lib/mooring/craft-agent-tools"
import { NATIVE_DETECTION_BOUND_MS, NATIVE_REAUTHORIZE_INTERVAL_MS } from "@/lib/mooring/native-revocation-bounds"
import { NativeMetadataTransportError } from "@/lib/mooring/native-document-client"
import { NativeSaveError, type NativeSaveFailure } from "@/lib/mooring/single-editor-save"
import { publishAgentVersion } from "@/lib/mooring/native-agent-version"
import { noteCraftAgentBetween } from "@/lib/craft-agent-activity"

const lease = (mine: boolean) => ({ can_edit: true, mine, can_write: mine, generation: mine ? "5" : null, holder: mine ? { display_name: "Me", kind: "human" } : null })
let port: { onmessage: ((event: { data: unknown }) => void) | null; postMessage: ReturnType<typeof vi.fn>; start: () => void; close: () => void }
let windowMessage: ((event: unknown) => void) | undefined
// The document stream's callback: "lease" makes the host read the lease again.
let events: ((event: string, value?: unknown) => void) | undefined

// WebCrypto's digest finishes on Node's thread pool, outside the fake clock, so a slow runner could let
// advanceTimersByTimeAsync return before a file was hashed and sent. The same SHA-256, answered in a
// microtask, keeps every step on the fake clock (as in single-editor-save-deadline.test.ts).
const digest = async (_algorithm: string, data: Uint8Array) => { const hash = createHash("sha256").update(data).digest(); return hash.buffer.slice(hash.byteOffset, hash.byteOffset + hash.byteLength) }
const testCrypto = () => ({ getRandomValues: webcrypto.getRandomValues.bind(webcrypto), randomUUID: webcrypto.randomUUID.bind(webcrypto), subtle: { digest } })

beforeEach(() => {
  vi.stubGlobal("crypto", testCrypto())
  m.client = {
    open: vi.fn(async () => ({ applicationId: "cadcraft", sessionId: "s1" })),
    read: vi.fn(async () => ({ version: "1", bytes: new Uint8Array([48]), fileFormat: "dxf", editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })),
    lease: vi.fn(async () => lease(true)),
    leaseAction: vi.fn(async () => lease(false)),
    events: vi.fn((_signal: unknown, onEvent: (event: string, value?: unknown) => void) => { events = onEvent; return new Promise(() => {}) }),
    reauthorize: vi.fn(async () => ({})),
    save: vi.fn(async () => ({ version: "2" })),
    // The server can't tell what became of a save, unless a test says otherwise.
    reconcile: vi.fn(async () => { throw new NativeSaveError("conflict") }),
    close: vi.fn(),
    releaseOnExit: vi.fn(() => true),
  }
  m.confirmStop.mockReset()
  m.read.mockReset().mockResolvedValue("unknown")
  port = { onmessage: null, postMessage: vi.fn(), start: () => {}, close: () => {} }
  vi.stubGlobal("MessageChannel", class { port1 = port; port2 = {} })
  const add = window.addEventListener.bind(window)
  vi.spyOn(window, "addEventListener").mockImplementation(((type: string, fn: (event: unknown) => void, options?: unknown) => {
    if (type === "message") windowMessage = fn
    else add(type, fn as EventListener, options as AddEventListenerOptions)
  }) as typeof window.addEventListener)
})
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals() })

/** The file as the server gives it now. */
const readFile = () => (m.client.read as unknown as () => Promise<Record<string, unknown>>)()
async function mounted(editing = true, onSaved?: (version: string) => void, version = "1") {
  const statuses: NativeCraftHostStatus[] = []
  const leaveRef: MutableRefObject<((kept?: () => void, staying?: AbortSignal) => Promise<NativeLeaveOutcome>) | null> = { current: null }
  const view = render(<FileCraftEditorHost workspaceId="w" pageId="p" humanId="h" applicationId="cadcraft" onSaved={onSaved} onStatus={s => statuses.push(s)} leaveRef={leaveRef} />)
  const frame = await waitFor(() => { const f = view.container.querySelector<HTMLElement & { contentWindow: unknown }>("[data-frame]"); expect(f).not.toBeNull(); return f! })
  act(() => windowMessage!({ source: frame.contentWindow, origin: "null", data: { type: "cadcraft:hello" } }))
  const send = (data: Record<string, unknown>) => act(() => port.onmessage!({ data: { protocol: 1, ...data } }))
  send({ type: "ready" })
  await waitFor(() => expect(statuses.at(-1)).toMatchObject(editing ? { ready: true, holderIsMe: true, editing: true, dirty: false, version } : { ready: true, dirty: false, version }))
  return { statuses, leaveRef, send }
}
const leaveWarns = () => { const e = new Event("beforeunload", { cancelable: true }); window.dispatchEvent(e); return e.defaultPrevented }

describe("the editor of a Craft file application", () => {
  it("reports changes not saved in the app as dirty, and a confirmed save as clean with its version", async () => {
    const { statuses, send } = await mounted()
    expect(leaveWarns()).toBe(false)
    send({ type: "dirty", dirty: true })
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ dirty: true, holderIsMe: true }))
    expect(leaveWarns()).toBe(true)
    send({ type: "save", bytes: new Uint8Array([48, 49]).buffer, id: "s1" })
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ dirty: false, savedVersion: "2", version: "2" }))
    expect(m.client.save).toHaveBeenCalledOnce()
    expect(leaveWarns()).toBe(false)
  })

  it("says in the bar that changes are not saved yet, and Saved once a save holds them", async () => {
    const { send } = await mounted()
    expect(screen.getByTestId("craft-status-bar")).toHaveTextContent("Editing · save in the app to keep a version")
    // The state text is the editor's one status region (the package gate reads it by role).
    expect(screen.getByRole("status")).toHaveTextContent(/^Editing · save in the app to keep a version$/)
    send({ type: "dirty", dirty: true })
    await waitFor(() => expect(screen.getByTestId("craft-status-bar")).toHaveTextContent("Unsaved changes · save in the app"))
    expect(screen.getByTestId("craft-status-bar")).toHaveAttribute("data-tone", "editing")
    send({ type: "save", bytes: new Uint8Array([48, 49]).buffer, id: "s1" })
    await waitFor(() => expect(screen.getByTestId("craft-status-bar")).toHaveTextContent("Saved"))
    expect(screen.getByRole("status")).toHaveTextContent(/^Saved$/)
    expect(screen.getByTestId("craft-status-bar")).not.toHaveTextContent("Unsaved")
  })

  it("keeps the editor and the lease on Back while the app holds unsaved changes", async () => {
    const { leaveRef, send } = await mounted()
    send({ type: "dirty", dirty: true })
    await expect(leaveRef.current!()).resolves.toEqual({ state: "unsaved", reason: "not-saved-in-app" })
    expect(m.client.leaseAction).not.toHaveBeenCalledWith("release", expect.anything(), expect.anything())
  })

  it("keeps the changes unsaved when the server refused the save", async () => {
    const { leaveRef, send } = await mounted()
    m.client.save.mockRejectedValueOnce(Error("conflict"))
    send({ type: "dirty", dirty: true })
    send({ type: "save", bytes: new Uint8Array([48]).buffer })
    await expect(leaveRef.current!()).resolves.toEqual({ state: "unsaved", reason: "not-saved-in-app" })
  })

  it("finishes a save on its way, then gives the lease back and answers released", async () => {
    const { leaveRef, statuses, send } = await mounted()
    let finish!: (value: unknown) => void
    m.client.save.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    send({ type: "dirty", dirty: true })
    send({ type: "save", bytes: new Uint8Array([48]).buffer })
    await waitFor(() => expect(m.client.save).toHaveBeenCalledOnce())
    const leaving = leaveRef.current!()
    await new Promise(resolve => setTimeout(resolve, 150))
    expect(m.client.leaseAction).not.toHaveBeenCalledWith("release", expect.anything(), expect.anything())
    await act(async () => finish({ version: "2" }))
    await expect(leaving).resolves.toEqual({ state: "released" })
    expect(m.client.leaseAction).toHaveBeenCalledWith("release", { generation: "5" }, expect.anything())
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ holderIsMe: false, editing: false, dirty: false }))
  })

  it("keeps the lease when the person stayed before a slow save landed, and gives it back the next time", async () => {
    const { leaveRef, statuses, send } = await mounted()
    let finish!: (value: unknown) => void
    m.client.save.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    send({ type: "dirty", dirty: true })
    send({ type: "save", bytes: new Uint8Array([48]).buffer })
    await waitFor(() => expect(m.client.save).toHaveBeenCalledOnce())
    const staying = new AbortController(), leaving = leaveRef.current!(undefined, staying.signal)
    staying.abort()
    await act(async () => finish({ version: "2" }))
    await expect(leaving).resolves.toMatchObject({ state: "unsaved" })
    expect(m.client.leaseAction).not.toHaveBeenCalledWith("release", expect.anything(), expect.anything())
    expect(statuses.at(-1)).toMatchObject({ holderIsMe: true, editing: true })
    await expect(leaveRef.current!()).resolves.toEqual({ state: "released" })
  })

  it("closes with the release left to a keepalive when the server did not confirm it", async () => {
    const { leaveRef } = await mounted()
    m.client.leaseAction.mockRejectedValue(Error("offline"))
    await expect(leaveRef.current!()).resolves.toEqual({ state: "release-unconfirmed" })
    expect(m.client.releaseOnExit).toHaveBeenCalledWith("5")
  })

  const released = () => m.client.leaseAction.mock.calls.filter(c => c[0] === "release")
  const opens = () => port.postMessage.mock.calls.filter(c => (c[0] as { type: string }).type === "open").length

  it("Stop editing with changes not saved in the app asks first and keeps editing on No", async () => {
    const { statuses, send } = await mounted()
    send({ type: "dirty", dirty: true })
    m.confirmStop.mockResolvedValue(false)
    fireEvent.click(screen.getByRole("button", { name: "Stop editing" }))
    await waitFor(() => expect(m.confirmStop).toHaveBeenCalledOnce())
    await waitFor(() => expect(screen.getByRole("button", { name: "Stop editing" })).toBeEnabled())
    expect(released()).toHaveLength(0)
    expect(statuses.at(-1)).toMatchObject({ dirty: true, holderIsMe: true })
  })

  it("Stop editing without saving, once confirmed, gives the lease back and shows the saved version again", async () => {
    const { statuses, send } = await mounted()
    const first = document.querySelector("[data-frame]")
    send({ type: "dirty", dirty: true })
    const before = opens()
    m.confirmStop.mockResolvedValue(true)
    fireEvent.click(screen.getByRole("button", { name: "Stop editing" }))
    await waitFor(() => expect(released()).toEqual([["release", { generation: "5" }, expect.anything()]]))
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ dirty: false, holderIsMe: false, editing: false }))
    // The saved version goes to a fresh editor, never as a second open into the app that holds the given-up
    // changes (CAD would add a second drawing beside them).
    const second = await waitFor(() => { const f = document.querySelector<HTMLElement & { contentWindow: unknown }>("[data-frame]:last-child"); expect(f).not.toBe(first); return f! })
    expect(first?.isConnected).toBe(true) // in view until the fresh one has the document
    expect(opens()).toBe(before)
    act(() => windowMessage!({ source: second.contentWindow, origin: "null", data: { type: "cadcraft:hello" } }))
    send({ type: "ready" })
    expect(opens()).toBe(before + 1)
    expect(leaveWarns()).toBe(false)
  })

  it("Stop editing waits for a save on its way and then releases without asking", async () => {
    const { send } = await mounted()
    let finish!: (value: unknown) => void
    m.client.save.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    send({ type: "dirty", dirty: true })
    send({ type: "save", bytes: new Uint8Array([48]).buffer })
    await waitFor(() => expect(m.client.save).toHaveBeenCalledOnce())
    fireEvent.click(screen.getByRole("button", { name: "Stop editing" }))
    await new Promise(resolve => setTimeout(resolve, 150))
    expect(released()).toHaveLength(0)
    await act(async () => finish({ version: "2" }))
    await waitFor(() => expect(released()).toHaveLength(1))
    expect(m.confirmStop).not.toHaveBeenCalled()
  })

  it("Stop editing of a clean editor releases without asking", async () => {
    await mounted()
    fireEvent.click(screen.getByRole("button", { name: "Stop editing" }))
    await waitFor(() => expect(released()).toHaveLength(1))
    expect(m.confirmStop).not.toHaveBeenCalled()
  })
})

// An agent asks for the lease while the person edits: "Riley wants to edit", as in the Word editor. The person's
// work is never given up for it: with changes not saved in the app the hand-over waits for the app's save.
describe("an agent waiting for the lease of a Craft file editor", () => {
  const asking = () => ({ ...lease(true), handoff_requested_by: [{ request_id: "r1", actor_id: "agent:a", display_name: "Riley", kind: "agent" }] })
  const handoffs = () => m.client.leaseAction.mock.calls.filter(c => c[0] === "handoff")

  it("hands over at once from a clean editor, without asking (the clean-editor rule)", async () => {
    m.client.lease.mockResolvedValue(asking())
    await mounted(false)
    await waitFor(() => expect(handoffs()).toEqual([["handoff", { generation: "5", request_id: "r1" }, expect.anything()]]))
    expect(screen.queryByTestId("craft-agent-handover")).toBeNull()
  })

  it("waits for the app's save when changes are not saved yet, then hands over", async () => {
    const { send } = await mounted()
    send({ type: "dirty", dirty: true })
    m.client.lease.mockResolvedValue(asking())
    events!("lease")
    await waitFor(() => expect(screen.getByTestId("craft-agent-handover")).toHaveTextContent("Riley wants to edit"))
    fireEvent.click(screen.getByRole("button", { name: "Save and hand over" }))
    await waitFor(() => expect(screen.getByTestId("craft-agent-handover")).toHaveTextContent("Save in the app to hand over"))
    expect(handoffs()).toHaveLength(0)
    send({ type: "save", bytes: new Uint8Array([48, 49]).buffer, id: "s1" })
    await waitFor(() => expect(handoffs()).toEqual([["handoff", { generation: "5", request_id: "r1" }, expect.anything()]]))
    expect(m.client.save).toHaveBeenCalledOnce()
  })

  it("Keep editing answers this request and keeps the lease", async () => {
    const { send } = await mounted()
    send({ type: "dirty", dirty: true })
    m.client.lease.mockResolvedValue(asking())
    events!("lease")
    await waitFor(() => expect(screen.getByTestId("craft-agent-handover")).toBeTruthy())
    fireEvent.click(screen.getByRole("button", { name: "Keep editing" }))
    await waitFor(() => expect(screen.queryByTestId("craft-agent-handover")).toBeNull())
    expect(handoffs()).toHaveLength(0)
  })

  it("shows nothing while a person, not an agent, asks or the editor only views", async () => {
    m.client.lease.mockResolvedValue({ ...lease(true), handoff_requested_by: [{ request_id: "r2", actor_id: "user:b", display_name: "Bo", kind: "human" }] })
    await mounted()
    expect(screen.queryByTestId("craft-agent-handover")).toBeNull()
  })
})

// An agent's version (lease hand-off). A file app opens bytes as a new document each time it is given
// some (PdfCraft adds a tab, CAD a drawing), so the version always goes to a fresh editor instance
// that receives exactly one open, and never while the app holds unsaved changes.
describe("an agent's version in the editor of a Craft file application", () => {
  const opens = () => port.postMessage.mock.calls.filter(c => (c[0] as { type: string }).type === "open")
  const agentVersion = () => m.client.read.mockResolvedValue({ version: "2", bytes: new Uint8Array([49]), fileFormat: "dxf", editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })

  it("opens the newer version in a fresh editor that gets one open", async () => {
    const { statuses, send } = await mounted()
    const first = document.querySelector("[data-frame]")
    const before = opens().length
    agentVersion()
    act(() => publishAgentVersion({ pageId: "p", version: "2" }))
    const second = await waitFor(() => { const f = document.querySelector<HTMLElement & { contentWindow: unknown }>("[data-frame]:last-child"); expect(f).not.toBe(first); return f! })
    expect(first?.isConnected).toBe(true) // in view until the fresh one has the document
    expect(opens()).toHaveLength(before)
    act(() => windowMessage!({ source: second.contentWindow, origin: "null", data: { type: "cadcraft:hello" } }))
    send({ type: "ready" })
    expect(opens()).toHaveLength(before + 1)
    expect(new Uint8Array((opens().at(-1)![0] as { bytes: ArrayBuffer }).bytes)).toEqual(new Uint8Array([49]))
    send({ type: "opened", requestId: (opens().at(-1)![0] as { requestId: string }).requestId })
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ version: "2" }))
  })

  it("keeps unsaved changes and shows the version once they are saved", async () => {
    const { send } = await mounted()
    const first = document.querySelector("[data-frame]")
    send({ type: "dirty", dirty: true })
    agentVersion()
    act(() => publishAgentVersion({ pageId: "p", version: "3" }))
    await new Promise(resolve => setTimeout(resolve, 20))
    expect(document.querySelector("[data-frame]")).toBe(first)
    expect(m.client.read).toHaveBeenCalledTimes(1)
    // The person saves (v2 on the server); the agent's v3 then goes to a fresh editor.
    m.client.read.mockResolvedValue({ version: "3", bytes: new Uint8Array([50]), fileFormat: "dxf", editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })
    send({ type: "save", bytes: new Uint8Array([51]).buffer, id: "s" })
    await waitFor(() => expect(document.querySelector("[data-frame]:last-child")).not.toBe(first))
  })

  it("ignores a version it already shows", async () => {
    await mounted()
    const first = document.querySelector("[data-frame]")
    act(() => publishAgentVersion({ pageId: "p", version: "1" }))
    await new Promise(resolve => setTimeout(resolve, 20))
    expect(document.querySelector("[data-frame]")).toBe(first)
    expect(m.client.read).toHaveBeenCalledTimes(1)
  })
})

// The document stream (core): agent_waiting_for_lease and agent_version, as native-document-client routes them.
describe("the document stream's agent events in a Craft file editor", () => {
  const waiting = (until = Date.now() + 15_000) => ({ type: "craft.agent_waiting_for_lease", page_id: "p", agent_id: "agent-1", agent_name: "Riley", run_id: "run-1", generation: "5", until: new Date(until).toISOString() })
  const version = (v: string) => ({ type: "craft.agent_version", app: "cadcraft", page_id: "p", version: v, base_version: String(Number(v) - 1), content_hash: "sha256:ab", mode: "lease_handoff", tool: "stretch", request_id: "door-2", agent_id: "agent-1", run_id: "run-1" })
  const releases = () => m.client.leaseAction.mock.calls.filter(c => c[0] === "release")

  it("a clean editor releases the lease to the waiting agent at once", async () => {
    await mounted()
    act(() => { routeCraftAgentStreamEvent("p", "agent_waiting_for_lease", waiting()) })
    await waitFor(() => expect(releases()).toEqual([["release", { generation: "5" }, expect.anything()]]))
    expect(screen.queryByTestId("craft-agent-handover")).toBeNull()
  })

  it("an editor with unsaved changes asks, keeps the lease, and takes the prompt down when the agent stops waiting", async () => {
    const { send } = await mounted()
    send({ type: "dirty", dirty: true })
    act(() => { routeCraftAgentStreamEvent("p", "agent_waiting_for_lease", waiting(Date.now() + 300)) })
    await waitFor(() => expect(screen.getByTestId("craft-agent-handover")).toHaveTextContent("Riley wants to edit"))
    expect(releases()).toHaveLength(0)
    const told = () => m.client.leaseAction.mock.calls.filter(c => c[0] === "renew").map(c => c[1])
    expect(told()).toEqual([{ generation: "5", agent_answer: "unsaved" }])
    fireEvent.click(screen.getByRole("button", { name: "Keep editing" }))
    expect(told()).toEqual([{ generation: "5", agent_answer: "unsaved" }, { generation: "5", agent_answer: "keep_editing" }])
    await waitFor(() => expect(screen.queryByTestId("craft-agent-handover")).toBeNull(), { timeout: 2000 })
    expect(releases()).toHaveLength(0)
  })

  it("Save and hand over after the agent asked over the stream: released once the app's save is in", async () => {
    const { send } = await mounted()
    send({ type: "dirty", dirty: true })
    act(() => { routeCraftAgentStreamEvent("p", "agent_waiting_for_lease", waiting()) })
    await waitFor(() => expect(screen.getByTestId("craft-agent-handover")).toBeTruthy())
    fireEvent.click(screen.getByRole("button", { name: "Save and hand over" }))
    expect(releases()).toHaveLength(0)
    send({ type: "save", bytes: new Uint8Array([48, 49]).buffer, id: "s1" })
    await waitFor(() => expect(releases()).toEqual([["release", { generation: "5" }, expect.anything()]]))
  })

  it("ignores a request for another lease generation", async () => {
    await mounted()
    act(() => { routeCraftAgentStreamEvent("p", "agent_waiting_for_lease", { ...waiting(), generation: "4" }) })
    await new Promise(resolve => setTimeout(resolve, 20))
    expect(releases()).toHaveLength(0)
  })

  it("opens agent_version from the stream in a fresh editor and shows that it did", async () => {
    m.client.lease.mockResolvedValue(lease(false))
    m.client.leaseAction.mockResolvedValue(lease(false))
    const statuses: NativeCraftHostStatus[] = []
    const view = render(<FileCraftEditorHost workspaceId="w" pageId="p" humanId="h" applicationId="cadcraft" onStatus={s => statuses.push(s)} />)
    const first = await waitFor(() => { const f = view.container.querySelector<HTMLElement & { contentWindow: unknown }>("[data-frame]"); expect(f).not.toBeNull(); return f! })
    act(() => windowMessage!({ source: first.contentWindow, origin: "null", data: { type: "cadcraft:hello" } }))
    const send = (data: Record<string, unknown>) => act(() => port.onmessage!({ data: { protocol: 1, ...data } }))
    send({ type: "ready" })
    const editor = screen.getByTestId("file-craft-editor")
    await waitFor(() => expect(editor).toHaveAttribute("data-shown-version", "1"))
    m.client.read.mockResolvedValue({ version: "2", bytes: new Uint8Array([49]), fileFormat: "dxf", editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })
    act(() => { routeCraftAgentStreamEvent("p", "agent_version", version("2")) })
    const second = await waitFor(() => { const f = view.container.querySelector<HTMLElement & { contentWindow: unknown }>("[data-frame]:last-child"); expect(f).not.toBe(first); return f! })
    act(() => windowMessage!({ source: second.contentWindow, origin: "null", data: { type: "cadcraft:hello" } }))
    send({ type: "ready" })
    expect(editor).toHaveAttribute("data-shown-version", "1")
    send({ type: "opened", requestId: port.postMessage.mock.calls.map(c => c[0] as { type: string; requestId?: string }).findLast(x => x.type === "open")!.requestId })
    await waitFor(() => expect(editor).toHaveAttribute("data-shown-version", "2"))
    expect(first.isConnected).toBe(false)
    const opened = port.postMessage.mock.calls.map(c => c[0] as { type: string; bytes?: ArrayBuffer }).filter(x => x.type === "open")
    expect(new Uint8Array(opened.at(-1)!.bytes!)).toEqual(new Uint8Array([49]))
    expect(screen.queryByTestId("craft-agent-version-note")).toBeNull()
    expect(screen.getByTestId("agent-line")).toHaveTextContent("The agent stretched objects.")
    expect(statuses.at(-1)).toMatchObject({ version: "2", savedVersion: "2" })
  })

  it("after handing over, takes the lease back with the agent's version", async () => {
    await mounted()
    m.client.leaseAction.mockImplementation(async (action: string) => action === "acquire" ? lease(true) : lease(false))
    act(() => { routeCraftAgentStreamEvent("p", "agent_waiting_for_lease", waiting()) })
    await waitFor(() => expect(releases()).toHaveLength(1))
    m.client.read.mockResolvedValue({ version: "2", bytes: new Uint8Array([49]), fileFormat: "dxf", editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })
    act(() => { routeCraftAgentStreamEvent("p", "agent_version", version("2")) })
    await waitFor(() => expect(m.client.leaseAction.mock.calls.filter(c => c[0] === "acquire")).toHaveLength(1))
  })
})

// Review M7: changes typed while an automatic hand-over was on its way are never dropped by Take over.
describe("changes typed during an automatic hand-over", () => {
  const waiting = () => ({ type: "craft.agent_waiting_for_lease", page_id: "p", agent_id: "agent-1", agent_name: "Riley", run_id: "run-1", generation: "5", until: new Date(Date.now() + 15_000).toISOString() })
  const frames = () => document.querySelectorAll("[data-frame]")
  async function handedOverWhileTyping() {
    const { statuses, send } = await mounted()
    const first = frames()[0]
    let release!: (value: unknown) => void
    m.client.leaseAction.mockImplementation((action: string) => action === "release" ? new Promise(resolve => { release = resolve }) : Promise.reject(Error("busy")))
    act(() => { routeCraftAgentStreamEvent("p", "agent_waiting_for_lease", waiting()) })
    await waitFor(() => expect(release).toBeTypeOf("function"))
    send({ type: "dirty", dirty: true })
    await act(async () => release({ can_edit: true, mine: false, can_write: false, generation: null, holder: { display_name: "Riley", kind: "agent" } }))
    // The agent already holds the lease: the editor says the changes are not saved; nothing is dropped.
    await waitFor(() => expect(screen.getByTestId("craft-agent-version-note")).toHaveTextContent("Changes made during the hand-over are not saved yet"))
    expect(statuses.at(-1)).toMatchObject({ dirty: true, holderIsMe: false })
    return { statuses, first }
  }

  it("Take over keeps them when the document did not move", async () => {
    const { statuses, first } = await handedOverWhileTyping()
    m.client.leaseAction.mockImplementation(async (action: string) => action === "acquire" ? lease(true) : lease(false))
    fireEvent.click(screen.getByRole("button", { name: "Take over" }))
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ holderIsMe: true, dirty: true }))
    expect(m.confirmTake).not.toHaveBeenCalled()
    expect(frames()[0]).toBe(first)
  })

  it("Take over asks before a newer version replaces them, and keeps them on No", async () => {
    const { statuses, first } = await handedOverWhileTyping()
    m.client.read.mockResolvedValue({ version: "2", bytes: new Uint8Array([49]), fileFormat: "dxf", editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })
    m.confirmTake.mockResolvedValue(false)
    m.client.leaseAction.mockClear()
    fireEvent.click(screen.getByRole("button", { name: "Take over" }))
    await waitFor(() => expect(m.confirmTake).toHaveBeenCalledWith("2"))
    await new Promise(resolve => setTimeout(resolve, 20))
    expect(m.client.leaseAction).not.toHaveBeenCalled()
    expect(frames()[0]).toBe(first)
    expect(statuses.at(-1)).toMatchObject({ dirty: true })
  })

  it("Take over opens the newer version once the person said yes", async () => {
    const { first } = await handedOverWhileTyping()
    m.client.read.mockResolvedValue({ version: "2", bytes: new Uint8Array([49]), fileFormat: "dxf", editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })
    m.confirmTake.mockResolvedValue(true)
    m.client.leaseAction.mockImplementation(async (action: string) => action === "acquire" ? lease(true) : lease(false))
    fireEvent.click(screen.getByRole("button", { name: "Take over" }))
    await waitFor(() => expect([...frames()].at(-1)).not.toBe(first))
  })
})

describe("opening a file without Edit", () => {
  const show = () => render(<FileCraftEditorHost workspaceId="w" pageId="p" humanId="h" applicationId="cadcraft" />)

  it("tells a person with Read to ask the owner for edit access", async () => {
    m.client.read = vi.fn(async () => { throw new Error("native_private_read_refused") })
    show()
    expect(await screen.findByRole("alert")).toHaveTextContent("You need Edit access to open this CAD file. Ask the owner for edit access.")
  })

  it("keeps the general message for any other failure", async () => {
    m.client.read = vi.fn(async () => { throw new Error("native_document_unavailable") })
    show()
    expect(await screen.findByRole("alert")).toHaveTextContent("The CAD document could not be opened.")
  })
})

describe("a save of a Craft file that did not become a version", () => {
  const failed = async (cause: unknown) => {
    const view = await mounted()
    m.client.save.mockRejectedValueOnce(cause)
    view.send({ type: "dirty", dirty: true })
    view.send({ type: "save", bytes: new Uint8Array([7, 8, 9]).buffer, id: "s1" })
    await waitFor(() => expect(screen.getByTestId("craft-status-bar")).toHaveAttribute("data-tone", "error"))
    return view
  }
  const text = () => screen.getByRole("status").textContent
  const button = (name: string) => screen.queryByRole("button", { name })
  const reloads = () => {
    const reload = vi.fn()
    vi.stubGlobal("location", { origin: "https://crewship.test", reload })
    return reload
  }

  it("says after a conflict where the changes are and that Reload discards them", async () => {
    await failed(new NativeSaveError("conflict"))
    expect(text()).toBe("Not saved: the document changed since you opened it. Your changes are only in this window, and Reload discards them.")
  })

  it("gives the person the file of the refused save", async () => {
    await failed(new NativeSaveError("conflict"))
    let file: Blob | undefined, name = ""
    URL.createObjectURL = vi.fn(b => { file = b as Blob; return "blob:x" }); URL.revokeObjectURL = vi.fn()
    vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (this: HTMLAnchorElement) { name = this.download })
    fireEvent.click(button("Download my version")!)
    expect(name).toBe("document (my version).dxf")
    expect(file!.size).toBe(3)
  })

  it("does not offer a file that lacks a change made while the save was on its way", async () => {
    const { send } = await mounted()
    let refuse!: (cause: unknown) => void
    m.client.save.mockImplementationOnce(() => new Promise((_, reject) => { refuse = reject }))
    send({ type: "dirty", dirty: true })
    send({ type: "save", bytes: new Uint8Array([7]).buffer })
    await waitFor(() => expect(m.client.save).toHaveBeenCalledOnce())
    send({ type: "dirty", dirty: true })
    await act(async () => refuse(new NativeSaveError("conflict")))
    await waitFor(() => expect(button("Reload")).not.toBeNull())
    expect(button("Download my version")).toBeNull()
  })

  it.each([false, true])("asks through the browser before every way out, also after a reload that did not happen (another edit: %s)", async edited => {
    const { leaveRef, send } = await failed(new NativeSaveError("conflict"))
    let asks: boolean | undefined
    const reload = reloads().mockImplementation(() => { asks = leaveWarns() })
    fireEvent.click(button("Reload")!)
    expect(reload).toHaveBeenCalledOnce()
    expect(asks).toBe(true)
    if (edited) send({ type: "dirty", dirty: true })
    expect(leaveWarns()).toBe(true)
    await expect(leaveRef.current!()).resolves.toEqual({ state: "unsaved", reason: "not-saved-in-app" })
    window.dispatchEvent(new Event("pagehide"))
    expect(m.client.releaseOnExit).not.toHaveBeenCalled()
  })

  it.each([
    ["a file over the limit", { type: "save-refused", reason: "too_large" }, "Not saved: the file is over 32 MiB."],
    ["an error of the editor", { type: "failed", error: "out of memory" }, "The editor reported: out of memory"],
  ])("never offers the earlier file after another edit and %s", async (_, message, said) => {
    const { send } = await failed(new NativeSaveError("conflict"))
    expect(button("Download my version")).not.toBeNull()
    send({ type: "dirty", dirty: true })
    send(message)
    await waitFor(() => expect(text()).toBe(said))
    expect(button("Download my version")).toBeNull()
  })

  it("does not claim that a save without an answer failed, and does not send the person to Reload", async () => {
    await failed(Error("native_snapshot_unconfirmed"))
    expect(text()).toBe("Crewship couldn't confirm the save. Check Version history before you save again.")
    expect(button("Reload")).toBeNull()
    expect(button("Download my version")).not.toBeNull()
  })

  it.each<[NativeSaveFailure, string]>([
    ["quota", "Not saved: the document's version history is full."],
    ["too_large", "Not saved: the file is too large."],
    ["storage_headroom", "The server doesn't have enough space to save. Nothing was changed."],
    ["write_revoked", "Not saved: your edit access ended. Take over editing, then save again."],
    ["busy", "Not saved. Try saving again."],
  ])("names the reason of a refused save: %s", async (reason, said) => {
    await failed(new NativeSaveError(reason))
    expect(text()).toBe(said)
  })

  it("keeps saying so when the lease is read again, until the next edit", async () => {
    const { send } = await failed(new NativeSaveError("conflict"))
    await act(async () => { events!("lease") })
    expect(m.client.lease).toHaveBeenCalledTimes(2)
    expect(button("Download my version")).not.toBeNull()
    send({ type: "dirty", dirty: true })
    await waitFor(() => expect(text()).toBe("Unsaved changes · save in the app"))
    expect(button("Download my version")).toBeNull()
  })

  it("says that the menu's download does not hold the unsaved changes", async () => {
    const { send } = await mounted()
    const open = () => fireEvent.keyDown(screen.getByRole("button", { name: "More" }), { key: "Enter" })
    open()
    expect(await screen.findByRole("menuitem", { name: "Download as .dxf" })).toBeInTheDocument()
    fireEvent.keyDown(screen.getByRole("menu"), { key: "Escape" })
    send({ type: "dirty", dirty: true })
    open()
    expect(await screen.findByRole("menuitem", { name: "Download saved version 1, without your unsaved changes" })).toBeInTheDocument()
  })
})

describe("the connection of a Craft file ends while the app holds unsaved changes", () => {
  const LOST = new NativeMetadataTransportError("native_stream_unavailable")
  const CHECKING = "New changes are not saved to the server. Your changes are kept in this window, and Crewship is checking your access before it shows them."
  const access = () => port.postMessage.mock.calls.map(c => c[0]).filter(x => x.type === "set-access").at(-1)
  let close: (cause: unknown) => void
  const open = async (dirty = true) => {
    m.client.events.mockImplementation((_signal: unknown, onEvent: typeof events) => { events = onEvent; return new Promise((_, reject) => { close = reject }) })
    const view = await mounted()
    if (dirty) view.send({ type: "dirty", dirty: true })
    return view
  }
  const frame = () => document.querySelector("[data-frame]")
  const button = (name: string) => screen.queryByRole("button", { name })
  const text = () => screen.getByRole("status").textContent
  const save = { type: "save", bytes: new Uint8Array([7, 8, 9]).buffer }
  const ENDS: [string, () => void, string][] = [
    ["the network is lost", () => close(LOST), "The connection was closed."],
    ["the session is retired and the draft may stay", () => events!("session_retired", { delivery: "stopped", reason: "write_revoked", draft: "retain" }), "The editing session ended."],
  ]

  it.each(ENDS)("keeps the editor and says where the changes are: %s", async (_, cut, reason) => {
    const { statuses, leaveRef } = await open()
    await act(async () => cut())
    expect(frame()).toBeInTheDocument()
    expect(text()).toBe(`${reason} You are working locally: new changes stay only in this window and are not saved to the server. Save in the app, then download your version.`)
    expect(leaveWarns()).toBe(true)
    expect(statuses.at(-1)).toMatchObject({ dirty: true, editing: false, holderIsMe: false })
    await expect(leaveRef.current!()).resolves.toEqual({ state: "unsaved", reason: "not-saved-in-app" })
  })

  describe("with an agent at work", () => {
    let end = () => {}
    afterEach(() => act(() => end()))
    const agent = () => screen.queryByTestId("agent-working")
    const works = () => {
      act(() => { end = noteCraftAgentBetween("p", "Alex", "w", { tool: "layer.new", saved: { type: "craft.agent_version", app: "cadcraft", pageId: "p", version: "2", baseVersion: "1", mode: "reload", tool: "layer.new", changes: [{ kind: "table_record", target: "LAYER/A-DOOR" }], agentId: "a", runId: "r" } }) })
      expect(agent()).toHaveTextContent("Alex added layer A-DOOR and is still working…")
    }

    it.each(ENDS)("says no more about it: %s", async (_, cut) => {
      await open()
      works()
      await act(async () => cut())
      expect(frame()).toBeInTheDocument()
      expect(agent()).toBeNull()
    })

    it.each(ENDS)("keeps the copy with the last changes when a save is on its way: %s", async (_, cut) => {
      const { send } = await open()
      m.client.save.mockImplementation(() => new Promise(() => {}))
      send(save)
      await waitFor(() => expect(m.client.save).toHaveBeenCalledOnce())
      // Changed and saved in the app again before the first answer.
      send({ type: "dirty", dirty: true })
      send({ type: "save", bytes: new Uint8Array([4, 5, 6, 7]).buffer })
      works()
      await act(async () => cut())
      expect(agent()).toBeNull()
      expect(text()).toContain("The last save is not confirmed.")
      let file: Blob | undefined
      URL.createObjectURL = vi.fn(b => { file = b as Blob; return "blob:x" }); URL.revokeObjectURL = vi.fn()
      vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {})
      fireEvent.click(button("Download my version")!)
      expect(new Uint8Array(await new Response(file!).arrayBuffer())).toEqual(new Uint8Array([4, 5, 6, 7]))
    })
  })

  it("covers the editor and gives nothing out while the access is unclear, then shows it once the read is confirmed", async () => {
    let answer!: (read: "readable") => void
    m.read.mockImplementationOnce(() => new Promise(resolve => { answer = resolve }))
    const { send } = await open()
    await act(async () => close(Error("native_stream_unavailable")))
    expect(frame()).toBeInTheDocument()
    expect(frame()!.parentElement).toHaveAttribute("inert")
    expect(text()).toBe(`The connection was closed. ${CHECKING}`)
    expect(access()).toMatchObject({ readOnly: true })
    expect(leaveWarns()).toBe(true)
    // A save and a copy that were already on their way from the app.
    URL.createObjectURL = vi.fn(() => "blob:x")
    send(save)
    send({ ...save, saveAs: true })
    expect(button("Download my version")).toBeNull()
    expect(URL.createObjectURL).not.toHaveBeenCalled()
    await act(async () => answer("readable"))
    expect(m.read).toHaveBeenCalledWith({ human: "h", workspace: "w", page: "p" }, expect.anything())
    expect(frame()!.parentElement).not.toHaveAttribute("inert")
    expect(access()).toMatchObject({ readOnly: false })
    expect(text()).toBe("The connection was closed. You are working locally: new changes stay only in this window and are not saved to the server. Download your version before you leave.")
    expect(button("Download my version")).not.toBeNull()
  })

  it("does not take a lost network for an answer about an access that was unclear", async () => {
    await open()
    await act(async () => close(Error("refused")))
    vi.spyOn(navigator, "onLine", "get").mockReturnValue(false)
    m.client.reauthorize.mockRejectedValue(LOST)
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)) })
    expect(text()).toContain(CHECKING)
    expect(access()).toMatchObject({ readOnly: true })
  })

  const reauthorizeFails = async (cause: Error) => {
    m.client.reauthorize.mockRejectedValue(cause)
    await act(async () => { await vi.advanceTimersByTimeAsync(NATIVE_REAUTHORIZE_INTERVAL_MS) })
  }
  const timed = (run: () => Promise<void>) => async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    try { await run() } finally { vi.useRealTimers() }
  }

  const timed2 = <T,>(run: (value: T) => Promise<void>) => (value: T) => timed(() => run(value))()

  describe("the minute after the last confirmed read, with the connection still open", () => {
    const covered = () => frame()?.parentElement?.hasAttribute("inert") ?? true
    const later = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })

    it("counts from the request also when the file took 20 s to arrive, and hides it while the renewal hangs", timed(async () => {
      const began = Date.now()
      const file = await readFile()
      m.client.confirmedAt = vi.fn(() => began)
      m.client.read.mockImplementation(async () => { vi.setSystemTime(began + 20_000); return file })
      m.client.reauthorize.mockImplementation(() => new Promise(() => {}))
      await open(false)
      expect(covered()).toBe(false)
      await later(began + 61_500 - Date.now())
      expect(covered()).toBe(true)
      expect(text()).toBe("Checking your access…")
      expect(screen.queryByRole("menuitem")).toBeNull()
      // Never answered: the editor ends.
      await later(31_000)
      expect(frame()).toBeNull()
    }))

    it("asks while the file is still on its way, so a 55 s opening is shown and stays", timed(async () => {
      let sent = Date.now(), arrive!: () => void
      const file = await readFile()
      m.client.confirmedAt = vi.fn(() => sent)
      m.client.read.mockImplementation(() => new Promise(resolve => { arrive = () => resolve(file) }))
      m.client.reauthorize.mockImplementation(async () => { sent = Date.now(); return false })
      const view = render(<FileCraftEditorHost workspaceId="w" pageId="p" humanId="h" applicationId="cadcraft" />)
      await later(55_000)
      expect(m.client.reauthorize).toHaveBeenCalled()
      await act(async () => arrive())
      await later(10_000)
      expect(view.container.querySelector("[data-frame]")).not.toBeNull()
      expect(covered()).toBe(false)
    }))

    it.each(["original", "history"])("does not give out a file (%s) whose answer was held up while the computer slept, and hides the history", timed2(async (which: string) => {
      const file = await readFile()
      m.firstSave = { description: "", lost: "", blank: "" }
      m.client.read.mockResolvedValue({ ...file, version: "2" })
      const entry = (version: string, current = false) => ({ version, createdAt: "2026-12-26T10:00:00Z", author: { kind: "human", displayName: "Me" }, current })
      m.client.versions = vi.fn(async () => ({ currentVersion: "2", versions: [entry("2", true), entry("1")], truncated: false }))
      let release!: () => void, answer!: () => void
      m.client.version = vi.fn(() => new Promise(resolve => { release = () => resolve({ version: "1", bytes: new Uint8Array([7]) }) }))
      URL.createObjectURL = vi.fn(() => "blob:x"); URL.revokeObjectURL = vi.fn()
      vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {})
      try {
        await mounted(true, undefined, "2")
        const history = await screen.findByRole("region", { name: "Version history" })
        fireEvent.click(screen.getByRole("button", { name: /^Version history/ }))
        const download = async () => {
          if (which === "history") { fireEvent.click(screen.getByRole("button", { name: "Download version 1" })); return }
          fireEvent.keyDown(screen.getByRole("button", { name: "More" }), { key: "Enter" })
          fireEvent.click(await screen.findByRole("menuitem", { name: "Download the original (version 1)" }))
        }
        await download()
        expect(m.client.version).toHaveBeenCalledTimes(1)
        m.client.reauthorize.mockImplementation(() => new Promise(resolve => { answer = () => resolve(false) }))
        vi.setSystemTime(Date.now() + 10 * 60_000)
        // Released before anything else noticed the time.
        await act(async () => release())
        expect(URL.createObjectURL).not.toHaveBeenCalled()
        await act(async () => { window.dispatchEvent(new Event("focus")) })
        expect(covered()).toBe(true)
        expect(history).toHaveAttribute("inert")
        expect(history).not.toBeVisible()
        expect(screen.getByTestId("craft-agent-version-note")).toHaveTextContent("Nothing was downloaded")
        await act(async () => answer())
        expect(history).toBeVisible()
        expect(history).not.toHaveAttribute("inert")
        expect(URL.createObjectURL).not.toHaveBeenCalled()
        await download()
        await act(async () => release())
        expect(URL.createObjectURL).toHaveBeenCalledTimes(1)
      } finally { m.firstSave = undefined }
    }))

    it("covers and asks after the computer slept, and the same editor goes on after a yes", timed(async () => {
      await open()
      let answer!: () => void
      m.client.reauthorize.mockImplementation(() => new Promise(resolve => { answer = () => resolve(false) }))
      const before = frame()
      vi.setSystemTime(Date.now() + 10 * 60_000)
      await act(async () => { window.dispatchEvent(new Event("focus")) })
      expect(covered()).toBe(true)
      expect(text()).toBe("Checking your access…")
      await act(async () => answer())
      expect(covered()).toBe(false)
      expect(frame()).toBe(before)
      expect(text()).toContain("Unsaved changes")
    }))
  })

  it("cuts the editor off when the check of the access finds no network", timed(async () => {
    await open()
    await reauthorizeFails(LOST)
    expect(text()).toBe("Editor access was not confirmed. You are working locally: new changes stay only in this window and are not saved to the server. Save in the app, then download your version.")
    expect(access()).toMatchObject({ readOnly: false })
  }))

  it("covers the editor when the check of the access is refused, and still takes the server's word from the stream", timed(async () => {
    const { send } = await open()
    await reauthorizeFails(Error("native_session_unavailable"))
    expect(text()).toBe(`Editor access was not confirmed. ${CHECKING}`)
    send(save)
    expect((m.client.events.mock.calls[0]![0] as AbortSignal).aborted).toBe(false)
    await act(async () => events!("session_retired", { delivery: "stopped", reason: "write_revoked", draft: "retain" }))
    expect(text()).toContain("Download your version before you leave.")
    expect(button("Download my version")).not.toBeNull()
    // The stream keeps the lease alive, so it ends here.
    expect((m.client.events.mock.calls[0]![0] as AbortSignal).aborted).toBe(true)
  }))

  const GONE = "You can no longer open this document. The editor is closed, and the changes that were not saved are gone."
  const gone = () => {
    expect(frame()).toBeNull()
    expect(screen.getByRole("alert")).toHaveTextContent(GONE)
    expect(button("Download my version")).toBeNull()
    expect(leaveWarns()).toBe(false)
  }

  it("closes an editor that was cut off when the stream reports the loss of read after the check was refused", timed(async () => {
    const { send, leaveRef } = await open()
    await reauthorizeFails(Error("native_session_unavailable"))
    send(save)
    await act(async () => events!("session_retired", { delivery: "stopped", reason: "read_revoked", draft: "purge" }))
    gone()
    await expect(leaveRef.current!()).resolves.toEqual({ state: "left" })
    // Nothing the app still says brings the file back.
    URL.createObjectURL = vi.fn(() => "blob:x")
    send({ ...save, saveAs: true })
    expect(URL.createObjectURL).not.toHaveBeenCalled()
  }))

  it("closes an editor that was cut off by the network once the server reports the loss of read", timed(async () => {
    const { send } = await open()
    await act(async () => close(LOST))
    send(save)
    expect(button("Download my version")).not.toBeNull()
    m.read.mockResolvedValue("revoked")
    await act(async () => { await vi.advanceTimersByTimeAsync(NATIVE_REAUTHORIZE_INTERVAL_MS) })
    gone()
  }))

  const pass = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
  const covered = () => {
    expect(frame()!.parentElement).toHaveAttribute("inert")
    expect(text()).toContain(CHECKING)
    expect(access()).toMatchObject({ readOnly: true })
    expect(button("Download my version")).toBeNull()
    expect(leaveWarns()).toBe(true)
  }
  const shown = () => {
    expect(frame()!.parentElement).not.toHaveAttribute("inert")
    expect(access()).toMatchObject({ readOnly: false })
    expect(button("Download my version")).not.toBeNull()
  }

  const LOCAL: [string, () => void, () => void][] = [
    ["the network was lost", () => close(LOST), () => {}],
    ["the server let the changes stay", () => events!("session_retired", { delivery: "stopped", reason: "write_revoked", draft: "retain" }), () => {}],
    ["the read was confirmed once", () => close(Error("refused")), () => m.read.mockResolvedValueOnce("readable")],
  ]
  it.each(LOCAL)("covers the changes again a minute after the last confirmed read: %s", (_, cut, before) => timed(async () => {
    const { send } = await open()
    before()
    await act(async () => cut())
    await pass(0)
    send(save)
    shown()
    // Every check after that says nothing, whether it answers or not.
    m.read.mockImplementationOnce(() => new Promise(() => {}))
    await pass(NATIVE_DETECTION_BOUND_MS + 100)
    covered()
    URL.createObjectURL = vi.fn(() => "blob:x")
    send({ ...save, saveAs: true })
    expect(URL.createObjectURL).not.toHaveBeenCalled()
  })())

  it("shows the covered changes again after a confirmed read, and covers them again when the next answers say nothing", timed(async () => {
    const { send } = await open()
    await act(async () => close(LOST))
    send(save)
    await pass(NATIVE_DETECTION_BOUND_MS + 100)
    covered()
    m.read.mockResolvedValueOnce("readable")
    await pass(5_000)
    shown()
    await pass(NATIVE_DETECTION_BOUND_MS + 100)
    covered()
    m.read.mockResolvedValue("revoked")
    await pass(5_000)
    gone()
  }))

  it.each([["online", () => window.dispatchEvent(new Event("online"))], ["focus", () => window.dispatchEvent(new Event("focus"))], ["visibilitychange", () => document.dispatchEvent(new Event("visibilitychange"))]] as [string, () => void][])("checks the access at once on %s", (_, back) => timed(async () => {
    await open()
    await act(async () => close(LOST))
    await pass(100)
    const before = m.read.mock.calls.length
    m.read.mockResolvedValueOnce("revoked")
    await act(async () => back())
    expect(m.read).toHaveBeenCalledTimes(before + 1)
    gone()
  })())

  it("covers a window that comes back after the minute before anything can be taken out of it", timed(async () => {
    const { send } = await open()
    await act(async () => close(LOST))
    send(save)
    // A sleeping computer runs no timers.
    vi.setSystemTime(Date.now() + NATIVE_DETECTION_BOUND_MS + 1)
    URL.createObjectURL = vi.fn(() => "blob:x")
    fireEvent.click(button("Download my version")!)
    expect(URL.createObjectURL).not.toHaveBeenCalled()
    covered()
  }))

  it("closes the editor on a loss of read while a save is on its way, and the late answer brings nothing back", async () => {
    const { send, statuses } = await open()
    let finish!: (value: unknown) => void
    m.client.save.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    send(save)
    await waitFor(() => expect(m.client.save).toHaveBeenCalledOnce())
    await act(async () => events!("session_retired", { delivery: "stopped", reason: "read_revoked", draft: "purge" }))
    gone()
    await act(async () => finish({ version: "2" }))
    gone()
    expect(statuses.at(-1)).not.toMatchObject({ savedVersion: "2" })
  })

  it("keeps the changes when only the write is refused: that says nothing about the read", async () => {
    const { send } = await open()
    m.client.save.mockRejectedValueOnce(new NativeSaveError("write_revoked"))
    await act(async () => send(save))
    await waitFor(() => expect(button("Download my version")).not.toBeNull())
    expect(frame()).toBeInTheDocument()
    expect(m.read).not.toHaveBeenCalled()
  })

  it("hands over the file of the app's own Save, sends nothing, and drops it after another edit", async () => {
    const { send } = await open()
    await act(async () => close(LOST))
    expect(port.postMessage.mock.calls.map(c => c[0]).filter(x => x.type === "set-access").at(-1)).toMatchObject({ readOnly: false })
    expect(button("Download my version")).toBeNull()
    send(save)
    send({ type: "dirty", dirty: false }) // the app counts its file as saved
    expect(text()).toBe("The connection was closed. You are working locally: new changes stay only in this window and are not saved to the server. Download your version before you leave.")
    let file: Blob | undefined
    URL.createObjectURL = vi.fn(b => { file = b as Blob; return "blob:x" }); URL.revokeObjectURL = vi.fn()
    vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {})
    fireEvent.click(button("Download my version")!)
    expect(file!.size).toBe(3)
    expect(m.client.save).not.toHaveBeenCalled()
    expect(leaveWarns()).toBe(true)
    send({ type: "dirty", dirty: true })
    expect(button("Download my version")).toBeNull()
    send({ type: "save-refused", reason: "too_large" })
    expect(text()).toContain("The file is over 32 MiB and cannot be downloaded here.")
  })

  it("offers the file of a save that was on its way, and says it is not confirmed", async () => {
    const { send } = await open()
    m.client.save.mockImplementationOnce(() => new Promise(() => {}))
    send(save)
    await waitFor(() => expect(m.client.save).toHaveBeenCalledOnce())
    await act(async () => close(LOST))
    expect(text()).toBe("The connection was closed. The last save is not confirmed. You are working locally: new changes stay only in this window and are not saved to the server. Download your version before you leave.")
    expect(button("Download my version")).not.toBeNull()
  })

  it("gives nothing of the server's any more: no newer version, no history, no saved file", async () => {
    await open()
    await act(async () => close(LOST))
    const before = m.client.read.mock.calls.length
    await act(async () => { publishAgentVersion({ pageId: "p", version: "9" }); events!("lease") })
    expect(m.client.read).toHaveBeenCalledTimes(before)
    expect(m.client.lease).toHaveBeenCalledOnce()
    for (const name of ["More", "Take over", "Stop editing"]) expect(button(name)).toBeNull()
    expect(screen.queryByText(/Version history/)).toBeNull()
  })

  it("closes the editor when the person may not read the document any more", async () => {
    await open()
    await act(async () => events!("session_retired", { delivery: "stopped", reason: "read_revoked", draft: "purge" }))
    expect(frame()).toBeNull()
    gone()
  })

  it("closes an editor without unsaved changes, as before", async () => {
    await open(false)
    await act(async () => close(LOST))
    expect(frame()).toBeNull()
    expect(screen.getByRole("alert")).toHaveTextContent("The connection was closed. Reload the page to continue.")
  })
})

describe("a save of a Craft file that got no answer is checked on the server", () => {
  const LOST = Error("native_snapshot_unconfirmed")
  const text = () => screen.getByRole("status").textContent
  const sent = (call: number) => m.client.save.mock.calls[call][0] as { bytes: Uint8Array; attemptId: string; baseVersion: string }
  const press = (send: (data: Record<string, unknown>) => void, byte: number) => { send({ type: "dirty", dirty: true }); send({ type: "save", bytes: new Uint8Array([byte]).buffer }) }
  const posted = (type: string) => port.postMessage.mock.calls.map(c => c[0]).filter(x => x.type === type)

  it("is saved when the server has it", async () => {
    const { statuses, send } = await mounted()
    m.client.save.mockRejectedValueOnce(LOST)
    let answer!: (value: unknown) => void
    m.client.reconcile.mockImplementationOnce(() => new Promise(resolve => { answer = resolve }))
    send({ type: "dirty", dirty: true })
    send({ type: "save", bytes: new Uint8Array([1]).buffer, id: "s1" })
    await waitFor(() => expect(text()).toBe("Checking the save…"))
    expect(leaveWarns()).toBe(true)
    // The question names exactly the attempt that was sent.
    expect(m.client.reconcile.mock.calls[0][0]).toBe(m.client.save.mock.calls[0][0])
    expect(sent(0).attemptId).toMatch(/^[A-Za-z0-9_-]{8,64}$/)
    await act(async () => answer({ version: "2" }))
    await waitFor(() => expect(text()).toBe("Saved"))
    expect(statuses.at(-1)).toMatchObject({ dirty: false, version: "2", savedVersion: "2" })
    expect(posted("saved")).toEqual([expect.objectContaining({ id: "s1" })])
    expect(m.client.save).toHaveBeenCalledOnce()
  })

  it("keeps a change made meanwhile unsaved", async () => {
    const { statuses, send } = await mounted()
    m.client.save.mockRejectedValueOnce(LOST)
    let answer!: (value: unknown) => void
    m.client.reconcile.mockImplementationOnce(() => new Promise(resolve => { answer = resolve }))
    press(send, 1)
    await waitFor(() => expect(m.client.reconcile).toHaveBeenCalledOnce())
    send({ type: "dirty", dirty: true })
    await act(async () => answer({ version: "2" }))
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ version: "2", dirty: true }))
  })

  it("is sent once more, as a new attempt, when the server ruled it out", async () => {
    const { send } = await mounted()
    m.client.save.mockRejectedValueOnce(LOST)
    m.client.reconcile.mockRejectedValueOnce(new NativeSaveError("absent"))
    press(send, 1)
    await waitFor(() => expect(text()).toBe("Saved"))
    expect(m.client.save).toHaveBeenCalledTimes(2)
    expect(sent(1).bytes).toEqual(sent(0).bytes)
    expect(sent(1).attemptId).not.toBe(sent(0).attemptId)
  })

  it("sends the newest file then, and only that one", async () => {
    const { statuses, send } = await mounted()
    m.client.save.mockRejectedValueOnce(LOST)
    let refuse!: (cause: unknown) => void
    m.client.reconcile.mockImplementationOnce(() => new Promise((_, reject) => { refuse = reject }))
    press(send, 1)
    await waitFor(() => expect(m.client.reconcile).toHaveBeenCalledOnce())
    press(send, 2)
    await act(async () => refuse(new NativeSaveError("absent")))
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ dirty: false, version: "2" }))
    expect(m.client.save).toHaveBeenCalledTimes(2)
    expect([...sent(1).bytes]).toEqual([2])
  })

  it("says Not saved when it is ruled out twice, and keeps the file", async () => {
    const { send } = await mounted()
    m.client.save.mockRejectedValue(LOST)
    m.client.reconcile.mockRejectedValue(new NativeSaveError("absent"))
    press(send, 1)
    await waitFor(() => expect(text()).toBe("Not saved. Try saving again."))
    expect(m.client.save).toHaveBeenCalledTimes(2)
    expect(screen.getByRole("button", { name: "Download my version" })).toBeInTheDocument()
  })

  it("asks again while the server does not answer, then says it is not confirmed", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    try {
      const { send } = await mounted()
      m.client.save.mockRejectedValueOnce(LOST)
      m.client.reconcile.mockRejectedValue(Error("offline"))
      press(send, 1)
      await act(async () => { await vi.advanceTimersByTimeAsync(20_000) })
      expect(m.client.reconcile).toHaveBeenCalledTimes(4)
      expect(text()).toBe("Crewship couldn't confirm the save. Check Version history before you save again.")
      expect(m.client.save).toHaveBeenCalledOnce()
    } finally { vi.useRealTimers() }
  })

  it("does not wait forever for one answer", async () => {
    const { send } = await mounted()
    vi.useFakeTimers()
    try {
      const firstCheck = Promise.withResolvers<AbortSignal>()
      m.client.save.mockRejectedValueOnce(LOST)
      m.client.reconcile.mockImplementationOnce((_: unknown, signal: AbortSignal) => {
        firstCheck.resolve(signal)
        return new Promise((_, reject) => signal.addEventListener("abort", () => reject(Error("aborted"))))
      }).mockResolvedValueOnce({ version: "2" })
      // Wait for the first check before advancing time.
      press(send, 1)
      await act(async () => { await firstCheck.promise })
      expect(text()).toBe("Checking the save…")
      await pass(10_000)
      expect((await firstCheck.promise).aborted).toBe(true)
      expect(m.client.reconcile).toHaveBeenCalledOnce()
      await pass(2_000)
      expect(m.client.reconcile).toHaveBeenCalledTimes(2)
      expect(text()).toBe("Saved")
    } finally { vi.useRealTimers() }
  })

  it("clears up an unknown save before the next one, so the person's own version is no conflict", async () => {
    const { statuses, send } = await mounted()
    m.client.save.mockRejectedValueOnce(LOST)
    press(send, 1)
    await waitFor(() => expect(text()).toContain("couldn't confirm the save"))
    m.client.reconcile.mockResolvedValueOnce({ version: "2" })
    m.client.save.mockResolvedValueOnce({ version: "3" })
    press(send, 2)
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ dirty: false, version: "3" }))
    expect(sent(1)).toMatchObject({ baseVersion: "2" })
  })

  it("does not store the same file twice when the unknown save turns out stored", async () => {
    const { statuses, send } = await mounted()
    m.client.save.mockRejectedValueOnce(LOST)
    press(send, 1)
    await waitFor(() => expect(text()).toContain("couldn't confirm the save"))
    m.client.reconcile.mockResolvedValueOnce({ version: "2" })
    press(send, 1)
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ dirty: false, version: "2" }))
    expect(m.client.save).toHaveBeenCalledOnce()
  })

  it("tells the surroundings once when the unknown save turns out stored", async () => {
    const saved = vi.fn()
    const { send } = await mounted(true, saved)
    m.client.save.mockRejectedValueOnce(LOST)
    press(send, 1)
    await waitFor(() => expect(text()).toContain("couldn't confirm the save"))
    m.client.reconcile.mockResolvedValueOnce({ version: "2" })
    press(send, 1)
    await waitFor(() => expect(text()).toBe("Saved"))
    expect(saved.mock.calls).toEqual([["2"]])
  })

  const timed = (run: () => Promise<void>) => async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    try { await run() } finally { vi.useRealTimers() }
  }
  const pass = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
  const never = () => new Promise<never>(() => {})
  const UNCONFIRMED = "Crewship couldn't confirm the save. Check Version history before you save again."

  it("ends a save that never answers within 45 seconds, keeps the file and sends it no second time", timed(async () => {
    const { send } = await mounted()
    m.client.save.mockImplementation(never)
    m.client.reconcile.mockImplementation(never)
    press(send, 1)
    await waitFor(() => expect(m.client.save).toHaveBeenCalledOnce())
    await pass(26_000)
    expect(text()).toBe("Checking the save…")
    await pass(20_000)
    expect(text()).toBe(UNCONFIRMED)
    expect(m.client.save).toHaveBeenCalledOnce()
    expect(screen.getByRole("button", { name: "Download my version" })).toBeInTheDocument()
    // It stays unknown: the next save asks about it first.
    m.client.reconcile.mockReset().mockResolvedValueOnce({ version: "2" })
    press(send, 1)
    await waitFor(() => expect(text()).toBe("Saved"))
    expect(m.client.save).toHaveBeenCalledOnce()
  }))

  it("counts both sendings and all checks into the same 45 seconds", timed(async () => {
    const { send } = await mounted()
    m.client.save.mockImplementation(never)
    m.client.reconcile.mockImplementationOnce(async () => { throw new NativeSaveError("absent") }).mockImplementation(never)
    press(send, 1)
    await waitFor(() => expect(m.client.save).toHaveBeenCalledOnce())
    await pass(26_000)
    expect(m.client.save).toHaveBeenCalledTimes(2)
    await pass(20_000)
    expect(text()).toBe(UNCONFIRMED)
    expect(m.client.save).toHaveBeenCalledTimes(2)
  }))

  // A sending whose bytes and answer the test moves.
  const upload = async () => {
    const { send } = await mounted()
    let report!: (sent: number) => void, finish!: (value: unknown) => void, signal!: AbortSignal
    m.client.save.mockImplementationOnce((_: unknown, ask: AbortSignal, progress: (sent: number, total: number) => void) => { signal = ask; report = sent => progress(sent, 1_000); return new Promise(resolve => { finish = resolve }) })
    m.client.reconcile.mockImplementation(never)
    press(send, 1)
    await waitFor(() => expect(m.client.save).toHaveBeenCalledOnce())
    return { send, sent: (bytes: number) => report(bytes), finish: (value: unknown) => act(async () => finish(value)), over: () => signal.aborted }
  }

  it("gives a large file on a slow uplink time while its bytes move", timed(async () => {
    const { sent, finish } = await upload()
    for (let i = 1; i <= 5; i++) { await pass(20_000); sent(i) }
    expect(text()).toBe("Saving…")
    await finish({ version: "2" })
    await waitFor(() => expect(text()).toBe("Saved"))
    expect(m.client.reconcile).not.toHaveBeenCalled()
  }))

  it("ends the whole save ten minutes after it began, also when bytes still move", timed(async () => {
    const { sent, over } = await upload()
    for (let i = 1; i <= 29; i++) { await pass(20_000); sent(i) }
    await pass(18_000) // 9:58
    sent(30)
    expect(over()).toBe(false)
    await pass(2_100) // 10:00
    expect(over()).toBe(true)
    expect(text()).toBe(UNCONFIRMED)
    expect(m.client.reconcile).not.toHaveBeenCalled()
  }))

  it("gives no more time for a report without new bytes", timed(async () => {
    const { sent, over } = await upload()
    await pass(10_000)
    sent(5)
    await pass(10_000)
    sent(5)
    await pass(14_000) // 24 s after the last new bytes
    expect(over()).toBe(false)
    await pass(1_100)
    expect(over()).toBe(true)
  }))

  it("gives no more time for a report after the sending ended", timed(async () => {
    const { sent, over } = await upload()
    await pass(25_100)
    expect(over()).toBe(true)
    expect(text()).toBe("Checking the save…")
    sent(5)
    await pass(19_800)
    await pass(200)
    expect(text()).toBe(UNCONFIRMED)
  }))

  it("sends nothing when the time ran out before the first sending", timed(async () => {
    const { send } = await mounted()
    let hashed!: () => void
    const digest = vi.spyOn(crypto.subtle, "digest").mockImplementationOnce(() => new Promise(resolve => { hashed = () => resolve(new ArrayBuffer(32)) }))
    press(send, 1)
    await waitFor(() => expect(digest).toHaveBeenCalledOnce())
    await pass(45_000)
    await act(async () => hashed())
    await waitFor(() => expect(text()).toBe("Not saved. Try saving again."))
    expect(m.client.save).not.toHaveBeenCalled()
    expect(screen.getByRole("button", { name: "Download my version" })).toBeInTheDocument()
  }))

  // While the server is asked, the lease goes and comes back, in between with a version another person saved.
  const takenOver = async (generation: string, version: string) => {
    const view = await mounted()
    m.client.save.mockRejectedValueOnce(LOST)
    let answer!: (value: unknown) => void, refuse!: (cause: unknown) => void
    m.client.reconcile.mockImplementationOnce(() => new Promise((resolve, reject) => { answer = resolve; refuse = reject }))
    press(view.send, 1)
    await waitFor(() => expect(m.client.reconcile).toHaveBeenCalledOnce())
    m.client.lease.mockResolvedValue(lease(false))
    await act(async () => { events!("lease") })
    m.client.read.mockResolvedValue({ version, bytes: new Uint8Array([99]), fileFormat: "dxf", editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })
    m.client.leaseAction.mockResolvedValue({ ...lease(true), generation })
    m.confirmTake.mockResolvedValue(true)
    await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Edit" })) })
    return { ...view, answer: (value: unknown) => act(async () => answer(value)), refuse: (cause: unknown) => act(async () => refuse(cause)) }
  }

  it("does not lay an old answer over a newer version that was opened meanwhile", async () => {
    const { statuses, answer } = await takenOver("7", "5")
    expect(statuses.at(-1)).toMatchObject({ version: "1", savedVersion: "5" })
    await answer({ version: "2" })
    expect(statuses.at(-1)).toMatchObject({ version: "1", savedVersion: "5", dirty: false })
    expect(text()).not.toBe("Saved")
    expect(text()).not.toContain("Saving")
  })

  it("does not send the old file over a newer version that was opened meanwhile", async () => {
    const { statuses, refuse } = await takenOver("7", "5")
    await refuse(new NativeSaveError("absent"))
    expect(m.client.save).toHaveBeenCalledOnce()
    expect(statuses.at(-1)).toMatchObject({ version: "1", savedVersion: "5", dirty: false })
  })

  it("does not send again by itself under a lease that was lost and taken again, and keeps the file", async () => {
    const { refuse } = await takenOver("7", "1")
    await refuse(new NativeSaveError("absent"))
    await waitFor(() => expect(text()).toBe("Not saved. Try saving again."))
    expect(m.client.save).toHaveBeenCalledOnce()
    expect(screen.getByRole("button", { name: "Download my version" })).toBeInTheDocument()
  })

  // The edit access ended while the save was unknown, and the person takes it again under a new generation.
  const lostThenTaken = async (head: { version: string; bytes: Uint8Array }, onSaved?: (version: string) => void) => {
    const view = await mounted(true, onSaved)
    m.confirmTake.mockReset().mockResolvedValue(false)
    m.client.save.mockRejectedValueOnce(LOST)
    press(view.send, 1)
    await waitFor(() => expect(text()).toContain("couldn't confirm the save"))
    m.client.lease.mockResolvedValue(lease(false))
    await act(async () => { events!("lease") })
    m.client.read.mockResolvedValue({ ...head, fileFormat: "dxf", editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })
    m.client.leaseAction.mockResolvedValue({ ...lease(true), generation: "7" })
    return { ...view, take: () => act(async () => { fireEvent.click(screen.getByRole("button", { name: "Edit" })) }) }
  }

  const takenAgain = async () => {
    const view = await lostThenTaken({ version: "1", bytes: new Uint8Array([48]) })
    await view.take()
    await waitFor(() => expect(view.statuses.at(-1)).toMatchObject({ holderIsMe: true, dirty: true, version: "1" }))
    return view
  }

  it.each(["conflict", "attempt_limit"] as const)("saves again after the edit access was taken again, although the server can't tell about the old save (%s)", async reason => {
    // The server rules nothing out for an access that ended, or after too many lost saves: it answers so every time.
    m.client.reconcile.mockRejectedValue(new NativeSaveError(reason))
    const { statuses, send } = await takenAgain()
    for (const [byte, base] of [[2, "1"], [3, "2"], [4, "3"]] as const) {
      const version = String(Number(base) + 1)
      m.client.save.mockResolvedValueOnce({ version })
      press(send, byte)
      await waitFor(() => expect(statuses.at(-1)).toMatchObject({ dirty: false, version }))
      expect(m.client.save.mock.calls.at(-1)![0]).toMatchObject({ baseVersion: base, generation: "7", bytes: new Uint8Array([byte]) })
    }
    expect(m.client.save).toHaveBeenCalledTimes(4)
    expect(m.confirmTake).not.toHaveBeenCalled()
  })

  it("keeps the changes and their file when the old save was stored after all and the server refuses the new one", async () => {
    const { statuses, send } = await takenAgain()
    m.client.save.mockRejectedValue(new NativeSaveError("conflict"))
    press(send, 2)
    await waitFor(() => expect(text()).toContain("Not saved: the document changed since you opened it."))
    expect(sent(1)).toMatchObject({ baseVersion: "1", generation: "7" })
    // Refused is refused: nothing goes out again by itself, and nothing counts as saved.
    expect(m.client.save).toHaveBeenCalledTimes(2)
    expect(statuses.at(-1)).toMatchObject({ dirty: true, version: "1" })
    expect(posted("saved")).toEqual([])
    expect(posted("open")).toHaveLength(1)
    expect(screen.getByRole("button", { name: "Download my version" })).toBeInTheDocument()
  })

  it("still sends nothing over an unknown save of the same edit access", async () => {
    const { send } = await mounted()
    m.client.save.mockRejectedValueOnce(LOST)
    press(send, 1)
    await waitFor(() => expect(text()).toContain("couldn't confirm the save"))
    press(send, 2)
    await waitFor(() => expect(m.client.reconcile).toHaveBeenCalledTimes(2))
    await waitFor(() => expect(text()).toContain("couldn't confirm the save"))
    expect(m.client.save).toHaveBeenCalledOnce()
  })

  it("still sends nothing while the server does not answer about the old save, also under a new edit access", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    try {
      const { send } = await takenAgain()
      m.client.reconcile.mockReset().mockRejectedValue(Error("offline"))
      press(send, 2)
      await act(async () => { await vi.advanceTimersByTimeAsync(20_000) })
      expect(m.client.reconcile).toHaveBeenCalledTimes(4)
      expect(text()).toContain("couldn't confirm the save")
      expect(m.client.save).toHaveBeenCalledOnce()
    } finally { vi.useRealTimers() }
  })

  it("goes on from the person's own version when only the answer to its save was lost", async () => {
    const saved = vi.fn()
    const { statuses, send, take } = await lostThenTaken({ version: "2", bytes: new Uint8Array([1]) }, saved)
    send({ type: "dirty", dirty: true })
    m.client.reconcile.mockResolvedValue({ version: "2" })
    await take()
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ holderIsMe: true, dirty: true, version: "2" }))
    // Nobody else changed the document, so nothing is asked and the app keeps the later changes.
    expect(m.confirmTake).not.toHaveBeenCalled()
    expect(posted("open")).toHaveLength(1)
    expect(saved.mock.calls).toEqual([["2"]])
    m.client.save.mockResolvedValueOnce({ version: "3" })
    press(send, 2)
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ dirty: false, version: "3" }))
    expect(sent(1)).toMatchObject({ baseVersion: "2", generation: "7" })
  })

  it("asks before another person's version replaces the changes, also when the own save is under it", async () => {
    const { statuses, take } = await lostThenTaken({ version: "3", bytes: new Uint8Array([99]) })
    m.client.reconcile.mockResolvedValue({ version: "2" })
    await take()
    await waitFor(() => expect(m.confirmTake).toHaveBeenCalledWith("3"))
    expect(statuses.at(-1)).toMatchObject({ dirty: true })
    expect(m.client.leaseAction).not.toHaveBeenCalled()
  })

  it("replaces and takes nothing while the server does not say whose the newer version is", async () => {
    const { statuses, take } = await lostThenTaken({ version: "2", bytes: new Uint8Array([1]) })
    m.client.reconcile.mockRejectedValue(Error("offline"))
    await take()
    await waitFor(() => expect(m.client.reconcile).toHaveBeenCalledTimes(2))
    expect(m.confirmTake).not.toHaveBeenCalled()
    expect(m.client.leaseAction).not.toHaveBeenCalled()
    expect(statuses.at(-1)).toMatchObject({ dirty: true, version: "1" })
  })

  describe("while taking over waits", () => {
    const file = (version: string) => ({ version, bytes: new Uint8Array([Number(version)]), fileFormat: "dxf", editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })
    const later = <T,>() => { let resolve!: (value: T) => void; const promise = new Promise<T>(r => { resolve = r }); return { promise, resolve: (value: T) => act(async () => resolve(value)) } }
    const edit = () => act(async () => { fireEvent.click(screen.getByRole("button", { name: "Edit" })) })
    const noLease = async () => { m.client.lease.mockResolvedValue(lease(false)); await act(async () => { events!("lease") }) }
    const acquires = () => m.client.leaseAction.mock.calls.filter(c => c[0] === "acquire").length

    it("does not go back to the own version when its save ends and another version opens during the check", async () => {
      const { statuses, send } = await mounted()
      m.confirmTake.mockReset().mockResolvedValue(false)
      m.client.save.mockRejectedValueOnce(LOST)
      const saving = later<unknown>(), asked = later<unknown>()
      m.client.reconcile.mockImplementationOnce(() => saving.promise).mockImplementationOnce(() => asked.promise)
      press(send, 1)
      await waitFor(() => expect(m.client.reconcile).toHaveBeenCalledOnce())
      await noLease()
      m.client.read.mockResolvedValueOnce(file("2")).mockResolvedValue(file("3"))
      m.client.leaseAction.mockResolvedValue({ ...lease(true), generation: "7" })
      await edit()
      await waitFor(() => expect(m.client.reconcile).toHaveBeenCalledTimes(2))
      await saving.resolve({ version: "2" })
      await waitFor(() => expect(statuses.at(-1)).toMatchObject({ dirty: false, version: "2" }))
      await act(async () => { publishAgentVersion({ pageId: "p", version: "3" }) })
      await waitFor(() => expect(statuses.at(-1)).toMatchObject({ version: "2", savedVersion: "3" }))
      await asked.resolve({ version: "2" })
      await waitFor(() => expect(acquires()).toBe(1))
      await act(async () => { await new Promise(r => setTimeout(r, 20)) })
      expect(statuses.at(-1)).toMatchObject({ dirty: false, version: "2", savedVersion: "3" })
      expect(m.confirmTake).not.toHaveBeenCalled()
    })

    it("opens the version saved last when the save ends and another one arrives before the edit access", async () => {
      const { statuses, send } = await mounted()
      m.confirmTake.mockReset().mockResolvedValue(false)
      m.client.save.mockRejectedValueOnce(LOST)
      const saving = later<unknown>(), acquired = later<unknown>()
      m.client.reconcile.mockImplementationOnce(() => saving.promise).mockResolvedValue({ version: "2" })
      press(send, 1)
      await waitFor(() => expect(m.client.reconcile).toHaveBeenCalledOnce())
      await noLease()
      m.client.read.mockResolvedValueOnce(file("2")).mockResolvedValue(file("3"))
      m.client.leaseAction.mockImplementation(() => acquired.promise)
      await edit()
      await waitFor(() => expect(acquires()).toBe(1))
      await saving.resolve({ version: "2" })
      await waitFor(() => expect(statuses.at(-1)).toMatchObject({ dirty: false, version: "2" }))
      await acquired.resolve({ ...lease(true), generation: "7" })
      await waitFor(() => expect(statuses.at(-1)).toMatchObject({ holderIsMe: true, dirty: false, version: "2", savedVersion: "3" }))
      expect(m.confirmTake).not.toHaveBeenCalled()
    })

    it("asks again for another version than the one agreed to, and gives the edit access back on No", async () => {
      const { statuses, take } = await lostThenTaken({ version: "3", bytes: new Uint8Array([3]) })
      m.confirmTake.mockReset().mockResolvedValueOnce(true).mockResolvedValue(false)
      m.client.leaseAction.mockImplementation(async (action: string) => {
        if (action !== "acquire") return lease(false)
        m.client.read.mockResolvedValue(file("4"))
        return { ...lease(true), generation: "7" }
      })
      await take()
      await waitFor(() => expect(m.confirmTake.mock.calls).toEqual([["3"], ["4"]]))
      await waitFor(() => expect(m.client.leaseAction).toHaveBeenLastCalledWith("release", { generation: "7" }, expect.anything()))
      await waitFor(() => expect(statuses.at(-1)).toMatchObject({ holderIsMe: false, dirty: true, version: "1" }))
      expect(posted("open")).toHaveLength(1)
    })

    it("gives the edit access back when the document can't be read under it", async () => {
      const { statuses, take } = await lostThenTaken({ version: "1", bytes: new Uint8Array([48]) })
      m.client.leaseAction.mockImplementation(async (action: string) => {
        if (action !== "acquire") return lease(false)
        m.client.read.mockRejectedValue(Error("offline"))
        return { ...lease(true), generation: "7" }
      })
      await take()
      await waitFor(() => expect(m.client.leaseAction).toHaveBeenLastCalledWith("release", { generation: "7" }, expect.anything()))
      await waitFor(() => expect(statuses.at(-1)).toMatchObject({ holderIsMe: false, dirty: true, version: "1" }))
    })

    // Generation 7 is got, and during the second read the stream reports the person's own generation 8.
    const superseded = async () => {
      const view = await lostThenTaken({ version: "1", bytes: new Uint8Array([48]) })
      let answer!: (value: unknown) => void, fail!: (cause: unknown) => void
      const second = new Promise((resolve, reject) => { answer = resolve; fail = reject })
      m.client.leaseAction.mockImplementation(async (action: string) => {
        if (action !== "acquire") return lease(false)
        m.client.read.mockImplementation(() => second)
        return { ...lease(true), generation: "7" }
      })
      const reads = m.client.read.mock.calls.length
      await view.take()
      await waitFor(() => expect(m.client.read).toHaveBeenCalledTimes(reads + 2))
      return { ...view, answer: (value: unknown) => act(async () => answer(value)), fail: () => act(async () => fail(Error("offline"))), eight: async () => {
        m.client.lease.mockResolvedValue({ ...lease(true), generation: "8" })
        await act(async () => { events!("lease") })
        await waitFor(() => expect(view.statuses.at(-1)).toMatchObject({ holderIsMe: true }))
      } }
    }
    const releases = () => m.client.leaseAction.mock.calls.filter(c => c[0] === "release").map(c => (c[1] as { generation: string }).generation)
    const settle = () => act(async () => { await new Promise(r => setTimeout(r, 20)) })

    it("never gives back a later generation, and keeps it, when the person declines", async () => {
      const { statuses, answer, eight } = await superseded()
      const asked = later<boolean>()
      m.confirmTake.mockReset().mockImplementation(() => asked.promise)
      await answer(file("4"))
      await waitFor(() => expect(m.confirmTake).toHaveBeenCalledWith("4"))
      await eight()
      await asked.resolve(false)
      await settle()
      expect(releases()).toEqual([])
      expect(statuses.at(-1)).toMatchObject({ holderIsMe: true, dirty: true, version: "1" })
    })

    it("never gives back a later generation, and keeps it, when the second read fails", async () => {
      const { statuses, fail, eight } = await superseded()
      await eight()
      await fail()
      await settle()
      expect(releases()).toEqual([])
      expect(statuses.at(-1)).toMatchObject({ holderIsMe: true, dirty: true, version: "1" })
    })

    it("does not drop the changes on a Yes that comes after the generation changed", async () => {
      const { statuses, answer, eight } = await superseded()
      const asked = later<boolean>()
      m.confirmTake.mockReset().mockImplementation(() => asked.promise)
      await answer(file("4"))
      await waitFor(() => expect(m.confirmTake).toHaveBeenCalledWith("4"))
      await eight()
      await asked.resolve(true)
      await settle()
      expect(statuses.at(-1)).toMatchObject({ dirty: true, version: "1" })
      expect(posted("open")).toHaveLength(1)
    })

    it("gives the edit access back only once, also when that fails", async () => {
      const { answer } = await superseded()
      m.confirmTake.mockReset().mockResolvedValue(false)
      m.client.leaseAction.mockRejectedValue(Error("offline"))
      await answer(file("4"))
      await settle()
      expect(releases()).toEqual(["7"])
    })

    it("does not lay a late answer to giving back over a newer state", async () => {
      const { statuses, answer, eight } = await superseded()
      m.confirmTake.mockReset().mockResolvedValue(false)
      const released = later<unknown>()
      m.client.leaseAction.mockImplementation(() => released.promise)
      await answer(file("4"))
      await waitFor(() => expect(releases()).toEqual(["7"]))
      await eight()
      await released.resolve(lease(false))
      await settle()
      expect(statuses.at(-1)).toMatchObject({ holderIsMe: true })
    })

    it("asks nothing after the editor closed during the check of the own save", async () => {
      const { take } = await lostThenTaken({ version: "3", bytes: new Uint8Array([3]) })
      const asked = later<unknown>()
      m.client.reconcile.mockImplementation(() => asked.promise)
      await take()
      await waitFor(() => expect(m.client.reconcile).toHaveBeenCalledTimes(2))
      cleanup()
      await asked.resolve({ version: "2" })
      await settle()
      expect(m.confirmTake).not.toHaveBeenCalled()
    })

    // The answer to acquire (generation 7) is late; the stream reports `news` first.
    const lateAcquire = async (news: Record<string, unknown>, then = news) => {
      const view = await lostThenTaken({ version: "1", bytes: new Uint8Array([48]) })
      m.confirmTake.mockReset().mockResolvedValue(true)
      const acquired = later<unknown>()
      m.client.leaseAction.mockImplementation((action: string) => action === "acquire" ? acquired.promise : Promise.resolve(lease(false)))
      await view.take()
      await waitFor(() => expect(acquires()).toBe(1))
      m.client.read.mockResolvedValue(file("4"))
      m.client.lease.mockResolvedValueOnce(news).mockResolvedValue(then)
      await act(async () => { events!("lease") })
      port.postMessage.mockClear()
      await acquired.resolve({ ...lease(true), generation: "7" })
      await settle()
      return view
    }
    const anothers = (generation: string | null) => ({ ...lease(false), generation, holder: { display_name: "Eva", kind: "human" } })

    it.each([["with its generation", "8"], ["without a generation", null]])("keeps the changes and grants no edit access when another person's lease was reported first, %s", async (_, generation) => {
      const { statuses, send } = await lateAcquire(anothers(generation))
      expect(statuses.at(-1)).toMatchObject({ holderIsMe: false, editing: false, dirty: true, version: "1" })
      expect(posted("open")).toEqual([])
      expect(posted("set-access").filter(x => x.readOnly === false)).toEqual([])
      expect(m.confirmTake).not.toHaveBeenCalled()
      // Nor can the app save: the server is not even asked.
      send({ type: "save", bytes: new Uint8Array([5]).buffer })
      await settle()
      expect(m.client.save).toHaveBeenCalledOnce()
    })

    it("goes on when the server confirms the edit access after unclear news", async () => {
      const { statuses } = await lateAcquire(lease(false), { ...lease(true), generation: "7" })
      await waitFor(() => expect(statuses.at(-1)).toMatchObject({ holderIsMe: true, dirty: false, version: "1", savedVersion: "4" }))
      expect(m.confirmTake).toHaveBeenCalledWith("4")
      expect(releases()).toEqual([])
    })

    // Held, but no longer allowed to write: the server reports the two apart.
    const held = (canWrite: boolean) => ({ ...lease(true), generation: "7", can_write: canWrite, can_edit: canWrite })
    const writes = () => posted("set-access").filter(x => x.readOnly === false)

    it("keeps the changes and grants nothing when the right to write was lost before the late answer", async () => {
      const { statuses } = await lateAcquire(held(false))
      expect(statuses.at(-1)).toMatchObject({ editing: false, dirty: true, version: "1" })
      expect(posted("open")).toEqual([])
      expect(writes()).toEqual([])
      expect(m.confirmTake).not.toHaveBeenCalled()
      // It is held all the same, so it goes back.
      expect(releases()).toEqual(["7"])
    })

    it("goes on when the server confirms the right to write after such news", async () => {
      const { statuses } = await lateAcquire(held(false), held(true))
      await waitFor(() => expect(statuses.at(-1)).toMatchObject({ holderIsMe: true, editing: true, dirty: false, version: "1", savedVersion: "4" }))
      expect(releases()).toEqual([])
    })

    const lostWhileAsked = async (then: Record<string, unknown>) => {
      const view = await superseded()
      const asked = later<boolean>()
      m.confirmTake.mockReset().mockImplementation(() => asked.promise)
      await view.answer(file("4"))
      await waitFor(() => expect(m.confirmTake).toHaveBeenCalledWith("4"))
      port.postMessage.mockClear()
      m.client.lease.mockReset().mockResolvedValueOnce(held(false)).mockResolvedValue(then)
      await act(async () => { events!("lease") })
      await asked.resolve(true)
      await settle()
      return view
    }

    it("keeps the changes on a Yes that comes after the right to write was lost", async () => {
      const { statuses } = await lostWhileAsked(held(false))
      expect(statuses.at(-1)).toMatchObject({ editing: false, dirty: true, version: "1" })
      expect(posted("open")).toEqual([])
      expect(writes()).toEqual([])
      expect(releases()).toEqual(["7"])
    })

    it("opens the version agreed to, without asking twice, when the server confirms the right to write", async () => {
      const { statuses } = await lostWhileAsked(held(true))
      await waitFor(() => expect(statuses.at(-1)).toMatchObject({ holderIsMe: true, dirty: false, version: "1", savedVersion: "4" }))
      expect(m.confirmTake).toHaveBeenCalledOnce()
      expect(releases()).toEqual([])
    })

    it("takes over once on a double click, and keeps what is typed afterwards", async () => {
      const { statuses, send } = await mounted()
      await noLease()
      m.client.read.mockResolvedValue(file("2"))
      const first = later<unknown>(), second = later<unknown>()
      m.client.leaseAction.mockImplementationOnce(() => second.promise).mockImplementationOnce(() => first.promise)
      await edit(); await edit()
      // Whichever request is answered first, the other one comes late.
      await first.resolve({ ...lease(true), generation: "7" })
      if (acquires() === 1) await second.resolve({ ...lease(true), generation: "7" })
      await waitFor(() => expect(statuses.at(-1)).toMatchObject({ holderIsMe: true }))
      const opened = posted("open").length
      send({ type: "dirty", dirty: true })
      await second.resolve({ ...lease(true), generation: "7" })
      await act(async () => { await new Promise(r => setTimeout(r, 20)) })
      expect(statuses.at(-1)).toMatchObject({ dirty: true, version: "1", savedVersion: "2" })
      expect(posted("open")).toHaveLength(opened)
      expect(acquires()).toBe(1)
    })
  })

  it("asks nothing after a clear refusal", async () => {
    const { send } = await mounted()
    m.client.save.mockRejectedValueOnce(new NativeSaveError("quota"))
    press(send, 1)
    await waitFor(() => expect(text()).toBe("Not saved: the document's version history is full."))
    expect(m.client.reconcile).not.toHaveBeenCalled()
  })

  it("sends nothing again once the edit access is gone", async () => {
    const { send } = await mounted()
    m.client.save.mockRejectedValueOnce(LOST)
    let refuse!: (cause: unknown) => void
    m.client.reconcile.mockImplementationOnce(() => new Promise((_, reject) => { refuse = reject }))
    press(send, 1)
    await waitFor(() => expect(m.client.reconcile).toHaveBeenCalledOnce())
    m.client.lease.mockResolvedValue(lease(false))
    await act(async () => { events!("lease") })
    await act(async () => refuse(new NativeSaveError("absent")))
    await waitFor(() => expect(text()).toBe("Not saved: your edit access ended. Take over editing, then save again."))
    expect(m.client.save).toHaveBeenCalledOnce()
  })
})
