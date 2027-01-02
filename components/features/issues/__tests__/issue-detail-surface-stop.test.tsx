import { beforeEach, describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor } from "@testing-library/react"

// The answer to a stop says that it was requested. It never proves that the
// running agent has ended, so the page must not say so.

const { toast } = vi.hoisted(() => ({ toast: { success: vi.fn(), error: vi.fn(), warning: vi.fn(), message: vi.fn(), info: vi.fn() } }))
vi.mock("sonner", () => ({ toast }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEvent: () => {} }))
vi.mock("@/hooks/use-pipelines", () => ({ usePipelines: () => ({ pipelines: [], loading: false }) }))
vi.mock("@/hooks/use-automations", () => ({ useAutomations: () => ({ automations: [], loading: false }) }))
vi.mock("@/components/features/issues/tiptap-editor", () => ({ TiptapEditor: () => <div data-testid="tiptap" /> }))
vi.mock("@/components/features/activity/run-activity-timeline", () => ({ RunActivityTimeline: () => null, RUN_WORK_ENTRY_TYPES: ["exec"] }))
vi.mock("next/link", () => ({ default: ({ children, href }: { children: React.ReactNode; href: string }) => <a href={href}>{children}</a> }))

import { IssueDetailSurface } from "../issue-detail-surface"

const issue = {
  id: "id-ENG-1", identifier: "ENG-1", title: "Coordinate the launch page", description: "", status: "IN_PROGRESS",
  crew_id: "crew-1", work_mode: "agent", work_revision: 1, delegate_agent_id: "agent-1", assignee_type: "agent", assignee_id: "agent-1",
  created_at: "2026-08-01T12:00:00Z", updated_at: "2026-08-01T12:00:00Z", labels: [],
}
const stops: string[] = []
const answer = (body: unknown) => Promise.resolve(new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json" } }))

beforeEach(() => {
  stops.length = 0
  vi.clearAllMocks()
  global.fetch = vi.fn((input: RequestInfo | URL) => {
    const url = String(input)
    if (url.includes("/stop?")) {
      stops.push(url)
      return answer({ status: "CANCELLED", identifier: "ENG-1", runs_stopped: 1, hard: url.includes("hard=true") })
    }
    if (url.includes("/api/v1/issues/ENG-1?")) return answer(issue)
    if (url.includes("/subtasks?")) return answer({ subtasks: [] })
    return answer([])
  }) as unknown as typeof fetch
})

describe("IssueDetailSurface: stopping", () => {
  it.each([
    [/^Stop Asks the running agent/, false],
    [/^Stop now /, true],
  ])("says that the stop was requested, not that the agent has ended (%s)", async (choice, hard) => {
    render(<IssueDetailSurface workspaceId="ws-1" identifier="ENG-1" editable />)
    fireEvent.click((await screen.findAllByRole("button", { name: "Stop" }, { timeout: 5000 }))[0])
    fireEvent.click(await screen.findByRole("button", { name: choice }))
    await waitFor(() => expect(toast.success).toHaveBeenCalledTimes(1))
    expect(stops).toHaveLength(1)
    expect(stops[0].includes("hard=true")).toBe(hard)
    expect(toast.success).toHaveBeenCalledWith("Stop requested · a running agent may take a moment to end")
  })
})
