import { useState } from "react"
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { describe, expect, it, vi } from "vitest"
import type { CalendarItem } from "@/lib/calendar/model"
import { CalendarAgenda, CalendarLanes, CalendarMonth, CalendarWeek } from "../calendar-views"
import { at, entry, items } from "./fixtures"

const NOW = new Date(2026, 9, 15, 8, 16) // Thu 15 Oct 2026, 08:16
const MONDAY = new Date(2026, 9, 12)

describe("calendar-week", () => {
  const week = items([
    entry({ id: "a", at: at(2026, 10, 15, 8), slug: "scan" }),
    entry({ id: "b", at: at(2026, 10, 15, 2), slug: "triage", kind: "run", status: "failed" }),
    entry({ id: "c", at: at(2026, 10, 16, 14), slug: "scan", kind: "pending" }),
    ...Array.from({ length: 5 }, (_, i) => entry({ id: `d${i}`, at: at(2026, 10, 17, 9, 0), slug: "triage" })),
    entry({ id: "h", at: at(2026, 10, 14, 7, 30), slug: "scan" }),
  ])

  it("has a row for each time that has an item (07:30, not 07:00), caps a cell and plans from an empty slot", () => {
    const onOpenDay = vi.fn()
    const onPlan = vi.fn()
    render(<CalendarWeek items={week} from={MONDAY} selectedId={null} onPick={vi.fn()} onOpenDay={onOpenDay} onPlan={onPlan} now={NOW} />)
    const grid = screen.getByRole("grid", { name: "Week" })
    expect([...grid.querySelectorAll("[data-hour-label]")].map((n) => n.textContent)).toEqual(["02:00", "07:30", "08:00", "09:00", "14:00"])
    // No date-only items yet: no All day row.
    expect(within(grid).queryByText("All day")).toBeNull()
    const busy = screen.getByTestId("week-cell-2026-10-17-09:00")
    expect(within(busy).getAllByRole("button", { pressed: false })).toHaveLength(3)
    fireEvent.click(within(busy).getByRole("button", { name: "+2" }))
    expect(onOpenDay).toHaveBeenCalledWith("2026-10-17")
    fireEvent.click(screen.getByRole("button", { name: "Schedule a start on Fri 16 Oct at 14:00" }))
    expect(onPlan).toHaveBeenCalledWith(new Date(2026, 9, 16, 14, 0))
    fireEvent.click(screen.getByRole("button", { name: "Schedule a start on Wed 14 Oct at 07:30" }))
    expect(onPlan).toHaveBeenCalledWith(new Date(2026, 9, 14, 7, 30))
  })

  it("draws the now line only in the current week", () => {
    const { rerender } = render(<CalendarWeek items={week} from={MONDAY} selectedId={null} onPick={vi.fn()} onOpenDay={vi.fn()} now={NOW} />)
    expect(screen.getByTestId("week-now")).toHaveTextContent("08:16")
    rerender(<CalendarWeek items={week} from={new Date(2026, 9, 19)} selectedId={null} onPick={vi.fn()} onOpenDay={vi.fn()} now={NOW} />)
    expect(screen.queryByTestId("week-now")).toBeNull()
  })

  it("names an item's state with an icon label, not colour alone, and picks it", () => {
    const onPick = vi.fn()
    render(<CalendarWeek items={week} from={MONDAY} selectedId={null} onPick={onPick} onOpenDay={vi.fn()} now={NOW} />)
    const failed = screen.getByTestId("week-cell-2026-10-15-02:00")
    expect(within(failed).getByRole("img", { name: "Could not finish" })).toBeInTheDocument()
    fireEvent.click(within(failed).getByRole("button", { name: /Nightly triage/ }))
    expect(onPick).toHaveBeenCalledWith("run:b")
  })
})

describe("calendar-agenda", () => {
  const list = items([
    entry({ id: "a", at: at(2026, 10, 15, 8), slug: "scan" }),
    entry({ id: "b", at: at(2026, 10, 15, 7), slug: "triage", kind: "run", status: "completed" }),
    entry({ id: "c", at: at(2026, 10, 20, 8), slug: "triage" }),
    ...Array.from({ length: 4 }, (_, i) => entry({ id: `e${i}`, at: at(2026, 10, 16, 9 + i), slug: "triage" })),
  ])

  it("groups by day, sorts by time, marks Mine only in Workspace scope", () => {
    const { rerender } = render(<CalendarAgenda items={list} scope="workspace" selectedId={null} onPick={vi.fn()} now={NOW} />)
    const sections = screen.getAllByRole("region")
    expect(sections.map((s) => s.getAttribute("aria-label"))).toEqual(["Today", "Tomorrow", "Tue 20 Oct"])
    const today = within(sections[0]).getAllByRole("button")
    expect(today.map((b) => b.textContent)).toEqual([expect.stringMatching(/07:00.*Nightly triage/), expect.stringMatching(/^08:00.*Weekly scan.*Mine$/)])
    // Four planned starts of one routine in a day fold into one row.
    expect(within(sections[1]).getByRole("button")).toHaveTextContent("×4")
    expect(within(sections[1]).getByRole("button")).toHaveTextContent("09:00–12:00")
    rerender(<CalendarAgenda items={list.filter((i) => i.mine)} scope="mine" selectedId={null} onPick={vi.fn()} now={NOW} />)
    expect(screen.queryByText("Mine")).toBeNull()
  })
})

describe("calendar-month", () => {
  it("caps 3 items per day with +N more and a risk dot", () => {
    const onOpenDay = vi.fn()
    const list = items([
      ...Array.from({ length: 5 }, (_, i) => entry({ id: `p${i}`, at: at(2026, 10, 15, 10 + i), slug: "scan" })),
      entry({ id: "f", at: at(2026, 10, 15, 7), slug: "triage", kind: "run", status: "failed" }),
      entry({ id: "n", at: at(2026, 10, 2, 7), slug: "triage" }),
    ])
    render(<CalendarMonth items={list} anchor={new Date(2026, 9, 1)} selectedId={null} onPick={vi.fn()} onOpenDay={onOpenDay} now={NOW} />)
    expect(screen.getAllByRole("gridcell")).toHaveLength(35)
    const day = screen.getByTestId("month-day-2026-10-15")
    expect(within(day).getAllByRole("button", { pressed: false })).toHaveLength(3)
    expect(within(day).getByRole("img", { name: "Something could not finish" })).toBeInTheDocument()
    fireEvent.click(within(day).getByRole("button", { name: "+3 more" }))
    expect(onOpenDay).toHaveBeenCalledWith("2026-10-15")
    expect(within(screen.getByTestId("month-day-2026-10-02")).queryByRole("img", { name: "Something could not finish" })).toBeNull()
  })
})

describe("calendar-lanes (Agents view)", () => {
  const scout = { id: "ag-scout", slug: "scout", name: "Scout" }
  const lanes = items([
    entry({ id: "a", at: at(2026, 10, 15, 8), slug: "scan", agents: [scout] }),
    entry({ id: "b", at: at(2026, 10, 16, 9), slug: "triage" }),
  ])

  it("draws one row per agent and a No agent row at the bottom", () => {
    const onPick = vi.fn()
    render(<CalendarLanes items={lanes} from={MONDAY} selectedId={null} onPick={onPick} now={NOW} />)
    const grid = screen.getByRole("grid", { name: "Agents" })
    const rows = within(grid).getAllByRole("row")
    expect(rows[1]).toHaveTextContent("Scout")
    expect(rows[rows.length - 1]).toHaveTextContent("No agent")
    fireEvent.click(within(rows[1]).getByRole("button", { name: /Weekly scan/ }))
    expect(onPick).toHaveBeenCalledWith("planned:a")
    expect(within(rows[rows.length - 1]).getByRole("button", { name: /Nightly triage/ })).toBeInTheDocument()
  })
})

describe("calendar items open in place (Harbor 4)", () => {
  const list = items([
    entry({ id: "a", at: at(2026, 10, 15, 8), slug: "scan" }),
    entry({ id: "b", at: at(2026, 10, 15, 9), slug: "triage", kind: "run", status: "failed" }),
    ...Array.from({ length: 4 }, (_, i) => entry({ id: `x${i}`, at: at(2026, 10, 17, 9, 0), slug: "triage" })),
  ])
  const detail = (i: CalendarItem) => <p data-testid="detail">Detail of {i.title}</p>

  function Picker({ view }: { view: "week" | "agenda" | "month" }) {
    const [id, setId] = useState<string | null>(null)
    if (view === "agenda") return <CalendarAgenda items={list} scope="mine" selectedId={id} onPick={setId} detail={detail} now={NOW} />
    if (view === "month")
      return <CalendarMonth items={list} anchor={new Date(2026, 9, 1)} selectedId={id} onPick={setId} onOpenDay={vi.fn()} detail={detail} now={NOW} />
    return <CalendarWeek items={list} from={MONDAY} selectedId={id} onPick={setId} onOpenDay={vi.fn()} detail={detail} now={NOW} />
  }

  it("agenda: the detail opens under the row, one at a time, and a second click closes it", () => {
    render(<Picker view="agenda" />)
    const today = screen.getByRole("region", { name: "Today" })
    const rows = within(today).getAllByRole("button")
    fireEvent.click(rows[0])
    expect(rows[0]).toHaveAttribute("aria-expanded", "true")
    expect(within(today).getByTestId("detail")).toHaveTextContent("Detail of Weekly scan")
    fireEvent.click(rows[1])
    expect(within(today).getAllByTestId("detail")).toHaveLength(1)
    expect(within(today).getByTestId("detail")).toHaveTextContent("Detail of Nightly triage")
    // The dot is the state, said in words for a screen reader; nothing else is coloured.
    expect(rows[1]).toHaveTextContent("Problem:")
    fireEvent.click(rows[1])
    expect(within(today).queryByTestId("detail")).toBeNull()
  })

  it("week: a chip opens its detail in a popover on the chip, not a side peek; Escape closes it", async () => {
    render(<Picker view="week" />)
    const chip = screen.getAllByRole("button", { name: /Weekly scan/ })[0]
    fireEvent.click(chip)
    const pop = screen.getByTestId("calendar-item-popover")
    expect(pop).toHaveTextContent("Detail of Weekly scan")
    expect(chip).toHaveAttribute("aria-pressed", "true")
    fireEvent.keyDown(pop, { key: "Escape" })
    expect(screen.queryByTestId("calendar-item-popover")).toBeNull()
    // Focus goes back to the chip, not to the page body.
    await waitFor(() => expect(chip).toHaveFocus())
  })

  it("week chips are neutral: no layer colour, only the state icon carries colour", () => {
    render(<Picker view="week" />)
    for (const chip of screen.getAllByRole("button", { pressed: false }).filter((b) => b.hasAttribute("data-calendar-item"))) {
      expect(chip.className).not.toMatch(/purple|violet/)
    }
  })

  it("month: a picked item beyond the cap still gets a chip to open on", () => {
    function Picked() {
      const [id, setId] = useState<string | null>("planned:x3")
      return <CalendarMonth items={list} anchor={new Date(2026, 9, 1)} selectedId={id} onPick={setId} onOpenDay={vi.fn()} detail={detail} now={NOW} />
    }
    render(<Picked />)
    expect(screen.getByTestId("calendar-item-popover")).toHaveTextContent("Detail of Nightly triage")
  })
})
