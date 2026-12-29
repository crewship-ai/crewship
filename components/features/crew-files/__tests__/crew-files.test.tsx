import { beforeEach, describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react"

const api = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api.fetch }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ role: "VIEWER" }) }))
// The real editor says "no changes" when it opens; the stand-in does the same.
vi.mock("@/components/features/chat/files/file-workspace", async () => {
  const React = await import("react")
  type Props = { subtitle?: React.ReactNode; actions?: React.ReactNode; closeLabel?: string; onClose: () => void; onDirtyChange?: (dirty: boolean) => void }
  return {
    FileWorkspace: (props: Props) => {
      React.useEffect(() => { props.onDirtyChange?.(false) })
      return React.createElement("div", null, props.subtitle, React.createElement("button", { type: "button", "aria-label": props.closeLabel, onClick: props.onClose }), props.actions)
    },
  }
})

import { CrewFiles } from "../crew-files"
import { buildPlaces, crumbs, isRunPlatformFile, placeOf } from "../places"
import { cliAddress, keepBothName, sameFile, toCrewFileItem } from "@/lib/crew-files/api"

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
  it("opens a file beside the list as the file itself, saying where it is, and lists the folder once", async () => {
    explorer()
    fireEvent.click(await screen.findByRole("gridcell", { name: /a\.md/ }))
    const pane = await screen.findByTestId("crew-files-detail")
    expect(pane.textContent).toContain("Sam’s files · visible to Research members")
    expect(pane.textContent).not.toContain("Command line")
    expect(within(pane).getByRole("button", { name: "Close file" })).toBeTruthy()
    // The list keeps the name and the size beside it.
    expect(screen.getAllByRole("columnheader").map(h => h.textContent)).toEqual(["Name", "Size"])
    // Opening the editor must not reload the list again and again.
    await new Promise(r => setTimeout(r, 300))
    const listings = api.fetch.mock.calls.filter(([url]) => String(url).includes("subdir=sam") && !String(url).includes("runs")).length
    await new Promise(r => setTimeout(r, 300))
    expect(api.fetch.mock.calls.filter(([url]) => String(url).includes("subdir=sam") && !String(url).includes("runs")).length).toBe(listings)
    expect(listings).toBeLessThanOrEqual(2)
  })

  it("shows Name, Modified, By and Size, with the agent who wrote a file and a New mark", async () => {
    explorer()
    const cell = await screen.findByRole("gridcell", { name: /a\.md/ })
    expect(screen.getAllByRole("columnheader").map(h => h.textContent)).toEqual(["Name", "Modified", "By", "Size"])
    expect(cell.textContent).toContain("sam")
    expect(cell.textContent).toContain("New")
    // No recorded change: the By cell stays empty rather than saying "unknown".
    expect(screen.getByRole("gridcell", { name: /b\.md/ }).textContent).not.toContain("unknown")
  })

  it("Delete moves the focused item to the trash; an item without organize stays", async () => {
    explorer()
    const a = await screen.findByRole("gridcell", { name: /a\.md/ })
    a.focus()
    fireEvent.keyDown(a, { key: "Delete" })
    await waitFor(() => expect(calls("POST").some(([url]) => String(url).startsWith("/api/v1/crews/c1/files/trash?"))).toBe(true))
    expect(body(calls("POST")[0])).toEqual({ path: "c1/sam/a.md" })
    expect((calls("POST")[0][1] as RequestInit).headers).toHaveProperty("Idempotency-Key")
    await waitFor(() => expect(screen.getByTestId("crew-files-status").textContent).toBe("a.md is in the trash.Undo"))
    const b = screen.getByRole("gridcell", { name: /b\.md/ })
    fireEvent.keyDown(b, { key: "ArrowDown" })
    fireEvent.keyDown(b, { key: "Delete" })
    expect(calls("POST")).toHaveLength(1)
  })

  it("Undo after a delete restores the item from the trash", async () => {
    explorer()
    const a = await screen.findByRole("gridcell", { name: /a\.md/ })
    a.focus()
    fireEvent.keyDown(a, { key: "Delete" })
    fireEvent.click(await screen.findByTestId("crew-files-status-action"))
    await waitFor(() => expect(calls("POST").map(([url]) => String(url))).toContain("/api/v1/crews/c1/files/trash/t1/restore?workspace_id=ws"))
    await waitFor(() => expect(screen.getByTestId("crew-files-status").textContent).toBe("a.md is back where it was."))
  })

  it("F2 renames in the row with the version seen, so a changed file is not renamed blind", async () => {
    explorer()
    const a = await screen.findByRole("gridcell", { name: /a\.md/ })
    fireEvent.keyDown(a, { key: "F2" })
    const input = screen.getByRole("textbox", { name: "New name for a.md" }) as HTMLInputElement
    // The extension stays out of the selection.
    expect([input.selectionStart, input.selectionEnd]).toEqual([0, 1])
    fireEvent.change(input, { target: { value: "c.md" } })
    fireEvent.keyDown(input, { key: "Enter" })
    await waitFor(() => expect(calls("POST")).toHaveLength(1))
    const [url, init] = calls("POST")[0]
    expect(String(url)).toBe("/api/v1/crews/c1/files/move?workspace_id=ws")
    expect(body(calls("POST")[0])).toEqual({ from: "c1/sam/a.md", to: "c1/sam/c.md", copy: false })
    expect((init as RequestInit).headers).toMatchObject({ "If-Match": "\"e-c1/sam/a.md\"" })
  })

  it("a rename onto a taken name says why and sends nothing; Escape leaves the name as it was", async () => {
    explorer()
    const a = await screen.findByRole("gridcell", { name: /a\.md/ })
    fireEvent.keyDown(a, { key: "F2" })
    const input = screen.getByRole("textbox", { name: "New name for a.md" })
    fireEvent.change(input, { target: { value: "b.md" } })
    fireEvent.keyDown(input, { key: "Enter" })
    expect(screen.getByRole("alert").textContent).toBe("“b.md” is already in this folder. Choose another name.")
    // Delete while typing edits the name; it never trashes the row.
    fireEvent.keyDown(input, { key: "Delete" })
    fireEvent.keyDown(input, { key: "Escape" })
    expect(screen.queryByTestId("crew-files-name-input")).toBeNull()
    expect(calls("POST")).toHaveLength(0)
    expect(screen.getByRole("gridcell", { name: /a\.md/ })).toBeTruthy()
  })

  it("New folder is typed in the list: a free default name, Enter creates it in the open folder", async () => {
    explorer()
    await screen.findByRole("gridcell", { name: /a\.md/ })
    fireEvent.click(screen.getByRole("button", { name: "New folder" }))
    const input = within(screen.getByTestId("crew-files-new-folder")).getByRole("textbox", { name: "Folder name" }) as HTMLInputElement
    expect(input.value).toBe("untitled folder")
    fireEvent.change(input, { target: { value: "a/b" } })
    fireEvent.keyDown(input, { key: "Enter" })
    expect(screen.getByRole("alert").textContent).toBe("A name can’t contain a slash.")
    fireEvent.change(input, { target: { value: "reports" } })
    fireEvent.keyDown(input, { key: "Enter" })
    await waitFor(() => expect(calls("POST")).toHaveLength(1))
    expect(String(calls("POST")[0][0])).toBe("/api/v1/crews/c1/files/mkdir?workspace_id=ws")
    expect(body(calls("POST")[0])).toEqual({ path: "c1/sam/reports" })
    await waitFor(() => expect(screen.getByTestId("crew-files-status").textContent).toBe("reports is created."))
    expect(screen.queryByTestId("crew-files-new-folder")).toBeNull()
  })

  it("a column header sorts; folders stay first", async () => {
    api.fetch.mockImplementation((url: string) => {
      if (url.includes("/files/activity")) return json([])
      if (url.includes("subdir=sam")) return json([row("c1/sam/big.md", { size: 900 }), row("c1/sam/small.md", { size: 2 }), row("c1/sam/zdir", { is_dir: true, size: 0 })], 200, { "X-Crewship-Folder-Actions": "read,write,organize" })
      return json([])
    })
    explorer()
    await screen.findByRole("gridcell", { name: /big\.md/ })
    const names = () => [...document.querySelectorAll("[role=row][data-path]")].map(r => r.getAttribute("data-path")!.split("/").pop())
    expect(names()).toEqual(["zdir", "big.md", "small.md"])
    fireEvent.click(screen.getByRole("button", { name: "Size" }))
    expect(names()).toEqual(["zdir", "big.md", "small.md"])
    expect(screen.getByRole("columnheader", { name: "Size" }).getAttribute("aria-sort")).toBe("descending")
    fireEvent.click(screen.getByRole("button", { name: "Size" }))
    expect(names()).toEqual(["zdir", "small.md", "big.md"])
  })

  it("right-click on the empty part of a folder offers New folder, Upload and Refresh", async () => {
    explorer()
    await screen.findByRole("gridcell", { name: /a\.md/ })
    fireEvent.contextMenu(screen.getByTestId("crew-files-area"))
    expect(within(screen.getByTestId("crew-files-area-menu")).getAllByRole("menuitem").map(m => m.textContent)).toEqual(["New folder", "Upload files", "Refresh", "Show hidden files"])
    fireEvent.click(screen.getByRole("menuitem", { name: "New folder" }))
    expect(screen.getByTestId("crew-files-new-folder")).toBeTruthy()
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

  it("knows the files the platform writes into every run, and only those", () => {
    const runs = places.find(p => p.id === "runs")!.root
    for (const rel of ["AGENTS.md", "CLAUDE.md", "GEMINI.md", ".cursor/rules/crewship.md", ".factory/AGENTS.md", ".claude", ".claude/skills/x/SKILL.md", ".agents/skills/x/SKILL.md", ".opencode"]) {
      expect(isRunPlatformFile(runs, `${runs}/r1/${rel}`), rel).toBe(true)
    }
    // What the run made, a nested file with a platform name, the run folder itself, and anything outside the runs.
    for (const path of [`${runs}/r1/report.pdf`, `${runs}/r1/docs/CLAUDE.md`, `${runs}/r1`, "c1/sam/AGENTS.md", "crews/c1/shared/r1/AGENTS.md"]) {
      expect(isRunPlatformFile(runs, path), path).toBe(false)
    }
    expect(isRunPlatformFile(undefined, `${runs}/r1/AGENTS.md`)).toBe(false)
  })

  it("names each place and who sees it; other agents' homes only on the crew's own view", () => {
    expect(places.map(p => p.id)).toEqual(["chat", "home", "shared", "runs", "trash"])
    expect(buildPlaces({ crewId: "c1", crewName: "Research", agents: ["sam", "alex"] }).map(p => p.id)).toEqual(["shared", "agent:sam", "agent:alex", "trash"])
    expect(places[1].who).toBe("Research members")
    expect(placeOf(places, "c1/sam/attachments/ch1/x/a.pdf")?.id).toBe("chat")
    expect(placeOf(places, "c1/sam/runs/r1/out.txt")?.id).toBe("runs")
    expect(placeOf(places, "c1/sam/notes.md")?.id).toBe("home")
    expect(placeOf(places, "crews/c1/shared/a")?.audience).toBe("Crew shared · everyone in Research")
    expect(crumbs(places[2], "crews/c1/shared/q1/x").map(c => c.label)).toEqual(["Crew shared", "q1", "x"])
    expect(places.map(p => p.label)).toEqual(["This chat", "Sam’s files", "Crew shared", "Run records", "Trash"])
  })

  it("shows each agent's own name and avatar and the crew's icon, and hides attachments and runs in every agent's files", () => {
    const people = { crew: { icon: "ship", color: "#336699" }, agents: [{ slug: "alex", name: "Alex", seed: "alex-seed", style: "bottts", url: "/a.png" }] }
    const crewView = buildPlaces({ crewId: "c1", crewName: "Research", agents: ["sam", "alex"], people })
    const alex = crewView.find(p => p.id === "agent:alex")!
    expect(alex.label).toBe("Alex’s files")
    expect(alex.face).toEqual({ kind: "agent", seed: "alex-seed", style: "bottts", url: "/a.png" })
    expect(alex.hidden).toEqual(["attachments", "runs"])
    expect(crewView.find(p => p.id === "agent:sam")!.face).toEqual({ kind: "agent", seed: "sam", style: undefined, url: undefined })
    expect(crewView.find(p => p.id === "shared")!.face).toEqual({ kind: "crew", icon: "ship", color: "#336699" })
  })

  it("keeps both under a free name and writes the CLI address", () => {
    expect(keepBothName("report.md", new Set(["report.md", "report (2).md"]))).toBe("report (3).md")
    expect(keepBothName("Makefile", new Set())).toBe("Makefile (2)")
    expect(cliAddress("c1", "crews/c1/shared/q1/a.csv", "research")).toBe("crew:research/shared/q1/a.csv")
    expect(cliAddress("c1", "c1/sam/notes.md")).toBe("agent:sam/notes.md")
  })
})

it.each([true, false])("checks actual copy bytes after a lost reply (match %s)", async same => {
  const original = api.fetch.getMockImplementation()!
  api.fetch.mockImplementation((url: string, init?: RequestInit) => {
    if (init?.method === "POST") throw new TypeError("offline")
    if (url.includes("/download?")) return new Response(same || url.includes("runs") ? "abcdefghij" : "abcdefghik")
    if (calls("POST").length && url.includes("subdir=sam") && !url.includes("runs")) return json([row("c1/sam/r1.log")])
    return original(url, init)
  })
  explorer()
  await screen.findByText("a.md")
  fireEvent.click(screen.getByTestId("crew-files-place-runs"))
  const copy = async () => {
    const log = await screen.findByRole("gridcell", { name: /r1\.log/ })
    fireEvent.contextMenu(log.closest("[role=row]")!)
    fireEvent.click(screen.getByRole("menuitem", { name: "Copy to Sam’s home" }))
  }
  await copy()
  expect(await screen.findByText(same ? /r1.log is copied/ : /couldn’t confirm/i)).toBeTruthy()
  if (same) {
    await copy()
    await waitFor(() => expect(api.fetch.mock.calls.filter(([url]) => url.includes("/download?")).length).toBe(4))
  }
  expect(calls("POST")).toHaveLength(1)
})

it("checks Crew shared before a retry when both the copy and the first check lost their replies", async () => {
  const original = api.fetch.getMockImplementation()!
  let checks = 0
  api.fetch.mockImplementation((url: string, init?: RequestInit) => {
    if (init?.method === "POST") return json({}, 502)
    if (url.includes("/download?")) return new Response("abcdefghij")
    if (url.includes("subdir=shared")) {
      if (!calls("POST").length) return json([])
      if (++checks === 1) throw new TypeError("offline")
      return json([row("crews/c1/shared/report.md", { place: "crew_shared" })])
    }
    if (url.includes("subdir=sam%2Fattachments")) return json([row("c1/sam/attachments/ch/report.md", { place: "chat" })])
    return original(url, init)
  })
  render(<CrewFiles layout="wide" workspaceId="ws" crewId="c1" agentSlug="sam" chatId="ch" initialPlace="chat" />)
  const copy = async () => {
    const report = await screen.findByRole("gridcell", { name: /report\.md/ })
    fireEvent.contextMenu(report.closest("[role=row]")!)
    fireEvent.click(screen.getByRole("menuitem", { name: "Copy to Crew shared" }))
  }
  await copy()
  expect(await screen.findByText(/couldn’t confirm/i)).toBeTruthy()
  await copy()
  expect(await screen.findByText(/report.md is copied/)).toBeTruthy()
  expect(calls("POST")).toHaveLength(1)
  expect(body(calls("POST")[0]).to).toBe("shared/report.md")
})

it.each([
  { sourceDir: false, targetDir: true, size: 10 },
  { sourceDir: true, targetDir: false, size: 10 },
  { sourceDir: true, targetDir: true, size: 10 },
  { sourceDir: false, targetDir: false, size: 11 },
])("keeps both without downloads for a collision %o", async ({ sourceDir, targetDir, size }) => {
  const original = api.fetch.getMockImplementation()!
  api.fetch.mockImplementation((url: string, init?: RequestInit) => {
    if (url.includes("subdir=sam%2Fruns")) return json([row("c1/sam/runs/report", { place: "runs", is_dir: sourceDir })])
    if (url.includes("subdir=sam")) return json([row("c1/sam/report", { is_dir: targetDir, size })])
    return original(url, init)
  })
  explorer()
  fireEvent.click(await screen.findByTestId("crew-files-place-runs"))
  const report = await screen.findByRole("gridcell", { name: /report/ })
  fireEvent.contextMenu(report.closest("[role=row]")!)
  fireEvent.click(screen.getByRole("menuitem", { name: "Copy to Sam’s home" }))
  await waitFor(() => expect(calls("POST")).toHaveLength(1))
  expect(body(calls("POST")[0])).toEqual({ from: "c1/sam/runs/report", to: "c1/sam/report (2)", copy: true })
  expect(api.fetch.mock.calls.some(([url]) => url.includes("/download?"))).toBe(false)
})

it("does not mistake the first three bytes of a ten-byte source for a complete match", async () => {
  api.fetch.mockImplementation(() => new Response("abc"))
  const source = toCrewFileItem(row("c1/sam/runs/report"))
  const target = toCrewFileItem(row("c1/sam/report", { size: 3 }))
  expect(await sameFile("ws", "c1", source, target)).toBe(false)
  expect(api.fetch).not.toHaveBeenCalled()
})

it("reports an occupied name when a different file wins the race to the destination", async () => {
  const original = api.fetch.getMockImplementation()!
  api.fetch.mockImplementation((url: string, init?: RequestInit) => {
    if (init?.method === "POST") return json({ error: "name_taken" }, 409)
    if (url.includes("/download?")) return new Response(url.includes("runs") ? "abcdefghij" : "abcdefghik")
    if (calls("POST").length && url.includes("subdir=sam") && !url.includes("runs")) return json([row("c1/sam/r1.log")])
    return original(url, init)
  })
  explorer()
  fireEvent.click(await screen.findByTestId("crew-files-place-runs"))
  const log = await screen.findByRole("gridcell", { name: /r1\.log/ })
  fireEvent.contextMenu(log.closest("[role=row]")!)
  fireEvent.click(screen.getByRole("menuitem", { name: "Copy to Sam’s home" }))
  expect(await screen.findByText(/r1.log already exists/)).toBeTruthy()
  expect(calls("POST")).toHaveLength(1)
})
