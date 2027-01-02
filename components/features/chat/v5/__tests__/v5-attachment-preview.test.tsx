import { afterEach, describe, expect, it, vi } from "vitest"
import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import type { ChatTurn } from "@/hooks/use-chat"

const api = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api.fetch }))
const pdf = vi.hoisted(() => ({ getDocument: vi.fn(), getPage: vi.fn(), worker: { workerSrc: "" } }))
vi.mock("pdfjs-dist", () => ({ GlobalWorkerOptions: pdf.worker, getDocument: pdf.getDocument }))

import { findAttachmentTarget, V5AttachmentPreview } from "../panel/attachment-preview"

const at = new Date("2026-12-03T10:00:00Z")
const userTurn = (attachments: unknown[]): ChatTurn => ({ id: "u1", role: "user", parts: [], timestamp: at, metadata: { attachments } } as unknown as ChatTurn)
const saved = { id: "att1", filename: "Loan book.pdf", content_type: "application/pdf", size_bytes: 10, path: "attachments/x/Loan book.pdf", preview_url: "/api/v1/chats/c1/attachments/att1/preview" }

afterEach(() => { cleanup(); api.fetch.mockReset() })

describe("V15 · an attachment opens in the panel", () => {
  it("finds the saved attachment behind a tile, with the workspace on the permission-checked route", () => {
    const target = findAttachmentTarget([userTurn([saved])], saved.path, "ws")
    expect(target).toEqual({ path: saved.path, name: "Loan book.pdf", contentType: "application/pdf", src: expect.stringContaining("/api/v1/chats/c1/attachments/att1/preview") })
    expect(target?.src).toContain("workspace_id=ws")
    expect(findAttachmentTarget([userTurn([saved])], "attachments/other.pdf", "ws")).toBeNull()
  })

  it("routes direct-chat PDFs to the same attachment as Files and keeps other chats on preview", () => {
    const turns = [userTurn([saved])]
    expect(findAttachmentTarget(turns, saved.path, "ws", "c1")?.craft).toMatchObject({
      id: "att1", chatId: "c1", filename: saved.filename, size: 10,
    })
    expect(findAttachmentTarget(turns, saved.path, "ws")?.craft).toBeUndefined()
    expect(findAttachmentTarget([userTurn([{ ...saved, filename: "image.png" }])], saved.path, "ws", "c1")?.craft).toBeUndefined()
  })

  it("shows an image inline, offers Download, and closes", async () => {
    const createObjectURL = vi.fn(() => "blob:x")
    Object.assign(URL, { createObjectURL, revokeObjectURL: vi.fn() })
    api.fetch.mockResolvedValue(new Response(new Blob(["x"], { type: "image/png" }), { status: 200 }))
    const onClose = vi.fn()
    render(<V5AttachmentPreview target={{ path: "a/p.png", name: "p.png", contentType: "image/png", src: "/api/v1/p" }} onClose={onClose} />)
    expect(await screen.findByRole("img", { name: "p.png" })).toBeTruthy()
    expect(screen.getByRole("link", { name: /Download/ }).getAttribute("download")).toBe("p.png")
    fireEvent.click(screen.getByRole("button", { name: "Close preview" }))
    expect(onClose).toHaveBeenCalled()
  })

  it("does not download a file it cannot preview until Download is pressed", async () => {
    const createObjectURL = vi.fn(() => "blob:z")
    Object.assign(URL, { createObjectURL, revokeObjectURL: vi.fn() })
    api.fetch.mockResolvedValue(new Response(new Blob(["PK"], { type: "application/zip" }), { status: 200 }))
    render(<V5AttachmentPreview target={{ path: "a/big.zip", name: "big.zip", contentType: "application/zip", src: "/api/v1/z" }} onClose={vi.fn()} />)
    expect(screen.getByText(/No preview for this file type/)).toBeTruthy()
    expect(api.fetch).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole("button", { name: /Download/ }))
    await vi.waitFor(() => expect(createObjectURL).toHaveBeenCalled())
    expect(api.fetch).toHaveBeenCalledWith("/api/v1/z")
  })

  it("draws a PDF with pdf.js, never in a frame the CSP blocks (live on dev3: a broken page icon)", async () => {
    Object.assign(URL, { createObjectURL: vi.fn(() => "blob:pdf"), revokeObjectURL: vi.fn() })
    pdf.getPage.mockResolvedValue({ getViewport: ({ scale }: { scale: number }) => ({ width: 300 * scale, height: 400 * scale }), render: () => ({ promise: Promise.resolve(), cancel: vi.fn() }) })
    pdf.getDocument.mockReturnValue({ promise: Promise.resolve({ numPages: 2, getPage: pdf.getPage }), destroy: vi.fn() })
    const bytes = new Uint8Array([37, 80, 68, 70, 45, 49, 46, 55])
    api.fetch.mockResolvedValue(new Response(new Blob([bytes], { type: "application/pdf" }), { status: 200 }))
    const { container } = render(<V5AttachmentPreview target={{ path: "a/p.pdf", name: "p.pdf", contentType: "application/pdf", src: "/api/v1/p" }} onClose={vi.fn()} />)
    await vi.waitFor(() => expect(pdf.getDocument).toHaveBeenCalled())
    expect(Array.from(pdf.getDocument.mock.calls[0][0].data as Uint8Array)).toEqual(Array.from(bytes))
    expect(container.querySelector("iframe")).toBeNull()
    expect(screen.getByRole("button", { name: /Download/ })).toBeTruthy()
  })

  it("applies the Files preview limit to PDFs and still offers download", async () => {
    const cancel = vi.fn()
    api.fetch.mockResolvedValue(new Response(new ReadableStream({ cancel }), {
      headers: { "content-type": "application/pdf", "content-length": String(21 * 1024 * 1024) },
    }))
    render(<V5AttachmentPreview target={{ path: "a/p.pdf", name: "p.pdf", contentType: "application/pdf", src: "/api/v1/p" }} onClose={vi.fn()} />)
    expect(await screen.findByText(/exceeds the 20 MiB preview limit/)).toBeTruthy()
    expect(screen.getByRole("button", { name: /Download/ })).toBeTruthy()
    expect(cancel).toHaveBeenCalledOnce()
  })

  it("says plainly when the file can't be read", async () => {
    api.fetch.mockResolvedValue(new Response("{}", { status: 403 }))
    render(<V5AttachmentPreview target={{ path: "a/p.pdf", name: "p.pdf", contentType: "application/pdf", src: "/api/v1/p" }} onClose={vi.fn()} />)
    expect((await screen.findByRole("alert")).textContent).toContain("Could not load file (403).")
  })
})
