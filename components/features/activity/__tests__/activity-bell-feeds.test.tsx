import { beforeEach, describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen, waitFor } from "@testing-library/react"
import { apiFetch } from "@/lib/api-fetch"
import { ActiveRoutineRunsProvider } from "@/hooks/use-active-routine-runs"
import { useLiveRunCount } from "@/hooks/use-live-run-count"
import { ActivityBell } from "../activity-bell"

// The bell over its real feeds: only HTTP is mocked. activity-bell.test.tsx
// replaces both hooks, so it cannot see one run arriving through two of them.

const push = vi.hoisted(() => vi.fn())

vi.mock("@/lib/api-fetch", () => ({ apiFetch: vi.fn() }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEvent: () => {} }))
vi.mock("@/hooks/use-workspace", () => ({
  useWorkspace: () => ({ workspaceId: "ws-1", role: "OWNER" }),
}))
vi.mock("@/hooks/use-access-mode", () => ({ useTrustedWorkspaceId: () => "ws-1" }))
vi.mock("@/hooks/use-navigation-guard", () => ({ useGuardedRouter: () => ({ push }) }))
vi.mock("@/components/layout/activity-system-status", () => ({ ActivitySystemStatus: () => null }))

const started = new Date(Date.now() - 60_000).toISOString()
const agentRow = { id: "a1", kind: "agent", status: "RUNNING", agent_name: "Casey", agent_slug: "casey", started_at: started }
// What GET /api/v1/runs?status=RUNNING says about the routine run r1.
const routineInRuns = { id: "r1", kind: "pipeline", status: "RUNNING", pipeline_slug: "digest", agent_id: "", started_at: started }
const routineRow = (status: string) => ({
  id: "r1", pipeline_id: "p1", pipeline_slug: "digest", pipeline_name: "Digest", status, started_at: started, current_step_id: "collect",
})

function serve(runs: unknown[], routines: unknown[]) {
  vi.mocked(apiFetch).mockImplementation((input: RequestInfo | URL) => {
    const url = String(input)
    let body: unknown = {}
    if (url.includes("/api/v1/runs?")) body = { data: runs }
    else if (url.includes("/pipeline-runs?")) body = { rows: routines, count: routines.length }
    return Promise.resolve({ ok: true, status: 200, json: async () => body } as Response)
  })
}

function LiveCount() {
  return <output data-testid="live-count">{useLiveRunCount("ws-1")}</output>
}

function open() {
  render(
    <ActiveRoutineRunsProvider>
      <ActivityBell />
      <LiveCount />
    </ActiveRoutineRunsProvider>,
  )
}

describe("<ActivityBell> over its real feeds", () => {
  beforeEach(() => {
    vi.mocked(apiFetch).mockReset()
    push.mockReset()
  })

  it.each(["queued", "running", "waiting"])("shows one %s routine once, linking to its run", async (status) => {
    serve([agentRow, routineInRuns], [routineRow(status)])
    open()
    await waitFor(() => expect(screen.getByTestId("activity-badge")).toHaveTextContent("2"))
    expect(screen.getByTestId("live-count")).toHaveTextContent("2")

    fireEvent.click(screen.getByTestId("activity-trigger"))
    expect(screen.getAllByTestId("activity-row")).toHaveLength(2)
    fireEvent.click(screen.getByText("Digest"))
    expect(push).toHaveBeenLastCalledWith("/activity?run=r1")
  })

  it("links an agent run to its chat", async () => {
    serve([agentRow], [])
    open()
    await waitFor(() => expect(screen.getByTestId("activity-badge")).toHaveTextContent("1"))
    fireEvent.click(screen.getByTestId("activity-trigger"))
    fireEvent.click(screen.getByText("Casey"))
    expect(push).toHaveBeenLastCalledWith("/chat/casey")
  })

  // A restart marks the routine run interrupted without a terminal journal
  // entry, so /runs keeps calling it RUNNING.
  it("does not show a routine interrupted by a restart as a live agent", async () => {
    serve([agentRow, routineInRuns], [routineRow("interrupted")])
    open()
    await waitFor(() => expect(screen.getByTestId("activity-badge")).toHaveTextContent("1"))
    expect(screen.getByTestId("live-count")).toHaveTextContent("1")
  })
})
