import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react"

const api = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api.fetch }))
vi.mock("@/lib/toast", () => ({ toast: { error: vi.fn(), success: vi.fn(), info: vi.fn() } }))
const realtime = vi.hoisted(() => ({ handlers: new Map<string, (event: { payload: Record<string, unknown> }) => void>() }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEventSafe: (type: string, fn: (event: { payload: Record<string, unknown> }) => void) => { realtime.handlers.set(type, fn) }, useRealtimeChannelSafe: () => {} }))
vi.mock("@/hooks/use-pages", () => ({ usePage: (_ws: string, slug: string) => ({ page: { id: slug.slice(1), name: "Overdue loans", artifactKind: "sheet" } }) }))
const sheets = vi.hoisted(() => ({ ids: [] as string[], documents: [] as { id: string; name: string; application?: string }[], panel: null as null | { openDocument: (id: string) => void }, invalidate: vi.fn() }))
vi.mock("@tanstack/react-query", async original => ({ ...await original<object>(), useQueryClient: () => ({ invalidateQueries: sheets.invalidate }) }))
vi.mock("../../artifact-context/sheet/sheet-panel-context", () => ({ useSheetPanel: () => sheets.panel }))
vi.mock("../../artifact-context/sheet/use-conversation-sheets", () => ({ useConversationSheets: () => sheets.ids, useConversationDocuments: () => sheets.documents, conversationRefsKey: (...key: unknown[]) => key }))
vi.mock("../../artifact-context/sheet/conversation-sheets", () => ({ conversationSheets: () => [] }))
vi.mock("../../right-panel-tabs/chat-document-access", () => ({ ChatDocumentAccess: () => null }))
const workspace = vi.hoisted(() => ({ role: "OWNER" as string | null }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ role: workspace.role }) }))
vi.mock("../../chat-agent-context", () => ({ useChatAgent: () => ({ id: "a1", name: "Scout", crewId: "c1", slug: "scout" }) }))

import { useArtifactStore } from "@/stores/artifact-store"
import { V5ArtifactsTab, ARTIFACTS_EMPTY_MADE, ARTIFACTS_NEUTRAL_FOOTER, artifactsEmptyShared } from "../panel/tabs/artifacts-tab"
import { V5FilesTab, dropStatus, fileKindIcon, uploadStatus } from "../panel/tabs/files-tab"
import { formatFileSize } from "../panel/tabs/format"
import { v5OpenInPanel, v5PanelAvailable, V5_RESTRICTED_OPEN_REASON } from "../panel/restricted"

const json = (body: unknown, status = 200) => Promise.resolve(new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } }))

beforeEach(() => {
  api.fetch.mockReset()
  sheets.ids = []
  sheets.documents = []
  sheets.panel = null
  workspace.role = "OWNER"
})

describe("Artifacts (P6)", () => {
  const tab = (extra: Partial<Parameters<typeof V5ArtifactsTab>[0]> = {}) =>
    <V5ArtifactsTab agentId="a1" agentName="Scout" crewName="Research crew" workspaceId="ws" chatId="c" viewerId="u" runActive={false} {...extra} />

  it("keeps both sections and the access line when nothing was made yet, each saying what shows up in it", async () => {
    api.fetch.mockImplementation(() => json([]))
    render(tab())
    expect(await screen.findByText(artifactsEmptyShared("Scout"))).toBeTruthy()
    expect(screen.getByRole("heading", { name: "Made in this chat" })).toBeTruthy()
    expect(screen.getByRole("heading", { name: "Shared with Scout" })).toBeTruthy()
    expect(screen.getByText(ARTIFACTS_EMPTY_MADE)).toBeTruthy()
    expect(screen.getByTestId("v5-artifacts-footer").textContent).toBe(ARTIFACTS_NEUTRAL_FOOTER)
    // The authorised access listing unfolds from the access line; there is no separate "Document access" block.
    expect(screen.getByText("Who can open what").closest("details")).toBeTruthy()
    expect(screen.queryByText("Document access")).toBeNull()
  })

  it("shows the Made heading without a hint when only shared files exist, as in the reference", async () => {
    api.fetch.mockImplementation(() => json([{ path: "c1/scout/outputs/Loan book.xlsx", name: "Loan book.xlsx", size: 2516582, is_dir: false, mod_time: "" }]))
    render(tab())
    expect(await screen.findByText("Loan book.xlsx")).toBeTruthy()
    expect(screen.getByRole("heading", { name: "Made in this chat" })).toBeTruthy()
    expect(screen.queryByTestId("v5-artifacts-empty-made")).toBeNull()
    expect(screen.queryByTestId("v5-artifacts-empty-shared")).toBeNull()
  })

  it("lists Made in this chat, Drafting… while the agent works, and Shared with the agent, with a neutral footer without a server signal", async () => {
    sheets.ids = ["p1"]
    api.fetch.mockImplementation(() => json([{ path: "c1/scout/outputs/report.pdf", name: "report.pdf", size: 217088, is_dir: false, mod_time: "" }]))
    render(tab({ runActive: true, drafts: ["Collections plan"] }))
    expect(screen.getByRole("heading", { name: "Made in this chat" })).toBeTruthy()
    expect(screen.getByText("Drafting…")).toBeTruthy()
    expect(screen.getByText("Overdue loans")).toBeTruthy()
    expect(await screen.findByRole("heading", { name: "Shared with Scout" })).toBeTruthy()
    expect(await screen.findByText("report.pdf")).toBeTruthy()
    expect(screen.getByText("PDF · 212 KB")).toBeTruthy()
    expect(screen.getByTestId("v5-artifacts-footer").textContent).toBe(ARTIFACTS_NEUTRAL_FOOTER)
  })

  it("lists every document the agent made here and opens it beside the chat", async () => {
    const openDocument = vi.fn()
    sheets.panel = { openDocument }
    sheets.documents = [{ id: "w1", name: "Loan letter", application: "wordcraft" }, { id: "d1", name: "Pitch", application: "deckcraft" }, { id: "a1", name: "Loan board" }]
    api.fetch.mockImplementation(() => json([]))
    render(tab())
    fireEvent.click(screen.getByRole("button", { name: /Loan letter/ }))
    fireEvent.click(screen.getByRole("button", { name: /Pitch/ }))
    expect(openDocument.mock.calls).toEqual([["w1"], ["d1"]])
    expect(screen.getByRole("button", { name: /Loan board/ }).textContent).toContain("App")
    expect(screen.queryByTestId("v5-artifacts-empty-made")).toBeNull()
  })

  it("opens the first selected file under the current viewer and discards an earlier viewer's tabs", async () => {
    const store = useArtifactStore.getState()
    const previous = { id: "previous", agentId: "a1", path: "c1/scout/outputs/previous.csv", title: "Previous file" }
    store.setOwnerScope(JSON.stringify(["previous-viewer", "ws"]))
    store.openFile(previous)
    api.fetch.mockImplementation(() => json([{ path: "c1/scout/outputs/report.pdf", name: "report.pdf", size: 12, is_dir: false, mod_time: "" }]))
    try {
      render(tab())
      fireEvent.click(await screen.findByRole("button", { name: /report.pdf/ }))
      expect(useArtifactStore.getState()).toMatchObject({
        ownerScope: JSON.stringify(["u", "ws"]),
        open: true,
        activeId: "a1:c1/scout/outputs/report.pdf",
        tabs: [{ path: "c1/scout/outputs/report.pdf" }],
      })
    } finally {
      store.closeAll()
    }
  })

  it("says who can open these only when the server confirmed the audience", async () => {
    sheets.ids = ["p1"]
    api.fetch.mockImplementation(() => json([]))
    render(tab({ audienceConfirmed: true }))
    await waitFor(() => expect(screen.getByTestId("v5-artifacts-footer").textContent).toBe("Only people in this chat and Research crew can open these."))
  })
})

describe("Artifacts footer from the server (P6 audience)", () => {
  const tab = (extra: Partial<Parameters<typeof V5ArtifactsTab>[0]> = {}) =>
    <V5ArtifactsTab agentId="a1" agentName="Scout" crewName="Research crew" workspaceId="ws" chatId="c" viewerId="u" runActive={false} {...extra} />
  const audienceCalls = () => api.fetch.mock.calls.filter(([url]) => String(url).includes("/artifacts-audience"))
  const serve = (audience: () => Promise<Response>) => api.fetch.mockImplementation((url: string) => String(url).includes("/artifacts-audience") ? audience() : json([]))
  const footer = () => screen.getByTestId("v5-artifacts-footer").textContent

  it("confirmed: names the crew the server returned, for the pages listed", async () => {
    sheets.ids = ["p1", "p2"]
    serve(() => json({ audience_confirmed: true, crew_name: "Finance", outside_readers: 0, reasons: [] }))
    render(tab())
    await waitFor(() => expect(footer()).toBe("Only people in this chat and Finance can open these."))
    expect(audienceCalls()[0][0]).toBe("/api/v1/chats/c/artifacts-audience?workspace_id=ws&page_id=p1&page_id=p2")
  })

  it("loading, unconfirmed and a failed read keep the neutral footer", async () => {
    serve(() => new Promise(() => {}))
    const loading = render(tab())
    expect(footer()).toBe(ARTIFACTS_NEUTRAL_FOOTER)
    loading.unmount()

    serve(() => json({ audience_confirmed: false, crew_name: "Finance", outside_readers: 12, reasons: ["agent_files_workspace_readable"] }))
    const unconfirmed = render(tab())
    await waitFor(() => expect(audienceCalls().length).toBeGreaterThan(1))
    await act(async () => {})
    expect(footer()).toBe(ARTIFACTS_NEUTRAL_FOOTER)
    unconfirmed.unmount()

    serve(() => json({ error: "boom" }, 500))
    render(tab())
    await waitFor(() => expect(audienceCalls().length).toBeGreaterThan(2))
    await act(async () => {})
    expect(footer()).toBe(ARTIFACTS_NEUTRAL_FOOTER)
  })

  it("reads again after the agent's run completes", async () => {
    let confirmed = false
    serve(() => json({ audience_confirmed: confirmed, crew_name: "Finance", outside_readers: null, reasons: confirmed ? [] : ["page_shared_beyond_chat"] }))
    render(tab())
    await waitFor(() => expect(audienceCalls()).toHaveLength(1))
    confirmed = true
    act(() => realtime.handlers.get("run.completed")?.({ payload: { agent_id: "other" } }))
    expect(audienceCalls()).toHaveLength(1)
    act(() => realtime.handlers.get("run.completed")?.({ payload: { agent_id: "a1" } }))
    await waitFor(() => expect(footer()).toBe("Only people in this chat and Finance can open these."))
    expect(audienceCalls()).toHaveLength(2)
  })
})

describe("Files (P9, D4)", () => {
  const ALL = ["read", "write", "organize", "share", "purge"]
  const row = (path: string, extra: Record<string, unknown> = {}) => ({
    path, name: path.split("/").pop(), size: 10, is_dir: false, mod_time: "", place: path.startsWith("crews/") ? "crew_shared" : "agent_home", actions: ALL, ...extra,
  })
  const dir = (path: string, extra: Record<string, unknown> = {}) => row(path, { is_dir: true, size: 0, ...extra })
  const listing = (rows: unknown[], folder = "read,write,organize,share") => Promise.resolve(new Response(JSON.stringify(rows), { status: 200, headers: { "Content-Type": "application/json", "X-Crewship-Folder-Actions": folder } }))

  function server(opts: { put?: (url: string, init: RequestInit) => Promise<Response>; folder?: string; home?: unknown[]; attachments?: unknown[] } = {}) {
    api.fetch.mockImplementation((url: string, init?: RequestInit) => {
      if (init?.method === "PUT") return opts.put ? opts.put(url, init) : json({})
      if (url.startsWith("/api/v1/agents/")) return json({ crew_id: "c1", crew_name: "Research crew", slug: "sam", name: "Sam" })
      if (init?.method === "POST") return json({})
      if (url.includes("/files/activity")) return json([])
      if (url.includes("subdir=sam%2Fattachments")) return listing(opts.attachments ?? [dir("c1/sam/attachments/chat1/att9", { place: "chat", actions: ["read"] }), row("c1/sam/attachments/chat1/att9/brief.pdf", { place: "chat", actions: ["read"] })], "read")
      if (url.includes("subdir=sam%2Fruns")) return listing([row("c1/sam/runs/r1.log", { place: "runs", actions: ["read"] })], "read")
      if (url.includes("subdir=sam%2Finputs")) return listing([row("c1/sam/inputs/Loan book.xlsx", { size: 2516582 })], opts.folder)
      if (url.includes("subdir=sam")) return listing(opts.home ?? [dir("c1/sam/inputs"), row("c1/sam/notes.md", { size: 6144 }), dir("c1/sam/attachments"), dir("c1/sam/runs"), dir("c1/sam/.claude")], opts.folder)
      if (url.includes("subdir=shared")) return listing([row("crews/c1/shared/team.csv")], opts.folder)
      return listing([dir("c1/sam"), dir("c1/alex")])
    })
  }
  const puts = () => api.fetch.mock.calls.filter(([, init]) => (init as RequestInit | undefined)?.method === "PUT")

  const dropFiles = (target: Element, files: File[]) => fireEvent.drop(target, { dataTransfer: { files, types: ["Files"] } })
  const confirmUpload = async (name: RegExp = /^Upload \d+ files?$/) => {
    const button = await screen.findByRole("button", { name }) as HTMLButtonElement
    await waitFor(() => expect(button.disabled).toBe(false))
    fireEvent.click(button)
  }

  it("is one list: this chat, the agent's files and Crew shared, each saying who sees it, with no place to switch", async () => {
    server()
    render(<V5FilesTab agentId="a1" workspaceId="ws" chatId="chat1" onAddFileToMessage={vi.fn()} />)
    expect(await screen.findByText("notes.md")).toBeTruthy()
    expect(await screen.findByText("team.csv")).toBeTruthy()
    expect(await screen.findByText("brief.pdf")).toBeTruthy()
    // An attachment's id folder is storage layout, not something to read.
    expect(screen.queryByText("att9")).toBeNull()
    expect(api.fetch.mock.calls.map(([url]) => String(url)).some(url => url.includes("subdir=sam%2Fattachments%2Fchat1") && url.includes("recursive=true"))).toBe(true)
    // Harbor 4: This chat first, then the agent's files by origin, then Crew shared.
    expect([...document.querySelectorAll("[data-section]")].map(el => el.getAttribute("data-section"))).toEqual(["chat", "home", "shared"])
    expect(screen.getByTestId("crew-files-audience-chat").textContent).toBe("Visible to chat participants")
    expect(screen.getByTestId("crew-files-audience-home").textContent).toBe("Visible to Research crew members")
    expect(screen.getByTestId("crew-files-audience-shared").textContent).toBe("Visible to everyone in Research crew")
    expect(screen.queryByRole("radiogroup", { name: "Place" })).toBeNull()
    // New folder is one step away, not on the toolbar.
    expect(screen.queryByRole("button", { name: "New folder" })).toBeNull()
  })

  it("keeps This chat in view while nothing is attached, and says what will show up there", async () => {
    server({ attachments: [] })
    render(<V5FilesTab agentId="a1" workspaceId="ws" chatId="chat1" onAddFileToMessage={vi.fn()} />)
    expect(await screen.findByText("notes.md")).toBeTruthy()
    expect(await screen.findByText("team.csv")).toBeTruthy()
    expect([...document.querySelectorAll("[data-section]")].map(el => el.getAttribute("data-section"))).toEqual(["chat", "home", "shared"])
    expect(await screen.findByText("Files sent in this chat, and the ones the agent makes, show up here.")).toBeTruthy()
    expect(screen.queryByRole("treeitem", { name: /Runs/ })).toBeNull()
  })

  it("keeps attachments, runs and dot-folders out of the agent's files; a click selects, and the card below adds or opens the file", async () => {
    server()
    const add = vi.fn()
    const preview = vi.fn()
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={add} onPreviewFile={preview} />)
    expect(await screen.findByText("notes.md")).toBeTruthy()
    expect(document.querySelector("[data-section=chat]")).toBeNull()
    expect(screen.queryByText("attachments")).toBeNull()
    expect(screen.queryByText("runs")).toBeNull()
    expect(screen.queryByText(".claude")).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "More file actions" }))
    fireEvent.click(screen.getByRole("menuitem", { name: "Show hidden files" }))
    expect(screen.getByText(".claude")).toBeTruthy()
    fireEvent.click(screen.getByRole("button", { name: "Add notes.md to chat" }))
    expect(add).toHaveBeenCalledWith(expect.objectContaining({ path: "c1/sam/notes.md", name: "notes.md", size: 6144, crewId: "c1" }))
    const opener = screen.getByRole("treeitem", { name: /notes\.md/ })
    fireEvent.click(opener)
    expect(preview).not.toHaveBeenCalled()
    const peek = within(screen.getByTestId("crew-files-peek"))
    expect(peek.getByText(/Sam’s files · visible to Research crew members/)).toBeTruthy()
    fireEvent.click(peek.getByRole("button", { name: "Open" }))
    expect(preview).toHaveBeenCalledWith({ path: "c1/sam/notes.md", name: "notes.md", size: 6144, crewId: "c1", canEdit: true, where: "Sam’s files · visible to Research crew members" }, opener)
    // A listing never carries `path`: the route reads `subdir`.
    expect(api.fetch.mock.calls.map(([url]) => String(url)).filter(url => /\/files\?/.test(url)).every(url => !/[?&]path=/.test(url))).toBe(true)
  })

  it("opens a folder in place, under its own row", async () => {
    server()
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    const folder = await screen.findByRole("treeitem", { name: /inputs/ })
    expect(folder.getAttribute("aria-expanded")).toBe("false")
    fireEvent.click(folder)
    expect(await screen.findByText("Loan book.xlsx")).toBeTruthy()
    expect(folder.getAttribute("aria-expanded")).toBe("true")
    // Loose files is level 1, its folders level 2, what they hold level 3.
    expect(screen.getByRole("treeitem", { name: /Loan book/ }).getAttribute("aria-level")).toBe("3")
    expect(screen.getByText("notes.md")).toBeTruthy()
  })

  it("a drop asks first: the folder it was dropped on is the target, with who sees it, and nothing is sent until Upload", async () => {
    server()
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    const folder = (await screen.findByRole("treeitem", { name: /inputs/ })).closest("[data-path]")!
    const file = new File(["a,b"], "rates.csv", { type: "text/csv" })
    dropFiles(folder, [file])
    const dialog = within(await screen.findByTestId("crew-files-upload"))
    expect((dialog.getByRole("radio", { name: /inputs · folder in Sam’s files/ }) as HTMLInputElement).checked).toBe(true)
    expect(dialog.getByRole("radio", { name: /Crew shared.*Visible to everyone in Research crew/ })).toBeTruthy()
    expect(puts()).toHaveLength(0)
    await confirmUpload()
    await waitFor(() => expect(api.fetch).toHaveBeenCalledWith("/api/v1/crews/c1/files/save?workspace_id=ws&path=c1%2Fsam%2Finputs%2Frates.csv", expect.objectContaining({ method: "PUT", body: file })))
    expect((puts()[0][1] as RequestInit).headers).toMatchObject({ "If-None-Match": "*" })
    await waitFor(() => expect(screen.getByTestId("crew-files-status").textContent).toBe("rates.csv is in the inputs folder."))
  })

  it("a taken name keeps both unless told otherwise; a script is said to be stored, not run; an oversized file is not sent", async () => {
    server()
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    await screen.findByText("notes.md")
    const big = new File(["x"], "big.bin")
    Object.defineProperty(big, "size", { value: 81 * 1024 * 1024 })
    dropFiles(screen.getByTestId("crew-files"), [new File(["x"], "notes.md"), new File(["#!/bin/sh"], "run.sh"), big])
    const dialog = within(await screen.findByTestId("crew-files-upload"))
    expect(dialog.getByText("This name is taken here.")).toBeTruthy()
    expect(dialog.getByRole("radio", { name: "Keep both" }).getAttribute("aria-checked")).toBe("true")
    expect(dialog.getByText("Script. It is saved as a file; uploading doesn’t run it.")).toBeTruthy()
    expect(dialog.getByText(/is over the 80\.0 MB limit\. It won’t be uploaded\./)).toBeTruthy()
    await confirmUpload(/^Upload 2 files$/)
    await waitFor(() => expect(puts()).toHaveLength(2))
    expect(puts().map(([url]) => String(url))).toEqual([
      "/api/v1/crews/c1/files/save?workspace_id=ws&path=c1%2Fsam%2Fnotes%20(2).md",
      "/api/v1/crews/c1/files/save?workspace_id=ws&path=c1%2Fsam%2Frun.sh",
    ])
    await waitFor(() => expect(screen.getByTestId("crew-files-status").textContent).toContain("Saved under a new name: notes (2).md."))
  })

  it("Replace is bound to the version listed: with an ETag it sends If-Match, and a name held by a folder can't be replaced", async () => {
    server({ home: [dir("c1/sam/inputs"), row("c1/sam/notes.md", { etag: "\"v7\"" })] })
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    await screen.findByText("notes.md")
    dropFiles(screen.getByTestId("crew-files"), [new File(["x"], "notes.md"), new File(["x"], "inputs")])
    const dialog = within(await screen.findByTestId("crew-files-upload"))
    const replace = dialog.getAllByRole("radio", { name: "Replace" }) as HTMLButtonElement[]
    expect(replace.map(b => b.disabled)).toEqual([false, true])
    expect(dialog.getByText("A folder has this name.")).toBeTruthy()
    fireEvent.click(replace[0])
    fireEvent.click(dialog.getAllByRole("radio", { name: "Skip" })[1])
    await confirmUpload(/^Upload 1 file$/)
    await waitFor(() => expect(puts()).toHaveLength(1))
    expect(String(puts()[0][0])).toContain("path=c1%2Fsam%2Fnotes.md")
    expect((puts()[0][1] as RequestInit).headers).toMatchObject({ "If-Match": "\"v7\"" })
  })

  it("a name taken since the folder was listed is kept under a new name, never overwritten", async () => {
    let first = true
    server({ put: (url) => { if (first && url.includes("fresh.md")) { first = false; return json({ error: "name_taken" }, 409) } return json({}) } })
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    await screen.findByText("notes.md")
    dropFiles(screen.getByTestId("crew-files"), [new File(["x"], "fresh.md")])
    await confirmUpload()
    await waitFor(() => expect(puts().map(([url]) => String(url))).toContain("/api/v1/crews/c1/files/save?workspace_id=ws&path=c1%2Fsam%2Ffresh%20(2).md"))
    expect(puts().every(([, init]) => ((init as RequestInit).headers as Record<string, string>)["If-None-Match"] === "*")).toBe(true)
  })

  it("is read-only where the server allows no write: no Upload, no drop, and it says so", async () => {
    server({ folder: "read" })
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    await screen.findByText("notes.md")
    await screen.findByText("team.csv")
    expect(screen.getByTestId("crew-files-readonly").textContent).toBe("Read-only")
    expect(screen.queryByRole("button", { name: "Upload" })).toBeNull()
    dropFiles(screen.getByTestId("crew-files"), [new File(["a"], "x.csv")])
    await act(async () => {})
    expect(screen.queryByTestId("crew-files-upload")).toBeNull()
    expect(puts()).toHaveLength(0)
    expect(screen.getByTestId("crew-files-status").textContent).toBe("Read-only: you can open and download files here, not upload.")
  })

  it("follows the server, not the workspace role: a MEMBER with write on this folder may upload", async () => {
    workspace.role = "MEMBER"
    server()
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    await screen.findByText("notes.md")
    expect(screen.getByRole("button", { name: "Upload" })).toBeTruthy()
  })

  it("when the server refuses a write it says why with the next step, and stops offering that place", async () => {
    server({ put: () => json({ error: "Forbidden" }, 403) })
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    await screen.findByText("notes.md")
    dropFiles(screen.getByTestId("crew-files"), [new File(["a"], "x.csv")])
    await confirmUpload()
    await waitFor(() => expect(screen.getByTestId("crew-files-status").textContent).toBe("x.csv wasn’t uploaded. Forbidden. Ask a crew manager or a workspace admin for write access."))
    expect(screen.queryByRole("button", { name: /^Retry/ })).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "More file actions" }))
    expect(screen.queryByRole("menuitem", { name: "New folder in Sam’s files" })).toBeNull()
    expect(screen.getByRole("menuitem", { name: "New folder in Crew shared" })).toBeTruthy()
  })

  it("says which files landed and retries only the ones that failed", async () => {
    let fail = true
    server({ put: (url) => url.includes("b.csv") && fail ? Promise.reject(new TypeError("Failed to fetch")) : json({}) })
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    await screen.findByText("notes.md")
    dropFiles(screen.getByTestId("crew-files"), [new File(["a"], "a.csv"), new File(["b"], "b.csv")])
    await confirmUpload()
    await waitFor(() => expect(screen.getByTestId("crew-files-status").textContent).toContain("1 of 2 files weren’t uploaded."))
    expect(screen.getByTestId("crew-files-status").textContent).toContain("In Sam’s files: a.csv.")
    fail = false
    fireEvent.click(screen.getByRole("button", { name: "Retry b.csv" }))
    await waitFor(() => expect(screen.getByTestId("crew-files-status").textContent).toBe("b.csv is in Sam’s files."))
    expect(puts()).toHaveLength(3)
    expect(String(puts()[2][0])).toContain("path=c1%2Fsam%2Fb.csv")
  })

  it("a new folder is named in the list, in the place chosen from More", async () => {
    server()
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    await screen.findByText("notes.md")
    fireEvent.click(screen.getByRole("button", { name: "More file actions" }))
    fireEvent.click(screen.getByRole("menuitem", { name: "New folder in Sam’s files" }))
    const input = screen.getByRole("textbox", { name: "Folder name" })
    fireEvent.change(input, { target: { value: "reports" } })
    fireEvent.keyDown(input, { key: "Enter" })
    const posts = () => api.fetch.mock.calls.filter(([, init]) => (init as RequestInit | undefined)?.method === "POST")
    await waitFor(() => expect(posts()).toHaveLength(1))
    expect(String(posts()[0][0])).toBe("/api/v1/crews/c1/files/mkdir?workspace_id=ws")
    expect(JSON.parse(String((posts()[0][1] as RequestInit).body))).toEqual({ path: "c1/sam/reports" })
  })

  it("without a chat, Run records and Trash wait in the footer, each with a way back", async () => {
    server()
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    await screen.findByText("notes.md")
    fireEvent.click(screen.getByRole("button", { name: "Run records" }))
    expect(screen.getByRole("heading", { name: "Run records" })).toBeTruthy()
    expect(await screen.findByText("r1.log")).toBeTruthy()
    expect(screen.queryByRole("radiogroup", { name: "Place" })).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "Back to files" }))
    expect(await screen.findByText("notes.md")).toBeTruthy()
    fireEvent.click(screen.getByRole("button", { name: "Trash" }))
    expect(screen.getByRole("heading", { name: "Trash" })).toBeTruthy()
  })

  it("drop status and type icons", () => {
    expect(dropStatus(["a.csv", "b.csv"], 0)).toEqual({ kind: "done", text: "2 files are in the crew folder." })
    expect(dropStatus(["a.csv"], 1, "You don’t have access.")).toEqual({ kind: "failed", text: "a.csv wasn’t uploaded. You don’t have access." })
    expect(dropStatus(["a", "b", "c"], 2)?.text).toBe("2 of 3 files weren’t uploaded.")
    expect(fileKindIcon("Loan book.xlsx")).not.toBe(fileKindIcon("overdue.py"))
    expect(fileKindIcon("report.pdf")).toBe(fileKindIcon("notes.md"))
    const a = new File(["a"], "a.csv"), b = new File(["b"], "b.csv"), c = new File(["c"], "c.csv")
    expect(uploadStatus({ succeeded: [a], staged: [], failed: [{ file: b, message: "Too large.", status: 413 }, { file: c, message: "Forbidden.", status: 403 }] }, "Crew shared"))
      .toEqual({ kind: "failed", text: "2 of 3 files weren’t uploaded. In Crew shared: a.csv.", failures: [{ name: "b.csv", message: "Too large." }, { name: "c.csv", message: "Forbidden." }] })
    // An idle crew accepts the file and says when the agent sees it.
    expect(uploadStatus({ succeeded: [a], staged: [a], failed: [] }, "Alex’s home", "Alex"))
      .toEqual({ kind: "done", text: "a.csv is in Alex’s home. The crew is idle, so Alex sees it when the crew next starts." })
    expect(uploadStatus({ succeeded: [a, b], staged: [b], failed: [] }, "Crew shared", "Alex")?.text)
      .toMatch(/The crew is idle, so Alex sees b\.csv when the crew next starts\.$/)
  })
})

describe("restricted chats (P13, V15)", () => {
  it("have no panel and a stated alternative for things that would open in it", () => {
    expect(v5PanelAvailable("trusted")).toBe(true)
    expect(v5PanelAvailable("restricted")).toBe(false)
    expect(v5OpenInPanel("restricted")).toEqual({ mode: "unavailable", reason: V5_RESTRICTED_OPEN_REASON, download: true })
    expect(v5OpenInPanel("pending").mode).toBe("checking")
    expect(v5OpenInPanel("trusted")).toEqual({ mode: "panel" })
  })
})

describe("formatFileSize", () => {
  it("reads like the prototype", () => {
    expect(formatFileSize(512)).toBe("512 B")
    expect(formatFileSize(901120)).toBe("880 KB")
    expect(formatFileSize(2516582)).toBe("2.4 MB")
    expect(formatFileSize(undefined)).toBe("")
  })
})
