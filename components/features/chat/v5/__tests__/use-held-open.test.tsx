import { act, cleanup, render } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { useDrawerStore } from "@/stores/drawer-store"
import { HELD_OPEN_SETTLE_MS, useHeldOpen } from "../panel/use-held-open"

const open = vi.fn()
let note: (file: string) => void
function Host({ dirty, surface = "a", panel = "v5" }: { dirty: boolean; surface?: string; panel?: "v5" | "classic" }) {
  note = useHeldOpen<string>(surface, open)
  // The classic layout has no document host; its Sheet shows the state in its own badge.
  return panel === "v5" ? <div data-v5-document-host=""><span data-dirty={dirty} /></div> : <span data-testid="sheet-panel-state" data-dirty={dirty} />
}
const settle = async (ms = HELD_OPEN_SETTLE_MS) => { await act(async () => { await vi.advanceTimersByTimeAsync(ms) }) }

beforeEach(() => { vi.useFakeTimers(); open.mockReset(); useDrawerStore.setState({ open: true }) })
afterEach(() => { cleanup(); vi.useRealTimers() })

it("opens at once when nothing is unsaved", () => {
  render(<Host dirty={false} />)
  note("new.xlsx")
  expect(open.mock.calls).toEqual([["new.xlsx"]])
})

it.each(["v5", "classic"] as const)("waits for the save in the %s layout, then opens the last file once", async panel => {
  const { rerender } = render(<Host dirty panel={panel} />)
  note("first.xlsx"); note("second.pdf")
  await settle()
  expect(open).not.toHaveBeenCalled()
  rerender(<Host dirty={false} panel={panel} />)
  await settle(HELD_OPEN_SETTLE_MS - 100)
  expect(open).not.toHaveBeenCalled()
  await settle(100)
  expect(open.mock.calls).toEqual([["second.pdf"]])
  rerender(<Host dirty panel={panel} />); await settle()
  rerender(<Host dirty={false} panel={panel} />); await settle()
  expect(open).toHaveBeenCalledTimes(1)
})

it("keeps waiting while the person goes on typing", async () => {
  const { rerender } = render(<Host dirty />)
  note("new.xlsx")
  rerender(<Host dirty={false} />); await settle(500)
  rerender(<Host dirty />); await settle()
  expect(open).not.toHaveBeenCalled()
  rerender(<Host dirty={false} />); await settle()
  expect(open).toHaveBeenCalledTimes(1)
})

it("forgets the file when the person moves on or closes the panel", async () => {
  const { rerender } = render(<Host dirty />)
  note("new.xlsx")
  rerender(<Host dirty={false} surface="b" />); await settle()
  rerender(<Host dirty surface="b" />)
  note("other.xlsx")
  act(() => useDrawerStore.setState({ open: false }))
  rerender(<Host dirty={false} surface="b" />); await settle()
  expect(open).not.toHaveBeenCalled()
})
