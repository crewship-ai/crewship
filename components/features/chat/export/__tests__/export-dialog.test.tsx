import { render, screen, within } from "@testing-library/react"
import { describe, expect, it } from "vitest"
import { ExportDialog } from "../export-dialog"

describe("ExportDialog", () => {
  it("offers only what works: Markdown download and copy, no disabled PDF placeholder", () => {
    render(<ExportDialog turns={[]} agentName="Scout" open onOpenChange={() => {}} />)
    const dialog = screen.getByRole("dialog", { name: "Export conversation" })
    expect(within(dialog).getByRole("button", { name: "Download as Markdown" })).toBeEnabled()
    expect(within(dialog).getByRole("button", { name: "Copy to clipboard" })).toBeEnabled()
    expect(within(dialog).queryByText(/PDF/)).toBeNull()
    expect(within(dialog).queryByText(/coming soon/i)).toBeNull()
    expect(within(dialog).getAllByRole("button").filter((b) => b.hasAttribute("disabled"))).toEqual([])
  })
})
