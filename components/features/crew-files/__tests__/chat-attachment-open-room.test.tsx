import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"

const m = vi.hoisted(() => ({ full: true, asked: [] as string[] }))
vi.mock("@/lib/api-fetch", async importOriginal => ({ ...await importOriginal<typeof import("@/lib/api-fetch")>(), apiFetch: vi.fn(async (url: string, init?: { method?: string }) => {
  if (init?.method !== "POST") return new Response(JSON.stringify({ enabled: true, can_edit: false }))
  m.asked.push(/attachments\/([^/]+)\//.exec(url)![1])
  return m.full
    ? new Response(JSON.stringify({ code: "artifact_storage_busy", error: "Too many artifact uploads are in progress. Nothing was saved; keep your draft and retry shortly." }), { status: 503, headers: { "Retry-After": "5" } })
    : new Response(JSON.stringify({ page_id: "page-1", application: "wordcraft" }))
}) }))
vi.mock("@/hooks/use-documents-availability", () => ({ useDocumentsAvailability: () => ({ isLoading: false, isError: false, gridcraftWorkbook: true, wordcraftNative: true, craftFiles: {} }) }))
vi.mock("@/components/features/pages/workbook-editor-host", () => ({ editorFrameSupported: () => true }))
vi.mock("@/components/features/chat/files/authenticated-download", () => ({ AuthenticatedDownload: (p: { children: React.ReactNode }) => <a>{p.children}</a> }))
vi.mock("@/components/features/artifacts-library/native-editor", () => ({ ArtifactNativeEditor: () => <div data-testid="native-editor" /> }))
vi.mock("../readable-document", () => ({ hasReadableView: () => false, ReadableDocument: () => null }))

import { ChatAttachmentOpen } from "../chat-attachment-open"
import { forgetOpenedChatDocuments } from "@/lib/crew-files/chat-document"

const file = (id: string) => ({ id, chatId: "chat-1", filename: `${id}.docx`, size: 10, contentType: "application/octet-stream", createdAt: "2026-12-17T10:00:00Z", storage: "blob", path: "" })
const shown = (id: string, unseen = false) => <ChatAttachmentOpen unseen={unseen} att={file(id)} workspaceId="w" agentId="a" onClose={() => {}} />
const pass = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })

describe("a chat file opened when the server has no room", () => {
  beforeEach(() => { cleanup(); vi.useFakeTimers(); m.full = true; m.asked = []; forgetOpenedChatDocuments() })
  afterEach(() => { cleanup(); vi.useRealTimers() })

  it("says it will open in a moment, then opens by itself", async () => {
    render(shown("one"))
    await pass(100)
    expect(screen.getByTestId("chat-attachment-fallback")).toHaveTextContent("Several documents are opening. This one will open in a moment.")
    expect(screen.getByRole("button", { name: "Close preview" }), "it can be read meanwhile").toBeInTheDocument()
    expect(screen.queryByRole("button", { name: "Try again" })).toBeNull()
    m.full = false
    await pass(8000)
    expect(screen.getByTestId("native-editor")).toBeInTheDocument()
    expect(document.body).not.toHaveTextContent(/draft/i)
  })

  it("does not ask for it in a closed panel, and opens it once the person is back", async () => {
    const { rerender } = render(shown("one"))
    await pass(100)
    rerender(shown("one", true))
    m.full = false
    await pass(60_000)
    expect(m.asked).toHaveLength(1)
    rerender(shown("one"))
    await pass(100)
    expect(m.asked).toHaveLength(2)
    expect(screen.getByTestId("native-editor")).toBeInTheDocument()
  })

  it("offers Try again once it gave up, and that opens it", async () => {
    render(shown("one"))
    await pass(120_000)
    expect(screen.getByTestId("chat-attachment-fallback")).toHaveTextContent("Several documents are still opening — showing a preview")
    expect(document.body).not.toHaveTextContent(/draft|uploads/i)
    m.full = false
    fireEvent.click(screen.getByRole("button", { name: "Try again" }))
    await pass(100)
    expect(screen.getByTestId("native-editor")).toBeInTheDocument()
  })

  it("stops asking for a file once another one is shown, or the panel closes", async () => {
    const { rerender, unmount } = render(shown("one"))
    await pass(100)
    rerender(shown("two"))
    await pass(20_000)
    expect(m.asked.filter(f => f === "one")).toHaveLength(1)
    expect(m.asked.filter(f => f === "two").length).toBeGreaterThan(1)
    unmount()
    const before = m.asked.length
    await pass(60_000)
    expect(m.asked).toHaveLength(before)
  })
})
