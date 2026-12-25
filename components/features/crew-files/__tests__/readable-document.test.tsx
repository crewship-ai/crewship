import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { beforeEach, describe, expect, it, onTestFinished, vi } from "vitest"

const m = vi.hoisted(() => ({
  fetch: vi.fn<(url: string) => Promise<Response>>(),
  human: "first",
  application: "cadcraft",
  delay: false,
  finish: undefined as (() => void) | undefined,
  failed: undefined as (() => void) | undefined,
}))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: m.human } } }) }))
vi.mock("@/lib/api-fetch", async importOriginal => ({ ...await importOriginal<typeof import("@/lib/api-fetch")>(), apiFetch: (url: string) => m.fetch(url) }))
vi.mock("@/hooks/use-documents-availability", () => ({ useDocumentsAvailability: () => ({ isLoading: false, isError: false, gridcraftWorkbook: true, wordcraftNative: true, craftFiles: { cadcraft: true, figcraft: true, pdfcraft: true, deckcraft: true } }) }))
vi.mock("@/lib/crew-files/chat-document", async importOriginal => ({ ...await importOriginal<typeof import("@/lib/crew-files/chat-document")>(), openChatDocument: vi.fn(async () => ({ pageId: "page-1" })) }))
vi.mock("@/hooks/use-pages", () => ({ usePage: () => m.application === "pending" ? { page: null, loading: true, notFound: false } : ({ page: { id: "page-1", name: "Site plan", nativeCraftApplication: m.application }, loading: false, notFound: false }) }))
vi.mock("@/components/features/chat/files/authenticated-download", () => ({ AuthenticatedDownload: (p: { children: React.ReactNode }) => <a>{p.children}</a> }))
vi.mock("@/components/features/artifacts-library/native-editor", () => ({ ArtifactNativeEditor: () => <div data-testid="native-editor" /> }))
vi.mock("@/components/features/chat/files/pdf-canvas", () => ({ PdfCanvas: (p: { bytes: Uint8Array; onFailed?: () => void; onRendered?: () => void }) => {
  m.failed = p.onFailed
  m.finish = p.onRendered
  if (!m.delay) queueMicrotask(() => p.onRendered?.())
  return <div data-testid="pdf">{new TextDecoder().decode(p.bytes)}</div> } }))

import { ChatAttachmentOpen, ChatPageDocument } from "../chat-attachment-open"
import { FIRST_VIEW_MS, ReadableDocument } from "../readable-document"
import { publishAgentVersion } from "@/lib/mooring/native-agent-version"
import { currentOpenDocument, resetOpenDocumentsForTest } from "@/components/features/chat/artifact-context/open-document"

const digest = (n: number) => String(n).repeat(64)
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status })
/** A server with one version of a document; its PDF says which. */
const serve = (version: number, more: object = {}) => m.fetch.mockImplementation(async url => {
  const pdf = new URL(url, "http://x").searchParams.get("pdf")
  if (pdf) return pdf === digest(version) ? new Response(`version ${version}`) : json({}, 404)
  return json({ state: "ready", version: String(version), pdf: digest(version), ...more })
})
const wrap = (node: React.ReactNode) => render(<QueryClientProvider client={new QueryClient()}>{node}</QueryClientProvider>)
const file = (filename: string) => ({ id: "att-1", chatId: "chat-1", filename, size: 10, contentType: "", createdAt: "2026-12-17T10:00:00Z", storage: "blob", path: "" })
const openFile = (filename: string) => wrap(<ChatAttachmentOpen att={file(filename)} workspaceId="w" agentId="a" onClose={() => {}} />)
const openPage = (application: string, onClose = vi.fn()) => { m.application = application; wrap(<ChatPageDocument pageId="page-1" chatId="chat-1" workspaceId="w" agentId="a" onClose={onClose} />); return onClose }

beforeEach(() => { m.human = "first"; m.delay = false; m.fetch.mockReset(); m.failed = undefined; resetOpenDocumentsForTest() })

describe("a PDF, a drawing or a design beside the chat", () => {
  it("allows closing a document immediately without flashing the opening label", () => {
    const close = openPage("pending")
    expect(screen.getByText("Opening…")).toHaveClass("sr-only")
    fireEvent.click(screen.getByRole("button", { name: "Close document" }))
    expect(close).toHaveBeenCalledOnce()
  })

  for (const [what, open] of [["a chat file", () => openFile("Form.pdf")], ["the agent's document", () => openPage("pdfcraft")]] as const) {
    it(`shows ${what} to read first and opens the editor on Edit`, async () => {
      serve(3)
      open()
      expect(await screen.findByTestId("pdf")).toHaveTextContent("version 3")
      expect(screen.queryByTestId("native-editor")).toBeNull()
      await waitFor(() => expect(currentOpenDocument("chat-1")).toMatchObject({ page_id: "page-1", version: 3, view: "viewing" }))
      // Only the view was asked for: no session and no edit lease.
      expect(m.fetch.mock.calls.every(([url]) => url.startsWith("/api/v1/pages/%40page-1/craft/view?"))).toBe(true)
      fireEvent.click(screen.getByRole("button", { name: "Edit" }))
      expect(screen.getByTestId("native-editor")).toBeInTheDocument()
      expect(screen.queryByTestId("pdf")).toBeNull()
      expect(screen.queryByRole("button", { name: "Edit" })).toBeNull()
    })
  }

  it("says what the picture of a drawing leaves out", async () => {
    serve(1, { missing: { image: 2 }, unchecked_dimensions: 4 })
    openPage("cadcraft")
    await screen.findByTestId("pdf")
    expect(screen.getByText(/have the dimensions confirmed.*inserted pictures \(2\).*checked: 4/)).toBeInTheDocument()
  })

  it("shows a design as its picture", async () => {
    m.fetch.mockResolvedValue(json({ state: "ready", kind: "fig", version: "2", body: { media_type: "image/jpeg", content: "AAAA" } }))
    openPage("figcraft")
    expect(await screen.findByRole("img", { name: "Site plan" })).toHaveAttribute("src", "data:image/jpeg;base64,AAAA")
    expect(m.fetch.mock.calls[0][0]).toMatch(/^\/api\/v1\/pages\/%40page-1\/preview\?/)
  })

  it.each([401, 403, 404])("drops the whole presentation when a later slide returns %i", async status => {
    vi.stubGlobal("IntersectionObserver", undefined)
    onTestFinished(() => { vi.unstubAllGlobals() })
    let refuse!: (response: Response) => void
    const second = new Promise<Response>(resolve => { refuse = resolve })
    m.fetch.mockImplementation(async url => url.includes("slide=2") ? second
      : json({ state: "ready", kind: "presentation", version: "4", body: { media_type: "image/jpeg", content: "AAAA", slides: 2 } }))
    openPage("deckcraft")
    await screen.findByRole("img", { name: "Site plan, slide 1" })
    refuse(json({}, status))
    await waitFor(() => expect(screen.queryByTestId("readable-document")).toBeNull())
    expect(screen.getByTestId("native-editor")).toBeInTheDocument()
  })

  it("shows a presentation as all its slides, one under another", async () => {
    // The test DOM never reports a crossing, so every slide counts as near the screen, but only once it is observed.
    const observed: Element[] = []
    vi.stubGlobal("IntersectionObserver", class {
      constructor(private readonly crossed: (entries: { isIntersecting: boolean }[]) => void) {}
      observe(target: Element) { observed.push(target); this.crossed([{ isIntersecting: true }]) }
      disconnect() {}
    })
    onTestFinished(() => { vi.unstubAllGlobals() })
    const letters = "ABC"
    const slide = (url: string) => Number(new URL(url, "http://x").searchParams.get("slide"))
    const body = (n: number) => ({ media_type: "image/jpeg", content: letters[n - 1].repeat(4), slides: 3, hidden: 2, more: 0 })
    let asked = 0
    m.fetch.mockImplementation(async url => slide(url) === 3 && asked++ === 0 ? json({ state: "pending", kind: "presentation", version: "4", retry_after_ms: 1000 })
      : json({ state: "ready", kind: "presentation", version: "4", body: body(slide(url)) }))
    openPage("deckcraft")
    expect(await screen.findByRole("img", { name: "Site plan, slide 1" })).toHaveAttribute("src", "data:image/jpeg;base64,AAAA")
    expect(await screen.findByRole("img", { name: "Site plan, slide 2" })).toHaveAttribute("src", "data:image/jpeg;base64,BBBB")
    expect(await screen.findByRole("img", { name: "Site plan, slide 3" }, { timeout: 4000 })).toHaveAttribute("src", "data:image/jpeg;base64,CCCC")
    expect(observed).toHaveLength(2)
    expect(screen.getByText("2 hidden slides are not shown here.")).toBeInTheDocument()
    expect(m.fetch.mock.calls.every(([url]) => /^\/api\/v1\/pages\/%40page-1\/preview\?.*slide=[123]$/.test(url))).toBe(true)
    fireEvent.click(screen.getByRole("button", { name: "Edit" }))
    expect(screen.getByTestId("native-editor")).toBeInTheDocument()
  })

  it("opens a presentation the server doesn't draw in the editor", async () => {
    m.fetch.mockResolvedValue(json({ state: "unsupported", kind: "presentation", version: "" }))
    openPage("deckcraft")
    expect(await screen.findByTestId("native-editor")).toBeInTheDocument()
  })

  it("clears the drawing and version on missing PDF bytes while it rechecks metadata", async () => {
    serve(1)
    openPage("cadcraft")
    await screen.findByTestId("pdf")
    await waitFor(() => expect(currentOpenDocument("chat-1")?.version).toBe(1))
    let resume!: (answer: Response) => void
    const metadata = new Promise<Response>(resolve => { resume = resolve })
    m.fetch.mockClear()
    m.fetch.mockResolvedValueOnce(json({ state: "ready", version: "2", pdf: digest(2) }))
      .mockResolvedValueOnce(json({}, 404)).mockReturnValueOnce(metadata)
    act(() => publishAgentVersion({ pageId: "page-1", version: "2" }))
    await waitFor(() => expect(screen.queryByTestId("pdf")).toBeNull())
    expect(currentOpenDocument("chat-1")?.version).toBeUndefined()
    expect(screen.getByText("Preparing the document…")).toHaveAttribute("aria-busy", "true")
    expect(m.fetch).toHaveBeenCalledTimes(3)
    expect(m.fetch.mock.calls[1][0]).toContain("pdf=" + digest(2))
    expect(m.fetch.mock.calls[2][0]).not.toContain("pdf=")
    serve(3)
    resume(json({ state: "ready", version: "3", pdf: digest(3) }))
    expect(await screen.findByTestId("pdf")).toHaveTextContent("version 3")
  })

  it("follows a version the agent saves and keeps the earlier one until it is ready", async () => {
    serve(1)
    openPage("cadcraft")
    await screen.findByTestId("pdf")
    m.fetch.mockResolvedValue(json({ state: "pending", version: "2", retry_after_ms: 1000 }))
    act(() => publishAgentVersion({ pageId: "page-1", version: "2" }))
    const notice = await screen.findByText(/newer version is being prepared/)
    expect(notice).toHaveClass("sr-only")
    await waitFor(() => expect(notice).not.toHaveClass("sr-only"))
    expect(screen.getByTestId("pdf")).toHaveTextContent("version 1")
    serve(2)
    await waitFor(() => expect(screen.getByTestId("pdf")).toHaveTextContent("version 2"), { timeout: 4000 })
    expect(screen.queryByText(/newer version is being prepared/)).toBeNull()
    expect(screen.queryByTestId("native-editor")).toBeNull()
  })

  it("reports the painted version to chat while the new PDF is rendering", async () => {
    serve(1)
    openPage("cadcraft")
    await waitFor(() => expect(currentOpenDocument("chat-1")?.version).toBe(1))
    m.delay = true
    serve(2)
    act(() => publishAgentVersion({ pageId: "page-1", version: "2" }))
    await waitFor(() => expect(screen.getByTestId("pdf")).toHaveTextContent("version 2"))
    expect(currentOpenDocument("chat-1")?.version).toBe(1)
    expect(screen.getByTestId("readable-document")).toHaveAttribute("data-version", "1")
    act(() => m.finish?.())
    await waitFor(() => expect(currentOpenDocument("chat-1")?.version).toBe(2))
  })

  it("accepts a new version with the same PDF without waiting for another draw", async () => {
    serve(1)
    openPage("pdfcraft")
    await waitFor(() => expect(currentOpenDocument("chat-1")?.version).toBe(1))
    m.delay = true
    serve(2, { pdf: digest(1) })
    act(() => publishAgentVersion({ pageId: "page-1", version: "2" }))
    await waitFor(() => expect(currentOpenDocument("chat-1")?.version).toBe(2))
    expect(m.fetch.mock.calls.filter(([url]) => url.includes("pdf="))).toHaveLength(1)
  })

  it("keeps what it shows through a failed request, and gives way when access ends", async () => {
    serve(1)
    openPage("pdfcraft")
    await screen.findByTestId("pdf")
    m.fetch.mockResolvedValue(json({}, 500))
    await act(async () => { publishAgentVersion({ pageId: "page-1", version: "2" }) })
    expect(screen.getByTestId("pdf")).toHaveTextContent("version 1")
    const retry = await screen.findByText(/We couldn’t check for updates. Retrying/)
    expect(retry).toBeVisible()
    const versions = screen.getAllByText(/Showing version 1/, { selector: ":not(.sr-only)" })
    expect(versions).toHaveLength(1)
    expect(versions[0]).toBeVisible()
    expect(retry).not.toHaveTextContent(/version/i)
    m.fetch.mockResolvedValue(json({}, 404))
    await act(async () => { publishAgentVersion({ pageId: "page-1", version: "3" }) })
    expect(await screen.findByTestId("native-editor")).toBeInTheDocument()
    expect(screen.queryByTestId("pdf")).toBeNull()
  })

  for (const [why, answer] of [["there is no view", () => json({ state: "unsupported" })], ["it is refused", () => json({}, 404)], ["the server fails", () => json({}, 500)]] as const) {
    it(`opens the editor when ${why}`, async () => {
      m.fetch.mockImplementation(async () => answer())
      openPage("cadcraft")
      expect(await screen.findByTestId("native-editor")).toBeInTheDocument()
    })
  }

  it("opens the editor when the PDF is damaged or locked", async () => {
    serve(1)
    const first = openPage("pdfcraft")
    await screen.findByTestId("pdf")
    act(() => m.failed?.())
    expect(screen.getByTestId("native-editor")).toBeInTheDocument()
    expect(first).not.toHaveBeenCalled()
  })

  it("waits while the server prepares the view, and says so after half a minute", async () => {
    vi.useFakeTimers()
    try {
      m.fetch.mockImplementation(async () => json({ state: "pending", retry_after_ms: 2000 }))
      openPage("cadcraft")
      await act(async () => { await vi.advanceTimersByTimeAsync(FIRST_VIEW_MS - 1000) })
      expect(screen.getByText("Preparing the document…")).toBeInTheDocument()
      await act(async () => { await vi.advanceTimersByTimeAsync(60_000) })
      expect(screen.queryByTestId("native-editor")).toBeNull()
      expect(screen.getByText(/To work in it now, choose Edit/)).toBeInTheDocument()
      m.fetch.mockImplementation(async () => json({ state: "unsupported" }))
      await act(async () => { await vi.advanceTimersByTimeAsync(3000) })
      expect(screen.getByTestId("native-editor")).toBeInTheDocument()
    } finally { vi.useRealTimers() }
  })

  it("opens the editor when the server gives no answer for half a minute", async () => {
    vi.useFakeTimers()
    try {
      m.fetch.mockImplementation(() => new Promise(() => {}))
      openPage("cadcraft")
      await act(async () => { await vi.advanceTimersByTimeAsync(FIRST_VIEW_MS + 1000) })
      expect(screen.getByTestId("native-editor")).toBeInTheDocument()
    } finally { vi.useRealTimers() }
  })

  it("closes at once: there is nothing to save", async () => {
    serve(1)
    const onClose = openPage("pdfcraft")
    await screen.findByTestId("pdf")
    fireEvent.click(screen.getByRole("button", { name: "Close document" }))
    expect(onClose).toHaveBeenCalledOnce()
  })

  it("leaves Word and Sheet in their editors", async () => {
    for (const name of ["Brief.docx", "Sales.xlsx"]) {
      const { unmount } = openFile(name)
      expect(await screen.findByTestId("native-editor")).toBeInTheDocument()
      unmount()
    }
    expect(m.fetch).not.toHaveBeenCalled()
  })
})

it("drops the drawn PDF and cached answer before another reader's request finishes", async () => {
  serve(3)
  const client = new QueryClient()
  const view = () => <QueryClientProvider client={client}>
    <ReadableDocument workspaceId="w" pageId="page-1" applicationId="cadcraft" name="Drawing" onVersion={vi.fn()} onUnavailable={vi.fn()} />
  </QueryClientProvider>
  const { rerender } = render(view())
  expect(await screen.findByTestId("pdf")).toHaveTextContent("version 3")
  m.fetch.mockImplementation(() => new Promise(() => {}))
  m.human = "second"
  rerender(view())
  expect(screen.queryByTestId("pdf")).toBeNull()
})
