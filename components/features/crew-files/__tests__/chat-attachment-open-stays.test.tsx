import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { useEffect, type MutableRefObject } from "react"
import type { NativeCraftHostStatus, NativeLeaveOutcome } from "@/components/features/pages/native-craft-editor-host"
import { SheetPanelProvider, type SheetPanelValue } from "@/components/features/chat/artifact-context/sheet/sheet-panel-context"

const m = vi.hoisted(() => ({
  leave: vi.fn<() => Promise<NativeLeaveOutcome>>(),
  confirm: vi.fn<() => Promise<boolean>>(),
  status: undefined as ((status: NativeCraftHostStatus) => void) | undefined,
  mounted: vi.fn(), unmounted: vi.fn(),
  answer: (() => new Response(null, { status: 503 })) as () => Response,
}))
vi.mock("@/lib/api-fetch", async importOriginal => ({ ...await importOriginal<typeof import("@/lib/api-fetch")>(), apiFetch: vi.fn(async (url: string) => url.includes("/documents/status") ? m.answer() : new Response("{}")) }))
vi.mock("@/lib/crew-files/chat-document", async importOriginal => ({ ...await importOriginal<typeof import("@/lib/crew-files/chat-document")>(), openChatDocument: vi.fn(async () => ({ pageId: "page-1" })) }))
vi.mock("@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet", () => ({ confirmLeaveUnsavedSheet: m.confirm }))
vi.mock("@/components/features/chat/files/authenticated-download", () => ({ AuthenticatedDownload: (p: { children: React.ReactNode }) => <a>{p.children}</a> }))
vi.mock("../attachment-preview", () => ({ ChatAttachmentPreview: (p: { notice?: string }) => <p data-testid="preview">{p.notice}</p> }))
vi.mock("../readable-document", () => ({ hasReadableView: () => false, ReadableDocument: () => null }))
vi.mock("@/components/features/artifacts-library/native-editor", () => ({
  ArtifactNativeEditor: (p: { leaveRef: MutableRefObject<(() => Promise<NativeLeaveOutcome>) | null>; onStatus: (status: NativeCraftHostStatus) => void }) => {
    m.status = p.onStatus
    useEffect(() => { p.leaveRef.current = m.leave; m.mounted(); return () => { p.leaveRef.current = null; m.unmounted() } }, []) // eslint-disable-line react-hooks/exhaustive-deps -- one opening
    return <div data-testid="native-editor" />
  },
}))

import { ChatAttachmentOpen } from "../chat-attachment-open"

const file = (filename: string) => ({ id: "att-1", chatId: "chat-1", filename, size: 10, contentType: "", createdAt: "2026-12-17T10:00:00Z", storage: "blob", path: "" })
const editing = (dirty: boolean) => ({ ready: true, phase: "saved", dirty, canEdit: true, editing: true, holder: null, holderIsMe: true, openProposals: 0, recoveredDrafts: 0 }) as NativeCraftHostStatus
const apps = (on: boolean) => () => new Response(JSON.stringify({ enabled: true, wordcraft_native: on, gridcraft_native: on, gridcraft_workbook: on, craft_files: { pdfcraft: on, cadcraft: on, figcraft: on } }))
const down = () => new Response(null, { status: 503 })

let client: QueryClient
const tree = (name: string, panel: SheetPanelValue | null, onClose: () => void) => <QueryClientProvider client={client}><SheetPanelProvider value={panel}>
  <ChatAttachmentOpen att={file(name)} workspaceId="w" agentId="a" onClose={onClose} />
</SheetPanelProvider></QueryClientProvider>

async function open(name: string, onClose = vi.fn()) {
  const view = render(tree(name, null, onClose))
  await screen.findByTestId("native-editor")
  return { onClose, panel: (value: SheetPanelValue | null) => view.rerender(tree(name, value, onClose)) }
}
const askAgain = () => act(async () => { await client.refetchQueries({ queryKey: ["documents-status", "w"] }) })

beforeEach(() => {
  client = new QueryClient()
  m.answer = apps(true)
  m.leave.mockReset().mockResolvedValue({ state: "released" })
  m.confirm.mockReset().mockResolvedValue(false)
  m.mounted.mockReset(); m.unmounted.mockReset()
})
afterEach(() => { cleanup(); client.clear() })

describe("the header of an open document on a phone", () => {
  it("leaves the room to the name and to Expand: no application badge, Share as an icon that keeps its name", async () => {
    await open("Form.pdf")
    expect(screen.getByTestId("chat-attachment-app").className).toContain("max-md:hidden")
    expect(within(screen.getByRole("button", { name: "Share as artifact" })).getByText("Share as artifact").className).toContain("max-md:sr-only")
  })
})

describe("an open document, when the server is asked again which applications are on", () => {
  it.each(["Form.pdf", "Plan.dxf", "UI.figcraft", "Brief.docx", "Budget.xlsx"])("%s keeps its editor and its unsaved work when the question fails", async name => {
    await open(name)
    act(() => m.status?.(editing(true)))
    m.answer = down
    await askAgain()
    await waitFor(() => expect(client.getQueryState(["documents-status", "w"])?.status).toBe("error"))
    expect(screen.queryByTestId("preview")).toBeNull()
    m.answer = apps(true)
    await askAgain()
    expect(screen.getByTestId("chat-attachment-craft")).toHaveAttribute("data-dirty", "true")
    expect(m.mounted).toHaveBeenCalledOnce()
    expect(m.unmounted).not.toHaveBeenCalled()
  })

  it("keeps it when the application was turned off meanwhile: the editor says so itself", async () => {
    await open("Form.pdf")
    act(() => m.status?.(editing(true)))
    m.answer = apps(false)
    await askAgain()
    expect(screen.queryByTestId("preview")).toBeNull()
    expect(m.unmounted).not.toHaveBeenCalled()
  })

  it.each([["failed", down, "PDF couldn’t be confirmed"], ["said no", apps(false), "PDF editing isn’t turned on"]] as const)("a file that is not open yet still shows its preview when the question %s", async (_, answer, notice) => {
    m.answer = answer
    render(tree("Form.pdf", null, vi.fn()))
    expect(await screen.findByTestId("preview")).toHaveTextContent(notice)
    expect(screen.queryByTestId("native-editor")).toBeNull()
  })
})

describe("a workbook open here, when the Sheet panel becomes available only later", () => {
  const panel = (): SheetPanelValue => ({ open: vi.fn(), noteChanged: vi.fn(), activePageId: null, chatId: "chat-1", mountedPageId: null, realtimeFiles: true, openFile: vi.fn() })

  it("stays with its unsaved changes, without asking", async () => {
    const view = await open("Budget.xlsx")
    act(() => m.status?.(editing(true)))
    const value = panel()
    view.panel(value)
    // The next save does not take the workbook away from the person either.
    await act(async () => m.status?.(editing(false)))
    expect(m.unmounted).not.toHaveBeenCalled()
    expect(m.leave).not.toHaveBeenCalled()
    expect(value.openFile).not.toHaveBeenCalled()
    expect(view.onClose).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    await waitFor(() => expect(view.onClose).toHaveBeenCalledOnce())
  })

  it("goes over only after the editor finished", async () => {
    let finish!: (outcome: NativeLeaveOutcome) => void
    m.leave.mockImplementation(() => new Promise(resolve => { finish = resolve }))
    const view = await open("Budget.xlsx")
    act(() => m.status?.(editing(false)))
    const value = panel()
    view.panel(value)
    expect(m.leave).toHaveBeenCalledOnce()
    expect(m.unmounted).not.toHaveBeenCalled()
    expect(value.openFile).not.toHaveBeenCalled()
    await act(async () => finish({ state: "released" }))
    expect(m.unmounted).toHaveBeenCalledOnce()
    expect(value.openFile).toHaveBeenCalledOnce()
    expect(view.onClose).toHaveBeenCalledOnce()
  })

  it.each([["is not saved", () => Promise.resolve({ state: "unsaved", reason: "local-only" } as NativeLeaveOutcome)], ["fails", () => Promise.reject(new Error("offline"))]])("stays, without a question, when finishing %s", async (_, leave) => {
    m.leave.mockImplementation(leave)
    const view = await open("Budget.xlsx")
    act(() => m.status?.(editing(false)))
    const value = panel()
    await act(async () => view.panel(value))
    expect(m.unmounted).not.toHaveBeenCalled()
    expect(m.confirm).not.toHaveBeenCalled()
    expect(value.openFile).not.toHaveBeenCalled()
    expect(screen.getByRole("button", { name: "Back to files" })).toBeEnabled()
  })

  async function moving() {
    let finish!: (outcome: NativeLeaveOutcome) => void
    m.leave.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    const view = await open("Budget.xlsx")
    act(() => m.status?.(editing(false)))
    view.panel(panel())
    expect(m.leave).toHaveBeenCalledOnce()
    return { ...view, finish: (outcome: NativeLeaveOutcome) => act(async () => finish(outcome)) }
  }

  it("does not start a second move while one is under way: it ends by the width at its end", async () => {
    const view = await moving()
    view.panel(null)
    const value = panel()
    view.panel(value)
    expect(m.leave).toHaveBeenCalledOnce()
    // What the person asks for now belongs to the one move there is.
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    expect(m.leave).toHaveBeenCalledOnce()
    await view.finish({ state: "released" })
    expect(m.leave).toHaveBeenCalledOnce()
    expect(value.openFile).not.toHaveBeenCalled()
    expect(view.onClose).toHaveBeenCalledOnce()
  })

  it("goes over once when the window is wide again at the end", async () => {
    const view = await moving()
    view.panel(null)
    const value = panel()
    view.panel(value)
    await view.finish({ state: "released" })
    expect(m.leave).toHaveBeenCalledOnce()
    expect(value.openFile).toHaveBeenCalledOnce()
    expect(view.onClose).toHaveBeenCalledOnce()
  })

  it("opens a fresh editor here when the window is narrow at the end, and can move later", async () => {
    const view = await moving()
    view.panel(null)
    await view.finish({ state: "released" })
    expect(m.unmounted).toHaveBeenCalledOnce()
    expect(m.mounted).toHaveBeenCalledTimes(2)
    expect(screen.getByTestId("native-editor")).toBeInTheDocument()
    expect(view.onClose).not.toHaveBeenCalled()
    // New work in it stays its own.
    act(() => m.status?.(editing(true)))
    view.panel(panel())
    expect(m.unmounted).toHaveBeenCalledOnce()
    view.panel(null)
    act(() => m.status?.(editing(false)))
    const value = panel()
    await act(async () => view.panel(value))
    expect(value.openFile).toHaveBeenCalledOnce()
  })

  it("keeps the same editor with its work when it could not finish and the window is narrow", async () => {
    const view = await moving()
    view.panel(null)
    await view.finish({ state: "unsaved", reason: "local-only" })
    expect(m.mounted).toHaveBeenCalledOnce()
    expect(m.unmounted).not.toHaveBeenCalled()
  })

  describe("when the editor never finishes", () => {
    afterEach(() => { vi.useRealTimers() })
    async function waited(leave: boolean) {
      const view = await moving()
      m.confirm.mockResolvedValue(leave)
      vi.useFakeTimers()
      fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
      await act(async () => { await vi.advanceTimersByTimeAsync(11_000) })
      expect(m.confirm).not.toHaveBeenCalled()
      await act(async () => { await vi.advanceTimersByTimeAsync(1_000) })
      expect(m.confirm).toHaveBeenCalledOnce()
      return view
    }

    it("lets the person leave after a while", async () => {
      const view = await waited(true)
      expect(view.onClose).toHaveBeenCalledOnce()
      await view.finish({ state: "released" })
      expect(view.onClose).toHaveBeenCalledOnce()
    })

    it("says why it stays when they don't, and asks again the next time", async () => {
      const view = await waited(false)
      expect(view.onClose).not.toHaveBeenCalled()
      expect(screen.getByTestId("chat-attachment-kept")).toHaveTextContent("Still finishing a change")
      expect(m.unmounted).not.toHaveBeenCalled()
      fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
      await act(async () => { await vi.advanceTimersByTimeAsync(12_000) })
      expect(m.confirm).toHaveBeenCalledTimes(2)
    })
  })
})
