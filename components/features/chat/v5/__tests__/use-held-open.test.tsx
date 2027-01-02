import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { useHeldOpen } from "../panel/use-held-open"

const open = vi.fn()
function Host({ empty, scope = "one" }: { empty: boolean; scope?: string }) {
  const { suggest, action } = useHeldOpen(scope, () => empty, open)
  return <><button onClick={() => suggest({ app: "garden" })}>Result</button>{action}</>
}
afterEach(() => { cleanup(); open.mockReset(); vi.useRealTimers() })

it("opens a new result once into an empty panel", () => {
  render(<Host empty />)
  fireEvent.click(screen.getByText("Result"))
  expect(open.mock.calls).toEqual([[{ app: "garden", manual: false }]])
})

it("waits for Open even after the existing document was saved and closed", () => {
  vi.useFakeTimers()
  const { rerender } = render(<Host empty={false} />)
  fireEvent.click(screen.getByText("Result"))
  rerender(<Host empty />)
  act(() => vi.advanceTimersByTime(5000))
  expect(open).not.toHaveBeenCalled()
  fireEvent.click(screen.getByText("Open App result"))
  expect(open.mock.calls).toEqual([[{ app: "garden", manual: true }]])
  expect(screen.queryByText("Open App result")).toBeNull()
})

it("forgets an offer on a chat change", () => {
  const { rerender } = render(<Host empty={false} />)
  fireEvent.click(screen.getByText("Result"))
  rerender(<Host empty scope="two" />)
  rerender(<Host empty scope="one" />)
  expect(screen.queryByText("Open App result")).toBeNull()
  expect(open).not.toHaveBeenCalled()
})
