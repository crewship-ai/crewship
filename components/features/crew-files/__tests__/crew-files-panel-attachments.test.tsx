import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react"

const api = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api.fetch, broadcastSessionExpired: vi.fn() }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ role: "OWNER" }) }))

import { CrewFilesPanel } from "../crew-files-panel"

const json = (body: unknown, status = 200, headers: Record<string, string> = {}) =>
  Promise.resolve(new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json", ...headers } }))
const row = (path: string, extra: Record<string, unknown> = {}) => ({ path, name: path.split("/").pop(), size: 10, is_dir: false, mod_time: "", place: "agent_home", actions: ["read"], ...extra })
const att = (id: string, filename: string, size: number, extra: Record<string, unknown> = {}) =>
  ({ id, filename, size_bytes: size, content_type: "application/octet-stream", created_at: "2026-12-16T09:14:00Z", owner_type: "chat", owner_id: "chat1", storage: "blob", path: "", agent_path: "", ...extra })

function server(opts: { attachments?: unknown[] | "fail"; folder?: unknown[]; document?: { status: number; body: unknown } } = {}) {
  api.fetch.mockImplementation((url: string, init?: RequestInit) => {
    if (url.includes("/shared-files/") && url.includes("/document") && init?.method === "POST") {
      const d = opts.document ?? { status: 200, body: { page_id: "page9" } }
      return json(d.body, d.status)
    }
    if (url.includes("/chats/chat1/attachments?")) {
      if (opts.attachments === "fail") return json({ error: "Boom" }, 500)
      return json(opts.attachments ?? [])
    }
    if (url.includes("/chats/chat1/files?")) return json({ files: [], truncated: false })
    if (url.includes("/files/activity")) return json([])
    if (url.includes("/chats?")) return json([], 200, { "X-Total-Count": "0" })
    if (url.includes("/runs?")) return json([])
    if (url.includes("subdir=scout%2Fattachments%2Fchat1")) return opts.folder ? json(opts.folder) : json([], 404)
    if (url.includes("subdir=scout")) return json([row("c1/scout/notes.md")], 200, { "X-Crewship-Folder-Actions": "read,write" })
    return json([])
  })
}

const panel = (extra: Record<string, unknown> = {}) => render(<CrewFilesPanel workspaceId="ws" crewId="c1" crewName="Research crew" agentSlug="scout" agentName="Scout" agentId="a1" chatId="chat1" {...extra} />)
const chatSection = () => document.querySelector("[data-section=chat]")!

beforeEach(() => { api.fetch.mockReset() })
afterEach(() => { vi.restoreAllMocks() })

describe("This chat lists the chat's attachment rows", () => {
  it("lists each stored attachment with its size and time, without an app tag, and counts them", async () => {
    server({ attachments: [att("at1", "Agent_1_strats.xlsx", 2048), att("at2", "notes.pdf", 10)] })
    panel()
    const book = await screen.findByRole("treeitem", { name: /Agent_1_strats\.xlsx/ })
    const line = book.closest("[data-attachment]") as HTMLElement
    expect(line.dataset.attachment).toBe("at1")
    // The row names the file, not the app that opens it; the time can fold away in a narrow panel.
    expect(within(line).queryByTestId("crew-files-app")).toBeNull()
    expect(within(line).getByTestId("crew-files-when").className).toMatch(/hidden @\[24rem\]\/files:inline/)
    expect(book).toHaveTextContent(/2(\.0)? KB/)
    expect(screen.getByRole("treeitem", { name: /notes\.pdf/ }).closest("[data-attachment]")).toBeTruthy()
    expect(chatSection()).toHaveTextContent("2")
    expect(screen.getByRole("link", { name: "Download Agent_1_strats.xlsx" })).toHaveAttribute("href",
      "/api/v1/agents/a1/chats/chat1/attachments/at1?workspace_id=ws")
  })

  it("shows the last Craft save's time and size, and who saved it, once the file was edited", async () => {
    const twoMinutesAgo = new Date(Date.now() - 2 * 60_000).toISOString()
    server({ attachments: [att("at1", "Agent_1_strats.xlsx", 2048, { created_at: "2026-12-01T09:14:00Z", modified_at: twoMinutesAgo, modified_by_name: "Ann Owner", current_size_bytes: 2_831_155 })] })
    panel()
    const book = await screen.findByRole("treeitem", { name: /Agent_1_strats\.xlsx/ })
    const when = within(book.closest("[data-attachment]") as HTMLElement).getByTestId("crew-files-when")
    expect(when).toHaveTextContent("2 min ago")
    expect(when.className).toMatch(/hidden @\[24rem\]\/files:inline/)
    expect(book).toHaveTextContent(/2\.7 MB/)
    expect(book).not.toHaveTextContent(/2(\.0)? KB/)
    expect(book.getAttribute("title")).toContain("edited by Ann Owner")
    // The download is the last saved version; the upload stays one explicit click away.
    expect(screen.getByRole("link", { name: "Download Agent_1_strats.xlsx" })).toHaveAttribute("href",
      "/api/v1/agents/a1/chats/chat1/attachments/at1?workspace_id=ws")
    expect(screen.getByRole("link", { name: "Download the original upload of Agent_1_strats.xlsx" })).toHaveAttribute("href",
      "/api/v1/agents/a1/chats/chat1/attachments/at1?workspace_id=ws&version=original")
  })

  it("shows only the save's time for an edited Word document, never the upload's size", async () => {
    const twoMinutesAgo = new Date(Date.now() - 2 * 60_000).toISOString()
    server({ attachments: [att("at1", "Report.docx", 1024, { modified_at: twoMinutesAgo, modified_by_name: "Ann Owner" })] })
    panel()
    const doc = await screen.findByRole("treeitem", { name: /Report\.docx/ })
    const when = within(doc.closest("[data-attachment]") as HTMLElement).getByTestId("crew-files-when")
    expect(when).toHaveTextContent("2 min ago")
    expect(when.className).not.toMatch(/hidden/)
    expect(doc).not.toHaveTextContent(/KB|·/)
  })

  it("keeps the upload's time and size for a file nobody edited", async () => {
    server({ attachments: [att("at1", "notes.pdf", 2048, { created_at: new Date(Date.now() - 40 * 60_000).toISOString() })] })
    panel()
    const file = await screen.findByRole("treeitem", { name: /notes\.pdf/ })
    expect(within(file.closest("[data-attachment]") as HTMLElement).getByTestId("crew-files-when")).toHaveTextContent("40 min ago")
    expect(file).toHaveTextContent(/2(\.0)? KB/)
    expect(file.getAttribute("title")).not.toContain("edited")
    expect(screen.queryByRole("link", { name: /original upload/ })).toBeNull()
  })

  it("keeps files from the attachments folder that no row names, listing a file once", async () => {
    server({
      attachments: [att("at1", "Agent_1_strats.xlsx", 2048, { storage: "output", path: "attachments/chat1/at1/Agent_1_strats.xlsx" })],
      folder: [row("c1/scout/attachments/chat1/at1/Agent_1_strats.xlsx", { size: 2048, place: "chat" }), row("c1/scout/attachments/chat1/old/legacy.csv", { place: "chat" })],
    })
    panel()
    await screen.findByRole("treeitem", { name: /legacy\.csv/ })
    expect(screen.getAllByRole("treeitem", { name: /Agent_1_strats\.xlsx/ })).toHaveLength(1)
    await waitFor(() => expect(chatSection()).toHaveTextContent("2"))
  })

  it("previews a workbook in the chat on click and creates no artifact", async () => {
    const onPreviewAttachment = vi.fn()
    server({ attachments: [att("at1", "Agent_1_strats.xlsx", 2048)] })
    panel({ onPreviewAttachment })
    fireEvent.click(await screen.findByRole("treeitem", { name: /Agent_1_strats\.xlsx/ }))
    expect(onPreviewAttachment).toHaveBeenCalledWith(expect.objectContaining({ id: "at1", chatId: "chat1", filename: "Agent_1_strats.xlsx" }), expect.any(HTMLElement))
    await act(async () => {})
    expect(api.fetch.mock.calls.some(([u]) => String(u).includes("/document"))).toBe(false)
  })

  it("makes the crew's Sheet only from the explicit Open as Sheet in Artifacts", async () => {
    const assign = vi.fn()
    vi.spyOn(window, "location", "get").mockReturnValue({ ...window.location, assign })
    server({ attachments: [att("at1", "Agent_1_strats.xlsx", 2048)] })
    panel({ onPreviewAttachment: vi.fn() })
    fireEvent.click(await screen.findByRole("button", { name: "Open Agent_1_strats.xlsx as Sheet in Artifacts" }))
    await waitFor(() => expect(assign).toHaveBeenCalledWith(expect.stringContaining("page9")))
    expect(api.fetch).toHaveBeenCalledWith(expect.stringContaining("/crews/c1/shared-files/at1/document"), expect.objectContaining({ method: "POST" }))
  })

  it("says why the Sheet can't be made", async () => {
    server({ attachments: [att("at1", "Agent_1_strats.xlsx", 2048)], document: { status: 409, body: { code: "unsupported" } } })
    panel()
    fireEvent.click(await screen.findByRole("button", { name: "Open Agent_1_strats.xlsx as Sheet in Artifacts" }))
    expect(await screen.findByText(/can't be opened here yet/)).toBeInTheDocument()
  })

  it("downloads an attachment where there is no chat preview, creating nothing", async () => {
    const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {})
    server({ attachments: [att("at2", "notes.pdf", 10)] })
    panel()
    fireEvent.click(await screen.findByRole("treeitem", { name: /notes\.pdf/ }))
    expect(click).toHaveBeenCalled()
    expect(click.mock.contexts[0]).toHaveAttribute("href", "/api/v1/agents/a1/chats/chat1/attachments/at2?workspace_id=ws")
  })

  it("offers Add to chat only for an attachment that is a file in the crew's tree", async () => {
    const onAddToChat = vi.fn()
    server({ attachments: [att("at1", "on-disk.csv", 5, { storage: "output", path: "attachments/chat1/at1/on-disk.csv" }), att("at2", "blob.csv", 6)] })
    panel({ onAddToChat })
    fireEvent.click(await screen.findByRole("button", { name: "Add on-disk.csv to chat" }))
    expect(onAddToChat).toHaveBeenCalledWith(expect.objectContaining({ path: "c1/scout/attachments/chat1/at1/on-disk.csv", name: "on-disk.csv", size: 5 }))
    expect(screen.queryByRole("button", { name: "Add blob.csv to chat" })).toBeNull()
  })

  it("shows the empty line when nothing is attached", async () => {
    server({ attachments: [] })
    panel()
    expect(await screen.findByText("Files sent in this chat, and the ones the agent makes, show up here.")).toBeInTheDocument()
  })

  it("says the attachments couldn't be listed", async () => {
    server({ attachments: "fail" })
    panel()
    expect(await screen.findByText(/Attachments couldn’t be listed/)).toBeInTheDocument()
  })

  it("reports the listed ids so the shared strip can leave them out", async () => {
    const onChatAttachmentIds = vi.fn()
    server({ attachments: [att("at1", "a.csv", 1), att("at2", "b.csv", 2)] })
    panel({ onChatAttachmentIds })
    await waitFor(() => expect(onChatAttachmentIds).toHaveBeenCalledWith(["at1", "at2"]))
  })

  it("search finds attachments", async () => {
    server({ attachments: [att("at1", "Agent_1_strats.xlsx", 2048), att("at2", "notes.pdf", 10)] })
    panel()
    await screen.findByRole("treeitem", { name: /notes\.pdf/ })
    fireEvent.change(screen.getByRole("searchbox"), { target: { value: "strats" } })
    await waitFor(() => expect(screen.queryByRole("treeitem", { name: /notes\.pdf/ })).toBeNull())
    expect(screen.getByRole("treeitem", { name: /Agent_1_strats\.xlsx/ })).toBeInTheDocument()
  })
})
