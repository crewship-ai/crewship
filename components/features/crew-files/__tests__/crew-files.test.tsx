import { beforeEach, describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react"

const api = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api.fetch }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ role: "VIEWER" }) }))
vi.mock("@/components/features/chat/files/file-workspace", () => ({ FileWorkspace: () => null }))

import { CrewFiles } from "../crew-files"
import { buildPlaces, crumbs, placeOf } from "../places"
import { cliAddress, keepBothName } from "@/lib/crew-files/api"

const ALL = ["read", "write", "organize", "share", "purge"]
const json = (body: unknown, status = 200, headers: Record<string, string> = {}) =>
  Promise.resolve(new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json", ...headers } }))
const row = (path: string, extra: Record<string, unknown> = {}) => ({ path, name: path.split("/").pop(), size: 10, is_dir: false, mod_time: "", etag: `"e-${path}"`, place: "agent_home", actions: ALL, ...extra })
const calls = (method: string) => api.fetch.mock.calls.filter(([, init]) => (init as RequestInit | undefined)?.method === method)
const body = (call: unknown[]) => JSON.parse(String((call[1] as RequestInit).body))

beforeEach(() => {
  api.fetch.mockReset()
  api.fetch.mockImplementation((url: string, init?: RequestInit) => {
    if (init?.method === "POST" && url.includes("/files/trash/")) return json({ path: "c1/sam/a.md" })
    if (init?.method === "POST" && url.includes("/files/trash")) return json({ id: "t1" })
    if (init?.method === "POST") return json({})
    if (url.includes("/files/activity")) return json([{ id: "e1", action: "write", path: "c1/sam/a.md", actor_kind: "agent", actor: "sam", source: "agent", at: new Date().toISOString() }])
    if (url.includes("/files/trash")) return json([{ id: "t9", name: "old.md", original_path: "c1/sam/old.md", is_dir: false, size: 3, deleted_at: new Date().toISOString(), actions: ["read", "restore", "purge"] }])
    if (url.includes("subdir=sam%2Fruns")) return json([row("c1/sam/runs/r1.log", { place: "runs", actions: ["read"] })], 200, { "X-Crewship-Folder-Actions": "read" })
    if (url.includes("subdir=sam")) return json([row("c1/sam/a.md"), row("c1/sam/b.md", { actions: ["read"] })], 200, { "X-Crewship-Folder-Actions": "read,write,organize" })
    return json([row("c1/sam", { is_dir: true })])
  })
})

function explorer() {
  return render(<CrewFiles layout="wide" workspaceId="ws" crewId="c1" crewName="Research" agentSlug="sam" agentName="Sam" agentId="a1" />)
}

describe("CrewFiles, wide", () => {
  it("shows Name, Modified, By and Size, with the agent who wrote a file and a New mark", async () => {
    explorer()
    const cell = await screen.findByRole("gridcell", { name: /a\.md/ })
    expect(screen.getAllByRole("columnheader").map(h => h.textContent)).toEqual(["Name", "Modified", "By", "Size"])
    expect(cell.textContent).toContain("sam")
    expect(cell.textContent).toContain("New")
    expect(within(screen.getByRole("gridcell", { name: /b\.md/ })).getByText("unknown")).toBeTruthy()
  })

  it("Delete moves the focused item to the trash; an item without organize stays", async () => {
    explorer()
    const a = await screen.findByRole("gridcell", { name: /a\.md/ })
    a.focus()
    fireEvent.keyDown(a, { key: "Delete" })
    await waitFor(() => expect(calls("POST").some(([url]) => String(url).startsWith("/api/v1/crews/c1/files/trash?"))).toBe(true))
    expect(body(calls("POST")[0])).toEqual({ path: "c1/sam/a.md" })
    expect((calls("POST")[0][1] as RequestInit).headers).toHaveProperty("Idempotency-Key")
    await waitFor(() => expect(screen.getByTestId("crew-files-status").textContent).toBe("a.md is in the trash. Restore it from Trash."))
    const b = screen.getByRole("gridcell", { name: /b\.md/ })
    fireEvent.keyDown(b, { key: "ArrowDown" })
    fireEvent.keyDown(b, { key: "Delete" })
    expect(calls("POST")).toHaveLength(1)
  })

  it("F2 renames with the version seen, so a changed file is not renamed blind", async () => {
    explorer()
    const a = await screen.findByRole("gridcell", { name: /a\.md/ })
    fireEvent.keyDown(a, { key: "F2" })
    const input = within(screen.getByTestId("crew-files-dialog")).getByRole("textbox", { name: "Name" })
    fireEvent.change(input, { target: { value: "c.md" } })
    fireEvent.submit(input.closest("form")!)
    await waitFor(() => expect(calls("POST")).toHaveLength(1))
    const [url, init] = calls("POST")[0]
    expect(String(url)).toBe("/api/v1/crews/c1/files/move?workspace_id=ws")
    expect(body(calls("POST")[0])).toEqual({ from: "c1/sam/a.md", to: "c1/sam/c.md", copy: false })
    expect((init as RequestInit).headers).toMatchObject({ "If-Match": "\"e-c1/sam/a.md\"" })
  })

  it("lists the trash with Restore and Delete forever", async () => {
    explorer()
    await screen.findByText("a.md")
    fireEvent.click(screen.getByTestId("crew-files-place-trash"))
    expect(await screen.findByText("old.md")).toBeTruthy()
    fireEvent.click(screen.getByRole("button", { name: /Restore/ }))
    await waitFor(() => expect(calls("POST").map(([url]) => String(url))).toContain("/api/v1/crews/c1/files/trash/t9/restore?workspace_id=ws"))
    await waitFor(() => expect(screen.getByTestId("crew-files-status").textContent).toBe("old.md is back where it was."))
  })

  it("Runs is read-only and offers Copy to the agent's home", async () => {
    explorer()
    await screen.findByText("a.md")
    fireEvent.click(screen.getByTestId("crew-files-place-runs"))
    const log = await screen.findByRole("gridcell", { name: /r1\.log/ })
    expect(screen.getByTestId("crew-files-readonly")).toBeTruthy()
    fireEvent.contextMenu(log.closest("[role=row]")!)
    const menu = screen.getByTestId("crew-files-menu")
    expect(within(menu).queryByRole("menuitem", { name: "Move to Trash" })).toBeNull()
    fireEvent.click(within(menu).getByRole("menuitem", { name: "Copy to Sam’s home" }))
    await waitFor(() => expect(calls("POST")).toHaveLength(1))
    expect(body(calls("POST")[0])).toEqual({ from: "c1/sam/runs/r1.log", to: "c1/sam/r1.log", copy: true })
  })
})

describe("places and helpers", () => {
  const places = buildPlaces({ crewId: "c1", crewName: "Research", agentSlug: "sam", agentName: "Sam", chatId: "ch1", agents: ["sam", "alex"] })

  it("names each place and who sees it; other agents' homes only on the crew's own view", () => {
    expect(places.map(p => p.id)).toEqual(["chat", "home", "shared", "runs", "trash"])
    expect(buildPlaces({ crewId: "c1", crewName: "Research", agents: ["sam", "alex"] }).map(p => p.id)).toEqual(["shared", "agent:sam", "agent:alex", "trash"])
    expect(places[1].who).toBe("Research members")
    expect(placeOf(places, "c1/sam/attachments/ch1/x/a.pdf")?.id).toBe("chat")
    expect(placeOf(places, "c1/sam/runs/r1/out.txt")?.id).toBe("runs")
    expect(placeOf(places, "c1/sam/notes.md")?.id).toBe("home")
    expect(placeOf(places, "crews/c1/shared/a")?.audience).toBe("Shared · Research")
    expect(crumbs(places[2], "crews/c1/shared/q1/x").map(c => c.label)).toEqual(["Crew · shared", "q1", "x"])
  })

  it("keeps both under a free name and writes the CLI address", () => {
    expect(keepBothName("report.md", new Set(["report.md", "report (2).md"]))).toBe("report (3).md")
    expect(keepBothName("Makefile", new Set())).toBe("Makefile (2)")
    expect(cliAddress("c1", "crews/c1/shared/q1/a.csv", "research")).toBe("crew:research/shared/q1/a.csv")
    expect(cliAddress("c1", "c1/sam/notes.md")).toBe("agent:sam/notes.md")
  })
})
