import { render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import type { ChatTurn, TurnPart } from "@/hooks/use-chat"

const api = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", async (orig) => ({ ...(await orig<typeof import("@/lib/api-fetch")>()), apiFetch: api.fetch }))
vi.mock("@/components/ai-elements/message", () => ({ MessageResponse: ({ children }: { children: string }) => <div>{children}</div> }))
vi.mock("../../messages/message-sheets", () => ({ MessageSheets: () => null }))
const pdfThumb = vi.hoisted(() => ({ render: vi.fn() }))
vi.mock("../thread/v5-pdf-thumb", () => ({ renderPdfThumbnail: pdfThumb.render }))

import { V5Turn } from "../thread/v5-turn"
import { composeMessageWithAttachments } from "@/lib/attachment-message"

const at = new Date("2026-12-02T10:00:00Z")
const base = { isLast: true, agentId: "a1", agentName: "Ledger", chatId: "c1", workspaceId: "w1", executionProfile: "trusted" as const, onCopy: async () => true }
const PNG = "attachments/c1/att_1/screen.png"
const XLSX = "attachments/c1/att_2/Loan book.xlsx"
const content = composeMessageWithAttachments("Check these", [{ name: "screen.png", status: "ready", path: PNG }, { name: "Loan book.xlsx", status: "ready", path: XLSX }])
const record = [
  { id: "att_1", filename: "screen.png", content_type: "image/png", size_bytes: 1_234, path: PNG, preview_url: "/api/v1/agents/a1/chats/c1/attachments/att_1" },
  { id: "att_2", filename: "Loan book.xlsx", content_type: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", size_bytes: 2_400_000, path: XLSX, preview_url: "/api/v1/agents/a1/chats/c1/attachments/att_2" },
]
const user = (metadata?: Record<string, unknown>): ChatTurn =>
  ({ id: "u1", role: "user", parts: [{ id: "p", type: "text", content, timestamp: at } as TurnPart], timestamp: at, metadata } as ChatTurn)

beforeEach(() => {
  api.fetch.mockReset()
  pdfThumb.render.mockReset()
  URL.createObjectURL = vi.fn(() => "blob:preview-1")
  URL.revokeObjectURL = vi.fn()
})
afterEach(() => vi.restoreAllMocks())

describe("V15 PDF first-page thumbnails", () => {
  const PDF = "attachments/c1/att_3/Board pack.pdf"
  const pdfTurn = () => ({ id: "u2", role: "user", timestamp: at, isStreaming: false,
    parts: [{ id: "p", type: "text", content: composeMessageWithAttachments("Read this", [{ name: "Board pack.pdf", status: "ready", path: PDF }]), timestamp: at } as TurnPart],
    metadata: { attachments: [{ id: "att_3", filename: "Board pack.pdf", content_type: "application/pdf", size_bytes: 2_400_000, path: PDF, preview_url: "/api/v1/agents/a1/chats/c1/attachments/att_3" }] } } as ChatTurn)

  // The tile comes into view at once (happy-dom's observer never reports).
  const inView = () => vi.stubGlobal("IntersectionObserver", class {
    constructor(private readonly cb: IntersectionObserverCallback) {}
    observe() { this.cb([{ isIntersecting: true } as IntersectionObserverEntry], this as unknown as IntersectionObserver) }
    disconnect() {}
  })
  afterEach(() => vi.unstubAllGlobals())

  it("draws page 1 from the authorised bytes once the tile is near the screen", async () => {
    inView()
    api.fetch.mockResolvedValue(new Response(new Blob(["%PDF-1.4"], { type: "application/pdf" }), { status: 200 }))
    pdfThumb.render.mockResolvedValue(new Blob(["png"], { type: "image/png" }))
    render(<V5Turn {...base} turn={pdfTurn()} />)
    const thumb = await screen.findByTestId("v5-attachment-pdf-thumb")
    expect(thumb).toHaveAttribute("alt", "First page of Board pack.pdf")
    expect(thumb).toHaveAttribute("src", "blob:preview-1")
    expect(screen.getByText("PDF · 2.4 MB")).toBeInTheDocument()
    expect(api.fetch.mock.calls[0][0]).toBe("/api/v1/agents/a1/chats/c1/attachments/att_3?workspace_id=w1")
    expect(pdfThumb.render.mock.calls[0][1]).toBe(120)
  })

  it("a PDF that can't be drawn keeps the tile", async () => {
    inView()
    api.fetch.mockResolvedValue(new Response(new Blob(["junk"]), { status: 200 }))
    pdfThumb.render.mockResolvedValue(null)
    render(<V5Turn {...base} turn={pdfTurn()} />)
    await waitFor(() => expect(pdfThumb.render).toHaveBeenCalled())
    expect(screen.queryByTestId("v5-attachment-pdf-thumb")).toBeNull()
    expect(screen.getByText("Board pack.pdf")).toBeInTheDocument()
  })

  it("reads nothing while the tile is off screen", () => {
    const observe = vi.fn()
    vi.stubGlobal("IntersectionObserver", class { observe = observe; disconnect() {} })
    render(<V5Turn {...base} turn={pdfTurn()} />)
    expect(observe).toHaveBeenCalled()
    expect(api.fetch).not.toHaveBeenCalled()
    vi.unstubAllGlobals()
  })
})

describe("V15 attachments on a reloaded message", () => {
  it("shows each file with name, type and the recorded size, and loads the image preview through the authorised route", async () => {
    api.fetch.mockResolvedValue(new Response(new Blob([new Uint8Array([137, 80])], { type: "image/png" }), { status: 200 }))
    render(<V5Turn {...base} turn={user({ attachments: record })} />)
    expect(screen.getByText("XLSX · 2.4 MB")).toBeInTheDocument()
    const preview = await screen.findByTestId("v5-attachment-preview")
    expect(preview).toHaveAttribute("src", "blob:preview-1")
    expect(preview).toHaveAttribute("alt", "screen.png")
    // Only the image is read, through apiFetch (session headers), never as a raw URL in <img>.
    expect(api.fetch).toHaveBeenCalledTimes(1)
    expect(api.fetch.mock.calls[0][0]).toBe("/api/v1/agents/a1/chats/c1/attachments/att_1?workspace_id=w1")
    expect(document.querySelector('img[src^="/api/"]')).toBeNull()
  })

  it("while the preview loads, or when it can't be read, the tile with name, type and size stays", async () => {
    api.fetch.mockResolvedValue(new Response("not found", { status: 404 }))
    render(<V5Turn {...base} turn={user({ attachments: record })} />)
    expect(screen.getByText("PNG · 1 KB")).toBeInTheDocument()
    await waitFor(() => expect(api.fetch).toHaveBeenCalled())
    expect(screen.queryByTestId("v5-attachment-preview")).toBeNull()
    expect(screen.getByText("screen.png")).toBeInTheDocument()
  })

  it("a non-image answer never becomes a preview", async () => {
    api.fetch.mockResolvedValue(new Response("<html>", { status: 200, headers: { "Content-Type": "text/html" } }))
    render(<V5Turn {...base} turn={user({ attachments: record })} />)
    await waitFor(() => expect(api.fetch).toHaveBeenCalled())
    expect(screen.queryByTestId("v5-attachment-preview")).toBeNull()
    expect(URL.createObjectURL).not.toHaveBeenCalled()
  })

  it("a classic message without the record shows the names from its text and reads nothing", () => {
    render(<V5Turn {...base} turn={user()} />)
    expect(screen.getByText("screen.png")).toBeInTheDocument()
    expect(screen.getByText("XLSX")).toBeInTheDocument()
    expect(api.fetch).not.toHaveBeenCalled()
  })

  it("ignores a malformed record and one whose preview is not an API route", () => {
    render(<V5Turn {...base} turn={user({ attachments: [{ id: "x", preview_url: "https://evil.example/x.png", path: PNG, content_type: "image/png" }, "junk"] })} />)
    expect(screen.getByText("PNG")).toBeInTheDocument()
    expect(api.fetch).not.toHaveBeenCalled()
  })
})
