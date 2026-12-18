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

const PLATFORM = (run: string) => [
  ...["AGENTS.md", "CLAUDE.md", "GEMINI.md"].map(name => row(`c1/scout/runs/${run}/${name}`, { place: "runs" })),
  row(`c1/scout/runs/${run}/.claude`, { place: "runs", is_dir: true }),
]

function server(opts: { runs?: unknown[]; chatsFail?: boolean } = {}) {
  api.fetch.mockImplementation((url: string) => {
    if (url.includes("/files/activity")) return json([])
    if (url.includes("/chats?")) {
      if (opts.chatsFail) return json({ error: "Boom" }, 500)
      const kind = new URL(url, "http://x").searchParams.get("kind") ?? ""
      const list = kind.startsWith("direct") ? CHATS.direct : kind === "routine" ? CHATS.routine : CHATS.issue
      return json(list, 200, { "X-Total-Count": String(list.length) })
    }
    if (url.includes("/runs?") && url.includes("chat_id=chat1")) return json(opts.runs ?? [
      { id: "run_live", chat_id: "chat1", status: "RUNNING", started_at: today(9, 31) },
      { id: "run_done", chat_id: "chat1", status: "COMPLETED", started_at: today(9, 14) },
    ])
    if (url.includes("/runs?") && url.includes("chat_id=chat2")) return json([{ id: "run_fx", chat_id: "chat2", status: "COMPLETED", started_at: today(8, 5) }])
    if (url.includes("/runs?")) return json([{ id: "run_step", chat_id: "step1", status: "FAILED", started_at: today(7, 0) }])
    if (url.includes("subdir=scout%2Fattachments%2Fchat1")) return json([row("c1/scout/attachments/chat1/a1/Loan book.xlsx", { place: "chat" })])
    if (url.includes("subdir=scout%2Fattachments")) return json([], 404)
    // Every run's folder also holds the instruction files the platform wrote before the agent started.
    if (url.includes("subdir=scout%2Fruns%2Frun_done")) return json([row("c1/scout/runs/run_done/Overdue loans.xlsx", { place: "runs" }), row("c1/scout/runs/run_done/report.pdf", { place: "runs" }), ...PLATFORM("run_done")])
    if (url.includes("subdir=scout%2Fruns%2Frun_prompt")) return json(PLATFORM("run_prompt"))
    if (url.includes("subdir=scout%2Fruns%2Frun_live")) return json([], 404)
    if (url.includes("subdir=scout%2Fruns%2Frun_fx")) return json([row("c1/scout/runs/run_fx/rates.csv", { place: "runs" })])
    if (url.includes("subdir=scout")) return json([row("c1/scout/notes.md"), row("c1/scout/attachments", { is_dir: true }), row("c1/scout/runs", { is_dir: true })], 200, { "X-Crewship-Folder-Actions": "read,write" })
    if (url.includes("subdir=shared")) return json([row("crews/c1/shared/team.csv", { place: "crew_shared" })])
    return json([])
  })
}

const panel = (extra: Record<string, unknown> = {}) => render(<CrewFilesPanel workspaceId="ws" crewId="c1" crewName="Research crew" agentSlug="scout" agentName="Scout" agentId="a1" chatId="chat1" onExpand={vi.fn()} {...extra} />)
const item = (name: RegExp | string) => screen.findByRole("treeitem", { name })

beforeEach(() => { api.fetch.mockReset() })

describe("chat Files panel by origin (Harbor 4)", () => {
  it("shows This chat with its attachments and runs, the agent's files by origin, and Crew shared", async () => {
    server()
    panel()
    expect([...document.querySelectorAll("[data-section]")].map(el => el.getAttribute("data-section"))).toEqual(["chat", "home", "shared"])
    expect(await screen.findByText("Loan book.xlsx")).toBeTruthy()
    // Runs are named by time and state, never by their id.
    const live = await item(/Today 09:31/)
    expect(within(live).getByTestId("crew-files-pill").textContent).toBe("Running")
    const done = await item(/Today 09:14/)
    await waitFor(() => expect(done.textContent).toContain("2 files"))
    expect(screen.queryByText(/run_done/)).toBeNull()
    // The agent's groups, each with its count; the open chat is not repeated under Other chats.
    expect((await item(/Other chats/)).textContent).toContain("1")
    expect((await item(/^Routines/)).textContent).toContain("1")
    expect((await item(/^Issues/)).textContent).toContain("1")
    expect((await item(/Schedules & webhooks/)).textContent).toContain("1")
    expect(await item(/Loose files/)).toBeTruthy()
    expect(await screen.findByText("notes.md")).toBeTruthy()
    expect(await screen.findByText("team.csv")).toBeTruthy()
    // The chat filter is asked for this chat only.
    expect(api.fetch.mock.calls.some(([url]) => String(url).includes("/agents/a1/runs?workspace_id=ws&chat_id=chat1"))).toBe(true)
  })

  it("opens a run onto its files, naming the file without an app tag", async () => {
    server()
    panel()
    fireEvent.click(await item(/Today 09:14/))
    const sheet = await item(/Overdue loans\.xlsx/)
    expect(within(sheet).queryByTestId("crew-files-app")).toBeNull()
    expect(sheet.getAttribute("aria-level")).toBe("3")
    expect(await item(/report\.pdf/)).toBeTruthy()
    // A run with no records left says so.
    fireEvent.click(await item(/Today 09:31/))
    expect(await screen.findByText("This run left no files.")).toBeTruthy()
  })

  it("leaves the platform's instruction files out of a run and its count until Show hidden files", async () => {
    server({ runs: [{ id: "run_prompt", chat_id: "chat1", status: "COMPLETED", started_at: today(9, 40) }] })
    panel()
    const run = await item(/Today 09:40/)
    await waitFor(() => expect(run.textContent).toContain("0 files"))
    fireEvent.click(run)
    expect(await screen.findByText("This run left no files.")).toBeTruthy()
    expect(screen.queryByText("AGENTS.md")).toBeNull()
    expect(screen.queryByText("CLAUDE.md")).toBeNull()
    expect(screen.queryByText("GEMINI.md")).toBeNull()
    // Still there for whoever needs them.
    fireEvent.click(screen.getByRole("button", { name: "More file actions" }))
    fireEvent.click(screen.getByRole("menuitem", { name: "Show hidden files" }))
    expect(await item(/AGENTS\.md/)).toBeTruthy()
    expect(await item(/GEMINI\.md/)).toBeTruthy()
    await waitFor(() => expect(run.textContent).toContain("3 files"))
    expect(screen.queryByText("This run left no files.")).toBeNull()
  })

  it("opens another chat, a routine with its Failing state, and an issue", async () => {
    server()
    panel()
    fireEvent.click(await item(/Other chats/))
    const fx = await item(/FX rates check/)
    expect(fx.textContent).toContain("CLI")
    fireEvent.click(fx)
    // One run and nothing attached: the chat opens straight onto that run's files.
    expect(await item(/rates\.csv/)).toBeTruthy()
    fireEvent.click(await item(/^Routines/))
    const routine = await item(/Sanctions list check/)
    expect(within(routine).getByTestId("crew-files-pill").textContent).toBe("Failing")
    fireEvent.click(await item(/^Issues/))
    expect(await item(/RES-42 · Check credit policy/)).toBeTruthy()
  })

  it("keeps the empty states honest and says when the origins couldn't be read", async () => {
    server({ runs: [], chatsFail: true })
    panel()
    expect(await screen.findByText("Files the agent makes in this chat show up here.")).toBeTruthy()
    expect(await screen.findByText(/couldn’t be sorted by origin/)).toBeTruthy()
    // The real folders still work.
    expect(await screen.findByText("notes.md")).toBeTruthy()
  })

  it("search finds what this chat's runs made and names the run, not its id", async () => {
    server()
    panel()
    await item(/Today 09:14/)
    fireEvent.change(screen.getByRole("searchbox", { name: "Search files" }), { target: { value: "overdue" } })
    const hit = await item(/Overdue loans\.xlsx/)
    expect(hit.textContent).toContain("run Today 09:14")
    expect(hit.textContent).not.toContain("run_done")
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
