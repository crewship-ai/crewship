import { act, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { V5Thread } from "../thread/v5-thread"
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

const thread = (extra: { pinned?: boolean } = {}) => {
  const resized = new Map<Element, () => void>()
  vi.stubGlobal("ResizeObserver", class { constructor(private run: ResizeObserverCallback) {} observe(el: Element) { resized.set(el, () => this.run([{ contentRect: { height: 0 } } as ResizeObserverEntry], this as unknown as ResizeObserver)) } unobserve() {} disconnect() {} })
  render(<V5Thread sessionId="s" turns={[{ id: "t", role: "assistant", parts: [], timestamp: new Date(0), isStreaming: false }]} turnKeys={["t"]} renderTurn={() => <p>Newest reply</p>} isStreaming={false} pinNonce={0} pinTurnId={null} />)
  const content = screen.getByText("Newest reply").parentElement!.parentElement!, scroller = content.parentElement!
  let height = 400
  Object.defineProperties(scroller, { clientHeight: { get: () => height }, scrollHeight: { get: () => 420 } })
  if (extra.pinned) Object.defineProperty(scroller.querySelector("[data-pin-spacer]")!, "offsetHeight", { get: () => 120 })
  const resize = (next: number) => { height = next; act(() => resized.get(scroller)?.()) }
  resize(400)
  return { content, scroller, resize }
}

// How much of the reply is seen is measured in e2e/shell-overflow.spec.ts; here only that the rules are there.
it("in a short window and above a keyboard, the plain thread leaves little room under its last reply", () => {
  const { content } = thread()
  expect(content.className).toContain("[@media(max-height:640px)]:pb-2")
  expect(content.className).toContain("max-md:in-data-typing:pb-2")
})

it("stays at its end when the keyboard makes it shorter, and does not move when it grows", () => {
  const { scroller, resize } = thread()
  resize(130)
  expect(scroller.scrollTop).toBe(420)
  scroller.scrollTop = 7
  resize(400)
  expect(scroller.scrollTop).toBe(7)
})

it("does not take a reader further up to the end when it gets shorter", () => {
  const { scroller, resize } = thread()
  fireEvent.wheel(scroller, { deltaY: -100 })
  scroller.style.overflow = "auto"
  fireEvent.wheel(scroller, { deltaY: -100 })
  resize(130)
  expect(scroller.scrollTop).toBe(0)
})

it("keeps a message pinned to the top where it is", () => {
  const { scroller, resize } = thread({ pinned: true })
  resize(130)
  expect(scroller.scrollTop).toBe(0)
})
