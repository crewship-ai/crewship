import { setPublicOrigin } from "@/lib/public-address"
import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, screen, fireEvent, waitFor } from "@testing-library/react"

import { IssueOptionsMenu } from "../issue-options-menu"
import { apiFetch } from "@/lib/api-fetch"
import type { Mission } from "@/lib/types/mission"

vi.mock("@/lib/api-fetch", () => ({ apiFetch: vi.fn() }))
vi.mock("@/lib/toast", () => ({ toast: { info: vi.fn(), success: vi.fn(), error: vi.fn() } }))

const ISSUE = {
  id: "m1",
  identifier: "ENG-7",
  crew_id: "crew-1",
  title: "Rotate the staging token",
  description: "Goal: rotate it",
  priority: "high",
  status: "DONE",
  project_id: "p1",
  labels: [{ id: "l1", name: "infra", color: "#0aa", label_group: null }],
  owner: { id: "u1", name: "Pavel" },
  delegate: { id: "a1", name: "Scout" },
} as unknown as Mission

function open() {
  const trigger = screen.getByRole("button", { name: "Issue options" })
  fireEvent.keyDown(trigger, { key: "Enter" })
}

describe("IssueOptionsMenu: Duplicate issue", () => {
  beforeEach(() => vi.mocked(apiFetch).mockReset())

  it("creates a copy on the existing create call (title, brief, priority, project, labels) and opens it", async () => {
    vi.mocked(apiFetch).mockResolvedValue({ ok: true, status: 201, json: async () => ({ identifier: "ENG-8" }) } as unknown as Response)
    const onDuplicated = vi.fn()
    render(<IssueOptionsMenu issue={ISSUE} projects={[]} workspaceId="ws-1" onChanged={vi.fn()} onDeleted={vi.fn()} onDuplicated={onDuplicated} />)
    open()
    fireEvent.click(await screen.findByText("Duplicate issue"))
    await waitFor(() => expect(onDuplicated).toHaveBeenCalledWith("ENG-8"))
    const [url, init] = vi.mocked(apiFetch).mock.calls[0]
    expect(String(url)).toContain("/api/v1/crews/crew-1/issues")
    expect(init?.method).toBe("POST")
    const body = JSON.parse(String(init?.body))
    expect(body).toMatchObject({ title: "Rotate the staging token (copy)", description: "Goal: rotate it", priority: "high", project_id: "p1", labels: ["l1"] })
    // A copy starts fresh: no status carried over, no owner or delegate copied.
    expect(body.status).toBeUndefined()
    expect(body.assignee_id).toBeUndefined()
  })

  it("says so when the copy fails, and does not navigate", async () => {
    vi.mocked(apiFetch).mockResolvedValue({ ok: false, status: 500, json: async () => ({ detail: "boom" }) } as unknown as Response)
    const onDuplicated = vi.fn()
    render(<IssueOptionsMenu issue={ISSUE} projects={[]} workspaceId="ws-1" onChanged={vi.fn()} onDeleted={vi.fn()} onDuplicated={onDuplicated} />)
    open()
    fireEvent.click(await screen.findByText("Duplicate issue"))
    const { toast } = await import("@/lib/toast")
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("boom"))
    expect(onDuplicated).not.toHaveBeenCalled()
  })

  it("is not offered to someone who cannot create", () => {
    render(<IssueOptionsMenu issue={{ ...ISSUE, allowed_actions: ["comment"] } as Mission} projects={[]} workspaceId="ws-1" onChanged={vi.fn()} onDeleted={vi.fn()} onDuplicated={vi.fn()} />)
    open()
    expect(screen.queryByText("Duplicate issue")).toBeNull()
  })
})

it.each([404, 403, 200, 503])("checks an uncertain deletion once (read status %i)", async status => {
  const { toast } = await import("@/lib/toast")
  vi.clearAllMocks()
  vi.mocked(apiFetch).mockReset().mockResolvedValueOnce(new Response(null, { status: 504 }))
    .mockResolvedValueOnce(new Response(null, { status }))
  const deleted = vi.fn()
  render(<IssueOptionsMenu issue={{ ...ISSUE, status: "BACKLOG", allowed_actions: ["delete"] } as Mission} projects={[]} workspaceId="ws-1" onChanged={vi.fn()} onDeleted={deleted} />)
  open()
  fireEvent.click(await screen.findByRole("menuitem", { name: /Delete issue/ }))
  fireEvent.click(await screen.findByRole("button", { name: "Delete issue" }))
  await waitFor(() => expect(toast.info).toHaveBeenCalledOnce())
  const url = "/api/v1/crews/crew-1/issues/ENG-7?workspace_id=ws-1"
  expect(vi.mocked(apiFetch).mock.calls).toEqual([[url, { method: "DELETE" }], [url, { method: "GET", cache: "no-store" }]])
  expect(deleted).toHaveBeenCalledTimes(status === 404 ? 1 : 0)
  expect(toast.success).not.toHaveBeenCalled()
  expect(toast.error).not.toHaveBeenCalled()
})

it("Copy link starts with the server's public address", async () => {
  const writeText = vi.fn().mockResolvedValue(undefined)
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText } })
  setPublicOrigin("https://crew.example.com")
  try {
    render(<IssueOptionsMenu issue={ISSUE} projects={[]} workspaceId="ws-1" onChanged={vi.fn()} onDeleted={vi.fn()} />)
    open()
    fireEvent.click(await screen.findByText("Copy link"))
    await waitFor(() => expect(writeText).toHaveBeenCalledWith("https://crew.example.com/issues/ENG-7"))
  } finally { setPublicOrigin("") }
})

it.each([
  ["FAILED", "Cancel it first.", true],
  ["IN_PROGRESS", "Cancel it first.", true],
  ["DONE", "Move it to Backlog first.", false],
  ["DUPLICATE", "A duplicate cannot be deleted.", false],
])("says what a %s issue needs before it can be deleted", async (status, hint, cancel) => {
  render(<IssueOptionsMenu issue={{ ...ISSUE, status } as Mission} projects={[]} workspaceId="ws-1" onChanged={vi.fn()} onDeleted={vi.fn()} />)
  open()
  const item = await screen.findByRole("menuitem", { name: /Delete issue/ })
  expect(item).toHaveAttribute("aria-disabled", "true")
  expect(item).toHaveTextContent(hint)
  expect(Boolean(screen.queryByRole("menuitem", { name: /Cancel issue/ }))).toBe(cancel)
})
