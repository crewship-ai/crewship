// Harbor 4 Routines root (prototype v93, revisions 81–82): one quiet list of
// every routine, grouped Needs you / Running now / Running on their own, the
// detail under the row with the one action that fixes the problem.

import { afterEach, describe, expect, it, vi } from "vitest"
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react"

import { RoutineDraftsQuietList, RoutineRunsQuietList, RoutinesQuietList, routineNeed } from "../routines-quiet-list"
import type { Pipeline } from "@/hooks/use-pipelines"
import type { PipelineRun } from "@/hooks/use-pipeline-runs"
import { EMPTY_PANEL_INDEX } from "@/lib/routine-panel-index"

afterEach(cleanup)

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
    head_version: 1,
    last_invocation_status: "completed",
    authored_via: "user_api",
    created_at: "2026-10-01T00:00:00Z",
    updated_at: "2026-10-01T00:00:00Z",
    status: "active",
    ...over,
  } as Pipeline
}

function run(over: Partial<PipelineRun>): PipelineRun {
  return {
    id: "run-00000001",
    pipeline_id: "p",
    pipeline_slug: "p",
    pipeline_name: "P",
    status: "completed",
    mode: "run",
    started_at: new Date(Date.now() - 3_600_000).toISOString(),
    ended_at: "",
    current_step_id: "",
    duration_ms: 61_000,
    triggered_via: "schedule",
    triggered_by_id: "",
    invoking_crew_id: "",
    invoking_agent_id: "",
    invoking_user_id: "",
    error_message: "",
    failed_at_step: "",
    issue_identifier: "",
    ...over,
  }
}

const routines = [
  pipeline({ slug: "triage", name: "Issue triage", author_crew_id: "crew_eng", last_invocation_status: "failed", description: "Labels new issues." }),
  pipeline({ slug: "weekly", name: "Weekly report", author_crew_id: "crew_res" }),
  pipeline({ slug: "pr", name: "PR review", author_crew_id: "crew_eng" }),
  pipeline({ slug: "invoice", name: "Invoice intake", status: "proposed" }),
]
const runs = [
  run({ id: "run-tri-0001", pipeline_slug: "triage", status: "failed", error_message: "HTTP 401: the Linear token was rejected" }),
  run({ id: "run-tri-0002", pipeline_slug: "triage", started_at: new Date(Date.now() - 86_400_000).toISOString() }),
  run({ id: "run-wee-0001", pipeline_slug: "weekly", status: "waiting" }),
  run({ id: "run-pr-00001", pipeline_slug: "pr", status: "running" }),
]
const active = runs.filter((r) => r.status === "waiting" || r.status === "running")
const crews: Record<string, string> = { crew_eng: "Engineering", crew_res: "Research" }

function renderList(over: Partial<React.ComponentProps<typeof RoutinesQuietList>> = {}) {
  const props: React.ComponentProps<typeof RoutinesQuietList> = {
    routines,
    filter: "overview",
    runs,
    active,
    index: { ...EMPTY_PANEL_INDEX, nextRun: new Map([["weekly", new Date(Date.now() + 86_400_000 * 2).toISOString()]]) },
    crewName: (id) => (id ? crews[id] : undefined),
    folderName: () => undefined,
    spend: { spent: 32.7, budget: 80, month: "2026-12" },
    onOpenRoutine: vi.fn(),
    onOpenRun: vi.fn(),
    onRunNow: vi.fn(),
    onApprove: vi.fn(),
    ...over,
  }
  render(<RoutinesQuietList {...props} />)
  return props
}

describe("routineNeed", () => {
  it("puts a waiting run first, then a proposal, turned off and a failed last run", () => {
    expect(routineNeed(routines[1], active)).toMatchObject({ kind: "waiting", runId: "run-wee-0001" })
    expect(routineNeed(routines[3], active)?.kind).toBe("proposed")
    expect(routineNeed(pipeline({ status: "disabled" }), [])?.kind).toBe("disabled")
    expect(routineNeed(routines[0], active)?.kind).toBe("failed")
    expect(routineNeed(routines[2], active)).toBeNull()
  })
})

describe("<RoutinesQuietList>", () => {
  it("a row whose triggers could not be read says so with Retry, not that it runs only by hand", () => {
    const retryTriggers = vi.fn()
    renderList({ routines: [pipeline({ slug: "solo", name: "Solo" })], runs: [], active: [], index: { ...EMPTY_PANEL_INDEX, retryTriggers } })
    fireEvent.click(screen.getByRole("button", { name: /^Solo/ }))
    expect(screen.getByRole("alert")).toHaveTextContent("Some could not be loaded.")
    expect(screen.queryByText("Only when someone presses Run")).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: "Retry" }))
    expect(retryTriggers).toHaveBeenCalledOnce()
  })

  it("says the summary once and groups the one list: Needs you, Running now", () => {
    renderList()
    expect(screen.getByTestId("routines-summary")).toHaveTextContent("4 routines · 3 need you · 1 running · next run")
    expect(screen.getByTestId("routines-summary")).toHaveTextContent("$32.70 of $80 in December")
    const needs = within(screen.getByRole("list", { name: "Needs you" }))
    expect(needs.getAllByRole("button").map((b) => b.textContent)).toEqual([
      expect.stringContaining("Issue triage"),
      expect.stringContaining("Weekly report"),
      expect.stringContaining("Invoice intake"),
    ])
    expect(within(screen.getByRole("list", { name: "Running now" })).getByRole("button", { name: /PR review/ })).toBeInTheDocument()
    expect(screen.queryByRole("list", { name: "Running on their own" })).not.toBeInTheDocument()
  })

  it("the Needs you filter keeps only that group; an empty filter says so", () => {
    renderList({ filter: "needs" })
    expect(screen.queryByRole("list", { name: "Running now" })).not.toBeInTheDocument()
    cleanup()
    renderList({ filter: "live", routines: [] })
    expect(screen.getByText("Nothing is running")).toBeInTheDocument()
  })

  it("opens the detail under the row, one at a time, with the problem and its one action", () => {
    const props = renderList()
    const triage = screen.getByRole("button", { name: /Issue triage/ })
    fireEvent.click(triage)
    expect(triage).toHaveAttribute("aria-expanded", "true")
    const detail = within(screen.getByTestId("routine-row-detail"))
    expect(detail.getByText("Labels new issues.")).toBeInTheDocument()
    expect(detail.getByTestId("routine-row-problem")).toHaveTextContent("Issue triage could not finish")
    expect(detail.getByRole("link", { name: "Fix credential" })).toHaveAttribute("href", "/credentials")
    fireEvent.click(detail.getAllByRole("button", { name: /Run #tri-/ })[0])
    expect(props.onOpenRun).toHaveBeenCalledWith("triage", "run-tri-0001")
    fireEvent.click(detail.getByRole("button", { name: "Open routine" }))
    expect(props.onOpenRoutine).toHaveBeenCalledWith("triage")
    fireEvent.click(detail.getByRole("button", { name: "Edit steps" }))
    expect(props.onOpenRoutine).toHaveBeenCalledWith("triage", "steps")
    // One row open at a time.
    fireEvent.click(screen.getByRole("button", { name: /Weekly report/ }))
    expect(triage).toHaveAttribute("aria-expanded", "false")
    fireEvent.click(within(screen.getByTestId("routine-row-detail")).getByRole("button", { name: "Approve" }))
    expect(props.onApprove).toHaveBeenCalledWith("run-wee-0001")
  })

  it("Approve is absent without the permission and disabled while the decision is in flight", async () => {
    renderList({ onApprove: undefined })
    fireEvent.click(screen.getByRole("button", { name: /Weekly report/ }))
    const detail = within(screen.getByTestId("routine-row-detail"))
    expect(detail.queryByRole("button", { name: "Approve" })).toBeNull()
    expect(detail.getByRole("button", { name: "Open run" })).toBeInTheDocument()
    cleanup()

    let resolve: (ok: boolean) => void = () => {}
    const onApprove = vi.fn(() => new Promise<boolean>((r) => (resolve = r)))
    renderList({ onApprove })
    fireEvent.click(screen.getByRole("button", { name: /Weekly report/ }))
    const open = within(screen.getByTestId("routine-row-detail"))
    fireEvent.click(open.getByRole("button", { name: "Approve" }))
    const busy = open.getByRole("button", { name: "Approving…" })
    expect(busy).toBeDisabled()
    fireEvent.click(busy)
    expect(onApprove).toHaveBeenCalledTimes(1)
    await act(async () => resolve(false))
    expect(open.getByRole("button", { name: "Approve" })).toBeEnabled()
  })

  it("a proposal's action is Review and approve; a quiet routine offers Run now", () => {
    const props = renderList({ routines: [...routines, pipeline({ slug: "calm", name: "Calm one" })] })
    fireEvent.click(screen.getByRole("button", { name: /Invoice intake/ }))
    fireEvent.click(screen.getByRole("button", { name: "Review and approve" }))
    expect(props.onOpenRoutine).toHaveBeenCalledWith("invoice")
    fireEvent.click(screen.getByRole("button", { name: /Calm one/ }))
    fireEvent.click(screen.getByRole("button", { name: "Run now" }))
    expect(props.onRunNow).toHaveBeenCalledWith("calm")
  })
})

describe("<RoutineRunsQuietList> and <RoutineDraftsQuietList>", () => {
  it("All runs: quiet rows, Open run under the row, no heading", () => {
    const onOpenRun = vi.fn()
    render(<RoutineRunsQuietList runs={runs} label="All runs" onOpenRun={onOpenRun} />)
    expect(screen.queryByRole("heading")).not.toBeInTheDocument()
    const row = screen.getAllByRole("button", { name: /P/ })[0]
    fireEvent.click(row)
    fireEvent.click(within(screen.getByTestId("run-row-detail")).getByRole("button", { name: "Open run" }))
    expect(onOpenRun).toHaveBeenCalledWith("triage", "run-tri-0001")
  })

  it("Drafts: one line, quiet rows, Open draft under the row", () => {
    const onOpen = vi.fn()
    render(<RoutineDraftsQuietList drafts={[{ slug: "weekly", revision: 3 } as never]} routines={routines} onOpenRoutine={onOpen} />)
    expect(screen.getByTestId("routines-summary")).toHaveTextContent("1 draft · not live")
    fireEvent.click(screen.getByRole("button", { name: /Weekly report/ }))
    fireEvent.click(screen.getByRole("button", { name: "Open draft" }))
    expect(onOpen).toHaveBeenCalledWith("weekly")
  })
})

describe("<RoutinesQuietList> select several and move", () => {
  const folders = { list: [{ id: "f_ops", name: "Ops daily" }, { id: "f_fin", name: "Finance" }], onMove: vi.fn(async () => null) }
  const bulk = () => ({ canTurnOff: true, onRunNow: vi.fn(), onTurnOff: vi.fn() })

  it("checkboxes select rows, shift-click selects a range, the bar acts on the selection, Esc clears", async () => {
    const b = bulk()
    renderList({ bulk: b, folders })
    expect(screen.queryByTestId("routines-selection-bar")).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Issue triage" }))
    const bar = within(screen.getByTestId("routines-selection-bar"))
    expect(bar.getByText("1 selected")).toBeInTheDocument()
    // Shift-click the third row: the range (triage, weekly, invoice) is selected.
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Invoice intake" }), { shiftKey: true })
    expect(bar.getByText("3 selected")).toBeInTheDocument()
    expect(screen.getByRole("checkbox", { name: "Select Weekly report" })).toBeChecked()
    // Selecting does not open the row.
    expect(screen.getByRole("button", { name: /Issue triage/ })).toHaveAttribute("aria-expanded", "false")
    fireEvent.click(bar.getByRole("button", { name: /Run now/ }))
    expect(b.onRunNow).toHaveBeenCalledWith(["triage", "weekly", "invoice"])
    await vi.waitFor(() => expect(screen.queryByTestId("routines-selection-bar")).not.toBeInTheDocument())
    fireEvent.click(screen.getByRole("checkbox", { name: "Select PR review" }))
    fireEvent.keyDown(window, { key: "Escape" })
    expect(screen.queryByTestId("routines-selection-bar")).not.toBeInTheDocument()
  })

  it("Turn off asks first; it is not offered without Owner or Admin", async () => {
    const b = bulk()
    renderList({ bulk: b, folders })
    fireEvent.click(screen.getByRole("checkbox", { name: "Select PR review" }))
    fireEvent.click(within(screen.getByTestId("routines-selection-bar")).getByRole("button", { name: /Turn off/ }))
    const dialog = await screen.findByRole("alertdialog")
    fireEvent.click(within(dialog).getByRole("button", { name: "Turn off" }))
    await vi.waitFor(() => expect(b.onTurnOff).toHaveBeenCalledWith(["pr"]))
    cleanup()
    renderList({ bulk: { ...bulk(), canTurnOff: false }, folders })
    fireEvent.click(screen.getByRole("checkbox", { name: "Select PR review" }))
    expect(within(screen.getByTestId("routines-selection-bar")).queryByRole("button", { name: /Turn off/ })).not.toBeInTheDocument()
  })

  it("Move to folder… moves the selection, and one routine from its row detail", async () => {
    const openMenu = (el: HTMLElement) => fireEvent.pointerDown(el, { button: 0, ctrlKey: false, pointerType: "mouse" })
    const user = { click: async (el: HTMLElement) => (el.getAttribute("aria-haspopup") === "menu" ? openMenu(el) : fireEvent.click(el)) }
    folders.onMove.mockClear()
    renderList({ bulk: bulk(), folders })
    await user.click(screen.getByRole("checkbox", { name: "Select PR review" }))
    await user.click(within(screen.getByTestId("routines-selection-bar")).getByRole("button", { name: /Move to folder/ }))
    await user.click(await screen.findByRole("menuitem", { name: "Ops daily" }))
    expect(folders.onMove).toHaveBeenCalledWith(["pr"], "f_ops")
    await user.click(screen.getByRole("button", { name: /Weekly report/ }))
    await user.click(within(screen.getByTestId("routine-row-detail")).getByRole("button", { name: /Move to folder/ }))
    await user.click(await screen.findByRole("menuitem", { name: "Finance" }))
    expect(folders.onMove).toHaveBeenCalledWith(["weekly"], "f_fin")
  })

  it("without bulk actions there are no checkboxes, and below Manager no Move", () => {
    renderList({ folders: { list: folders.list } })
    expect(screen.queryByRole("checkbox")).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole("button", { name: /Weekly report/ }))
    expect(screen.queryByRole("button", { name: /Move to folder/ })).not.toBeInTheDocument()
  })
})
