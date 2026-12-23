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
vi.mock("@/lib/mooring/craft-apps", () => ({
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
import { publishAgentVersion } from "@/lib/mooring/native-agent-version"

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
  const view = render(<FileCraftEditorHost workspaceId="w" pageId="p" applicationId="figcraft" onStatus={s => statuses.push(s)} leaveRef={leaveRef} />)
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
    await waitFor(() => expect(statuses.at(-1)).toMatchObject({ version: "2", savedVersion: "2", editing: false }))
    // The app opens each document it is given as another one, so the version goes to a fresh editor instance,
    // which asks for it with its own ready and gets exactly one open.
    const second = await waitFor(() => { const f = document.querySelector<HTMLElement & { contentWindow: unknown }>("[data-frame]"); expect(f).not.toBe(first); return f! })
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
