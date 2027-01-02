import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, screen, waitFor, fireEvent } from "@testing-library/react"

// A failed fetch is not an empty state (README §6, S6). The surface used to
// fold every sub-resource failure into `[]`, so a 500 on comments rendered
// "Nobody has said anything about this issue yet" — a lie the reader could
// not detect and had no way to retry. And an unknown identifier was one
// grey sentence with nowhere to go.

vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEvent: () => {} }))
vi.mock("@/hooks/use-pipelines", () => ({
  usePipelines: () => ({ pipelines: [], loading: false }),
}))
vi.mock("@/hooks/use-automations", () => ({
  useAutomations: () => ({ automations: [], loading: false }),
}))
vi.mock("@/components/features/issues/tiptap-editor", () => ({
  TiptapEditor: () => <div data-testid="tiptap" />,
}))
vi.mock("@/components/features/activity/run-activity-timeline", () => ({
  RunActivityTimeline: () => null,
  RUN_WORK_ENTRY_TYPES: ["exec"],
}))
vi.mock("next/link", () => ({
  default: ({ children, href }: { children: React.ReactNode; href: string }) => <a href={href}>{children}</a>,
}))

import { IssueDetailSurface } from "../issue-detail-surface"

const issueBody = {
  id: "id-ENG-1",
  identifier: "ENG-1",
  title: "Coordinate the launch page",
  description: "",
  status: "IN_PROGRESS",
  crew_id: "crew-1",
  created_at: "2026-08-01T12:00:00Z",
  updated_at: "2026-08-01T12:00:00Z",
  labels: [],
}

function jsonResponse(status: number, body: unknown) {
  return Promise.resolve({
    ok: status >= 200 && status < 300,
    status,
    json: () => Promise.resolve(body),
    text: () => Promise.resolve(JSON.stringify(body)),
    headers: new Headers(),
  } as unknown as Response)
}

let commentsStatus = 500
let commentsCalls = 0

beforeEach(() => {
  commentsStatus = 500
  commentsCalls = 0
  global.fetch = vi.fn((input: RequestInfo | URL) => {
    const url = String(input)
    if (url.includes("/api/v1/issues/ENG-1?")) return jsonResponse(200, issueBody)
    if (url.includes("/api/v1/issues/ENG-404?")) return jsonResponse(404, { detail: "Issue not found" })
    if (url.includes("/comments?")) {
      commentsCalls += 1
      return jsonResponse(commentsStatus, commentsStatus === 200 ? [] : { detail: "boom" })
    }
    if (url.includes("/subtasks?")) return jsonResponse(200, { subtasks: [] })
    return jsonResponse(200, [])
  }) as unknown as typeof fetch
})

describe("IssueDetailSurface — failures are not empties", () => {
  it("says which sub-resource failed and retries it, instead of showing an empty comments card", async () => {
    render(<IssueDetailSurface workspaceId="ws-1" identifier="ENG-1" editable={false} />)
    // The alert waits for the issue, then its comments; under a full parallel
    // run that chain overran findBy's default 1 s (1.65 s on candidate5).
    const alert = await screen.findByRole("alert", {}, { timeout: 5000 })
    expect(alert).toHaveTextContent(/could not load comments/i)
    expect(screen.queryByText(/nobody has said anything/i)).toBeNull()

    commentsStatus = 200
    fireEvent.click(screen.getByRole("button", { name: /try again/i }))
    await waitFor(() => expect(commentsCalls).toBe(2), { timeout: 5000 })
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull(), { timeout: 5000 })
  })

  it("gives an unknown identifier a way back", async () => {
    render(<IssueDetailSurface workspaceId="ws-1" identifier="ENG-404" editable={false} />)
    expect(await screen.findByText(/no issue is called ENG-404/i)).toBeInTheDocument()
    expect(screen.getByRole("link", { name: /back to issues/i })).toHaveAttribute("href", "/issues")
  })

  it("keeps a comment whose answer was lost and sends it again as the same one", async () => {
    commentsStatus = 200
    const answers = vi.mocked(global.fetch).getMockImplementation()!
    const keys: string[] = []
    let lost = true
    vi.mocked(global.fetch).mockImplementation((input, init) => {
      if (init?.method !== "POST" || !String(input).includes("/comments?")) return answers(input, init)
      keys.push(new Headers(init.headers).get("Idempotency-Key") ?? "")
      return lost ? Promise.reject(new TypeError("Failed to fetch")) : jsonResponse(201, { id: "c1" })
    })
    render(<IssueDetailSurface workspaceId="ws-1" identifier="ENG-1" editable />)
    const box = await screen.findByPlaceholderText(/Write a comment/, {}, { timeout: 5000 })
    const post = async (n: number) => {
      fireEvent.change(box, { target: { value: "Paid." } })
      fireEvent.click(screen.getByRole("button", { name: "Comment" }))
      await waitFor(() => expect(keys).toHaveLength(n))
      await waitFor(() => expect(screen.getByPlaceholderText(/Write a comment/)).toHaveValue(lost ? "Paid." : ""))
    }
    await post(1)
    lost = false
    await post(2)
    await post(3)
    expect(keys[0]).not.toBe("")
    expect(keys[1]).toBe(keys[0])
    // Said again on purpose: a new comment.
    expect(keys[2]).not.toBe(keys[0])
  })

  it.each([
    ["the connection drops", () => Promise.reject(new TypeError("Failed to fetch"))],
    ["the server refuses", () => jsonResponse(500, { detail: "boom" })],
    ["the answer is cut off", () => Promise.resolve(new Response('[{"id":', { status: 200 }))],
  ])("takes a comment as saved when only showing it fails: %s", async (_what, reload) => {
    commentsStatus = 200
    const answers = vi.mocked(global.fetch).getMockImplementation()!
    let posted = 0
    let down = false
    vi.mocked(global.fetch).mockImplementation((input, init) => {
      if (!String(input).includes("/comments?")) return answers(input, init)
      if (init?.method === "POST") {
        posted++
        down = true
        return jsonResponse(201, { id: "c1" })
      }
      return down ? reload() : answers(input, init)
    })
    render(<IssueDetailSurface workspaceId="ws-1" identifier="ENG-1" editable />)
    const box = await screen.findByPlaceholderText(/Write a comment/, {}, { timeout: 5000 })
    fireEvent.change(box, { target: { value: "Paid." } })
    fireEvent.click(screen.getByRole("button", { name: "Comment" }))
    // Nothing left to send again, and the page says what is out of date.
    expect(await screen.findByRole("alert")).toHaveTextContent(/could not load comments/i)
    expect(screen.getByPlaceholderText(/Write a comment/)).toHaveValue("")
    expect(posted).toBe(1)

    down = false
    fireEvent.click(screen.getByRole("button", { name: /try again/i }))
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull())
    expect(posted).toBe(1)
  })
})
