import { describe, it, expect, vi } from "vitest"
import { act, fireEvent, render, screen, within } from "@testing-library/react"

vi.mock("@/components/features/logs/egress-allowlist-action", () => ({
  EgressAllowlistAction: ({ entry }: { entry: { entry_type: string } }) =>
    entry.entry_type === "network.egress" ? <button type="button">Allow this host</button> : null,
}))
vi.mock("@/components/features/logs/chat-jump-link", () => ({ ChatJumpLink: () => null }))

import { TechnicalLog, TechnicalLogPanel, topValues, typeFilterOf, withTypeFilter, type TechnicalLogProps } from "../technical-log"
import type { JournalEntry } from "@/lib/types/journal"

const now = Date.now()
const entry = (id: string, over: Partial<JournalEntry> = {}): JournalEntry => ({
  id,
  workspace_id: "ws",
  ts: new Date(now - 60_000).toISOString(),
  entry_type: "llm.call",
  severity: "info",
  actor_type: "agent",
  summary: `summary ${id}`,
  agent_id: "a1",
  trace_id: "run-00001",
  payload: { model: "haiku" },
  ...over,
})

const ENTRIES = [
  entry("e1"),
  entry("e2", { entry_type: "network.egress", severity: "warn", summary: "blocked · example.org:443", trace_id: "run-00002" }),
  entry("e3", { entry_type: "run.failed", severity: "error", summary: "tool error", agent_id: "a2" }),
]

function props(over: Partial<TechnicalLogProps> = {}): TechnicalLogProps {
  return {
    entries: ENTRIES,
    loading: false,
    error: null,
    agents: [{ id: "a1", name: "Scout" }, { id: "a2", name: "Reviewer" }],
    window: { fromMs: now - 86_400_000, toMs: now },
    endsToday: true,
    onZoom: vi.fn(),
    zoomBack: null,
    severity: "all",
    onSeverity: vi.fn(),
    query: "",
    onQuery: vi.fn(),
    traceId: "",
    onTrace: vi.fn(),
    agentId: "",
    onAgent: vi.fn(),
    missionId: "",
    onClearMission: vi.fn(),
    live: true,
    onLive: vi.fn(),
    metricsHidden: true,
    onMetricsHidden: vi.fn(),
    onClearAll: vi.fn(),
    ...over,
  }
}

describe("technical log helpers", () => {
  it("reads and writes the type: token of the search", () => {
    expect(typeFilterOf("type:llm.call foo")).toBe("llm.call")
    expect(typeFilterOf("foo")).toBeNull()
    expect(withTypeFilter("foo type:x", "llm.call")).toBe("type:llm.call foo")
    expect(withTypeFilter("type:llm.call foo", null)).toBe("foo")
  })
  it("ranks the most frequent values", () => {
    expect(topValues(ENTRIES, (e) => e.agent_id, 5)).toEqual([["a1", 2], ["a2", 1]])
  })
})

describe("TechnicalLog", () => {
  it("draws one row per entry with time, type, summary and run; the strip counts them", () => {
    render(<TechnicalLog {...props()} />)
    const rows = screen.getAllByRole("button", { expanded: false })
    expect(rows.filter((r) => r.getAttribute("data-slot") === "technical-log-row")).toHaveLength(3)
    expect(screen.getByText("3 entries")).toBeTruthy()
    expect(screen.getByText("blocked · example.org:443")).toBeTruthy()
    expect(screen.getAllByText("#00001").length).toBe(2)
    expect(screen.getByTestId("technical-log-histogram")).toBeTruthy()
  })

  it("opens the raw entry under the row, one at a time, and pauses the live tail", () => {
    const p = props()
    render(<TechnicalLog {...p} />)
    const rows = () => document.querySelectorAll<HTMLButtonElement>("[data-slot=technical-log-row]")
    fireEvent.click(rows()[0])
    expect(rows()[0].getAttribute("aria-expanded")).toBe("true")
    const detail = screen.getByTestId("technical-log-detail")
    expect(detail.textContent).toContain('"model": "haiku"')
    // The detail sits right under its row.
    expect(rows()[0].nextElementSibling).toBe(detail)
    expect(p.onLive).toHaveBeenCalledWith(false)

    fireEvent.click(rows()[1])
    expect(screen.getAllByTestId("technical-log-detail")).toHaveLength(1)
    expect(within(screen.getByTestId("technical-log-detail")).getByRole("button", { name: "Allow this host" })).toBeTruthy()
  })

  it("closing the row resumes Live if opening it paused it; Live can be switched while a row is open", () => {
    const onLive = vi.fn()
    const { rerender } = render(<TechnicalLog {...props({ onLive })} />)
    const rows = () => document.querySelectorAll<HTMLButtonElement>("[data-slot=technical-log-row]")
    fireEvent.click(rows()[0])
    expect(onLive).toHaveBeenLastCalledWith(false)
    expect(rows()[0].getAttribute("aria-controls")).toBe(screen.getByTestId("technical-log-detail").id)
    rerender(<TechnicalLog {...props({ onLive, live: false })} />)
    fireEvent.click(rows()[0])
    expect(onLive).toHaveBeenLastCalledWith(true)

    // Paused by hand first: closing a row leaves it paused.
    onLive.mockClear()
    fireEvent.click(rows()[1])
    fireEvent.click(rows()[1])
    expect(onLive).not.toHaveBeenCalled()

    // A row open, Live turned on by hand stays on.
    fireEvent.click(rows()[2])
    rerender(<TechnicalLog {...props({ onLive, live: true })} />)
    expect(onLive).not.toHaveBeenCalled()
  })

  it("the search keeps letters typed while the URL catches up with an earlier pause", () => {
    vi.useFakeTimers()
    try {
      const onQuery = vi.fn()
      const { rerender } = render(<TechnicalLog {...props({ onQuery })} />)
      const box = screen.getByRole("searchbox", { name: "Search entries" }) as HTMLInputElement
      fireEvent.change(box, { target: { value: "ab" } })
      act(() => vi.advanceTimersByTime(400))
      expect(onQuery).toHaveBeenLastCalledWith("ab")
      fireEvent.change(box, { target: { value: "abc" } })
      // The URL lands with what was sent before the last letter.
      rerender(<TechnicalLog {...props({ onQuery, query: "ab" })} />)
      expect(box.value).toBe("abc")
      // A change from elsewhere (a chip, Back) still replaces the draft.
      rerender(<TechnicalLog {...props({ onQuery, query: "type:llm.call" })} />)
      expect(box.value).toBe("type:llm.call")
    } finally {
      vi.useRealTimers()
    }
  })

  it("a /regex/ search narrows the list", () => {
    render(<TechnicalLog {...props({ query: "/^blocked/" })} />)
    expect(document.querySelectorAll("[data-slot=technical-log-row]")).toHaveLength(1)
    expect(screen.getByText("blocked · example.org:443")).toBeTruthy()
  })

  it("does not filter again in the browser what the server already filtered by its tokens", () => {
    // agent:scout is bound on the server (by slug); the rows it returns carry agent ids, not the slug.
    render(<TechnicalLog {...props({ query: "agent:scout" })} />)
    expect(document.querySelectorAll("[data-slot=technical-log-row]")).toHaveLength(3)
  })

  it("the detail's actions narrow to the run and to the same entries", () => {
    const p = props()
    render(<TechnicalLog {...p} />)
    fireEvent.click(document.querySelectorAll("[data-slot=technical-log-row]")[0])
    const detail = screen.getByTestId("technical-log-detail")
    fireEvent.click(within(detail).getByRole("button", { name: "Only this run" }))
    expect(p.onTrace).toHaveBeenCalledWith("run-00001")
    fireEvent.click(within(detail).getByRole("button", { name: "Same entries" }))
    expect(p.onQuery).toHaveBeenCalledWith("type:llm.call")
  })

  it("shows the active filters as chips that clear them", () => {
    const p = props({ traceId: "run-00001", query: "type:llm.call" })
    render(<TechnicalLog {...p} />)
    const chips = screen.getByLabelText("Active filters")
    fireEvent.click(within(chips).getByRole("button", { name: "Clear Run #00001" }))
    expect(p.onTrace).toHaveBeenCalledWith("")
    fireEvent.click(within(chips).getByRole("button", { name: "Clear llm.call" }))
    expect(p.onQuery).toHaveBeenCalledWith("")
  })

  it("shows a group hidden by a link or saved view as a chip that shows it again", () => {
    const onShowGroup = vi.fn()
    render(<TechnicalLog {...props({ hiddenGroups: ["container", "network"], onShowGroup })} />)
    const chips = screen.getByLabelText("Active filters")
    expect(within(chips).getByText("Hiding container")).toBeInTheDocument()
    fireEvent.click(within(chips).getByRole("button", { name: "Clear Hiding network" }))
    expect(onShowGroup).toHaveBeenCalledWith("network")
  })

  it("narrows by free text on the client and offers to clear when nothing matches", () => {
    const p = props({ query: "nothing-matches-this" })
    render(<TechnicalLog {...p} />)
    expect(document.querySelectorAll("[data-slot=technical-log-row]")).toHaveLength(0)
    expect(screen.getByText("0 entries")).toBeTruthy()
  })

  it("says when the log could not be loaded", () => {
    render(<TechnicalLog {...props({ entries: [], error: "boom" })} />)
    expect(screen.getByText("Could not load the technical log")).toBeTruthy()
  })

  it("severity buttons and Back to after a zoom", () => {
    const back = vi.fn()
    const p = props({ zoomBack: { label: "last 24 hours", onClick: back } })
    render(<TechnicalLog {...p} />)
    fireEvent.click(within(screen.getByRole("group", { name: "Severity" })).getByRole("button", { name: "Errors" }))
    expect(p.onSeverity).toHaveBeenCalledWith("error")
    fireEvent.click(screen.getByRole("button", { name: /Back to last 24 hours/ }))
    expect(back).toHaveBeenCalled()
  })
})

describe("TechnicalLogPanel", () => {
  it("lists severity, agents, types and runs as filters with neutral icons", () => {
    const onAgent = vi.fn()
    const onQuery = vi.fn()
    const onTrace = vi.fn()
    render(
      <TechnicalLogPanel
        entries={ENTRIES}
        agents={[{ id: "a1", name: "Scout" }, { id: "a2", name: "Reviewer" }]}
        severity="all"
        onSeverity={vi.fn()}
        agentId=""
        onAgent={onAgent}
        traceId=""
        onTrace={onTrace}
        query=""
        onQuery={onQuery}
      />,
    )
    for (const name of ["Severity", "Agent", "Type", "Run"]) expect(screen.getByRole("list", { name })).toBeTruthy()
    fireEvent.click(within(screen.getByRole("list", { name: "Agent" })).getByText("Scout"))
    expect(onAgent).toHaveBeenCalledWith("a1")
    fireEvent.click(within(screen.getByRole("list", { name: "Type" })).getByText("run.failed"))
    expect(onQuery).toHaveBeenCalledWith("type:run.failed")
    fireEvent.click(within(screen.getByRole("list", { name: "Run" })).getByText("#00002"))
    expect(onTrace).toHaveBeenCalledWith("run-00002")
    // Rule 5: panel icons in the text colour.
    for (const svg of screen.getByRole("list", { name: "Type" }).querySelectorAll("svg")) {
      expect(svg.getAttribute("class")).toContain("text-muted-foreground")
    }
  })
})
