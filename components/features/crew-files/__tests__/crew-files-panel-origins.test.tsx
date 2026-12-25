import { beforeEach, describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react"

const api = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api.fetch, broadcastSessionExpired: vi.fn() }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ role: "OWNER" }) }))

import { CrewFilesPanel } from "../crew-files-panel"

const json = (body: unknown, status = 200, headers: Record<string, string> = {}) =>
  Promise.resolve(new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json", ...headers } }))
const row = (path: string, extra: Record<string, unknown> = {}) => ({ path, name: path.split("/").pop(), size: 10, is_dir: false, mod_time: "", place: "agent_home", actions: ["read"], ...extra })
const today = (h: number, m: number) => { const d = new Date(); d.setHours(h, m, 0, 0); return d.toISOString() }

const CHATS = {
  direct: [
    { id: "chat1", title: "Loan review", kind: "direct", origin: "UI", started_at: today(9, 0), last_activity_at: today(9, 31) },
    { id: "chat2", title: "FX rates check", kind: "direct", origin: "CLI", started_at: today(8, 0), last_activity_at: today(8, 10) },
  ],
  routine: [
    { id: "step1", title: "step", kind: "routine", origin: "ROUTINE", started_at: today(7, 0), last_activity_at: today(7, 2), source: { kind: "routine", id: "p1", name: "Sanctions list check" } },
    { id: "cron1", title: "Inbox triage", kind: "routine", origin: "CRON", started_at: today(6, 0), last_activity_at: today(6, 1) },
  ],
  issue: [{ id: "m1", title: "RES-42", kind: "issue", origin: null, started_at: today(5, 0), last_activity_at: today(5, 0), source: { kind: "issue", id: "m1", name: "Check credit policy", slug: "RES-42" } }],
}

const made = (run: string, rel: string, at: string, extra: Record<string, unknown> = {}) =>
  row(`c1/scout/runs/${run}/${rel}`, { place: "runs", rel_path: rel, mod_time: at, ...extra })
const FOLDER = [
  made("run_3", "report.md", today(9, 31), { versions: [made("run_2", "report.md", today(9, 20)), made("run_1", "report.md", today(9, 14))] }),
  made("run_1", "data/Overdue loans.xlsx", today(9, 14), { versions: [] }),
  made("run_1", "build.py", today(9, 14), { versions: [] }),
]

function server(opts: { files?: unknown[]; chatsFail?: boolean; filesFail?: boolean; truncated?: boolean } = {}) {
  api.fetch.mockImplementation((url: string) => {
    if (url.includes("/files/activity")) return json([])
    if (url.includes("/chats?")) {
      if (opts.chatsFail) return json({ error: "Boom" }, 500)
      const kind = new URL(url, "http://x").searchParams.get("kind") ?? ""
      const list = kind.startsWith("direct") ? CHATS.direct : kind === "routine" ? CHATS.routine : CHATS.issue
      return json(list, 200, { "X-Total-Count": String(list.length) })
    }
    if (url.includes("/chats/chat1/files?")) return opts.filesFail ? json({ error: "Boom" }, 502) : json({
      files: [...(opts.files ?? FOLDER), ...(url.includes("hidden=true") ? [made("run_1", "AGENTS.md", today(9, 14), { versions: [] })] : [])], truncated: !!opts.truncated })
    if (url.includes("/chats/chat2/files?")) return json({ files: [made("run_fx", "rates.csv", today(8, 5), { versions: [] })], truncated: false })
    if (url.includes("/runs?")) return json([{ id: "run_step", chat_id: "step1", status: "FAILED", started_at: today(7, 0) }])
    if (url.includes("subdir=scout%2Fattachments%2Fchat1")) return json([row("c1/scout/attachments/chat1/a1/Loan book.xlsx", { place: "chat" })])
    if (url.includes("subdir=scout%2Fattachments")) return json([], 404)
    if (url.includes("subdir=scout")) return json([row("c1/scout/notes.md"), row("c1/scout/attachments", { is_dir: true }), row("c1/scout/runs", { is_dir: true })], 200, { "X-Crewship-Folder-Actions": "read,write" })
    if (url.includes("subdir=shared")) return json([row("crews/c1/shared/team.csv", { place: "crew_shared" })])
    return json([])
  })
}

const panel = (extra: Record<string, unknown> = {}) => render(<CrewFilesPanel workspaceId="ws" crewId="c1" crewName="Research crew" agentSlug="scout" agentName="Scout" agentId="a1" chatId="chat1" onExpand={vi.fn()} {...extra} />)
const item = (name: RegExp | string) => screen.findByRole("treeitem", { name })

beforeEach(() => { api.fetch.mockReset() })

describe("chat Files panel by origin (Harbor 4)", () => {
  it("shows This chat as one folder without runs, the agent's files by origin, and Crew shared", async () => {
    server()
    panel()
    expect([...document.querySelectorAll("[data-section]")].map(el => el.getAttribute("data-section"))).toEqual(["chat", "home", "shared"])
    expect(await screen.findByText("Loan book.xlsx")).toBeTruthy()
    // What was attached and what the agent made are in one list, right under This chat.
    const sheet = await item(/Overdue loans\.xlsx/)
    expect(sheet.getAttribute("aria-level")).toBe("1")
    expect(sheet.textContent).toContain("in data")
    expect(screen.getAllByRole("treeitem", { name: /report\.md/ })).toHaveLength(1)
    // No run, no run count and no way into run records from a chat.
    const chat = document.querySelector("[data-section=chat]")!.closest("[data-testid=crew-files-card]")!
    expect(chat.textContent).not.toMatch(/\bruns?\b/i)
    expect(screen.queryByText(/run_\d/)).toBeNull()
    expect(screen.queryByRole("button", { name: "Run records" })).toBeNull()
    expect(api.fetch.mock.calls.some(([url]) => String(url).includes("subdir=scout%2Fruns"))).toBe(false)
    // The agent's groups, each with its count; the open chat is not repeated under Other chats.
    expect((await item(/Other chats/)).textContent).toContain("1")
    expect((await item(/^Routines/)).textContent).toContain("1")
    expect((await item(/^Issues/)).textContent).toContain("1")
    expect((await item(/Schedules & webhooks/)).textContent).toContain("1")
    expect(await item(/Loose files/)).toBeTruthy()
    expect(await screen.findByText("notes.md")).toBeTruthy()
    expect(await screen.findByText("team.csv")).toBeTruthy()
  })

  it("keeps a file's older versions under it, each one openable", async () => {
    server()
    const onPreviewFile = vi.fn()
    panel({ onPreviewFile })
    await item(/report\.md/)
    expect(screen.queryByRole("treeitem", { name: /Version 2/ })).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "3 versions of report.md" }))
    const second = await item(/Version 2/)
    expect(second.textContent).toContain("Today 09:20")
    expect(await item(/Version 1/)).toBeTruthy()
    fireEvent.doubleClick(second)
    expect(onPreviewFile).toHaveBeenCalledWith(expect.objectContaining({ path: "c1/scout/runs/run_2/report.md", where: "This chat · visible to chat participants" }), expect.anything())
    fireEvent.click(screen.getByRole("button", { name: "3 versions of report.md" }))
    expect(screen.queryByRole("treeitem", { name: /Version 2/ })).toBeNull()
  })

  it("folds scripts under Working files, unless scripts are all there is", async () => {
    server()
    const { unmount } = panel()
    const working = await item(/^Working files/)
    expect(screen.queryByText("build.py")).toBeNull()
    fireEvent.click(working)
    expect(await item(/build\.py/)).toBeTruthy()
    unmount()
    server({ files: [made("run_1", "build.py", today(9, 14), { versions: [] })] })
    panel()
    expect(await item(/build\.py/)).toBeTruthy()
    expect(screen.queryByRole("treeitem", { name: /^Working files/ })).toBeNull()
  })

  it("shows the newest 40 files and folds the older ones", async () => {
    server({ truncated: true, files: Array.from({ length: 45 }, (_, i) => made(`run_${i}`, `file-${String(i).padStart(2, "0")}.md`, today(8, i), { versions: [] })) })
    panel()
    expect(await item(/file-44\.md/)).toBeTruthy()
    expect(screen.queryByText("file-00.md")).toBeNull()
    fireEvent.click(await item(/^Older files/))
    expect(await item(/file-00\.md/)).toBeTruthy()
    expect(screen.getByText("Only the newest files are listed here.")).toBeTruthy()
  })

  it("asks for the platform's instruction files only with Show hidden files", async () => {
    server()
    panel()
    await item(/report\.md/)
    expect(screen.queryByText("AGENTS.md")).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "More file actions" }))
    fireEvent.click(screen.getByRole("menuitem", { name: "Show hidden files" }))
    expect(await item(/AGENTS\.md/)).toBeTruthy()
  })

  it("says when the agent's files couldn't be listed, and keeps the attachments", async () => {
    server({ filesFail: true })
    panel()
    expect(await screen.findByText(/^Files couldn’t be listed/)).toBeTruthy()
    expect(await screen.findByText("Loan book.xlsx")).toBeTruthy()
  })

  it("opens another chat, a routine with its Failing state, and an issue", async () => {
    server()
    panel()
    fireEvent.click(await item(/Other chats/))
    const fx = await item(/FX rates check/)
    expect(fx.textContent).toContain("CLI")
    fireEvent.click(fx)
    // Another chat is one folder too.
    expect(await item(/rates\.csv/)).toBeTruthy()
    fireEvent.click(await item(/^Routines/))
    const routine = await item(/Sanctions list check/)
    expect(within(routine).getByTestId("crew-files-pill").textContent).toBe("Failing")
    fireEvent.click(await item(/^Issues/))
    expect(await item(/RES-42 · Check credit policy/)).toBeTruthy()
  })

  it("keeps the empty states honest and says when the origins couldn't be read", async () => {
    server({ files: [], chatsFail: true })
    panel()
    expect(await screen.findByText(/couldn’t be sorted by origin/)).toBeTruthy()
    // The real folders still work.
    expect(await screen.findByText("notes.md")).toBeTruthy()
  })

  it("search finds what the agent made in this chat", async () => {
    server()
    panel()
    await item(/report\.md/)
    fireEvent.change(screen.getByRole("searchbox", { name: "Search files" }), { target: { value: "overdue" } })
    await waitFor(() => expect(screen.queryByRole("treeitem", { name: /report\.md/ })).toBeNull())
    expect((await item(/Overdue loans\.xlsx/)).textContent).not.toMatch(/run/)
  })

  it("caps a group at six with a way to Crews › Files in the chat, and lists it whole on the agent's Files page", async () => {
    server()
    const many = Array.from({ length: 9 }, (_, i) => ({ id: `c${i}`, title: `Chat ${i}`, kind: "direct", origin: "UI", started_at: today(8, i), last_activity_at: today(8, i) }))
    const base = api.fetch.getMockImplementation()!
    api.fetch.mockImplementation((url: string, init?: RequestInit) => url.includes("/chats?") && url.includes("kind=direct") ? json(many, 200, { "X-Total-Count": "9" }) : base(url, init))
    const onExpand = vi.fn()
    const { unmount } = panel({ onExpand })
    fireEvent.click(await item(/Other chats/))
    expect(await item(/Chat 8/)).toBeTruthy()
    expect(screen.queryByRole("treeitem", { name: /Chat 2/ })).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: /Show all 9 in Crews › Files/ }))
    expect(onExpand).toHaveBeenCalled()
    unmount()
    panel({ page: true, chatId: undefined, onExpand: undefined })
    fireEvent.click(await item(/Other chats/))
    expect(await item(/Chat 0/)).toBeTruthy()
    expect(screen.queryByText(/Show all/)).toBeNull()
    expect(screen.getByTestId("crew-files").getAttribute("data-layout")).toBe("page")
    // Without a chat there is no This chat.
    expect(document.querySelector("[data-section=chat]")).toBeNull()
  })
})
