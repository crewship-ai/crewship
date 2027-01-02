import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { act, render, screen } from "@testing-library/react"
import { HELD_NOTICE_MS, HeldSends } from "../held-sends"

const send = (id: string, content: string, onScreen = false) => ({ id, sessionId: "chat-1", content, onScreen })

beforeEach(() => { vi.useFakeTimers() })
afterEach(() => { vi.useRealTimers() })
const wait = (ms: number) => act(() => { vi.advanceTimersByTime(ms) })

it("says nothing while access is only being read again", () => {
  const view = render(<HeldSends sends={[send("a", "Pay invoice 42")]} />)
  wait(HELD_NOTICE_MS - 1)
  expect(screen.queryByRole("status")).toBeNull()
  view.rerender(<HeldSends sends={[]} />)
  view.rerender(<HeldSends sends={[send("a", "Pay invoice 42")]} />)
  wait(HELD_NOTICE_MS - 1)
  expect(screen.queryByRole("status")).toBeNull()
  wait(1)
  expect(screen.getByRole("status")).toHaveTextContent("Pay invoice 42")
})

it("says what is not confirmed and shows the text that stands nowhere else", () => {
  const view = render(<HeldSends sends={[]} />)
  expect(screen.queryByRole("status")).toBeNull()
  view.rerender(<HeldSends sends={[send("a", "Pay invoice 42", true), send("b", "And the second one")]} />)
  wait(HELD_NOTICE_MS)
  expect(screen.getByRole("status")).toHaveTextContent("2 of your messages are not confirmed as sent.")
  expect(screen.getByText("And the second one")).toBeInTheDocument()
  expect(screen.queryByText("Pay invoice 42")).toBeNull()
})
