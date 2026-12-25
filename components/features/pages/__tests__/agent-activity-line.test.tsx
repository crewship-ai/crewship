import { act, render } from "@testing-library/react"
import { expect, it, vi } from "vitest"
import { AgentActivityLine } from "../agent-activity-line"

it("shows each step immediately but announces only the latest in three seconds and cancels pending speech on stop", () => {
  vi.useFakeTimers()
  try {
    const line = (text?: string) => <AgentActivityLine text={text} />
    const { container, rerender } = render(line("First"))
    const live = container.querySelector('[aria-live="polite"]')
    expect(live).toHaveTextContent("First")
    rerender(line("Second"))
    rerender(line("Third"))
    expect(container.querySelector('[data-testid="agent-working"]')).toHaveTextContent("Third")
    expect(live).toBeEmptyDOMElement()
    act(() => vi.advanceTimersByTime(3000))
    expect(live).toHaveTextContent("Third")
    rerender(line("Last"))
    rerender(line())
    act(() => vi.advanceTimersByTime(3000))
    expect(container.textContent).toBe("")
  } finally { vi.useRealTimers() }
})
