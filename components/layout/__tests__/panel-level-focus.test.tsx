import * as React from "react"
import { afterEach, describe, expect, it } from "vitest"
import { cleanup, fireEvent, render, screen } from "@testing-library/react"

import { PanelLevelHeader } from "../panel-level"

afterEach(cleanup)

/** A two-level panel: the root lists places, a place has ‹ Back. */
function Panel() {
  const [place, setPlace] = React.useState<string | null>(null)
  return (
    <section data-slot="secondary-panel">
      {place ? (
        <PanelLevelHeader parent="Inbox" onBack={() => setPlace(null)} title={place} />
      ) : (
        <>
          <PanelLevelHeader title="Inbox" />
          <button type="button" onClick={() => setPlace("To handle")}>
            To handle
          </button>
        </>
      )}
    </section>
  )
}

describe("PanelLevelHeader focus", () => {
  it("a level change moves focus to the new level's heading, not to the page body", () => {
    render(<Panel />)
    const row = screen.getByRole("button", { name: "To handle" })
    row.focus()
    fireEvent.click(row)
    expect(screen.getByRole("heading", { name: "To handle" })).toHaveFocus()
    const back = screen.getByRole("button", { name: "Back to Inbox" })
    back.focus()
    fireEvent.click(back)
    expect(screen.getByRole("heading", { name: "Inbox" })).toHaveFocus()
  })

  it("leaves focus alone when it was outside the panel", () => {
    render(
      <>
        <input aria-label="Elsewhere" />
        <Panel />
      </>,
    )
    const field = screen.getByRole("textbox", { name: "Elsewhere" })
    field.focus()
    fireEvent.click(screen.getByRole("button", { name: "To handle" }))
    expect(field).toHaveFocus()
  })
})
