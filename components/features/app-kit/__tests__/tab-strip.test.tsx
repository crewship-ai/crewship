import { cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { useTabStrip } from "../tab-strip"

function Row({ open }: { open: string }) {
  return <div ref={useTabStrip(open)} data-testid="row">{["a", "b", "c", "d"].map(id => <button key={id} aria-current={id === open ? "page" : undefined}>{id}</button>)}</div>
}
const size = (name: string, of: (element: HTMLElement) => number) => vi.spyOn(HTMLElement.prototype, name as "offsetWidth", "get").mockImplementation(function (this: HTMLElement) { return of(this) })
const place = (element: HTMLElement) => element.tagName === "BUTTON" ? "abcd".indexOf(element.textContent!) * 100 : 0

beforeEach(() => {
  size("offsetWidth", () => 100); size("offsetLeft", place)
  size("clientWidth", () => 200); size("scrollWidth", () => 400)
})
afterEach(() => { cleanup(); vi.restoreAllMocks() })

it("moves the open tab into view and says where the row goes on", () => {
  const { rerender } = render(<Row open="c" />)
  const row = screen.getByTestId("row")
  expect(row.scrollLeft).toBe(150)
  expect(row.dataset.more).toBe("both")
  rerender(<Row open="d" />)
  expect(row.scrollLeft).toBe(250)
  row.scrollLeft = 0; fireEvent.scroll(row)
  expect(row.dataset.more).toBe("after")
  row.scrollLeft = 200; fireEvent.scroll(row)
  expect(row.dataset.more).toBe("before")
})
