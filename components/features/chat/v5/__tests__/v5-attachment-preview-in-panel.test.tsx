import { useState } from "react"
import { fireEvent, render, screen, within } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { beforeEach, describe, expect, it, vi } from "vitest"

const api = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api.fetch, broadcastSessionExpired: vi.fn() }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ role: "OWNER" }) }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "user-1" } } }) }))
vi.mock("@/hooks/use-user-preference", async () => {
  const { useState } = await import("react")
  return { useUserPreference: <T,>(_key: string, fallback: T) => useState<T>(fallback) }
})
vi.mock("../panel/tabs/artifacts-tab", () => ({ V5ArtifactsTab: () => null }))
vi.mock("../panel/tabs/work-tab", () => ({ V5WorkTab: () => null }))
vi.mock("../panel/tabs/memory-tab", () => ({ V5MemoryTab: () => null }))
vi.mock("@/components/features/chat/artifact/xlsx-preview", () => ({ XlsxPreview: ({ path }: { path: string }) => <div data-testid="xlsx-preview">{path}</div> }))
vi.mock("@/components/features/artifacts-library/native-editor", () => ({
  ArtifactNativeEditor: ({ pageId }: { pageId: string }) => <div data-testid="craft-editor" data-page={pageId} />,
}))

import { V5RightPanel } from "../panel/v5-right-panel"
import { V5TopDocument } from "../panel/top-document"
import { useTopDocument } from "../panel/use-top-document"
import type { V5PanelTab } from "../panel/types"
import { forgetOpenedChatDocuments } from "@/lib/crew-files/chat-document"

const json = (body: unknown, status = 200) => Promise.resolve(new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } }))

type Att = { id: string; filename: string }
let attachments: Att[]
let status: Record<string, unknown>
let made: number
let refuse: boolean
let application: string

function serve() {
  api.fetch.mockImplementation((url: string, init?: RequestInit) => {
    if (url.startsWith("/api/v1/documents/status")) return json(status)
    const doc = url.match(/\/chats\/chat1\/attachments\/([^/?]+)\/document\?/)
    if (doc && init?.method === "POST" && refuse) return json({ code: "chat_owner_only", error: "Only the person who started this chat can open its files in Sheet." }, 403)
    if (doc && init?.method === "POST") {
      // The server makes the document once and answers with the same one after.
      made += 1
      return made === 1
        ? json({ session_token: "f".repeat(64), session_id: "s", application_id: application, page_id: "page-" + doc[1], generation: "1", version: "1" }, 201)
        : json({ page_id: "page-" + doc[1], slug: "chat-x", application, state: "ready", shared: false })
    }
    if (url.includes("/craft/lease/release")) return json({})
    if (/\/chats\/chat1\/attachments\/[^/?]+\?/.test(url)) return Promise.resolve(new Response(new Uint8Array([80, 75, 3, 4])))
    if (url.includes("/chats/chat1/attachments?")) return json(attachments.map(a => ({ ...a, size_bytes: 2048, created_at: "2026-12-16T09:14:00Z", storage: "blob", path: "" })))
    if (url.startsWith("/api/v1/agents/a1?")) return json({ crew_id: "c1", crew_name: "Operations", slug: "scout", name: "Scout" })
    if (url.includes("/shared-files?")) return json({ files: [] })
    return json([])
  })
}

beforeEach(() => {
  api.fetch.mockReset()
  forgetOpenedChatDocuments()
  attachments = [{ id: "at1", filename: "Agent_1_strats.xlsx" }]
  status = { enabled: true, gridcraft_native: true, gridcraft_workbook: true, wordcraft_native: true, craft_files: { cadcraft: true } }
  made = 0
  refuse = false
  application = "gridcraft"
  serve()
  Object.defineProperty(window, "innerWidth", { configurable: true, value: 1440 })
})

/** The panel with the document the chat keeps on top of it, as ChatPanel wires them. */
function Panel() {
  const [tab, setTab] = useState<V5PanelTab>("files")
  const { target, opener, show, closed } = useTopDocument("chat1")
  return <V5RightPanel sessionId="chat1" agentId="a1" agentName="Scout" crewName="Operations" executionProfile="trusted" open onOpenChange={vi.fn()} workspaceId="ws"
    activeTab={tab} onTabChange={setTab} onCloseDocument={vi.fn()} onAddFileToMessage={vi.fn()} runActive={false}
    onOpenAttachment={(att, from) => show({ craft: att, path: att.path, name: att.filename, contentType: att.contentType, src: "" }, from)}
    openDocument={target && { id: `attachment:${target.craft?.id}`, title: target.name, opener, content: <V5TopDocument target={target} workspaceId="ws" agentId="a1" onClose={closed} /> }} />
}

function renderPanel() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(<QueryClientProvider client={client}><Panel /></QueryClientProvider>)
}

const documentPosts = () => api.fetch.mock.calls.filter(([u, init]) => /\/attachments\/[^/]+\/document\?/.test(String(u)) && (init as RequestInit | undefined)?.method === "POST")
/** Anything that would put the file into Artifacts: a new Page or the crew's shared document. */
const artifactWrites = () => api.fetch.mock.calls.filter(([u, init]) => (init as RequestInit | undefined)?.method === "POST" && (/^\/api\/v1\/pages\?/.test(String(u)) || String(u).includes("/shared-files/") || String(u).includes("/document/share")))

describe("a chat attachment clicked in Files", () => {
  it("opens in its Craft application as the chat's own document, and nothing reaches Artifacts", async () => {
    renderPanel()
    fireEvent.click(await screen.findByRole("treeitem", { name: /Agent_1_strats\.xlsx/ }))
    const craft = await screen.findByTestId("chat-attachment-craft")
    expect(craft).toHaveAttribute("data-app", "gridcraft")
    expect(await within(craft).findByTestId("craft-editor")).toHaveAttribute("data-page", "page-at1")
    expect(within(craft).getByTestId("chat-attachment-app")).toHaveTextContent("Sheet")
    expect(within(craft).getByRole("button", { name: /Share as artifact/ })).toBeEnabled()
    expect(documentPosts()).toHaveLength(1)
    expect(artifactWrites()).toEqual([])
    // The initializing session gives its lease back for the editor.
    expect(api.fetch.mock.calls.some(([u]) => String(u).includes("/pages/%40page-at1/craft/lease/release"))).toBe(true)

    // Back to Files and again: the same document, not a new one.
    fireEvent.click(within(craft).getByRole("button", { name: "Back to files" }))
    expect(screen.queryByTestId("chat-attachment-craft")).toBeNull()
    fireEvent.click(await screen.findByRole("treeitem", { name: /Agent_1_strats\.xlsx/ }))
    expect(await within(await screen.findByTestId("chat-attachment-craft")).findByTestId("craft-editor")).toHaveAttribute("data-page", "page-at1")
    expect(documentPosts()).toHaveLength(1)
    expect(artifactWrites()).toEqual([])
  })

  it("keeps the same editor through Work and back, and hides it there", async () => {
    attachments = [{ id: "at2", filename: "Brief.docx" }]
    application = "wordcraft"
    renderPanel()
    fireEvent.click(await screen.findByRole("treeitem", { name: /Brief\.docx/ }))
    const editor = await screen.findByTestId("craft-editor")
    for (const tab of ["work", "memory", "artifacts", "files"]) {
      fireEvent.click(screen.getByTestId(`v5-rail-${tab}`))
      expect(screen.getByTestId("craft-editor")).toBe(editor)
      if (tab === "work" || tab === "memory") expect(editor).not.toBeVisible()
      else expect(editor).toBeVisible()
    }
    expect(documentPosts()).toHaveLength(1)
  })

  it("shows the read-only preview and says why when Sheet isn't turned on", async () => {
    status = { enabled: true, gridcraft_native: false, gridcraft_workbook: false }
    renderPanel()
    fireEvent.click(await screen.findByRole("treeitem", { name: /Agent_1_strats\.xlsx/ }))
    const preview = await screen.findByTestId("chat-attachment-preview")
    expect(await within(preview).findByTestId("xlsx-preview")).toHaveTextContent("Agent_1_strats.xlsx")
    expect(within(preview).getByTestId("chat-attachment-fallback")).toHaveTextContent("Sheet isn’t turned on — showing a preview")
    expect(documentPosts()).toEqual([])
    expect(artifactWrites()).toEqual([])
  })

  it("opens a .docx in Word as the chat's own document", async () => {
    attachments = [{ id: "at2", filename: "Brief.docx" }]
    application = "wordcraft"
    renderPanel()
    fireEvent.click(await screen.findByRole("treeitem", { name: /Brief\.docx/ }))
    const craft = await screen.findByTestId("chat-attachment-craft")
    expect(craft).toHaveAttribute("data-app", "wordcraft")
    expect(within(craft).getByTestId("chat-attachment-app")).toHaveTextContent("Word")
    expect(await within(craft).findByTestId("craft-editor")).toHaveAttribute("data-page", "page-at2")
    expect(screen.queryByTestId("chat-attachment-preview")).toBeNull()
    expect(documentPosts()).toHaveLength(1)
    expect(artifactWrites()).toEqual([])
  })

  it("previews a .docx and says why only when Word isn't turned on", async () => {
    attachments = [{ id: "at2", filename: "Brief.docx" }]
    status = { ...status, wordcraft_native: false }
    renderPanel()
    fireEvent.click(await screen.findByRole("treeitem", { name: /Brief\.docx/ }))
    const preview = await screen.findByTestId("chat-attachment-preview")
    expect(within(preview).getByTestId("chat-attachment-fallback")).toHaveTextContent("Word isn’t turned on — showing a preview")
    expect(documentPosts()).toEqual([])
  })

  it("falls back to the preview with the server's reason when it refuses", async () => {
    refuse = true
    renderPanel()
    fireEvent.click(await screen.findByRole("treeitem", { name: /Agent_1_strats\.xlsx/ }))
    const preview = await screen.findByTestId("chat-attachment-preview")
    expect(await within(preview).findByTestId("chat-attachment-fallback")).toHaveTextContent("Only the person who started this chat can open its files in Sheet — showing a preview")
  })

  it("keeps the file viewer for a PDF while PdfCraft isn't turned on, and says editing is off", async () => {
    attachments = [{ id: "at3", filename: "Report.pdf" }]
    renderPanel()
    fireEvent.click(await screen.findByRole("treeitem", { name: /Report\.pdf/ }))
    const preview = await screen.findByTestId("chat-attachment-preview")
    expect(preview).toHaveAttribute("data-kind", "binary")
    expect(within(preview).getByTestId("chat-attachment-fallback")).toHaveTextContent("PDF editing isn’t turned on — showing a read-only preview")
    expect(documentPosts()).toEqual([])
  })

  it("previews a .pptx and says Presentation isn't available while the server has no DeckCraft", async () => {
    status = { ...status, applications: { deckcraft: "open" }, craft_files: { deckcraft: false } }
    attachments = [{ id: "at9", filename: "Review.pptx" }]
    renderPanel()
    fireEvent.click(await screen.findByRole("treeitem", { name: /Review\.pptx/ }))
    const preview = await screen.findByTestId("chat-attachment-preview")
    expect(await within(preview).findByText("Presentation isn’t available on this server — showing a preview")).toBeInTheDocument()
    expect(documentPosts()).toEqual([])
  })

  it("opens a PDF in PdfCraft as the chat's own document once PdfCraft is turned on", async () => {
    attachments = [{ id: "at3", filename: "Report.pdf" }]
    status = { ...status, craft_files: { cadcraft: true, pdfcraft: true } }
    application = "pdfcraft"
    renderPanel()
    fireEvent.click(await screen.findByRole("treeitem", { name: /Report\.pdf/ }))
    const craft = await screen.findByTestId("chat-attachment-craft")
    expect(craft).toHaveAttribute("data-app", "pdfcraft")
    expect(within(craft).getByTestId("chat-attachment-app")).toHaveTextContent("PDF")
    expect(await within(craft).findByTestId("craft-editor")).toHaveAttribute("data-page", "page-at3")
    expect(screen.queryByTestId("chat-attachment-preview")).toBeNull()
    expect(documentPosts()).toHaveLength(1)
    expect(artifactWrites()).toEqual([])
  })
})
