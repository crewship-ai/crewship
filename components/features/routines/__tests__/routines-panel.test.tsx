// The Routines secondary panel (Harbor 4, v81–82c): views of the one list,
// Records › All runs, folders (or crews) that filter the list, facets; a
// routine's level is its tabs, a run's level is the routine's runs by day.

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import { render, screen, fireEvent, within, cleanup } from "@testing-library/react"

import { RoutinesExplorer, routineRowState } from "../routines-explorer"
import type { Pipeline } from "@/hooks/use-pipelines"
import type { RoutineFilterState } from "@/lib/routine-filters"

const h = vi.hoisted(() => ({ live: new Map<string, unknown>(), prefs: {} as Record<string, unknown> }))
vi.mock("@/hooks/use-active-routine-runs", async (importOriginal) => {
  const mod = await importOriginal<typeof import("@/hooks/use-active-routine-runs")>()
  return { ...mod, useActiveRoutineRuns: () => ({ bySlug: h.live, runs: [], activeCount: 0 }) }
})
// GET /api/v1/me/preferences answers with h.prefs: the panel's group and sort
// are user preferences (the test setup stubs localStorage out).
vi.mock("@/lib/api-fetch", () => ({
  apiFetch: vi.fn(async (url: string) => ({ ok: true, status: 200, json: async () => (url === "/api/v1/me/preferences" ? h.prefs : {}) })),
  broadcastSessionExpired: vi.fn(),
}))

function pipeline(over: Partial<Pipeline>): Pipeline {
  return {
    id: over.slug ?? "p",
    slug: "p",
    name: "P",
    dsl_version: "1.0",
    definition_hash: "h",
    ephemeral: false,
    workspace_visible: true,
    invocation_count: 1,
    last_invocation_status: "completed",
    authored_via: "user_api",
    created_at: "2026-10-01T00:00:00Z",
    updated_at: "2026-10-01T00:00:00Z",
    status: "active",
    ...over,
  } as Pipeline
}

const routines = [
  pipeline({ slug: "weekly", name: "Weekly report", author_crew_id: "crew_res", draft: { id: "d", revision: 2, updated_at: "" } }),
  pipeline({ slug: "news", name: "News digest", author_crew_id: "crew_res", last_invocation_status: "failed" }),
  pipeline({ slug: "invoice", name: "Invoice intake", author_crew_id: "crew_fin", status: "proposed" }),
  pipeline({ slug: "cert", name: "Cert check", author_crew_id: "crew_ops", status: "disabled" }),
  pipeline({ slug: "orphan", name: "Orphan", author_crew_id: undefined, invocation_count: 0, last_invocation_status: undefined }),
]
const crews = new Map([
  ["crew_res", { id: "crew_res", name: "Research" }],
  ["crew_fin", { id: "crew_fin", name: "Finance" }],
  ["crew_ops", { id: "crew_ops", name: "Ops" }],
])
const filters: RoutineFilterState = { status: "all", invocations: "all", authorAgentId: null, showEphemeral: false }

function renderPanel(over: Partial<React.ComponentProps<typeof RoutinesExplorer>> = {}) {
  const props = {
    routines,
    search: "",
    onSearchChange: vi.fn(),
    filters,
    onChange: vi.fn(),
    view: "overview" as const,
    onViewChange: vi.fn(),
    counts: { needs: 4, live: 1, drafts: 2 },
    crews,
    ...over,
  }
  render(<RoutinesExplorer {...props} />)
  return props
}

beforeEach(() => {
  h.live = new Map()
  h.prefs = {}
  window.localStorage.clear()
})
afterEach(cleanup)

describe("<RoutinesExplorer> Harbor 2 panel", () => {
  it("filter facets count Status, Last run and Crew", () => {
    const props = renderPanel()
    fireEvent.click(screen.getByRole("button", { name: /Filter/ }))
    const panel = screen.getByRole("group", { name: "Filter routines" })
    expect(within(panel).getByRole("button", { name: /Active\s*3/ })).toBeInTheDocument()
    expect(within(panel).getByRole("button", { name: /Has draft changes\s*1/ })).toBeInTheDocument()
    expect(within(panel).getByRole("button", { name: /Proposed\s*1/ })).toBeInTheDocument()
    expect(within(panel).getByRole("button", { name: /Turned off\s*1/ })).toBeInTheDocument()
    expect(within(panel).getByRole("button", { name: /Could not finish\s*1/ })).toBeInTheDocument()
    expect(within(panel).getByRole("button", { name: /Never run\s*1/ })).toBeInTheDocument()
    expect(within(panel).getByRole("button", { name: /Research\s*2/ })).toBeInTheDocument()
    fireEvent.click(within(panel).getByRole("button", { name: /Proposed\s*1/ }))
    expect(props.onChange).toHaveBeenCalledWith({ ...filters, lifecycle: "proposed" })
    fireEvent.click(within(panel).getByRole("button", { name: /Finance\s*1/ }))
    expect(props.onChange).toHaveBeenCalledWith({ ...filters, crewId: "crew_fin" })
  })

  it("an active facet shows as a removable chip named after it", () => {
    const props = renderPanel({ filters: { ...filters, lifecycle: "proposed", crewId: "crew_fin" } })
    fireEvent.click(screen.getByRole("button", { name: "Remove filter Proposed" }))
    expect(props.onChange).toHaveBeenCalledWith({ ...filters, lifecycle: "all", crewId: "crew_fin" })
    fireEvent.click(screen.getByRole("button", { name: "Remove filter Finance" }))
    expect(props.onChange).toHaveBeenCalledWith({ ...filters, lifecycle: "proposed", crewId: null })
  })

})

describe("<RoutinesExplorer> triggers, next run and spend (RT-02)", () => {
  // Composed in the browser from the schedule, webhook and budget lists and
  // the chat command catalog (lib/routine-panel-index).
  const index = {
    triggers: new Map<string, ("schedule" | "webhook" | "issue" | "chat")[]>([
      ["weekly", ["schedule", "chat"]],
      ["news", ["schedule"]],
      ["invoice", ["webhook", "issue"]],
    ]),
    nextRun: new Map([
      ["weekly", "2026-10-22T08:00:00Z"],
      ["news", "2026-10-18T07:30:00Z"],
    ]),
    spend: new Map([
      ["invoice", 4.5],
      ["weekly", 12],
    ]),
  }

  it("the Trigger facet counts Schedule, Webhook, Issue start and Chat command", () => {
    const props = renderPanel({ index })
    fireEvent.click(screen.getByRole("button", { name: /Filter/ }))
    const panel = screen.getByRole("group", { name: "Filter routines" })
    expect(within(panel).getByRole("button", { name: /Schedule\s*2/ })).toBeInTheDocument()
    expect(within(panel).getByRole("button", { name: /Webhook\s*1/ })).toBeInTheDocument()
    expect(within(panel).getByRole("button", { name: /Issue start\s*1/ })).toBeInTheDocument()
    expect(within(panel).getByRole("button", { name: /Chat command\s*1/ })).toBeInTheDocument()
    fireEvent.click(within(panel).getByRole("button", { name: /Webhook\s*1/ }))
    expect(props.onChange).toHaveBeenCalledWith({ ...filters, trigger: "webhook" })
  })

})

describe("<RoutinesExplorer> facets inside the panel (RT-01, kit COM-01)", () => {
  it("Filter opens the facet block in the panel's flow, not a floating popover; Escape closes it", () => {
    renderPanel()
    const trigger = screen.getByRole("button", { name: /Filter/ })
    fireEvent.click(trigger)
    expect(trigger).toHaveAttribute("aria-expanded", "true")
    const block = screen.getByRole("group", { name: "Filter routines" })
    expect(block).toHaveAttribute("data-slot", "facet-block")
    expect(screen.queryByTestId("sidebar-filter-dismiss")).not.toBeInTheDocument()
    const headers = Array.from(block.querySelectorAll("[data-slot=facet] > div > button[aria-expanded]")).map((b) => b.textContent)
    expect(headers).toEqual([expect.stringMatching(/^Status/), expect.stringMatching(/^Last run/), expect.stringMatching(/^Trigger/), expect.stringMatching(/^Crew/), expect.stringMatching(/^Visibility/)])
    fireEvent.keyDown(within(block).getAllByRole("button")[0], { key: "Escape" })
    expect(screen.queryByRole("group", { name: "Filter routines" })).not.toBeInTheDocument()
    expect(trigger).toHaveFocus()
  })

  it("a facet header names its choice and clears just that facet", () => {
    const props = renderPanel({ filters: { ...filters, lifecycle: "proposed", crewId: "crew_fin" } })
    fireEvent.click(screen.getByRole("button", { name: /Filter/ }))
    const block = screen.getByRole("group", { name: "Filter routines" })
    expect(within(block).getByRole("button", { name: /^Status\s*Proposed/ })).toBeInTheDocument()
    fireEvent.click(within(block).getByRole("button", { name: "Clear Status" }))
    expect(props.onChange).toHaveBeenCalledWith({ ...filters, lifecycle: "all", crewId: "crew_fin" })
  })
})

describe("<RoutinesExplorer> Harbor 4 views and places", () => {
  it("lists All routines / Needs you / Running now / Drafts with counts, then Records › All runs, with neutral icons and no routine rows", () => {
    const props = renderPanel({ counts: { needs: 4, live: 1, drafts: 2, runs: 37 } })
    // The section's card (Harbor 4, as Artifacts).
    const views = within(screen.getByRole("tablist", { name: "Routines" }))
    expect(views.getAllByRole("tab").map((b) => b.textContent)).toEqual(["All routines5", "Needs you4", "Running now1", "Drafts2"])
    expect(views.getByRole("tab", { name: /All routines/ })).toHaveAttribute("aria-selected", "true")
    fireEvent.click(screen.getByRole("button", { name: /All runs/ }))
    expect(props.onViewChange).toHaveBeenCalledWith("runs")
    // The panel never repeats the list on the right (rule 3): no routine rows.
    expect(screen.queryByText("Weekly report")).not.toBeInTheDocument()
    // Rule 5: no coloured icon in the panel.
    for (const svg of document.querySelectorAll("svg")) expect(svg.getAttribute("class") ?? "").not.toMatch(/text-(success|warn|destructive|primary|purple|info)/)
  })

  it("without folders the crews filter the list; picking one reports the place and marks it", () => {
    const props = renderPanel({ onPlace: vi.fn() })
    const crewsGroup = within(screen.getByRole("group", { name: "Crews" }))
    expect(crewsGroup.getAllByRole("button").map((b) => b.textContent)).toEqual(["Finance1", "Ops1", "Research2"])
    fireEvent.click(crewsGroup.getByRole("button", { name: /Research/ }))
    expect(props.onPlace).toHaveBeenCalledWith({ kind: "crew", id: "crew_res" })
    cleanup()
    renderPanel({ place: { kind: "crew", id: "crew_res" } })
    expect(within(screen.getByRole("group", { name: "Crews" })).getByRole("button", { name: /Research/ })).toHaveAttribute("aria-current", "page")
    expect(within(screen.getByRole("tablist", { name: "Routines" })).getByRole("tab", { name: /All routines/ })).toHaveAttribute("aria-selected", "false")
  })

  it("an open routine turns the panel into ‹ Routines + its tabs", () => {
    const onTab = vi.fn()
    const onBack = vi.fn()
    renderPanel({ routinePage: { name: "Weekly report", tab: "overview", tabs: [{ id: "overview", label: "Overview" }, { id: "steps", label: "Steps" }, { id: "triggers", label: "Triggers" }, { id: "settings", label: "Settings" }], onTab, onBack } })
    expect(screen.getByRole("heading", { name: "Weekly report" })).toBeInTheDocument()
    const tabs = within(screen.getByRole("group", { name: "Routine" }))
    expect(tabs.getByRole("button", { name: "Overview" })).toHaveAttribute("aria-current", "page")
    fireEvent.click(tabs.getByRole("button", { name: "Steps" }))
    expect(onTab).toHaveBeenCalledWith("steps")
    fireEvent.click(screen.getByRole("button", { name: "Back to Routines" }))
    expect(onBack).toHaveBeenCalled()
  })
})

describe("<RoutinesExplorer> runs of the open routine (RT-07, v67 rtPanel)", () => {
  const today = new Date()
  today.setHours(8, 0, 0, 0)
  const longAgo = new Date(today.getTime() - 30 * 86_400_000)
  const rec = (id: string, over: Record<string, unknown> = {}) => ({
    id,
    pipeline_id: "p",
    pipeline_slug: "weekly",
    status: "completed",
    mode: "run",
    started_at: today.toISOString(),
    cost_usd: 0.1,
    duration_ms: 61_000,
    triggered_via: "schedule",
    ...over,
  })
  const runsOf = (over: Record<string, unknown> = {}) => ({
    routineName: "Weekly report",
    runs: [rec("run_20", { status: "waiting" }), rec("run_19"), rec("run_16", { status: "failed", started_at: longAgo.toISOString(), triggered_via: "manual" })],
    current: "run_20",
    onOpen: vi.fn(),
    onBack: vi.fn(),
    ...over,
  })

  it("v82: ‹ <routine> + Runs, the runs by day; a row opens that run, no status list", () => {
    const r = runsOf()
    renderPanel({ runsOf: r })
    // The level reads "‹ Weekly report  Runs", not the routine's name twice.
    expect(screen.getByRole("heading", { name: "Runs" })).toBeInTheDocument()
    expect(screen.queryByRole("heading", { name: "Weekly report" })).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "Back to Weekly report" }))
    expect(r.onBack).toHaveBeenCalled()
    expect(within(screen.getByRole("group", { name: "Today" })).getAllByRole("button")).toHaveLength(2)
    expect(within(screen.getByRole("group", { name: "Earlier" })).getAllByRole("button")).toHaveLength(1)
    expect(screen.getByRole("button", { name: /^Run 20 / })).toHaveAttribute("aria-current", "page")
    fireEvent.click(screen.getByRole("button", { name: /^Run 19 / }))
    expect(r.onOpen).toHaveBeenCalledWith("run_19")
    expect(screen.queryByRole("group", { name: "Run status" })).not.toBeInTheDocument()
  })
})

describe("routineRowState", () => {
  it.each([
    [{ status: "proposed" }, null, "Proposed"],
    [{ status: "disabled" }, null, "Off"],
    [{ last_invocation_status: "failed" }, null, "Failed"],
    [{ last_run_outcome: "FAILED" }, null, "Failed"],
    [{}, { status: "waiting" }, "Waiting"],
    [{ status: "proposed" }, { status: "running" }, "Running"],
    [{}, null, null],
  ] as const)("%j live=%j → %s", (row, live, label) => {
    expect(routineRowState(pipeline(row as Partial<Pipeline>), live)?.label ?? null).toBe(label)
  })
})

describe("<RoutinesExplorer> folders (ODCH-RT-01)", () => {
  const folderRoutines = routines.map((r) => (r.slug === "weekly" || r.slug === "news" ? { ...r, folder_id: "f_intel" } : r))
  const list = [
    { id: "f_intel", name: "Market intel" },
    { id: "f_empty", name: "Archive" },
  ]
  it("New folder opens a dialog and shows the server's refusal without losing the name", async () => {
    const onCreate = vi.fn(async () => 'a folder named "Ops" already exists')
    renderPanel({ routines: folderRoutines, folders: { list, onCreate } })
    fireEvent.click(screen.getByRole("button", { name: "New folder" }))
    const name = await screen.findByRole("textbox", { name: /Name/ })
    fireEvent.change(name, { target: { value: "Ops" } })
    fireEvent.click(screen.getByRole("button", { name: "Create folder" }))
    expect(await screen.findByText('a folder named "Ops" already exists')).toBeInTheDocument()
    expect(onCreate).toHaveBeenCalledWith("Ops")
    expect(screen.getByRole("textbox", { name: /Name/ })).toHaveValue("Ops")
  })

  it("has no New folder button without the right to create", () => {
    renderPanel({ routines: folderRoutines, folders: { list } })
    expect(screen.queryByRole("button", { name: "New folder" })).toBeNull()
  })

})

it("says that the folders could not be loaded and reads them again", () => {
  const onRetry = vi.fn()
  renderPanel({ folders: { list: [], onRetry } })
  expect(screen.getByRole("alert")).toHaveTextContent("Folders could not be loaded.")
  fireEvent.click(screen.getByRole("button", { name: "Retry" }))
  expect(onRetry).toHaveBeenCalledOnce()
  cleanup()
  renderPanel({ folders: { list: [] } })
  expect(screen.queryByRole("alert")).toBeNull()
})
