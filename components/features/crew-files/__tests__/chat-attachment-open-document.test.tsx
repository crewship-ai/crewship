import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { beforeEach, describe, expect, it, vi } from "vitest"
import { noteCraftAgentCall } from "@/lib/craft-agent-activity"
import type { NativeCraftHostStatus } from "@/components/features/pages/native-craft-editor-host"

const m = vi.hoisted(() => ({ reading: false, onVersion: undefined as ((v?: string) => void) | undefined, status: undefined as ((status: NativeCraftHostStatus) => void) | undefined }))
// A reader: the server does not let this person edit the document.
vi.mock("@/lib/api-fetch", async importOriginal => ({ ...await importOriginal<typeof import("@/lib/api-fetch")>(), apiFetch: vi.fn(async () => new Response(JSON.stringify({ enabled: true, can_edit: false }))) }))
vi.mock("@/hooks/use-documents-availability", () => ({ useDocumentsAvailability: () => ({ isLoading: false, isError: false, gridcraftWorkbook: true, wordcraftNative: true, craftFiles: { cadcraft: true, figcraft: true, pdfcraft: true } }) }))
vi.mock("@/lib/crew-files/chat-document", async importOriginal => ({ ...await importOriginal<typeof import("@/lib/crew-files/chat-document")>(), openChatDocument: vi.fn(async () => ({ pageId: "page-1" })) }))
vi.mock("@/components/features/chat/files/authenticated-download", () => ({ AuthenticatedDownload: (p: { children: React.ReactNode }) => <a>{p.children}</a> }))
vi.mock("@/components/features/artifacts-library/native-editor", () => ({
  ArtifactNativeEditor: (p: { onStatus?: (status: NativeCraftHostStatus) => void }) => { m.status = p.onStatus; return <div data-testid="native-editor" /> },
}))
vi.mock("../readable-document", () => ({ hasReadableView: () => m.reading, ReadableDocument: (p: { onVersion(v?: string): void }) => { m.onVersion = p.onVersion; return null } }))

import { ChatAttachmentOpen } from "../chat-attachment-open"
import { openChatDocument } from "@/lib/crew-files/chat-document"
import { currentOpenDocument, resetOpenDocumentsForTest, withOpenDocument } from "@/components/features/chat/artifact-context/open-document"

const file = (filename: string) => ({ id: "att-1", chatId: "chat-1", filename, size: 10, contentType: "application/octet-stream", createdAt: "2026-12-17T10:00:00Z", storage: "blob", path: "" })
const status = (over: Partial<NativeCraftHostStatus>): NativeCraftHostStatus =>
  ({ ready: true, phase: "saved", dirty: false, canEdit: true, editing: false, holder: null, holderIsMe: false, openProposals: 0, recoveredDrafts: 0, ...over })

describe("a chat file opened from Files is the open document (P1b)", () => {
  beforeEach(() => { cleanup(); resetOpenDocumentsForTest(); m.status = undefined; m.reading = false })

  it.each([
    ["Form.pdf", "comment_add", "adding a comment on page 3"],
    ["Plan.dxf", "line", "drawing a line"],
    ["UI.figcraft", "text.set", "changing text"],
  ])("reserves a line for activity on just the open %s", async (name, tool, action) => {
    m.reading = true
    render(<ChatAttachmentOpen att={file(name)} workspaceId="w" agentId="a" onClose={() => {}} />)
    const line = await screen.findByRole("group", { name: "Document activity" })
    const call = { agentName: "Alex", tool, params: { page: 3 } }
    let end!: () => void
    act(() => { end = noteCraftAgentCall("other", "1", call) })
    expect(line.textContent).toBe("")
    act(() => { end(); end = noteCraftAgentCall("page-1", "2", call, "w") })
    expect(line.outerHTML).not.toContain("Alex")
    expect(line.outerHTML).not.toContain(action)
    act(() => m.onVersion?.("7"))
    expect(line.querySelector("[title]")?.textContent).toBe("Showing version 7")
    expect(line.outerHTML).not.toContain("Alex")
    act(() => m.onVersion?.(undefined))
    act(() => end())
    expect(line.textContent).toBe("")
    expect(line).toBeInTheDocument()
  })

  for (const [name, format] of [["Brief.docx", "docx"], ["Plan.DXF", "dxf"], ["UI.figcraft", "figcraft"], ["Form.pdf", "pdf"], ["Sales.xlsx", "xlsx"]] as const) {
    it(`reports ${format}: the file at once, its page, version and view once the editor shows them`, async () => {
      const { unmount } = render(<ChatAttachmentOpen att={file(name)} workspaceId="w" agentId="a" onClose={() => {}} />)
      await screen.findByTestId("native-editor")
      await waitFor(() => expect(currentOpenDocument("chat-1")).toEqual({ attachment_id: "att-1", page_id: "page-1", format, view: "viewing" }))
      act(() => m.status?.(status({ version: "4", editing: true })))
      expect(withOpenDocument("chat-1", undefined)).toEqual({ open_document: { attachment_id: "att-1", page_id: "page-1", version: 4, format, view: "editing" } })
      // Another chat never gets it; closing the document forgets it.
      expect(currentOpenDocument("chat-2")).toBeNull()
      unmount()
      expect(currentOpenDocument("chat-1")).toBeNull()
    })
  }

  it("a status not ready yet claims no version and no editing", async () => {
    render(<ChatAttachmentOpen att={file("Plan.dxf")} workspaceId="w" agentId="a" onClose={() => {}} />)
    await screen.findByTestId("native-editor")
    act(() => m.status?.(status({ ready: false, version: "9", editing: true })))
    expect(currentOpenDocument("chat-1")).toEqual({ attachment_id: "att-1", page_id: "page-1", format: "dxf", view: "viewing" })
  })

  it("a file without a Craft application, shown as a preview, is still the open document, read only", () => {
    // Too large to preview: nothing is fetched, the file is still reported.
    render(<ChatAttachmentOpen att={{ ...file("notes.txt"), size: 1 << 30 }} workspaceId="w" agentId="a" onClose={() => {}} />)
    expect(currentOpenDocument("chat-1")).toEqual({ attachment_id: "att-1", view: "viewing" })
  })

  it.each(["Brief.docx", "Sales.xlsx"])("shows %s as a preview at once in a browser that can't run its editor, and makes no document", async name => {
    const kept = Object.getOwnPropertyDescriptor(HTMLIFrameElement.prototype, "credentialless")!
    delete (HTMLIFrameElement.prototype as { credentialless?: unknown }).credentialless
    vi.mocked(openChatDocument).mockClear()
    try {
      const onExpandedChange = vi.fn()
      // Too large to preview, so nothing of the file is fetched here.
      render(<ChatAttachmentOpen att={{ ...file(name), size: 1 << 30 }} workspaceId="w" agentId="a" onClose={() => {}} expanded onExpandedChange={onExpandedChange} />)
      expect(screen.getByText(/opens in Chrome or Edge on a computer — showing a preview you can download/)).toBeInTheDocument()
      expect(screen.queryByTestId("native-editor")).toBeNull()
      await act(async () => {})
      expect(openChatDocument).not.toHaveBeenCalled()
      // A phone opens it over the whole screen, so the preview has the way back to the chat.
      fireEvent.click(screen.getByRole("button", { name: "Show chat alongside" }))
      expect(onExpandedChange).toHaveBeenCalledWith(false)
    } finally { Object.defineProperty(HTMLIFrameElement.prototype, "credentialless", kept) }
  })
})
