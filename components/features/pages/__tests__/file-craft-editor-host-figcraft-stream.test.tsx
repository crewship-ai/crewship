import { act, cleanup, render, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import type { MutableRefObject } from "react"
import type { NativeCraftHostStatus, NativeLeaveOutcome } from "../native-craft-editor-host"

// An agent saved a version of an open Craft file document (FigCraft here, lease hand-off): a viewing editor opens it,
// an editor that holds the lease or has the person's changes keeps them.
const m = vi.hoisted(() => ({ client: undefined as unknown as Record<string, ReturnType<typeof vi.fn>>, confirmStop: vi.fn<() => Promise<boolean>>() }))
vi.mock("@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet", () => ({ confirmStopEditingUnsaved: m.confirmStop, confirmTakeOverUnsaved: async () => false }))
vi.mock("@/lib/mooring/native-document-client", () => ({ createNativeDocumentClient: () => m.client }))
vi.mock("@/lib/mooring/channel", () => ({ verifyEditorHello: () => "accept" }))
vi.mock("@/lib/mooring/craft-apps", async importOriginal => ({
  ...(await importOriginal<object>()),
  craftApp: () => ({ format: "file", label: "FigCraft" }),
  craftFileKind: () => ({ extension: "figcraft", mediaType: "application/vnd.figcraft" }),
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
const actual = await vi.importActual<typeof import("@/lib/mooring/native-document-client")>("@/lib/mooring/native-document-client")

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
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals(); stream = undefined })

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

// The server's stream: the test pushes SSE packets into it.
let stream: ReadableStreamDefaultController<Uint8Array> | undefined
const packet = (event: string, value: unknown) => new TextEncoder().encode(`event: ${event}\ndata: ${JSON.stringify(value)}\n\n`)
// The Go HandoffEvent of a FigCraft write (internal/craftagent/types.go), as the stream sends it.
const agentVersion = (version: string, base: string) => ({
  type: "craft.agent_version", app: "figcraft", page_id: "p", version, base_version: base, content_hash: "sha256:" + "c".repeat(64),
  mode: "lease_handoff", tool: "command.batch", request_id: "r-blue", changes: [{ kind: "node.set", target: "node:101" }, { kind: "instance.setProperties", target: "node:101" }],
  agent_id: "agent-1", run_id: "run-1",
})

function streamThroughTheRealClient() {
  const send = vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input)
    if (url.includes("/sessions?")) return new Response(JSON.stringify({ session_token: "b".repeat(64), session_id: "stream-session", application_id: "figcraft", page_id: "p" }))
    if (url.includes("/events?")) return new Response(new ReadableStream<Uint8Array>({ start(c) { stream = c } }), { headers: { "Content-Type": "text/event-stream" } })
    throw new Error("unexpected route " + url)
  })
  const real = actual.createNativeDocumentClient({ workspaceId: "w", pageId: "p", fetch: send as unknown as typeof fetch })
  m.client.events = vi.fn(async (signal: AbortSignal, onEvent: (event: string, value: unknown) => void) => {
    await real.open(signal)
    return real.events(signal, onEvent as Parameters<typeof real.events>[1])
  })
  return send
}

describe("an agent's FigCraft version on the document stream", () => {
  it("is opened by a viewing editor", async () => {
    const send = streamThroughTheRealClient()
    m.client.lease = vi.fn(async () => ({ can_edit: true, mine: false, can_write: false, generation: null, holder: { display_name: "Agent", kind: "agent" } }))
    const { statuses, send: fromFrame } = await mounted(false)
    await waitFor(() => expect(stream).toBeDefined())
    expect(send.mock.calls.some(([u]) => String(u).startsWith("/api/v1/pages/%40p/craft/events?"))).toBe(true)
    const first = document.querySelector("[data-frame]")
    expect(opens()).toHaveLength(1)
    m.client.read.mockResolvedValueOnce({ version: "2", bytes: new Uint8Array([49]), fileFormat: "figcraft", editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })
    act(() => stream!.enqueue(packet("agent_version", agentVersion("2", "1"))))
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ version: "2", savedVersion: "2", editing: false }))
    const second = await waitFor(() => { const f = document.querySelector<HTMLElement & { contentWindow: unknown }>("[data-frame]:last-child"); expect(f).not.toBe(first); return f! })
    act(() => windowMessage!({ source: second.contentWindow, origin: "null", data: { type: "figcraft:hello" } }))
    fromFrame({ type: "ready" })
    expect(opens()).toHaveLength(2)
    expect(new Uint8Array(opens().at(-1)!.bytes as ArrayBuffer)).toEqual(new Uint8Array([49]))
    // Delivered again (a reconnect, the heartbeat): already shown, nothing read.
    act(() => stream!.enqueue(packet("agent_version", agentVersion("2", "1"))))
    await new Promise(r => setTimeout(r, 20))
    expect(m.client.read).toHaveBeenCalledTimes(2)
  })

  it("never replaces the person's editor", async () => {
    streamThroughTheRealClient()
    const { statuses, send: fromFrame } = await mounted(true)
    await waitFor(() => expect(stream).toBeDefined())
    fromFrame({ type: "dirty", dirty: true })
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ dirty: true }))
    act(() => stream!.enqueue(packet("agent_version", agentVersion("2", "1"))))
    await new Promise(r => setTimeout(r, 20))
    expect(m.client.read).toHaveBeenCalledOnce()
    expect(opens()).toHaveLength(1)
    expect(statuses.at(-1)).toMatchObject({ dirty: true, version: "1" })
  })
})
