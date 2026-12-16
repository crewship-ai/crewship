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
  it("is one level: ‹ Issues, the status glyph, id and status; the path ends at this issue", () => {
    const navigate = setup()
    expect(screen.getByRole("heading", { name: "OPS-4" })).toBeInTheDocument()
    expect(screen.getByText("In Progress")).toBeInTheDocument()
    const path = screen.getByRole("group", { name: "Path" })
    const rows = within(path).getAllByRole("button")
    expect(rows.map((r) => r.textContent)).toEqual(["All issues"])
    // The issue you are on is marked current, not a button that does nothing.
    const here = path.querySelector("[aria-current=page]")!
    expect(here.tagName).not.toBe("BUTTON")
    expect(here).toHaveTextContent("Fetch weather")
    fireEvent.click(screen.getByRole("button", { name: "Back to Issues" }))
    expect(navigate).toHaveBeenLastCalledWith("/issues")
    fireEvent.click(rows[0])
    expect(navigate).toHaveBeenLastCalledWith("/issues")
  })

  it("says nothing it has nothing for: no empty Sub-issues, relations, Also in or Move sections", () => {
    setup()
    for (const g of ["Sub-issues", "Blocked by", "Blocks", "Related", "Move"]) expect(screen.queryByRole("group", { name: g })).toBeNull()
  })

  it("a sub-issue's path goes project › parent › issue; siblings are capped at six and counted", () => {
    const siblings = Array.from({ length: 8 }, (_, k) => issue(`x${k}`, `OPS-${10 + k}`, `Other ${k}`, "TODO"))
    const navigate = setup({
      project: PROJECT,
      parent: issue("i1", "OPS-1", "Parent work", "IN_PROGRESS"),
      siblings,
      prev: issue("i3", "OPS-3", "Third", "TODO"),
    })
    const path = screen.getByRole("group", { name: "Path" })
    expect(within(path).getAllByRole("button").map((r) => r.textContent)).toEqual(["Launch v2", "Parent work1"])
    expect(path.querySelector("[aria-current=page]")).toHaveTextContent("Fetch weather")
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
