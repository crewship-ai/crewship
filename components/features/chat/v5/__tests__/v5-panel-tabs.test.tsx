import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"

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
vi.mock("../../chat-agent-context", () => ({ useChatAgent: () => ({ id: "a1", name: "Scout", crewId: "c1", slug: "scout" }) }))

import { useArtifactStore } from "@/stores/artifact-store"
import { V5ArtifactsTab, ARTIFACTS_EMPTY_MADE, ARTIFACTS_NEUTRAL_FOOTER, artifactsEmptyShared } from "../panel/tabs/artifacts-tab"
import { V5FilesTab, dropStatus, fileKindIcon } from "../panel/tabs/files-tab"
import { formatFileSize } from "../panel/tabs/format"
import { v5OpenInPanel, v5PanelAvailable, V5_RESTRICTED_OPEN_REASON } from "../panel/restricted"

const json = (body: unknown, status = 200) => Promise.resolve(new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } }))

beforeEach(() => {
  api.fetch.mockReset()
  sheets.ids = []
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

describe("Files (P9)", () => {
  function crew() {
    api.fetch.mockImplementation((url: string, init?: RequestInit) => {
      if (init?.method === "PUT") return Promise.resolve(new Response("{}", { status: 200 }))
      if (url.startsWith("/api/v1/agents/")) return json({ crew_id: "c1", crew_name: "Research crew" })
      if (url.includes("subdir=inputs")) return json([{ path: "c1/inputs/Loan book.xlsx", name: "Loan book.xlsx", size: 2516582, is_dir: false, mod_time: "" }])
      return json([{ path: "c1/inputs", name: "inputs", size: 0, is_dir: true, mod_time: "" }, { path: "c1/notes.md", name: "notes.md", size: 6144, is_dir: false, mod_time: "" }])
    })
  }

  it("shows the crew folder as a tree with sizes, folders open and close, and + adds the file to the message", async () => {
    crew()
    const add = vi.fn()
    const preview = vi.fn()
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={add} onPreviewFile={preview} />)
    expect(await screen.findByText("notes.md")).toBeTruthy()
    expect(screen.getByText("6 KB")).toBeTruthy()
    fireEvent.click(screen.getByRole("button", { name: /inputs/ }))
    expect(await screen.findByText("Loan book.xlsx")).toBeTruthy()
    expect(screen.getByText("2.4 MB")).toBeTruthy()
    const previewButton = screen.getByRole("button", { name: "Preview Loan book.xlsx" })
    fireEvent.click(previewButton)
    expect(preview).toHaveBeenCalledWith({ path: "c1/inputs/Loan book.xlsx", name: "Loan book.xlsx", size: 2516582, crewId: "c1" }, previewButton)
    expect(add).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole("button", { name: "Add Loan book.xlsx to your message" }))
    expect(add).toHaveBeenCalledWith({ path: "c1/inputs/Loan book.xlsx", name: "Loan book.xlsx", size: 2516582, crewId: "c1" })
    expect(preview).toHaveBeenCalledTimes(1)
    fireEvent.click(screen.getByRole("button", { name: /inputs/ }))
    expect(screen.queryByText("Loan book.xlsx")).toBeNull()
  })

  it("uploads a dropped file into the folder it was dropped on", async () => {
    crew()
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    const folder = (await screen.findByRole("button", { name: /inputs/ })).closest("li")!
    const file = new File(["a,b"], "rates.csv", { type: "text/csv" })
    fireEvent.drop(folder, { dataTransfer: { files: [file], types: ["Files"] } })
    await waitFor(() => expect(api.fetch).toHaveBeenCalledWith("/api/v1/crews/c1/files/save?workspace_id=ws&path=inputs%2Frates.csv", expect.objectContaining({ method: "PUT", body: file })))
  })

  it("says what the drop did in the tab, once, and shows the breadcrumb", async () => {
    crew()
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    const folder = (await screen.findByRole("button", { name: /inputs/ })).closest("li")!
    expect(screen.getByRole("navigation", { name: "Folder" }).textContent).toBe("Research crew/workspace")
    fireEvent.drop(folder, { dataTransfer: { files: [new File(["a"], "rates.csv")], types: ["Files"] } })
    await waitFor(() => expect(screen.getByTestId("v5-files-status").textContent).toBe("rates.csv is in the inputs folder."))
    expect(screen.getByTestId("v5-files-status").dataset.state).toBe("done")
  })

  it("opens in the agent's home folder, hides dot-folders, and switches to the whole crew workspace", async () => {
    api.fetch.mockImplementation((url: string, init?: RequestInit) => {
      if (init?.method === "PUT") return Promise.resolve(new Response("{}", { status: 200 }))
      if (url.startsWith("/api/v1/agents/")) return json({ crew_id: "c1", crew_name: "Research crew", slug: "sam", name: "Sam" })
      if (url.includes("subdir=sam")) return json([{ path: "c1/sam/.claude", name: ".claude", size: 0, is_dir: true, mod_time: "" }, { path: "c1/sam/report.pdf", name: "report.pdf", size: 1024, is_dir: false, mod_time: "" }])
      return json([{ path: "c1/sam", name: "sam", size: 0, is_dir: true, mod_time: "" }, { path: "c1/notes.md", name: "notes.md", size: 6144, is_dir: false, mod_time: "" }])
    })
    render(<V5FilesTab agentId="a1" workspaceId="ws" onAddFileToMessage={vi.fn()} />)
    expect(await screen.findByText("report.pdf")).toBeTruthy()
    expect(screen.getByRole("navigation", { name: "Folder" }).textContent).toBe("Sam/home")
    expect(screen.getByRole("radio", { name: "Sam" }).getAttribute("aria-checked")).toBe("true")
    expect(screen.queryByText(".claude")).toBeNull()
    expect(screen.getByTestId("v5-files-status").textContent).toBe("Drop files here to put them in Sam’s folder.")
    fireEvent.click(screen.getByRole("checkbox", { name: /Show hidden files/ }))
    expect(screen.getByText(".claude")).toBeTruthy()
    fireEvent.drop(screen.getByTestId("v5-files-status").parentElement!, { dataTransfer: { files: [new File(["a"], "x.csv")], types: ["Files"] } })
    await waitFor(() => expect(api.fetch).toHaveBeenCalledWith("/api/v1/crews/c1/files/save?workspace_id=ws&path=sam%2Fx.csv", expect.objectContaining({ method: "PUT" })))
    fireEvent.click(screen.getByRole("radio", { name: "Crew" }))
    expect(await screen.findByText("notes.md")).toBeTruthy()
    expect(screen.getByRole("navigation", { name: "Folder" }).textContent).toBe("Research crew/workspace")
    expect(screen.getByTestId("v5-files-status").textContent).toBe("Drop files here to put them in the crew folder.")
  })

  it("drop status and type icons", () => {
    expect(dropStatus(["a.csv", "b.csv"], 0)).toEqual({ kind: "done", text: "2 files are in the crew folder." })
    expect(dropStatus(["a.csv"], 1, "You don’t have access.")).toEqual({ kind: "failed", text: "a.csv wasn’t uploaded. You don’t have access." })
    expect(dropStatus(["a", "b", "c"], 2)?.text).toBe("2 of 3 files weren’t uploaded.")
    expect(fileKindIcon("Loan book.xlsx")).not.toBe(fileKindIcon("overdue.py"))
    expect(fileKindIcon("report.pdf")).toBe(fileKindIcon("notes.md"))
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
