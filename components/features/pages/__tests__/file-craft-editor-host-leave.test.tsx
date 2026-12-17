import { act, cleanup, render, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import type { MutableRefObject } from "react"
import type { NativeCraftHostStatus, NativeLeaveOutcome } from "../native-craft-editor-host"

// A Craft file application (CAD here) reports its save and lock state and answers Back the way Sheet and Word
// do: nothing unsaved in the app leaves the editor without the person's choice.
const m = vi.hoisted(() => ({ client: undefined as unknown as Record<string, ReturnType<typeof vi.fn>> }))
vi.mock("@/lib/mooring/native-document-client", () => ({ createNativeDocumentClient: () => m.client }))
vi.mock("@/lib/mooring/channel", () => ({ verifyEditorHello: () => "accept" }))
vi.mock("@/lib/mooring/craft-apps", () => ({
  craftApp: () => ({ format: "file", label: "CAD" }),
  craftFileKind: () => ({ extension: "dxf", mediaType: "image/vnd.dxf" }),
}))
vi.mock("../native-craft-editor-host", () => ({ nativeCraftFrameURL: () => "https://editor.test/b/x/index.html" }))
vi.mock("../workbook-editor-host", () => ({
  createEditorFrame: () => {
    // A stand-in element: the test environment loads no frame pages.
    const frame = document.createElement("div")
    frame.dataset.frame = ""
    Object.defineProperty(frame, "contentWindow", { value: { postMessage: vi.fn() } })
    return frame
  },
}))

import { FileCraftEditorHost } from "../file-craft-editor-host"

const lease = (mine: boolean) => ({ can_edit: true, mine, can_write: mine, generation: mine ? "5" : null, holder: mine ? { display_name: "Me", kind: "human" } : null })
let port: { onmessage: ((event: { data: unknown }) => void) | null; postMessage: ReturnType<typeof vi.fn>; start: () => void; close: () => void }
let windowMessage: ((event: unknown) => void) | undefined

beforeEach(() => {
  m.client = {
    open: vi.fn(async () => ({ applicationId: "cadcraft", sessionId: "s1" })),
    read: vi.fn(async () => ({ version: "1", bytes: new Uint8Array([48]), fileFormat: "dxf", editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })),
    lease: vi.fn(async () => lease(true)),
    leaseAction: vi.fn(async () => lease(false)),
    events: vi.fn(() => new Promise(() => {})),
    reauthorize: vi.fn(async () => ({})),
    save: vi.fn(async () => ({ version: "2" })),
    close: vi.fn(),
    releaseOnExit: vi.fn(() => true),
  }
  port = { onmessage: null, postMessage: vi.fn(), start: () => {}, close: () => {} }
  vi.stubGlobal("MessageChannel", class { port1 = port; port2 = {} })
  const add = window.addEventListener.bind(window)
  vi.spyOn(window, "addEventListener").mockImplementation(((type: string, fn: (event: unknown) => void, options?: unknown) => {
    if (type === "message") windowMessage = fn
    else add(type, fn as EventListener, options as AddEventListenerOptions)
  }) as typeof window.addEventListener)
})
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals() })

async function mounted() {
  const statuses: NativeCraftHostStatus[] = []
  const leaveRef: MutableRefObject<(() => Promise<NativeLeaveOutcome>) | null> = { current: null }
  const view = render(<FileCraftEditorHost workspaceId="w" pageId="p" applicationId="cadcraft" onStatus={s => statuses.push(s)} leaveRef={leaveRef} />)
  const frame = await waitFor(() => { const f = view.container.querySelector<HTMLElement & { contentWindow: unknown }>("[data-frame]"); expect(f).not.toBeNull(); return f! })
  act(() => windowMessage!({ source: frame.contentWindow, origin: "null", data: { type: "cadcraft:hello" } }))
  const send = (data: Record<string, unknown>) => act(() => port.onmessage!({ data: { protocol: 1, ...data } }))
  send({ type: "ready" })
  await waitFor(() => expect(statuses.at(-1)).toMatchObject({ ready: true, holderIsMe: true, editing: true, dirty: false, version: "1" }))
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

  it("closes with the release left to a keepalive when the server did not confirm it", async () => {
    const { leaveRef } = await mounted()
    m.client.leaseAction.mockRejectedValue(Error("offline"))
    await expect(leaveRef.current!()).resolves.toEqual({ state: "release-unconfirmed" })
    expect(m.client.releaseOnExit).toHaveBeenCalledWith("5")
  })
})
