import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react"

const api = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api.fetch }))
vi.mock("@/lib/toast", () => ({ toast: { error: vi.fn(), success: vi.fn(), info: vi.fn() } }))
const realtime = vi.hoisted(() => ({ handlers: new Map<string, (event: { payload: Record<string, unknown> }) => void>() }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEventSafe: (type: string, fn: (event: { payload: Record<string, unknown> }) => void) => { realtime.handlers.set(type, fn) }, useRealtimeChannelSafe: () => {} }))
vi.mock("@/hooks/use-pages", () => ({ usePage: (_ws: string, slug: string) => ({ page: { id: slug.slice(1), name: "Overdue loans", artifactKind: "sheet" } }) }))
const sheets = vi.hoisted(() => ({ ids: [] as string[] }))
vi.mock("../../artifact-context/sheet/use-conversation-sheets", () => ({ useConversationSheets: () => sheets.ids }))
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

  function server(opts: { put?: (url: string, init: RequestInit) => Promise<Response>; folder?: string; home?: unknown[] } = {}) {
    api.fetch.mockImplementation((url: string, init?: RequestInit) => {
      if (init?.method === "PUT") return opts.put ? opts.put(url, init) : json({})
      if (url.startsWith("/api/v1/agents/")) return json({ crew_id: "c1", crew_name: "Research crew", slug: "sam", name: "Sam" })
      if (url.includes("/files/activity")) return json([])
      if (url.includes("subdir=sam%2Finputs")) return listing([row("c1/sam/inputs/Loan book.xlsx", { size: 2516582 })], opts.folder)
      if (url.includes("subdir=sam")) return listing(opts.home ?? [dir("c1/sam/inputs"), row("c1/sam/notes.md", { size: 6144 }), dir("c1/sam/attachments"), dir("c1/sam/runs"), dir("c1/sam/.claude")], opts.folder)
      if (url.includes("subdir=shared")) return listing([row("crews/c1/shared/team.csv")], opts.folder)
      return listing([dir("c1/sam"), dir("c1/alex")])
    })
  }
  const puts = () => api.fetch.mock.calls.filter(([, init]) => (init as RequestInit | undefined)?.method === "PUT")

  it("opens on the agent's home, keeps attachments, runs and dot-folders out of it, and + adds the file with its content path", async () => {
    server()
    const add = vi.fn()
    const preview = vi.fn()
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={add} onPreviewFile={preview} />)
    expect(await screen.findByText("notes.md")).toBeTruthy()
    expect(screen.getByTestId("crew-files-audience").textContent).toBe("Visible to Research crew members")
    expect(screen.queryByText("attachments")).toBeNull()
    expect(screen.queryByText("runs")).toBeNull()
    expect(screen.queryByText(".claude")).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "View options" }))
    fireEvent.click(screen.getByRole("checkbox", { name: /Show hidden files/ }))
    expect(screen.getByText(".claude")).toBeTruthy()
    fireEvent.click(screen.getByRole("button", { name: "Add notes.md to chat" }))
    expect(add).toHaveBeenCalledWith({ path: "c1/sam/notes.md", name: "notes.md", size: 6144, crewId: "c1" })
    const opener = screen.getByRole("gridcell", { name: /notes\.md/ })
    fireEvent.click(opener)
    expect(preview).toHaveBeenCalledWith({ path: "c1/sam/notes.md", name: "notes.md", size: 6144, crewId: "c1" }, opener)
    // A listing never carries `path`: the route reads `subdir`.
    expect(api.fetch.mock.calls.map(([url]) => String(url)).filter(url => /\/files\?/.test(url)).every(url => !/[?&]path=/.test(url))).toBe(true)
  })

  it("opens a folder in place with a breadcrumb, and goes to Crew shared from the place list", async () => {
    server()
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    fireEvent.click(await screen.findByRole("gridcell", { name: /inputs/ }))
    expect(await screen.findByText("Loan book.xlsx")).toBeTruthy()
    expect(screen.getByRole("navigation", { name: "Folder" }).textContent).toContain("inputs")
    fireEvent.click(screen.getByRole("radio", { name: "Shared" }))
    expect(await screen.findByText("team.csv")).toBeTruthy()
    expect(screen.getByTestId("crew-files-audience").textContent).toBe("Visible to everyone in Research crew")
  })

  it("uploads a drop on a folder into that folder, never over a file that is there", async () => {
    server()
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    const folder = (await screen.findByRole("gridcell", { name: /inputs/ })).closest("[role=row]")!
    const file = new File(["a,b"], "rates.csv", { type: "text/csv" })
    fireEvent.drop(folder, { dataTransfer: { files: [file], types: ["Files"] } })
    await waitFor(() => expect(api.fetch).toHaveBeenCalledWith("/api/v1/crews/c1/files/save?workspace_id=ws&path=c1%2Fsam%2Finputs%2Frates.csv", expect.objectContaining({ method: "PUT", body: file })))
    expect((puts()[0][1] as RequestInit).headers).toMatchObject({ "If-None-Match": "*" })
    await waitFor(() => expect(screen.getByTestId("crew-files-status").textContent).toBe("rates.csv is in the inputs folder."))
  })

  it("asks Replace, Keep both or Skip when the name is taken, and Keep both saves under a free name", async () => {
    let first = true
    server({ put: (url) => { if (first && url.includes("notes.md")) { first = false; return json({ error: "name_taken", detail: "notes.md already exists." }, 409) } return json({}) } })
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    await screen.findByText("notes.md")
    fireEvent.drop(screen.getByTestId("crew-files"), { dataTransfer: { files: [new File(["x"], "notes.md")], types: ["Files"] } })
    expect(await screen.findByTestId("crew-files-conflict")).toBeTruthy()
    fireEvent.click(screen.getByRole("button", { name: "Keep both" }))
    await waitFor(() => expect(puts().map(([url]) => String(url))).toContain("/api/v1/crews/c1/files/save?workspace_id=ws&path=c1%2Fsam%2Fnotes%20(2).md"))
  })

  it("Replace is bound to the version seen: with an ETag it sends If-Match, without one it is not offered", async () => {
    server({ put: (url, init) => {
      const h = (init?.headers ?? {}) as Record<string, string>
      if (h["If-None-Match"] === "*" && url.includes("notes.md")) return json({ error: "name_taken", etag: "\"v7\"" }, 409)
      if (h["If-None-Match"] === "*" && url.includes("inputs")) return json({ error: "name_taken" }, 409)
      return json({})
    } })
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    await screen.findByText("notes.md")
    fireEvent.drop(screen.getByTestId("crew-files"), { dataTransfer: { files: [new File(["x"], "notes.md")], types: ["Files"] } })
    await screen.findByTestId("crew-files-conflict")
    fireEvent.click(screen.getByRole("button", { name: "Replace" }))
    await waitFor(() => expect(puts().some(([, init]) => ((init as RequestInit).headers as Record<string, string>)["If-Match"] === "\"v7\"")).toBe(true))

    // A folder holds the name "inputs": no version to bind Replace to.
    fireEvent.drop(screen.getByTestId("crew-files"), { dataTransfer: { files: [new File(["x"], "inputs")], types: ["Files"] } })
    await screen.findByTestId("crew-files-conflict")
    const before = puts().length
    const replace = screen.getByRole("button", { name: "Replace" }) as HTMLButtonElement
    expect(replace.disabled).toBe(true)
    fireEvent.click(replace)
    await act(async () => {})
    expect(puts()).toHaveLength(before)
    expect(screen.getByTestId("crew-files-conflict").textContent).toContain("can't be replaced")
  })

  it("is read-only where the server allows no write: no Upload, no drop, and it says so", async () => {
    server({ folder: "read" })
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    await screen.findByText("notes.md")
    expect(screen.getByTestId("crew-files-readonly").textContent).toBe("Read-only")
    expect(screen.queryByRole("button", { name: /Upload/ })).toBeNull()
    fireEvent.drop(screen.getByTestId("crew-files"), { dataTransfer: { files: [new File(["a"], "x.csv")], types: ["Files"] } })
    await act(async () => {})
    expect(puts()).toHaveLength(0)
    expect(screen.getByTestId("crew-files-status").textContent).toBe("Read-only: you can open and download files here, not change them.")
  })

  it("follows the server, not the workspace role: a MEMBER with write on this folder may upload", async () => {
    workspace.role = "MEMBER"
    server()
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    await screen.findByText("notes.md")
    expect(screen.getByRole("button", { name: /Upload/ })).toBeTruthy()
  })

  it("turns read-only when the server refuses a write, and says why with the next step", async () => {
    server({ put: () => json({ error: "Forbidden" }, 403) })
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    await screen.findByText("notes.md")
    fireEvent.drop(screen.getByTestId("crew-files"), { dataTransfer: { files: [new File(["a"], "x.csv")], types: ["Files"] } })
    await waitFor(() => expect(screen.getByTestId("crew-files-status").textContent).toBe("x.csv wasn’t uploaded. Forbidden. Ask a crew manager or a workspace admin for write access."))
    expect(screen.getByTestId("crew-files-readonly")).toBeTruthy()
    expect(screen.queryByRole("button", { name: /^Retry/ })).toBeNull()
  })

  it("says which files landed and retries only the ones that failed", async () => {
    let fail = true
    server({ put: (url) => url.includes("b.csv") && fail ? Promise.reject(new TypeError("Failed to fetch")) : json({}) })
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    await screen.findByText("notes.md")
    fireEvent.drop(screen.getByTestId("crew-files"), { dataTransfer: { files: [new File(["a"], "a.csv"), new File(["b"], "b.csv")], types: ["Files"] } })
    await waitFor(() => expect(screen.getByTestId("crew-files-status").textContent).toContain("1 of 2 files weren’t uploaded."))
    expect(screen.getByTestId("crew-files-status").textContent).toContain("In Sam · home: a.csv.")
    fail = false
    fireEvent.click(screen.getByRole("button", { name: "Retry b.csv" }))
    await waitFor(() => expect(screen.getByTestId("crew-files-status").textContent).toBe("b.csv is in Sam · home."))
    expect(puts()).toHaveLength(3)
    expect(String(puts()[2][0])).toContain("path=c1%2Fsam%2Fb.csv")
  })

  it("offers This chat and a read-only Runs place in a chat, and no other agent's home", async () => {
    server()
    render(<V5FilesTab agentId="a1" workspaceId="ws" chatId="chat1" onAddFileToMessage={vi.fn()} />)
    await screen.findByText("notes.md")
    const tabs = within(screen.getByRole("radiogroup", { name: "Place" })).getAllByRole("radio").map(o => o.textContent)
    expect(tabs).toEqual(["Chat", "Home", "Shared", "Runs", "Trash"])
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
