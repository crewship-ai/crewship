import { setPublicOrigin } from "@/lib/public-address"
import * as React from "react"
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, describe, expect, it, vi } from "vitest"

import type { ChainSummary } from "@/hooks/use-chains"
import { EventHistogram } from "@/components/layout/event-histogram"
import { SecondaryPanelContext } from "@/components/layout/secondary-panel"
import { EMPTY_FILTERS, workFromChain, type ChangeItem, type FeedGroup, type FeedItem } from "@/lib/activity-feed"
import type { JournalEntry } from "@/lib/types/journal"

vi.mock("@/lib/api-fetch", () => ({ apiFetch: vi.fn(async () => new Response("{}")) }))

import { ActivityPanel } from "../activity-panel"
import { ActivityQuietList, workReason, type QuietDetailActions } from "../activity-quiet-list"

const NOW = Date.parse("2026-12-15T12:00:00Z")
const iso = (minAgo: number) => new Date(NOW - minAgo * 60_000).toISOString()

const chain = (origin: string, over: Partial<ChainSummary> = {}): ChainSummary => ({
  origin,
  started_by_kind: "schedule",
  started_by: "nightly",
  runs: 1,
  max_chain_depth: 0,
  failed_runs: 0,
  failed: false,
  first_activity: iso(30),
  last_activity: iso(29),
  duration_ms: 42_000,
  issue_count: 0,
  agent_count: 1,
  agents: [{ id: "a1", name: "Scout", assignments: 1 }],
  routine_slug: "triage",
  ...over,
})

const routineName = (slug: string) => (slug === "triage" ? "Nightly triage" : undefined)
const bad = workFromChain(chain("run_bad", { failed: true, failed_runs: 1 }), { routineName })
const live = workFromChain(chain("run_live", { running_runs: 1 }), { routineName })
const entry: JournalEntry = {
  id: "e1",
  workspace_id: "ws",
  ts: iso(45),
  entry_type: "mission.status_change",
  severity: "info",
  actor_type: "user",
  summary: "CRW-1 moved to In review",
  mission_id: "m1",
  payload: { from: "In progress", to: "In review" },
}
const change: ChangeItem = { type: "change", id: "e1", ts: NOW - 45 * 60_000, kind: "issue", object: "CRW-1 Fix flaky login", action: "Status changed", who: "Jana", diff: "In progress → In review", missionId: "m1", entry }

const groups: FeedGroup[] = [
  { key: "now", label: "Active now", items: [live] },
  { key: "d0", label: "Today", items: [bad, change] },
]

function actions(over: Partial<QuietDetailActions> = {}): QuietDetailActions {
  return {
    workspaceId: "ws",
    role: "ADMIN",
    now: NOW,
    routineName,
    onOpenFull: vi.fn(),
    onShowRoutine: vi.fn(),
    onShowIssue: vi.fn(),
    onOpenRecord: vi.fn(),
    onChanged: vi.fn(),
    ...over,
  }
}

function Harness({ a }: { a: QuietDetailActions }) {
  const [open, setOpen] = React.useState<string | null>(null)
  return <ActivityQuietList groups={groups} openId={open} onToggle={(x: FeedItem) => setOpen((c) => (c === x.id ? null : x.id))} actions={a} />
}

afterEach(cleanup)

describe("ActivityQuietList (Harbor 4 v76)", () => {
  it("draws one quiet row per item: state dot, title, reason, who, time; grouped", () => {
    render(<Harness a={actions()} />)
    const list = screen.getByRole("group", { name: "Activity" })
    expect(within(list).getByText("Active now")).toBeVisible()
    expect(within(list).getByText("Today")).toBeVisible()
    // Each heading names its own list; no heading sits between list items.
    expect(within(list).getByRole("list", { name: "Active now · 1" })).toBeInTheDocument()
    expect(within(list).getByRole("list", { name: "Today · 2" })).toBeInTheDocument()
    const rows = within(list).getAllByRole("listitem")
    expect(rows).toHaveLength(3)
    // The state is a dot plus words for screen readers, not a coloured icon tile.
    expect(within(rows[1]).getByText("Problem:", { exact: false })).toHaveClass("sr-only")
    expect(rows[1]).toHaveTextContent("could not finish")
    expect(rows[2]).toHaveTextContent("CRW-1 Fix flaky login")
    expect(rows[2]).toHaveTextContent("Issues · Status changed")
    expect(document.querySelector("[data-slot=peek]")).toBeNull()
  })

  it("opens the detail under the row, one at a time, with the main action in it", () => {
    const a = actions()
    render(<Harness a={a} />)
    const runRow = screen.getAllByRole("button", { expanded: false })[1]
    fireEvent.click(runRow)
    expect(runRow).toHaveAttribute("aria-expanded", "true")
    const detail = screen.getByTestId("activity-row-detail")
    // The detail sits inside the row's own list item, right under it.
    expect(runRow.closest("[role=listitem]")).toContainElement(detail)
    expect(detail).toHaveTextContent("Could not finish")
    fireEvent.click(within(detail).getByRole("button", { name: "Open run" }))
    expect(a.onOpenFull).toHaveBeenCalledWith(expect.objectContaining({ id: "run_bad" }))
    // Admins can run a finished routine run again from the detail.
    expect(within(detail).getByRole("button", { name: "Run again" })).toBeVisible()

    // Opening the change closes the run.
    fireEvent.click(screen.getByRole("button", { name: /CRW-1 Fix flaky login/ }))
    expect(screen.getAllByTestId("activity-row-detail")).toHaveLength(1)
    const changeDetail = screen.getByTestId("activity-row-detail")
    expect(changeDetail).toHaveTextContent("What changed")
    expect(changeDetail).toHaveTextContent("In review")
    fireEvent.click(within(changeDetail).getByRole("button", { name: "Open full record" }))
    expect(a.onOpenRecord).toHaveBeenCalledWith(change)
  })

  it("a manager's Run again starts the run with the same input and opens the new run", async () => {
    const { apiFetch } = await import("@/lib/api-fetch")
    vi.mocked(apiFetch).mockResolvedValueOnce(new Response(JSON.stringify({ run_id: "run_new" })))
    const a = actions({ role: "MANAGER", onOpenRun: vi.fn() })
    render(<Harness a={a} />)
    fireEvent.click(screen.getAllByRole("button", { expanded: false })[1])
    fireEvent.click(within(screen.getByTestId("activity-row-detail")).getByRole("button", { name: "Run again" }))
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Run again" }))
    await waitFor(() => expect(a.onOpenRun).toHaveBeenCalledWith("run_new"))
    expect(vi.mocked(apiFetch).mock.calls.some(([u, o]) => String(u).endsWith("/pipelines/runs/run_bad/replay") && o?.method === "POST")).toBe(true)
  })

  it("a viewer gets no Stop or Run again", () => {
    render(<Harness a={actions({ role: "VIEWER" })} />)
    fireEvent.click(screen.getAllByRole("button", { expanded: false })[0])
    const detail = screen.getByTestId("activity-row-detail")
    expect(within(detail).queryByRole("button", { name: "Stop" })).toBeNull()
    expect(within(detail).queryByRole("button", { name: "Run again" })).toBeNull()
  })

  it("names the reason in words: waits for a person, could not finish", () => {
    expect(workReason(bad).text).toMatch(/could not finish$/)
    expect(workReason(bad).tone).toBe("bad")
    expect(workReason(live).tone).toBeUndefined()
  })
})

describe("EventHistogram", () => {
  it("marks the share of a bar that could not finish and picks a bar on click", () => {
    const onSelect = vi.fn()
    const from = NOW - 24 * 3_600_000
    render(
      <EventHistogram
        times={[NOW - 1000, NOW - 2000, NOW - 3000]}
        marks={[NOW - 1000]}
        markLabel="could not finish"
        noun="item"
        window={{ fromMs: from, toMs: NOW }}
        endsToday
        selected={null}
        onSelect={onSelect}
      />,
    )
    const bars = document.querySelectorAll("[data-bar]")
    expect(bars).toHaveLength(24)
    const last = bars[23] as HTMLElement
    expect(last).toHaveAttribute("title", "3 items · 1 could not finish")
    expect(last.querySelector("[data-mark]")).toHaveStyle({ height: "33%" })
    // Keyboard: End, Enter picks the last bar.
    const strip = screen.getByRole("application")
    fireEvent.keyDown(strip, { key: "End" })
    fireEvent.keyDown(strip, { key: "Enter" })
    expect(onSelect).toHaveBeenCalledWith(expect.objectContaining({ toMs: NOW }))
  })
})

describe("ActivityPanel What section", () => {
  it("lists the kinds with their counts and narrows the list to one", () => {
    const onFilters = vi.fn()
    render(
      <SecondaryPanelContext.Provider value={{ toggle: null, claim: () => () => {} }}>
        <ActivityPanel
          filters={EMPTY_FILTERS}
          onFilters={onFilters}
          viewCounts={{ all: 4, need: 0, live: 1, failed: 1 }}
          routines={[]}
          agents={[]}
          crews={[]}
          sources={[]}
          whatCounts={{ work: 3, changes: 1, issue: 1 }}
        />
      </SecondaryPanelContext.Provider>,
    )
    const what = screen.getByRole("list", { name: "What" })
    expect(within(what).getByText("Runs and agent work").closest("[role=button],button,li")).toHaveTextContent("3")
    fireEvent.click(within(what).getByText("Issues"))
    expect(onFilters).toHaveBeenCalledWith(expect.objectContaining({ what: "issue", status: null }))
  })
})

it("Copy link of a run and of a change starts with the server's public address", async () => {
  const writeText = vi.fn().mockResolvedValue(undefined)
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText } })
  setPublicOrigin("https://crew.example.com")
  try {
    render(<Harness a={actions()} />)
    const rows = screen.getAllByRole("listitem")
    fireEvent.click(within(rows[1]).getAllByRole("button")[0])
    fireEvent.click(await screen.findByRole("button", { name: "Copy link" }))
    await waitFor(() => expect(writeText).toHaveBeenLastCalledWith("https://crew.example.com/activity?run=run_bad"))
    fireEvent.click(within(rows[2]).getAllByRole("button")[0])
    fireEvent.click(await within(rows[2]).findByRole("button", { name: "Copy link" }))
    await waitFor(() => expect(writeText).toHaveBeenLastCalledWith("https://crew.example.com/activity?entry=e1"))
  } finally { setPublicOrigin("") }
})
