import { fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { V5Prose } from "../thread/v5-turn"

const TABLE = "| Region | Loans | Overdue |\n|---|---|---|\n| Retail | 24 | 1.2 M |\n| Corporate | 4 | 2.4 M |\n"

/** The browser's ClipboardItem, enough to read back what was copied. */
class FakeClipboardItem {
  constructor(readonly items: Record<string, Blob>) {}
}

describe("V16 tables in agent replies", () => {
  const written: FakeClipboardItem[][] = []
  const write = vi.fn(async (items: FakeClipboardItem[]) => { written.push(items) })
  beforeEach(() => {
    vi.stubGlobal("ClipboardItem", FakeClipboardItem)
    Object.defineProperty(navigator, "clipboard", { configurable: true, value: { write, writeText: vi.fn(async () => {}) } })
  })
  afterEach(() => { written.length = 0; write.mockClear(); vi.unstubAllGlobals() })
  const lastPlain = () => written.at(-1)![0].items["text/plain"].text()

  it("gives a table its own horizontal scroll at its content width, taller than the default before scrolling down", () => {
    render(<V5Prose content={TABLE} streaming={false} />)
    const table = screen.getByRole("table")
    const scroller = table.parentElement!
    expect(scroller.className).toMatch(/\boverflow-x-auto\b/)
    expect(scroller.style.maxHeight).toBe("min(60vh, 32rem)")
    // The prose container sizes the table to its content (w-max, at least the column) and keeps headers on one line.
    const prose = screen.getByTestId("v5-prose")
    expect(prose.className).toContain("[&_[data-streamdown=table]]:w-max")
    expect(prose.className).toContain("[&_[data-streamdown=table]]:min-w-full")
    expect(prose.className).toContain("[&_[data-streamdown=table-header-cell]]:whitespace-nowrap")
  })

  it("copies a table as TSV and as Markdown", async () => {
    render(<V5Prose content={TABLE} streaming={false} />)
    fireEvent.click(screen.getByTitle("Copy table"))
    fireEvent.click(await screen.findByRole("button", { name: "TSV" }))
    await waitFor(() => expect(write).toHaveBeenCalledTimes(1))
    const tsv = await lastPlain()
    expect(tsv.split("\n")[0]).toBe("Region\tLoans\tOverdue")
    expect(tsv).toContain("Corporate\t4\t2.4 M")

    fireEvent.click(screen.getByTitle("Copy table"))
    fireEvent.click(await screen.findByRole("button", { name: "Markdown" }))
    await waitFor(() => expect(write).toHaveBeenCalledTimes(2))
    expect(await lastPlain()).toMatch(/^\| Region \| Loans \| Overdue \|/)
  })

  it("gives a code block its own copy button that copies the code", async () => {
    render(<V5Prose content={"```ts\nconst total = 24\n```\n"} streaming={false} />)
    const writeText = navigator.clipboard.writeText as ReturnType<typeof vi.fn>
    fireEvent.click(await screen.findByTitle("Copy Code"))
    await waitFor(() => expect(writeText).toHaveBeenCalled())
    expect(String(writeText.mock.calls[0][0]).trim()).toBe("const total = 24")
  })
})
