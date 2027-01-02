import { setPublicOrigin } from "@/lib/public-address"
import { describe, it, expect, vi } from "vitest"
import { fireEvent, render, screen, within } from "@testing-library/react"

vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEvent: () => {} }))

import { FleetRuns, FleetRunsPanel, runTone, triggerLabel, type FleetRun, type FleetRunsData } from "../fleet-runs"
import type { RunInsights } from "@/lib/runs-insights"

const iso = (minAgo: number) => new Date(Date.now() - minAgo * 60_000).toISOString()
const run = (id: string, over: Partial<FleetRun> = {}): FleetRun => ({
  id,
  agent_id: "a1",
  status: "COMPLETED",
  trigger_type: "CRON",
  started_at: iso(10),
  finished_at: iso(9),
  error_message: null,
  exit_code: 0,
  created_at: iso(10),
  model: "claude-haiku-5-5",
  agent_name: "Scout",
  agent_slug: "scout",
  crew_name: "Research",
  ...over,
})

const INSIGHTS: RunInsights = {
  window: "24h",
  totals: { total: 12, succeeded: 10, failed: 2, running: 1 },
  duration: { p50_ms: 72_000, p95_ms: 400_000 },
  by_trigger: [{ key: "CRON", total: 8, failed: 1 }, { key: "WEBHOOK", total: 4, failed: 1 }],
  by_model: [{ key: "claude-haiku-5-5", total: 12, failed: 2 }],
  by_crew: [{ id: "c1", name: "Research", total: 12, failed: 2 }],
  top_agents: [],
  truncated: false,
}

function data(over: Partial<FleetRunsData> = {}): FleetRunsData {
  return {
    runs: [run("r1"), run("r2", { status: "FAILED", error_message: "tool error: linear.search 401", agent_name: "Triage bot" })],
    total: 2,
    totalPages: 1,
    insights: INSIGHTS,
    live: [run("r3", { status: "RUNNING", finished_at: null, agent_name: "Reviewer" })],
    loading: false,
    error: null,
    refresh: vi.fn(),
    ...over,
  }
}

describe("fleet runs helpers", () => {
  it("names triggers and tones statuses the way Activity does", () => {
    expect(triggerLabel("CRON")).toBe("Schedule")
    expect(triggerLabel("", "pipeline")).toBe("Routine")
    expect(runTone("FAILED")).toBe("bad")
    expect(runTone("RUNNING")).toBe("running")
    expect(runTone("COMPLETED")).toBe("good")
  })
})

describe("FleetRuns", () => {
  it("shows Running now, the numbers and the three breakdowns", () => {
    render(<FleetRuns data={data()} window="24h" page={1} onPageChange={vi.fn()} filtered={false} onClearFilters={vi.fn()} onTechnicalLog={vi.fn()} />)
    expect(within(screen.getByRole("region", { name: "Running now" })).getByText("Reviewer")).toBeTruthy()
    const kpis = screen.getByTestId("fleet-kpis")
    expect(kpis.textContent).toContain("12")
    expect(kpis.textContent).toContain("83 %")
    expect(kpis.textContent).toContain("1m 12s")
    for (const name of ["By trigger", "Top crews", "By model"]) expect(screen.getByRole("region", { name })).toBeTruthy()
    expect(within(screen.getByRole("region", { name: "By model" })).getByText("haiku-5-5")).toBeTruthy()
  })

  it("a Running now card whose run the list does not show opens the run itself", () => {
    const onOpenRun = vi.fn()
    render(<FleetRuns data={data()} window="24h" page={1} onPageChange={vi.fn()} filtered onClearFilters={vi.fn()} onTechnicalLog={vi.fn()} onOpenRun={onOpenRun} />)
    fireEvent.click(within(screen.getByRole("region", { name: "Running now" })).getByRole("button"))
    expect(onOpenRun).toHaveBeenCalledWith("r3")
  })

  it("says when the numbers are a floor because the server capped its count", () => {
    render(<FleetRuns data={data({ insights: { ...INSIGHTS, truncated: true } })} window="24h" page={1} onPageChange={vi.fn()} filtered={false} onClearFilters={vi.fn()} onTechnicalLog={vi.fn()} />)
    expect(screen.getByTestId("fleet-capped")).toHaveTextContent("most recent runs")
    expect(screen.getByTestId("fleet-kpis")).toHaveTextContent("≥ 12")
  })

  it("opens the run's detail under its row, one at a time, with the technical log of that run", () => {
    const onTechnicalLog = vi.fn()
    render(<FleetRuns data={data()} window="24h" page={1} onPageChange={vi.fn()} filtered={false} onClearFilters={vi.fn()} onTechnicalLog={onTechnicalLog} />)
    const list = screen.getByRole("list", { name: "Runs" })
    const rows = list.querySelectorAll<HTMLButtonElement>("[data-slot=quiet-row] > button")
    expect(rows).toHaveLength(2)
    fireEvent.click(rows[1])
    const detail = screen.getByTestId("fleet-run-detail")
    expect(detail.textContent).toContain("tool error: linear.search 401")
    expect(detail.textContent).toContain("Could not finish")
    fireEvent.click(rows[0])
    expect(screen.getAllByTestId("fleet-run-detail")).toHaveLength(1)
    fireEvent.click(within(screen.getByTestId("fleet-run-detail")).getByRole("button", { name: "Technical log of this run" }))
    expect(onTechnicalLog).toHaveBeenCalledWith("r1")
  })

  it("a Running now card opens its row", () => {
    const d = data({ runs: [run("r3", { status: "RUNNING", finished_at: null, agent_name: "Reviewer" })] })
    render(<FleetRuns data={d} window="24h" page={1} onPageChange={vi.fn()} filtered={false} onClearFilters={vi.fn()} onTechnicalLog={vi.fn()} />)
    fireEvent.click(within(screen.getByRole("region", { name: "Running now" })).getByRole("button"))
    expect(screen.getByTestId("fleet-run-detail")).toBeTruthy()
  })

  it("empty, filtered-empty and error states", () => {
    const { rerender } = render(<FleetRuns data={data({ runs: [], total: 0, live: [] })} window="24h" page={1} onPageChange={vi.fn()} filtered={false} onClearFilters={vi.fn()} onTechnicalLog={vi.fn()} />)
    expect(screen.getByText("No runs yet")).toBeTruthy()
    const clear = vi.fn()
    rerender(<FleetRuns data={data({ runs: [], total: 0, live: [] })} window="24h" page={1} onPageChange={vi.fn()} filtered onClearFilters={clear} onTechnicalLog={vi.fn()} />)
    expect(screen.queryByText("No runs yet")).toBeNull()
    rerender(<FleetRuns data={data({ error: "The runs could not be loaded." })} window="24h" page={1} onPageChange={vi.fn()} filtered={false} onClearFilters={vi.fn()} onTechnicalLog={vi.fn()} />)
    expect(screen.getByText("Could not load runs")).toBeTruthy()
  })
})

describe("FleetRunsPanel", () => {
  it("filters by status and trigger, with the window's counts", () => {
    const onStatus = vi.fn()
    const onTrigger = vi.fn()
    render(<FleetRunsPanel insights={INSIGHTS} status="all" onStatus={onStatus} trigger="all" onTrigger={onTrigger} />)
    const status = screen.getByRole("list", { name: "Status" })
    fireEvent.click(within(status).getByText("Could not finish"))
    expect(onStatus).toHaveBeenCalledWith("FAILED")
    const trigger = screen.getByRole("list", { name: "Trigger" })
    expect(within(trigger).getByText("8")).toBeTruthy()
    fireEvent.click(within(trigger).getByText("Webhook"))
    expect(onTrigger).toHaveBeenCalledWith("WEBHOOK")
  })
})

it("Copy link of a run starts with the server's public address", async () => {
  const writeText = vi.fn().mockResolvedValue(undefined)
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText } })
  setPublicOrigin("https://crew.example.com")
  try {
    render(<FleetRuns data={data()} window="24h" page={1} onPageChange={vi.fn()} filtered={false} onClearFilters={vi.fn()} onTechnicalLog={vi.fn()} />)
    fireEvent.click(screen.getByRole("list", { name: "Runs" }).querySelector<HTMLButtonElement>("[data-slot=quiet-row] > button")!)
    fireEvent.click(within(screen.getByTestId("fleet-run-detail")).getByRole("button", { name: "Copy link" }))
    expect(writeText).toHaveBeenCalledWith("https://crew.example.com/activity?section=log&trace_id=r1")
    expect(await screen.findByRole("button", { name: "Copied" })).toBeInTheDocument()
  } finally { setPublicOrigin("") }
})

describe("a run whose end nobody saw", () => {
  it("shows no duration instead of zero", () => {
    const at = iso(10)
    render(<FleetRuns data={data({ runs: [run("r9", { started_at: at, finished_at: at })], live: [] })} window="24h" page={1} onPageChange={vi.fn()} filtered={false} onClearFilters={vi.fn()} onTechnicalLog={vi.fn()} />)
    const row = within(screen.getByRole("list", { name: "Runs" }))
    expect(row.getByText("—")).toBeTruthy()
    fireEvent.click(row.getAllByRole("button")[0])
    expect(screen.getByTestId("fleet-run-detail").textContent).toContain("Took—")
  })
})
