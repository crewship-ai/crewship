import { act, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { V5ConnectionLost } from "../states/v5-connection-lost"
import { V5InterruptedBlock, V5ModelRetry, V5StoppedLabel } from "../states/v5-run-states"
import { V5BudgetReached, V5MissingCredential } from "../states/v5-run-blocked"
import { V5Thread } from "../thread/v5-thread"
import { RECONNECT_GRACE_MS } from "@/components/layout/realtime-outage"

// PRD ch. 7 (state catalogue) gaps found by the coverage inventory in
// e2e/chat-v5/COVERAGE.md: the connection bar's timing, the rule that a state
// speaks once and never leaks internal ids, and the loading state.

beforeEach(() => { vi.useFakeTimers() })
afterEach(() => { vi.useRealTimers() })

describe("Connection lost (ch. 7)", () => {
  it("shows nothing for the first seconds of a drop, then one bar with Retry now", () => {
    const retry = vi.fn()
    render(<V5ConnectionLost status="connecting" reason="retrying" onRetry={retry} />)
    expect(screen.queryByTestId("v5-connection-lost")).toBeNull()
    act(() => { vi.advanceTimersByTime(RECONNECT_GRACE_MS - 1) })
    expect(screen.queryByTestId("v5-connection-lost")).toBeNull()
    act(() => { vi.advanceTimersByTime(1) })
    expect(screen.getAllByTestId("v5-connection-lost")).toHaveLength(1)
    expect(screen.getByText("Connection lost. Reconnecting…")).toBeInTheDocument()
    act(() => { screen.getByRole("button", { name: "Retry now" }).click() })
    expect(retry).toHaveBeenCalledOnce()
  })

  it("goes away by itself when the socket is back, and a first connect never shows it", () => {
    const { rerender } = render(<V5ConnectionLost status="connecting" reason="retrying" />)
    act(() => { vi.advanceTimersByTime(RECONNECT_GRACE_MS) })
    expect(screen.getByTestId("v5-connection-lost")).toBeInTheDocument()
    rerender(<V5ConnectionLost status="connected" reason={null} />)
    expect(screen.queryByTestId("v5-connection-lost")).toBeNull()
    rerender(<V5ConnectionLost status="connecting" reason={null} />)
    act(() => { vi.advanceTimersByTime(RECONNECT_GRACE_MS * 2) })
    expect(screen.queryByTestId("v5-connection-lost")).toBeNull()
  })

  it("is a polite status, so a screen reader hears it once without interrupting", () => {
    render(<V5ConnectionLost status="offline" reason="unreachable" />)
    act(() => { vi.advanceTimersByTime(RECONNECT_GRACE_MS) })
    const bar = screen.getByTestId("v5-connection-lost")
    expect(bar).toHaveAttribute("role", "status")
    expect(bar).toHaveAttribute("aria-live", "polite")
  })
})

describe("Concurrent states each speak once (ch. 7 rules)", () => {
  it("a lost connection and a missing credential are two separate manifestations", () => {
    render(<>
      <V5ConnectionLost status="offline" reason="unreachable" />
      <V5MissingCredential agentName="Ledger" crewName="Finance" messageKept canManage />
    </>)
    act(() => { vi.advanceTimersByTime(RECONNECT_GRACE_MS) })
    expect(screen.getAllByText(/Connection lost/)).toHaveLength(1)
    expect(screen.getAllByText(/has no model credential/)).toHaveLength(1)
    expect(screen.queryByText(/^Error$/)).toBeNull()
  })

  it("the stop label, the interrupted block and the retry line never claim a server fact they were not given", () => {
    render(<>
      <V5StoppedLabel />
      <V5InterruptedBlock agentName="Ledger" onContinue={() => {}} />
      <V5ModelRetry retry={{ runtime: "Codex", attempt: 0, maxAttempts: 0 }} />
    </>)
    expect(screen.queryByText(/saved/i)).toBeNull()
    expect(screen.queryByText(/will be answered/i)).toBeNull()
    expect(screen.queryByText(/attempt \d+/)).toBeNull()
    expect(screen.getByTestId("v5-model-retry")).toHaveTextContent("Codex can’t reach the model API. Retrying now")
  })

  it("blocked states show no internal ids", () => {
    const { container } = render(<>
      <V5MissingCredential agentName="Ledger" crewName="Finance" messageKept canManage={false} onAskAdmin={() => {}} />
      <V5BudgetReached agentName="Ledger" canManage={false} onAskAdmin={() => {}} />
    </>)
    expect(container.textContent).not.toMatch(/\b(agent|crew|run|chat|ws)[-_][0-9a-f]{6,}\b/i)
    expect(container.textContent).not.toMatch(/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}/i)
  })
})

describe("Loading history (ch. 7)", () => {
  const thread = (historyLoading: boolean) => (
    <V5Thread sessionId="s1" turns={[]} turnKeys={[]} renderTurn={() => null} isStreaming={false}
      empty={<div data-testid="empty">Empty</div>} pinNonce={0} pinTurnId={null} historyLoading={historyLoading} />
  )

  it("does not flash the empty-session greeting while the history is loading", () => {
    render(thread(true))
    expect(screen.queryByTestId("empty")).toBeNull()
    act(() => { vi.advanceTimersByTime(5000) })
    expect(screen.queryByTestId("empty")).toBeNull()
  })

  it("shows the empty session once loading has finished with no turns", () => {
    render(thread(false))
    expect(screen.getByTestId("empty")).toBeInTheDocument()
  })

  // PRD ch. 7 "Show the skeleton if history takes more than two seconds to load" (v5-thread-skeleton).
  it("draws a skeleton after 2 s of loading, and nothing before", () => {
    const { container } = render(thread(true))
    act(() => { vi.advanceTimersByTime(1999) })
    expect(container.querySelector('[data-slot="skeleton"], [data-testid="v5-thread-skeleton"]')).toBeNull()
    act(() => { vi.advanceTimersByTime(1) })
    expect(container.querySelector('[data-slot="skeleton"], [data-testid="v5-thread-skeleton"]')).not.toBeNull()
    // One status for screen readers; the pulse stops under reduced motion.
    expect(screen.getByRole("status")).toHaveTextContent("Loading conversation…")
    expect(container.querySelector('[data-slot="skeleton"]')!.className).toContain("motion-reduce:animate-none")
  })

  it("the skeleton goes once the turns arrive", () => {
    const view = render(thread(true))
    act(() => { vi.advanceTimersByTime(2000) })
    expect(screen.getByTestId("v5-thread-skeleton")).toBeInTheDocument()
    view.rerender(thread(false))
    expect(screen.queryByTestId("v5-thread-skeleton")).toBeNull()
    expect(screen.getByTestId("empty")).toBeInTheDocument()
  })
})
