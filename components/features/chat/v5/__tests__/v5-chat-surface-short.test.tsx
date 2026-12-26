import { fireEvent, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { V5ChatSurface } from "../v5-chat-surface"

beforeEach(() => {
  vi.stubGlobal("matchMedia", (query: string) => ({ matches: query === "(max-height: 640px)" }))
  vi.stubGlobal("requestAnimationFrame", (run: () => void) => { run(); return 0 })
})
afterEach(() => vi.unstubAllGlobals())

it("in a short window, typing brings back the message box but leaves an agent's form in place", () => {
  render(
    <V5ChatSurface
      header={null}
      thread={null}
      composer={<><textarea aria-label="Form answer" /><textarea aria-label="Message" data-chat-composer-input="" /></>}
    />,
  )
  const column = document.getElementById("chat-conversation-column")!
  column.scrollTop = -200
  fireEvent.input(screen.getByLabelText("Form answer"), { target: { value: "a" } })
  expect(column.scrollTop).toBe(-200)
  fireEvent.input(screen.getByLabelText("Message"), { target: { value: "a" } })
  expect(column.scrollTop).toBe(0)
})

it("above a phone's keyboard the column scrolls from its end, and typing brings back the message box", () => {
  vi.stubGlobal("matchMedia", () => ({ matches: false }))
  document.documentElement.dataset.typing = ""
  try {
    render(<V5ChatSurface header={null} thread={null} composer={<textarea aria-label="Message" data-chat-composer-input="" />} />)
    const column = document.getElementById("chat-conversation-column")!
    expect(column.className).toContain("max-md:in-data-typing:flex-col-reverse")
    expect(column.className).toContain("max-md:in-data-typing:overflow-y-auto")
    column.scrollTop = -200
    fireEvent.input(screen.getByLabelText("Message"), { target: { value: "a" } })
    expect(column.scrollTop).toBe(0)
  } finally { delete document.documentElement.dataset.typing }
})
