import { describe, expect, it } from "vitest"
import { render, screen } from "@testing-library/react"

import { QuietRow } from "../quiet-row"

describe("QuietRow detail region", () => {
  it("is named by the title's text when the title is not plain text and no label is given", () => {
    render(
      <QuietRow id="r1" open title={<><img alt="" src="data:," /> Slack</>}>
        <p>Detail</p>
      </QuietRow>,
    )
    expect(screen.getByRole("region", { name: "Slack" })).toHaveTextContent("Detail")
  })

  it("prefers the label when one is given", () => {
    render(
      <QuietRow id="r2" open label="Slack app" title={<b>Slack</b>}>
        <p>Detail</p>
      </QuietRow>,
    )
    expect(screen.getByRole("region", { name: "Slack app" })).toBeInTheDocument()
  })
})
