import { beforeEach, describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react"

// The dock used to send a folder's storage key (`<crewId>/…`) as `subdir`, and
// the server joined the crew id onto it a second time: every expanded folder
// listed a path that does not exist and showed empty. Rows were keyed by name,
// so two folders called the same under different parents shared one state.

vi.mock("@/hooks/use-user-preference", () => ({
  useUserPreference: <T,>(_key: string, def: T) => [def, vi.fn(), { ready: true }] as const,
}))
vi.mock("@/components/features/files/file-editor", () => ({ FileEditor: () => null }))
const apiFetch = vi.fn()
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...a: unknown[]) => apiFetch(...a) }))
vi.mock("@/lib/toast", () => ({ toast: { error: vi.fn(), success: vi.fn() } }))

import { FilesTab } from "../files-tab"

const dir = (path: string) => ({ name: path.split("/").pop()!, path, is_dir: true })
const file = (path: string) => ({ name: path.split("/").pop()!, path, is_dir: false, size: 10 })
const ok = (body: unknown) => Promise.resolve(new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json" } }))

/** A crew with two agents, each with a `data` folder, and a shared tree with a `data` folder too. */
const TREE: Record<string, unknown[]> = {
  "crew:": [dir("c1/alex"), dir("c1/sam")],
  "crew:alex": [dir("c1/alex/data")],
  "crew:alex/data": [file("c1/alex/data/alex.csv")],
  "crew:sam": [dir("c1/sam/data")],
  "crew:sam/data": [file("c1/sam/data/sam.csv")],
  "crew:shared": [dir("crews/c1/shared/data")],
  "crew:shared/data": [file("crews/c1/shared/data/team.csv")],
  "agent:": [dir("c1/alex/data"), file("c1/root.md")],
  "agent:data": [dir("c1/alex/data/q1")],
  "agent:data/q1": [file("c1/alex/data/q1/deep.csv")],
}

function serve() {
  apiFetch.mockImplementation((url: string) => {
    const u = new URL(url, "http://x")
    const kind = u.pathname.startsWith("/api/v1/agents/") ? "agent" : "crew"
    const rows = TREE[`${kind}:${u.searchParams.get("subdir") ?? ""}`]
    return rows ? ok(rows) : Promise.resolve(new Response(JSON.stringify({ error: "not found" }), { status: 404 }))
  })
}

const subdirs = () => apiFetch.mock.calls.map(c => new URL(String(c[0]), "http://x").searchParams.get("subdir")).filter(Boolean)
const click = (name: string, index = 0) => fireEvent.click(screen.getAllByRole("button", { name: new RegExp(`^${name}`) })[index])

beforeEach(() => {
  apiFetch.mockReset()
  serve()
})

describe("crew dock Files — two levels in every tree", () => {
  it("opens two levels in an agent's folder and in shared, keeping same-named folders apart", async () => {
    render(<FilesTab workspaceId="ws" context={{ kind: "crew", crewId: "c1", crewSlug: "research" }} />)
    expect(await screen.findByText("research · /output (all agents) and /crew/shared")).toBeTruthy()

    click("alex")
    await screen.findByText("data")
    click("sam")
    await waitFor(() => expect(screen.getAllByRole("button", { name: /^data/ })).toHaveLength(2))
    click("shared")
    await waitFor(() => expect(screen.getAllByRole("button", { name: /^data/ })).toHaveLength(3))

    // Crew shared sits at the top, so the DOM order is shared, alex, sam.
    // Open only Sam's data: Alex's and the shared one stay closed.
    click("data", 2)
    expect(await screen.findByText("sam.csv")).toBeTruthy()
    expect(screen.queryByText("alex.csv")).toBeNull()
    expect(screen.queryByText("team.csv")).toBeNull()
    click("data", 0)
    expect(await screen.findByText("team.csv")).toBeTruthy()
    expect(screen.queryByText("alex.csv")).toBeNull()

    // Every subdir is relative to the listing root, never carrying the crew id.
    expect(subdirs()).toEqual(["alex", "sam", "shared", "sam/data", "shared/data"])
    expect(subdirs().some(s => s!.includes("c1"))).toBe(false)
  })

  it("opens two levels in the agent view, relative to the agent's home", async () => {
    const { container } = render(<FilesTab workspaceId="ws" context={{ kind: "agent", agentId: "a1", agentSlug: "alex", agentName: "Alex", crewId: "c1", crewSlug: "research" }} />)
    expect(await screen.findByText("/output/alex/")).toBeTruthy()
    click("data")
    await screen.findByText("q1")
    click("q1")
    expect(await screen.findByText("deep.csv")).toBeTruthy()
    expect(subdirs()).toEqual(["data", "data/q1"])
    expect(within(container).queryByText("/crew/agents/alex/")).toBeNull()
  })

  it("downloads a shared file through the shared/ content path", async () => {
    render(<FilesTab workspaceId="ws" context={{ kind: "crew", crewId: "c1", crewSlug: "research" }} />)
    await screen.findByText("shared")
    click("shared")
    await screen.findByText("data")
    click("data")
    apiFetch.mockImplementation(() => Promise.resolve(new Response("a,b", { status: 200 })))
    fireEvent.click(await screen.findByRole("button", { name: /team\.csv/ }))
    await waitFor(() => expect(apiFetch).toHaveBeenLastCalledWith("/api/v1/crews/c1/files/download?workspace_id=ws&path=shared%2Fdata%2Fteam.csv"))
  })
})
