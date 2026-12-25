import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { strFromU8, strToU8, unzipSync, zipSync } from "fflate"
import { readFileSync } from "node:fs"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import type { NativeCraftHostStatus } from "../native-craft-editor-host"

// A presentation in DeckCraft: what becomes a version, what is only a copy for the person, and the slide show.
const m = vi.hoisted(() => ({ client: undefined as unknown as Record<string, ReturnType<typeof vi.fn>>, confirmFirst: vi.fn<() => Promise<boolean>>() }))
vi.mock("@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet", () => ({ confirmFirstFileSave: m.confirmFirst, confirmStopEditingUnsaved: vi.fn(), confirmTakeOverUnsaved: vi.fn() }))
vi.mock("@/lib/mooring/native-document-client", () => ({ createNativeDocumentClient: () => m.client }))
vi.mock("@/lib/mooring/channel", () => ({ verifyEditorHello: () => "accept" }))
vi.mock("../native-craft-editor-host", () => ({ nativeCraftFrameURL: () => "https://editor.test/b/x/index.html" }))
const framePost = vi.fn()
vi.mock("../workbook-editor-host", () => ({
  editorFrameSupported: () => true,
  createEditorFrame: () => {
    const frame = document.createElement("div")
    frame.dataset.frame = ""
    Object.defineProperty(frame, "contentWindow", { value: { postMessage: framePost } })
    return frame
  },
}))

import { craftDownloadName, FileCraftEditorHost } from "../file-craft-editor-host"

const TYPE = "application/vnd.openxmlformats-officedocument.presentationml.presentation.main+xml"
const deck = (text: string) => zipSync({ "[Content_Types].xml": strToU8(`<Types><Override PartName="/ppt/presentation.xml" ContentType="${TYPE}"/></Types>`), "ppt/presentation.xml": strToU8(text) })
const lease = (mine: boolean) => ({ can_edit: mine, mine, can_write: mine, generation: mine ? "5" : null, holder: mine ? { display_name: "Me", kind: "human" } : null })
type Port = { onmessage: ((event: { data: unknown }) => void) | null; postMessage: ReturnType<typeof vi.fn>; start: () => void; close: () => void }
// The document's port first, then the slide show's.
let ports: Port[]
let windowMessage: ((event: unknown) => void) | undefined
let downloads: string[]

beforeEach(() => {
  m.confirmFirst.mockReset()
  framePost.mockReset()
  ports = []; downloads = []
  m.client = {
    open: vi.fn(async () => ({ applicationId: "deckcraft", sessionId: "s1" })),
    read: vi.fn(async () => ({ version: "1", bytes: deck("uploaded"), fileFormat: "pptx", editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })),
    lease: vi.fn(async () => lease(true)),
    leaseAction: vi.fn(async () => lease(false)),
    events: vi.fn(() => new Promise(() => {})),
    reauthorize: vi.fn(async () => ({})),
    save: vi.fn(async () => ({ version: "2" })),
    version: vi.fn(async () => ({ version: "1", bytes: deck("uploaded") })),
    close: vi.fn(),
    releaseOnExit: vi.fn(() => true),
  }
  vi.stubGlobal("MessageChannel", class {
    port1: Port = { onmessage: null, postMessage: vi.fn(), start: () => {}, close: () => {} }
    port2 = {}
    constructor() { ports.push(this.port1) }
  })
  URL.createObjectURL = vi.fn(() => "blob:x")
  URL.revokeObjectURL = vi.fn()
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (this: HTMLAnchorElement) { downloads.push(this.download) })
  const add = window.addEventListener.bind(window)
  vi.spyOn(window, "addEventListener").mockImplementation(((type: string, fn: (event: unknown) => void, options?: unknown) => {
    if (type === "message") windowMessage = fn
    else add(type, fn as EventListener, options as AddEventListenerOptions)
  }) as typeof window.addEventListener)
})
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals() })

async function mounted(fileName?: string, app = "deckcraft") {
  const statuses: NativeCraftHostStatus[] = []
  const view = render(<FileCraftEditorHost workspaceId="w" pageId="p" humanId="h" applicationId={app} fileName={fileName} onStatus={s => statuses.push(s)} />)
  const frame = await waitFor(() => { const f = view.container.querySelector<HTMLElement & { contentWindow: unknown }>("[data-frame]"); expect(f).not.toBeNull(); return f! })
  act(() => windowMessage!({ source: frame.contentWindow, origin: "null", data: { type: `${app}:hello` } }))
  const send = (data: Record<string, unknown>) => act(() => ports[0].onmessage!({ data: { protocol: 1, ...data } }))
  send({ type: "ready" })
  await waitFor(() => expect(statuses.at(-1)).toMatchObject({ ready: true, version: "1" }))
  const last = () => statuses.at(-1)
  // What the app does on Save: the file, then at once "nothing unsaved".
  const save = (bytes: Uint8Array, more: Record<string, unknown> = {}) => { send({ type: "save", name: "document.pptx", bytes: bytes.slice().buffer, id: "s1", saveAs: false, ...more }); send({ type: "dirty", dirty: false }) }
  return { last, send, save }
}

describe("a PDF in the file editor", () => {
  it("downloads extracted pages and other copies, and saves only the document itself", async () => {
    const pdf = (text: string) => strToU8(`%PDF-1.7 ${text}`)
    m.client.open.mockResolvedValue({ applicationId: "pdfcraft", sessionId: "s1" })
    m.client.read.mockResolvedValue({ version: "1", bytes: pdf("contract"), fileFormat: "pdf", editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })
    const { last, send } = await mounted("Contract", "pdfcraft")
    send({ type: "save", name: "Contract - pages 2-3.pdf", bytes: pdf("two pages").slice().buffer, saveAs: true })
    expect(downloads).toEqual(["Contract - pages 2-3.pdf"])
    expect(m.client.save).not.toHaveBeenCalled()
    send({ type: "save", name: "Contract.pdf", bytes: pdf("signed").slice().buffer, id: "s1", saveAs: false })
    await waitFor(() => expect(last()).toMatchObject({ version: "2" }))
    expect(strFromU8((m.client.save.mock.calls[0][0] as { bytes: Uint8Array }).bytes)).toContain("signed")
  })
})

describe("a drawing or a design in the file editor", () => {
  it.each([
    ["cadcraft", "dxf", "0\nSECTION\n", "Plan.svg"], ["figcraft", "figcraft", "PK\x03\x04", "Poster.png"],
  ])("%s downloads exports and other files, and saves only the document itself", async (app, fileFormat, start, exported) => {
    const file = (text: string) => strToU8(start + text)
    m.client.open.mockResolvedValue({ applicationId: app, sessionId: "s1" })
    m.client.read.mockResolvedValue({ version: "1", bytes: file("document"), fileFormat, editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })
    const { last, send } = await mounted("Work", app)
    send({ type: "dirty", dirty: true })
    for (const name of [exported, `Other.${fileFormat}`]) send({ type: "save", name, bytes: file("other").slice().buffer, saveAs: true })
    expect(downloads).toEqual([exported, `Other.${fileFormat}`])
    expect(m.client.save).not.toHaveBeenCalled()
    expect(last()).toMatchObject({ dirty: true, version: "1" })
    send({ type: "save", name: `Work.${fileFormat}`, bytes: file("edited").slice().buffer, saveAs: false })
    await waitFor(() => expect(last()).toMatchObject({ version: "2" }))
    expect(strFromU8((m.client.save.mock.calls[0][0] as { bytes: Uint8Array }).bytes)).toContain("edited")
  })
})

describe("a presentation in the file editor", () => {
  it("downloads a copy (Save As, an export, a print) and leaves the document unsaved and at its version", async () => {
    const { last, send, save } = await mounted()
    send({ type: "dirty", dirty: true })
    send({ type: "save", name: "../Review.pdf", bytes: strToU8("%PDF-1.7").slice().buffer, saveAs: true })
    expect(downloads).toEqual(["Review.pdf"])
    expect(m.client.save).not.toHaveBeenCalled()
    expect(last()).toMatchObject({ dirty: true, version: "1" })
    expect(screen.getByRole("status")).not.toHaveTextContent("Not saved")
    // The document itself still saves afterwards.
    m.confirmFirst.mockResolvedValue(true)
    save(deck("edited"))
    await waitFor(() => expect(last()).toMatchObject({ dirty: false, version: "2" }))
  })

  it("names a download after the document, and what the app saves as too", async () => {
    await mounted("Q1/Q2 plán")
    expect(ports[0].postMessage).toHaveBeenCalledWith(expect.objectContaining({ type: "open", name: "Q1_Q2 plán.pptx" }), expect.anything())
    fireEvent.pointerDown(screen.getByRole("button", { name: "More" }), { button: 0, ctrlKey: false })
    fireEvent.click(await screen.findByRole("menuitem", { name: "Download as .pptx" }))
    expect(downloads).toEqual(["Q1_Q2 plán.pptx"])
  })

  it.each([
    ["Report.pptx", "", "Report.pptx"], ["Report.PPTX", " (original)", "Report (original).pptx"], ["v1.2 final", "", "v1.2 final.pptx"],
    ["../a\\b", "", ".._a_b.pptx"], [" ", "", "document.pptx"], [undefined, "", "document.pptx"], [".pptx", "", "document.pptx"], ["😀".repeat(200), "", "😀".repeat(120) + ".pptx"],
  ])("calls a download of %j%s %s", (name, suffix, expected) => { expect(craftDownloadName(name, "pptx", suffix)).toBe(expected) })

  it("asks before the first save over an uploaded presentation; Not now keeps the changes unsaved", async () => {
    const { last, send, save } = await mounted()
    m.confirmFirst.mockResolvedValueOnce(false)
    send({ type: "dirty", dirty: true })
    save(deck("edited"))
    await waitFor(() => expect(m.confirmFirst).toHaveBeenCalledOnce())
    await new Promise(resolve => setTimeout(resolve, 20))
    expect(m.client.save).not.toHaveBeenCalled()
    expect(last()).toMatchObject({ dirty: true, version: "1" })
    m.confirmFirst.mockResolvedValueOnce(true)
    save(deck("edited"))
    await waitFor(() => expect(last()).toMatchObject({ dirty: false, savedVersion: "2" }))
    save(deck("edited again"))
    await waitFor(() => expect(m.client.save).toHaveBeenCalledTimes(2))
    expect(m.confirmFirst).toHaveBeenCalledTimes(2)
  })

  const savedText = (call: number) => strFromU8(unzipSync((m.client.save.mock.calls[call][0] as { bytes: Uint8Array }).bytes)["ppt/presentation.xml"])

  it("asks once and saves once, with the newest file, when Save comes again while it asks", async () => {
    const { last, send, save } = await mounted()
    let answer!: (yes: boolean) => void
    m.confirmFirst.mockImplementationOnce(() => new Promise(resolve => { answer = resolve }))
    send({ type: "dirty", dirty: true })
    save(deck("older"))
    await waitFor(() => expect(m.confirmFirst).toHaveBeenCalledOnce())
    send({ type: "dirty", dirty: true })
    save(deck("newer"))
    await act(async () => answer(true))
    await waitFor(() => expect(last()).toMatchObject({ dirty: false, savedVersion: "2" }))
    expect(m.confirmFirst).toHaveBeenCalledOnce()
    expect(m.client.save).toHaveBeenCalledOnce()
    expect(savedText(0)).toBe("newer")
  })

  it("stays unsaved after a save when something was typed while it asked or saved", async () => {
    const { last, send, save } = await mounted()
    let answer!: (yes: boolean) => void, finish!: (value: unknown) => void
    m.confirmFirst.mockImplementationOnce(() => new Promise(resolve => { answer = resolve }))
    send({ type: "dirty", dirty: true })
    save(deck("sent"))
    await waitFor(() => expect(m.confirmFirst).toHaveBeenCalledOnce())
    send({ type: "dirty", dirty: true })
    await act(async () => answer(true))
    await waitFor(() => expect(last()).toMatchObject({ dirty: true, savedVersion: "2" }))
    // The same while a save is on its way.
    m.client.save.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    save(deck("third"))
    await waitFor(() => expect(m.client.save).toHaveBeenCalledTimes(2))
    send({ type: "dirty", dirty: true })
    await act(async () => finish({ version: "3" }))
    await waitFor(() => expect(last()).toMatchObject({ dirty: true, savedVersion: "3" }))
  })

  it("sends a save that came during another one after it, on the version that one made", async () => {
    const { last, send, save } = await mounted()
    m.confirmFirst.mockResolvedValue(true)
    let finish!: (value: unknown) => void
    m.client.save.mockImplementationOnce(() => new Promise(resolve => { finish = resolve })).mockResolvedValueOnce({ version: "3" })
    save(deck("first"))
    await waitFor(() => expect(m.client.save).toHaveBeenCalledOnce())
    send({ type: "dirty", dirty: true })
    save(deck("second"))
    expect(m.client.save).toHaveBeenCalledOnce()
    await act(async () => finish({ version: "2" }))
    await waitFor(() => expect(last()).toMatchObject({ dirty: false, savedVersion: "3" }))
    expect(m.client.save.mock.calls[1][0]).toMatchObject({ baseVersion: "2" })
    expect(savedText(1)).toBe("second")
  })

  it("does not ask over the blank presentation Crewship made", async () => {
    m.client.read.mockResolvedValue({ version: "1", bytes: new Uint8Array(readFileSync("public/craft-samples/blank.pptx")), fileFormat: "pptx", editorBundle: "a".repeat(64), editorURL: "/b/x/index.html", enginePin: "pin" })
    const { save } = await mounted()
    save(deck("first slide"))
    await waitFor(() => expect(m.client.save).toHaveBeenCalledOnce())
    expect(m.confirmFirst).not.toHaveBeenCalled()
  })

  it.each([
    ["a .deckcraft file", strToU8('{"slides":[]}')],
    ["a Sheet", zipSync({ "[Content_Types].xml": strToU8('<Types><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/></Types>') })],
  ])("never sends %s, says so and keeps the changes unsaved", async (_, bytes) => {
    const { last, send, save } = await mounted()
    send({ type: "dirty", dirty: true })
    save(bytes)
    await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("Not saved: this is not a PowerPoint (.pptx) file."))
    expect(m.client.save).not.toHaveBeenCalled()
    expect(last()).toMatchObject({ dirty: true, version: "1" })
  })

  it("says a file is too large and keeps the changes unsaved", async () => {
    const { last, send } = await mounted()
    send({ type: "save-refused", reason: "too_large" })
    send({ type: "dirty", dirty: false })
    await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("Not saved: the file is over 32 MiB."))
    expect(last()).toMatchObject({ dirty: true })
  })

  it("presents over a port of its own, also for a person who can't edit, and ends with the show", async () => {
    m.client.lease.mockResolvedValue(lease(false))
    await mounted()
    fireEvent.click(await screen.findByRole("button", { name: "Present" }))
    expect(framePost).toHaveBeenCalledWith({ type: "deckcraft:show-connect", protocol: 1 }, "*", [expect.anything()])
    const show = ports[1]
    expect(show.postMessage).toHaveBeenCalledWith({ type: "start", protocol: 1 })
    expect(screen.getByRole("button", { name: "End show" })).toBeInTheDocument()
    // Nothing on the show's port can save.
    act(() => show.onmessage!({ data: { protocol: 1, type: "save", bytes: deck("x").slice().buffer } }))
    act(() => show.onmessage!({ data: { protocol: 1, type: "started" } }))
    act(() => show.onmessage!({ data: { protocol: 1, type: "ended" } }))
    await waitFor(() => expect(screen.queryByRole("button", { name: "End show" })).toBeNull())
    expect(m.client.save).not.toHaveBeenCalled()
    expect(m.client.leaseAction).not.toHaveBeenCalled()
  })

  it("ends the show when full screen is left", async () => {
    await mounted()
    fireEvent.click(await screen.findByRole("button", { name: "Present" }))
    act(() => { document.dispatchEvent(new Event("fullscreenchange")) })
    expect(ports[1].postMessage).toHaveBeenLastCalledWith({ type: "end", protocol: 1 })
  })
})
