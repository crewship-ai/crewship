import { fireEvent, render, screen } from "@testing-library/react"
import { Inbox } from "lucide-react"
import { describe, expect, it, vi } from "vitest"

import { PanelLevelHeader, PanelShortList } from "../panel-level"
import { QuietList, QuietRow, useQuietOpen } from "../quiet-row"

describe("PanelLevelHeader (Harbor 4, rule 3)", () => {
  it("draws the way back and the level's title in one row", () => {
    const onBack = vi.fn()
    render(<PanelLevelHeader parent="Inbox" onBack={onBack} icon={Inbox} title="To handle" count={16} />)
    fireEvent.click(screen.getByRole("button", { name: "Back to Inbox" }))
    expect(onBack).toHaveBeenCalledOnce()
    expect(screen.getByRole("heading", { name: "To handle" })).toBeInTheDocument()
    expect(screen.getByText("16")).toBeInTheDocument()
  })

  it("has no way back at the section's root", () => {
    render(<PanelLevelHeader icon={Inbox} title="Inbox" />)
    expect(screen.queryByRole("button")).toBeNull()
    expect(screen.getByRole("heading", { name: "Inbox" })).toBeInTheDocument()
  })

  it("draws the icon in the text colour, never a coloured tile (rule 5)", () => {
    const { container } = render(<PanelLevelHeader icon={Inbox} title="Inbox" />)
    expect(container.querySelector("svg")?.getAttribute("class")).toContain("text-muted-foreground")
  })
})

describe("PanelShortList", () => {
  it("names the list, counts it and opens the whole list", () => {
    const onAll = vi.fn()
    render(<PanelShortList label="Needs you first" count={7} onAll={onAll}><p>row</p></PanelShortList>)
    expect(screen.getByRole("region", { name: "Needs you first" })).toHaveTextContent("7")
    fireEvent.click(screen.getByRole("button", { name: /All/ }))
    expect(onAll).toHaveBeenCalledOnce()
  })
})

function Rows() {
  const quiet = useQuietOpen()
  return (
    <QuietList label="Runs">
      <QuietRow id="a" tone="bad" title="Nightly sync" reason="Credential expired" who="Scout" time="2m" open={quiet.isOpen("a")} onToggle={() => quiet.toggle("a")}>
        <button type="button">Fix credential</button>
      </QuietRow>
      <QuietRow id="b" tone="running" title="Weekly scan" who="Atlas" time="now" open={quiet.isOpen("b")} onToggle={() => quiet.toggle("b")}>
        <p>Step 3 of 5</p>
      </QuietRow>
    </QuietList>
  )
}

describe("QuietRow (Harbor 4, rule 4)", () => {
  it("opens its detail under the row, one row at a time", () => {
    render(<Rows />)
    const first = screen.getByRole("button", { name: /Nightly sync/ })
    expect(first).toHaveAttribute("aria-expanded", "false")
    fireEvent.click(first)
    expect(first).toHaveAttribute("aria-expanded", "true")
    expect(screen.getByRole("region", { name: "Nightly sync" })).toContainElement(screen.getByRole("button", { name: "Fix credential" }))
    fireEvent.click(screen.getByRole("button", { name: /Weekly scan/ }))
    expect(first).toHaveAttribute("aria-expanded", "false")
    expect(screen.queryByRole("button", { name: "Fix credential" })).toBeNull()
    expect(screen.getByText("Step 3 of 5")).toBeInTheDocument()
  })

  it("says the state in words for assistive technology, not only by the dot's colour", () => {
    render(<Rows />)
    expect(screen.getByRole("button", { name: /Problem: Nightly sync/ })).toBeInTheDocument()
    expect(screen.getAllByRole("listitem")).toHaveLength(2)
  })
})
