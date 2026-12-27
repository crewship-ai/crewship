import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { useEffect, useRef } from "react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { beforeEach, describe, expect, it, onTestFinished, vi } from "vitest"

const m = vi.hoisted(() => ({
  fetch: vi.fn<(url: string) => Promise<Response>>(),
  human: "first",
  application: "cadcraft",
  delay: false,
  finish: undefined as (() => void) | undefined,
  failed: undefined as (() => void) | undefined,
  status: undefined as ((status: object) => void) | undefined,
  realtime: new Set<[string, (event: { payload: Record<string, unknown> }) => void]>(),
  answer: undefined as ((state: string, wait?: string) => void) | undefined,
  saved: undefined as ((version: string) => void) | undefined,
  admin: false,
  down: false,
}))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: m.human } } }), useIsInstanceAdmin: () => m.admin }))
vi.mock("@/lib/api-fetch", async importOriginal => ({ ...await importOriginal<typeof import("@/lib/api-fetch")>(), apiFetch: (url: string) => m.fetch(url) }))
vi.mock("@/hooks/use-documents-availability", () => ({ useDocumentsAvailability: () => ({ isLoading: false, isError: false, gridcraftWorkbook: true, wordcraftNative: true, craftFiles: { cadcraft: true, figcraft: true, pdfcraft: true, deckcraft: true } }) }))
vi.mock("@/lib/crew-files/chat-document", async importOriginal => ({ ...await importOriginal<typeof import("@/lib/crew-files/chat-document")>(), openChatDocument: vi.fn(async () => ({ pageId: "page-1" })) }))
vi.mock("@/hooks/use-realtime", async importOriginal => ({ ...await importOriginal<typeof import("@/hooks/use-realtime")>(), useRealtimeDownSafe: () => m.down, useRealtimeEventSafe: (type: string, tell: (event: { payload: Record<string, unknown> }) => void) => {
  const latest = useRef(tell)
  useEffect(() => { latest.current = tell })
  useEffect(() => { const listener = (event: { payload: Record<string, unknown> }) => latest.current(event); m.realtime.add([type, listener]); return () => { for (const row of m.realtime) if (row[1] === listener) m.realtime.delete(row) } }, [type])
} }))
vi.mock("@/hooks/use-pages", () => ({ usePage: () => m.application === "pending" ? { page: null, loading: true, notFound: false } : m.application === "denied" || m.application === "deleted" ? { page: null, loading: false, accessDenied: true, notFound: m.application === "deleted" } : ({ page: { id: "page-1", name: "Site plan", nativeCraftApplication: m.application }, loading: false, notFound: false }) }))
vi.mock("@/components/features/chat/files/authenticated-download", () => ({ AuthenticatedDownload: (p: { children: React.ReactNode }) => <a>{p.children}</a> }))
vi.mock("@/components/features/artifacts-library/native-editor", () => ({ ArtifactNativeEditor: (p: { onStatus?: (status: object) => void; onAvailability?: (state: string, wait?: string) => void; onSaved?: (version: string) => void }) => { m.status = p.onStatus; m.answer = p.onAvailability; m.saved = p.onSaved; return <button data-testid="native-editor">Editor</button> } }))
vi.mock("@/components/features/chat/files/pdf-canvas", () => ({ PdfCanvas: (p: { bytes: Uint8Array; onFailed?: () => void; onRendered?: () => void }) => {
  m.failed = p.onFailed
  m.finish = p.onRendered
  if (!m.delay) queueMicrotask(() => p.onRendered?.())
  return <div data-testid="pdf">{new TextDecoder().decode(p.bytes)}</div> } }))

import { ChatAttachmentOpen, ChatPageDocument } from "../chat-attachment-open"
import { FIRST_VIEW_MS, ReadableDocument } from "../readable-document"
import { CRAFT_AGENT_LINGER_MS, noteCraftAgentCall } from "@/lib/craft-agent-activity"
import { publishCraftAgentVersion } from "@/lib/mooring/craft-agent-tools"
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

it.each(["deleted", "denied"])("says that a document which was %s is not available, with the way back, instead of opening it", async answer => {
  const close = openPage(answer)
  expect(screen.getByRole("status")).toHaveTextContent(/^This document is not available\.$/)
  expect(screen.queryByTestId("native-editor")).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "Close document" }))
  expect(close).toHaveBeenCalledOnce()
})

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
      act(() => m.status!({ ready: true }))
      expect(screen.queryByTestId("pdf")).toBeNull()
      expect(screen.queryByRole("button", { name: "Edit" })).toBeNull()
    })
  }

  it.each([
    ["preparing", false, "PDF is getting ready. You can keep reading; the editor opens here by itself."],
    ["failed", false, "PDF isn’t ready on this server. You can keep reading; the editor opens here by itself once an administrator fixes that."],
    ["off", true, "PDF is turned off on this server. You can keep reading; the editor opens here by itself once that is fixed. Open Admin, Artifacts"],
  ])("keeps the document and says in the line above why its editor can't open yet (%s)", async (wait, admin, text) => {
    m.admin = admin
    serve(3)
    openPage("pdfcraft")
    await screen.findByText("Showing version 3", { ignore: ".sr-only" })
    vi.useFakeTimers({ shouldAdvanceTime: true })
    onTestFinished(() => { vi.useRealTimers(); m.admin = false })
    fireEvent.click(screen.getByRole("button", { name: "Edit" }))
    act(() => m.answer!("readonly", wait))
    const line = screen.getByRole("group", { name: "Document activity" })
    expect(screen.getByTestId("pdf")).toHaveTextContent("version 3")
    expect(line).toHaveTextContent(text)
    expect(screen.getByTestId("native-editor").parentElement).toHaveAttribute("inert")
    // For as long as it takes.
    act(() => { vi.advanceTimersByTime(10 * 60_000) })
    expect(screen.getByTestId("pdf")).toBeInTheDocument()
    // Then the editor opens under the document, and takes its place once drawn.
    act(() => m.answer!("enabled"))
    expect(line).not.toHaveTextContent(/getting ready|on this server/)
    act(() => m.status!({ ready: false, opening: true }))
    expect(screen.getByTestId("pdf")).toBeInTheDocument()
    expect(screen.getByTestId("native-editor").parentElement).toHaveAttribute("inert")
    act(() => m.status!({ ready: true }))
    expect(screen.queryByTestId("pdf")).toBeNull()
    expect(screen.getByTestId("native-editor").parentElement).not.toHaveAttribute("inert")
  })

  it("keeps the document while the first answer about the editor is late, and through a late answer that it is not ready", async () => {
    serve(3)
    openPage("pdfcraft")
    const read = await screen.findByTestId("pdf")
    await screen.findByText("Showing version 3", { ignore: ".sr-only" })
    vi.useFakeTimers({ shouldAdvanceTime: true })
    onTestFinished(() => { vi.useRealTimers() })
    fireEvent.click(screen.getByRole("button", { name: "Edit" }))
    act(() => { vi.advanceTimersByTime(5 * 60_000) })
    const line = screen.getByRole("group", { name: "Document activity" })
    expect(screen.getByTestId("pdf")).toBe(read)
    expect(line).toHaveTextContent("PDF is still loading. You can keep reading")
    expect(screen.getByRole("button", { name: "Reload" })).toBeInTheDocument()
    act(() => m.answer!("readonly", "preparing"))
    expect(screen.getByTestId("pdf")).toBe(read)
    expect(line).toHaveTextContent("PDF is getting ready.")
    expect(screen.queryByRole("button", { name: "Reload" })).toBeNull()
  })

  it.each([["preparing", "readonly", "preparing"], ["ready to open", "enabled", undefined]])("brings the document back when the editor turns out to be %s after an answer that failed", async (_, state, wait) => {
    serve(3)
    openPage("pdfcraft")
    await screen.findByText("Showing version 3", { ignore: ".sr-only" })
    fireEvent.click(screen.getByRole("button", { name: "Edit" }))
    act(() => m.answer!("error"))
    // Its reason, with Try again, is what shows meanwhile.
    expect(screen.queryByTestId("pdf")).toBeNull()
    expect(screen.getByTestId("native-editor").closest("[inert]")).toBeNull()
    act(() => m.answer!(state, wait))
    expect(await screen.findByTestId("pdf")).toHaveTextContent("version 3")
    act(() => m.status!({ ready: true, version: "3" }))
    expect(screen.queryByTestId("pdf")).toBeNull()
    // A drawn editor is never covered again, not even while it opens a newer version.
    act(() => m.status!({ ready: false, opening: true }))
    act(() => m.answer!(state, wait))
    expect(screen.queryByTestId("pdf")).toBeNull()
  })

  it("keeps the document in view from Edit until the editor has drawn it", async () => {
    serve(3)
    openPage("pdfcraft")
    const read = await screen.findByTestId("pdf")
    await screen.findByText("Showing version 3", { ignore: ".sr-only" })
    fireEvent.click(screen.getByRole("button", { name: "Edit" }))
    for (const status of [undefined, { ready: false, opening: true }, { ready: true, opening: true, version: "3" }]) {
      if (status) act(() => m.status!(status))
      // The very same view: it was neither hidden nor drawn again.
      expect(screen.getByTestId("pdf")).toBe(read)
      expect(currentOpenDocument("chat-1")).toMatchObject({ version: 3 })
    }
    act(() => m.status!({ ready: true, version: "3" }))
    expect(screen.queryByTestId("pdf")).toBeNull()
  })

  it("keeps the keyboard and a screen reader out of the editor while the document covers it", async () => {
    serve(3)
    openPage("pdfcraft")
    await screen.findByText("Showing version 3", { ignore: ".sr-only" })
    fireEvent.click(screen.getByRole("button", { name: "Edit" }))
    // jsdom does not move focus by inert, so the attribute the browser acts on is what is checked.
    expect(screen.getByTestId("native-editor").closest("[inert]")).not.toBeNull()
    expect(screen.getByTestId("pdf").closest("[inert]")).toBeNull()
    expect(screen.getByRole("button", { name: "Close document" }).closest("[inert]")).toBeNull()
    act(() => m.status!({ ready: true, version: "3" }))
    expect(screen.getByTestId("native-editor").closest("[inert]")).toBeNull()
  })

  it("uncovers the editor when it saved a newer version than the one in view, before it says it has drawn", async () => {
    serve(3)
    openPage("pdfcraft")
    await screen.findByText("Showing version 3", { ignore: ".sr-only" })
    fireEvent.click(screen.getByRole("button", { name: "Edit" }))
    act(() => m.status!({ ready: false, opening: true }))
    act(() => m.saved!("3"))
    expect(screen.getByTestId("pdf")).toBeInTheDocument()
    act(() => m.saved!("4"))
    expect(screen.queryByTestId("pdf")).toBeNull()
    expect(screen.getByTestId("native-editor").closest("[inert]")).toBeNull()
  })

  for (const [why, end] of [["the editor failed", () => m.status!({ ready: false })], ["the server offers no editor", () => m.answer!("disabled")]] as const) {
    it(`gives way to the reason when ${why}`, async () => {
      serve(3)
      openPage("pdfcraft")
      await screen.findByText("Showing version 3", { ignore: ".sr-only" })
      fireEvent.click(screen.getByRole("button", { name: "Edit" }))
      expect(screen.getByTestId("pdf")).toBeInTheDocument()
      act(end)
      expect(screen.queryByTestId("pdf")).toBeNull()
    })
  }

  describe("while an agent changes the document that is read", () => {
    const line = () => screen.getByRole("group", { name: "Document activity" }).querySelector('[data-testid="agent-working"]')?.textContent
    const asked = () => m.fetch.mock.calls.filter(([url]) => url.includes("/craft/availability?")).length
    const serveRight = (version: number, canEdit: boolean) => {
      serve(version)
      const view = m.fetch.getMockImplementation()!
      m.fetch.mockImplementation(async url => url.includes("/craft/availability?") ? json({ enabled: true, can_edit: canEdit }) : view(url))
    }
    const start = () => { let end = () => {}; act(() => { end = noteCraftAgentCall("page-1", "c1", { tool: "comment_add", params: { page: 2 }, agentName: "Alex" }, "w") }); return end }
    const save = () => publishCraftAgentVersion({ type: "craft.agent_version", app: "pdfcraft", pageId: "page-1", version: "4", baseVersion: "3", mode: "reload", tool: "comment_add", changes: [{ kind: "annotation", target: "page:2 note", count: 1 }], agentId: "a", runId: "r" })

    it("says what and where to a person who may edit, and then the version again", async () => {
      serveRight(3, true)
      openPage("pdfcraft")
      await waitFor(() => expect(line()).toBe("Showing version 3"))
      expect(asked()).toBe(0)
      const end = start()
      await waitFor(() => expect(line()).toBe("Alex is adding a comment on page 2…"))
      act(() => { end(); save() })
      expect(line()).toBe("The agent added a comment on page 2. Opening the new version…")
      vi.useFakeTimers({ shouldAdvanceTime: true })
      onTestFinished(() => { vi.useRealTimers() })
      serveRight(4, true)
      act(() => publishAgentVersion({ pageId: "page-1", version: "4", baseVersion: "3" }))
      await screen.findByText("version 4")
      act(() => { vi.advanceTimersByTime(CRAFT_AGENT_LINGER_MS) })
      await waitFor(() => expect(line()).toBe("Showing version 4"))
    })

    const recheck = () => act(() => { for (const [type, tell] of [...m.realtime]) if (type === "page.access_recheck") tell({ payload: { page_id: "page-1" } }) })
    it.each(["while the step runs", "for the next step"])("asks again after a yes and says nothing to a person who lost Edit %s", async when => {
      serveRight(3, true)
      openPage("pdfcraft")
      await waitFor(() => expect(line()).toBe("Showing version 3"))
      let end = start()
      await waitFor(() => expect(line()).toBe("Alex is adding a comment on page 2…"))
      if (when !== "while the step runs") act(() => end())
      let answer!: () => void
      const view = m.fetch.getMockImplementation()!
      m.fetch.mockImplementation(url => url.includes("/craft/availability?") ? new Promise(resolve => { answer = () => resolve(json({ enabled: true, can_edit: false })) }) : view(url))
      if (when === "while the step runs") recheck()
      else end = start()
      // Not even until the answer.
      expect(line()).toBe("Showing version 3")
      await waitFor(() => expect(asked()).toBe(2))
      await act(async () => answer())
      expect(line()).toBe("Showing version 3")
      act(() => end())
    })

    it("does not carry a yes over to another account", async () => {
      serveRight(3, true)
      m.application = "pdfcraft"
      const node = () => <QueryClientProvider client={client}><ChatPageDocument pageId="page-1" chatId="chat-1" workspaceId="w" agentId="a" onClose={() => {}} /></QueryClientProvider>
      const client = new QueryClient(), view = render(node())
      await waitFor(() => expect(line()).toBe("Showing version 3"))
      const end = start()
      await waitFor(() => expect(line()).toBe("Alex is adding a comment on page 2…"))
      let answer!: () => void
      const serving = m.fetch.getMockImplementation()!
      m.fetch.mockImplementation(url => url.includes("/craft/availability?") ? new Promise(resolve => { answer = () => resolve(json({ enabled: true, can_edit: false })) }) : serving(url))
      m.human = "second"
      view.rerender(node())
      const said = () => document.body.textContent
      expect(said()).not.toContain("Alex")
      await waitFor(() => expect(asked()).toBe(2))
      await act(async () => answer())
      expect(said()).not.toContain("Alex")
      act(() => end())
    })

    it("does not use a yes while the live connection is down, and asks again after it", async () => {
      serveRight(3, true)
      m.application = "pdfcraft"
      const client = new QueryClient()
      const node = () => <QueryClientProvider client={client}><ChatPageDocument pageId="page-1" chatId="chat-1" workspaceId="w" agentId="a" onClose={() => {}} /></QueryClientProvider>
      const view = render(node())
      await waitFor(() => expect(line()).toBe("Showing version 3"))
      const end = start()
      await waitFor(() => expect(line()).toBe("Alex is adding a comment on page 2…"))
      m.down = true
      onTestFinished(() => { m.down = false })
      view.rerender(node())
      expect(line()).toBe("Showing version 3")
      expect(asked()).toBe(1)
      m.down = false
      view.rerender(node())
      await waitFor(() => expect(line()).toBe("Alex is adding a comment on page 2…"))
      expect(asked()).toBe(2)
      act(() => end())
    })

    it("says only the version to a reader", async () => {
      serveRight(3, false)
      openPage("pdfcraft")
      await waitFor(() => expect(line()).toBe("Showing version 3"))
      const end = start()
      await waitFor(() => expect(asked()).toBe(1))
      await act(async () => { await Promise.resolve() })
      expect(line()).toBe("Showing version 3")
      act(() => end())
    })
  })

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
