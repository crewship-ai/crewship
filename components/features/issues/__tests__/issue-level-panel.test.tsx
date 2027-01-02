import { describe, it, expect, vi } from "vitest"
import { render, screen, within, fireEvent } from "@testing-library/react"

import { IssueLevelPanel } from "../issue-level-panel"
import type { Mission, Project } from "@/lib/types/mission"

const issue = (id: string, identifier: string, title: string, status: string, extra: Partial<Mission> = {}) =>
  ({ id, identifier, title, status, ...extra }) as unknown as Mission
const PROJECT = { id: "p1", name: "Launch v2" } as unknown as Project

function setup(over: Partial<React.ComponentProps<typeof IssueLevelPanel>> = {}) {
  const navigate = vi.fn()
  render(
    <IssueLevelPanel
      issue={issue("i4", "OPS-4", "Fetch weather", "IN_PROGRESS")}
      identifier="OPS-4"
      subIssues={[]}
      relations={[]}
      siblings={[]}
      listHref="/issues"
      navigate={navigate}
      issueHref={(id) => `/issues/${id}`}
      {...over}
    />,
  )
  return navigate
}

describe("IssueLevelPanel (Harbor 4 round 79)", () => {
  it("is one level: ‹ Issues, the status glyph and the issue's title; the path lists only its ancestors", () => {
    const navigate = setup()
    // Round 83: the header names the place by its name, never its code, and no status word.
    const heading = screen.getByRole("heading", { level: 2, name: "Fetch weather" })
    expect(heading).toHaveAttribute("title", "Fetch weather")
    expect(heading.className).not.toMatch(/font-mono/)
    expect(screen.queryByText("OPS-4")).toBeNull()
    expect(screen.queryByText("In Progress")).toBeNull()
    const path = screen.getByRole("group", { name: "Path" })
    const rows = within(path).getAllByRole("button")
    expect(rows.map((r) => r.textContent)).toEqual(["All issues"])
    // The issue itself is the header, not a row of its own path.
    expect(path.querySelector("[aria-current=page]")).toBeNull()
    expect(within(path).queryByText("Fetch weather")).toBeNull()
    fireEvent.click(screen.getByRole("button", { name: "Back to Issues" }))
    expect(navigate).toHaveBeenLastCalledWith("/issues")
    fireEvent.click(rows[0])
    expect(navigate).toHaveBeenLastCalledWith("/issues")
  })

  it("names the issue by its id only while the title has not loaded", () => {
    setup({ issue: null })
    expect(screen.getByRole("heading", { level: 2, name: "OPS-4" })).toBeInTheDocument()
  })

  it("says nothing it has nothing for: no empty Sub-issues, relations, Also in or Move sections", () => {
    setup()
    for (const g of ["Sub-issues", "Blocked by", "Blocks", "Related", "Move"]) expect(screen.queryByRole("group", { name: g })).toBeNull()
  })

  it("a sub-issue's path goes project › parent; siblings are capped at six and counted", () => {
    const siblings = Array.from({ length: 8 }, (_, k) => issue(`x${k}`, `OPS-${10 + k}`, `Other ${k}`, "TODO"))
    const navigate = setup({
      project: PROJECT,
      parent: issue("i1", "OPS-1", "Parent work", "IN_PROGRESS"),
      siblings,
      prev: issue("i3", "OPS-3", "Third", "TODO"),
    })
    const path = screen.getByRole("group", { name: "Path" })
    expect(within(path).getAllByRole("button").map((r) => r.textContent)).toEqual(["Launch v2", "Parent work1"])
    expect(path.querySelector("[aria-current=page]")).toBeNull()
    fireEvent.click(within(path).getByText("Parent work"))
    expect(navigate).toHaveBeenLastCalledWith("/issues/OPS-1")
    expect(within(screen.getByRole("group", { name: "Also in Launch v2" })).getAllByRole("button")).toHaveLength(6)
    expect(screen.getByText("8")).toBeInTheDocument()
    expect(screen.getByRole("button", { name: "Previous issue: Third" })).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: /Next issue/ })).toBeNull()
  })

  it("keeps the panel neutral: no coloured project tile", () => {
    setup({ project: PROJECT })
    const path = screen.getByRole("group", { name: "Path" })
    expect(path.querySelector("[style*='--pc'], [style*='background']")).toBeNull()
  })
})
