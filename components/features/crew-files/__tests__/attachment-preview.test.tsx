import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { strToU8, zipSync } from "fflate"

const api = vi.hoisted(() => ({ fetch: vi.fn(), human: "first" }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: api.human } } }) }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api.fetch, broadcastSessionExpired: vi.fn() }))
vi.mock("@/components/features/chat/artifact/xlsx-preview", () => ({ XlsxPreview: ({ path, bytes }: { path: string; bytes: Uint8Array }) => <div data-testid="xlsx-preview">{path}:{bytes.byteLength}</div> }))
vi.mock("@/components/features/chat/artifact/table-preview", () => ({ TablePreview: ({ path }: { path: string }) => <div data-testid="table-preview">{path}</div> }))
vi.mock("@/components/features/chat/files/file-preview", () => ({ FilePreview: ({ name }: { name: string }) => <div data-testid="file-preview">{name}</div> }))

import { ChatAttachmentPreview, attachmentPreviewKind, openAttachmentAsSheet } from "../attachment-preview"
import type { ChatAttachment } from "@/lib/crew-files/origins"

const att = (filename: string, extra: Partial<ChatAttachment> = {}): ChatAttachment =>
  ({ id: "at1", chatId: "chat1", filename, size: 100, contentType: "", createdAt: "", storage: "blob", path: "", ...extra })
const bytes = (data: Uint8Array | string) => Promise.resolve(new Response(typeof data === "string" ? data : new Blob([new Uint8Array(data)])))
const W = 'xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"'
const docx = zipSync({ "word/document.xml": strToU8(`<w:document ${W}><w:body>
  <w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>Strategy</w:t></w:r></w:p>
  <w:p><w:r><w:t>Buy low,</w:t></w:r><w:r><w:t xml:space="preserve"> sell high.</w:t></w:r></w:p>
  <w:tbl><w:tr><w:tc><w:p><w:r><w:t>A1</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:t>B1</w:t></w:r></w:p></w:tc></w:tr></w:tbl>
</w:body></w:document>`) })
const show = (a: ChatAttachment, extra: Record<string, unknown> = {}) =>
  render(<ChatAttachmentPreview att={a} workspaceId="ws" agentId="a1" onClose={vi.fn()} {...extra} />)
const created = () => api.fetch.mock.calls.some(([u, init]) => String(u).includes("/document") || (init as RequestInit | undefined)?.method === "POST")

beforeEach(() => { api.human = "first"; api.fetch.mockReset() })

describe("a chat attachment's preview", () => {
  it("announces loading but waits 400 ms before showing it", () => {
    vi.useFakeTimers()
    try {
      api.fetch.mockReturnValue(new Promise(() => {}))
      show(att("a.txt"))
      act(() => vi.advanceTimersByTime(399))
      expect(screen.getByText("Loading…")).toHaveClass("sr-only")
      act(() => vi.advanceTimersByTime(1))
      expect(screen.getByText("Loading…")).not.toHaveClass("sr-only")
    } finally { vi.useRealTimers() }
  })

  it("knows which viewer each file takes", () => {
    expect(["a.xlsx", "a.XLSM", "a.csv", "a.docx", "a.pdf", "a.png", "a.md", "a.zip"].map(attachmentPreviewKind))
      .toEqual(["workbook", "workbook", "table", "word", "binary", "binary", "text", "none"])
  })

  it("shows a workbook in the workbook viewer, read from the chat's attachment route, and creates nothing", async () => {
    api.fetch.mockImplementation(() => bytes(new Uint8Array([1, 2, 3])))
    show(att("Agent_1_strats.xlsx"))
    expect(await screen.findByTestId("xlsx-preview")).toHaveTextContent("Agent_1_strats.xlsx:3")
    expect(api.fetch).toHaveBeenCalledWith("/api/v1/agents/a1/chats/chat1/attachments/at1?workspace_id=ws", expect.anything())
    expect(created()).toBe(false)
    // Without the explicit action there is no way to make one from here.
    expect(screen.queryByRole("button", { name: /Open as Sheet in Artifacts/ })).toBeNull()
  })

  it("makes the Sheet only when Open as Sheet in Artifacts is pressed, and says why not", async () => {
    api.fetch.mockImplementation(() => bytes(new Uint8Array([1])))
    const onOpenAsArtifact = vi.fn().mockResolvedValue("The person who shared this file has not opened it yet.")
    show(att("Book.xlsx"), { onOpenAsArtifact })
    await screen.findByTestId("xlsx-preview")
    expect(onOpenAsArtifact).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole("button", { name: /Open as Sheet in Artifacts/ }))
    expect(onOpenAsArtifact).toHaveBeenCalledWith(expect.objectContaining({ id: "at1" }))
    expect(await screen.findByRole("alert")).toHaveTextContent("has not opened it yet")
  })

  it("offers no Sheet for a file that isn't a workbook", async () => {
    api.fetch.mockImplementation(() => bytes("a,b"))
    show(att("rates.csv"), { onOpenAsArtifact: vi.fn() })
    expect(await screen.findByTestId("table-preview")).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: /Open as Sheet in Artifacts/ })).toBeNull()
  })

  it("shows a Word document's text", async () => {
    api.fetch.mockImplementation(() => bytes(docx))
    show(att("plan.docx"))
    expect(await screen.findByRole("heading", { name: "Strategy" })).toBeInTheDocument()
    expect(screen.getByText("Buy low, sell high.")).toBeInTheDocument()
    expect(screen.getByRole("cell", { name: "B1" })).toBeInTheDocument()
  })

  it("previews a PDF with the file viewer and text as text", async () => {
    api.fetch.mockImplementation(() => bytes("%PDF-1.4"))
    const { unmount } = show(att("r.pdf"))
    expect(await screen.findByTestId("file-preview")).toHaveTextContent("r.pdf")
    unmount()
    api.fetch.mockImplementation(() => bytes("# hello"))
    show(att("n.md"))
    expect(await screen.findByText("# hello")).toBeInTheDocument()
  })

  it("says so when the file can't be read, and doesn't fetch what it can't show", async () => {
    api.fetch.mockImplementation(() => Promise.resolve(new Response("", { status: 404 })))
    const { unmount } = show(att("gone.xlsx"))
    expect(await screen.findByRole("alert")).toHaveTextContent("no longer there")
    unmount(); api.fetch.mockReset()
    show(att("a.zip"))
    expect(screen.getByText(/No preview for this file type/)).toBeInTheDocument()
    show(att("huge.pdf", { size: 200 * 1024 * 1024 }))
    expect(screen.getByText(/too large to preview/)).toBeInTheDocument()
    await waitFor(() => expect(api.fetch).not.toHaveBeenCalled())
  })

  it("Open as Sheet opens the crew's document it makes", async () => {
    api.fetch.mockImplementation(() => Promise.resolve(new Response(JSON.stringify({ page_id: "p1" }), { status: 201 })))
    const navigate = vi.fn()
    expect(await openAttachmentAsSheet("ws", "c1", att("B.xlsx"), navigate)).toBeNull()
    expect(api.fetch).toHaveBeenCalledWith("/api/v1/crews/c1/shared-files/at1/document?workspace_id=ws", { method: "POST" })
    expect(navigate).toHaveBeenCalledWith(expect.stringContaining("p1"))
  })
})

it("removes the previous reader's bytes immediately on identity change", async () => {
  api.fetch.mockImplementationOnce(() => bytes("first reader only")).mockReturnValue(new Promise(() => {}))
  const attachment = att("note.txt")
  const { rerender } = show(attachment)
  expect(await screen.findByText("first reader only")).toBeTruthy()
  api.human = "second"
  rerender(<ChatAttachmentPreview att={attachment} workspaceId="ws" agentId="a1" onClose={vi.fn()} />)
  expect(screen.queryByText("first reader only")).toBeNull()
  expect(api.fetch).toHaveBeenCalledTimes(2)
})
