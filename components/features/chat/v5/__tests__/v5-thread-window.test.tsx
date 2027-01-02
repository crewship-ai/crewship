import { act, fireEvent, render, screen } from "@testing-library/react"
import { describe, expect, it, vi } from "vitest"
import type { ChatTurn } from "@/hooks/use-chat"

vi.mock("../../message-anchor-release", () => ({ MessageAnchorRelease: () => null }))
vi.mock("../../pin-to-top-spacer", () => ({ PinToTopSpacer: () => null }))

import { V5Thread } from "../thread/v5-thread"
import { revealThreadTurn, V5_THREAD_EARLIER, V5_THREAD_TAIL } from "../thread/v5-thread-window"

const at = new Date("2026-12-02T10:00:00Z")
const make = (n: number, from = 0): ChatTurn[] => Array.from({ length: n }, (_, i) => ({
  id: `t${from + i}`, role: (from + i) % 2 ? "assistant" : "user", timestamp: at,
  parts: [{ id: `p${from + i}`, type: "text", content: `Message ${from + i}`, timestamp: at }],
} as ChatTurn))

function setup(turns: ChatTurn[], sessionId = "s1") {
  const renderTurn = vi.fn((turn: ChatTurn, _index: number) => <p data-turn-id={turn.id}>{turn.parts[0]?.content}</p>)
  const props = (list: ChatTurn[], sid = sessionId) => ({ sessionId: sid, turns: list, turnKeys: list.map((t) => t.id), renderTurn, isStreaming: true, pinNonce: 0, pinTurnId: null })
  const view = render(<V5Thread {...props(turns)} />)
  return { renderTurn, rerender: (list: ChatTurn[], sid?: string) => view.rerender(<V5Thread {...props(list, sid)} />) }
}
const rows = () => document.querySelectorAll("[data-turn-id]")

describe("V12 a 2 000-message thread", () => {
  it("draws only the newest turns, and a streaming token re-renders at most that window", () => {
    const turns = make(2000)
    const { renderTurn, rerender } = setup(turns)
    expect(rows()).toHaveLength(V5_THREAD_TAIL)
    expect(rows()[0]).toHaveAttribute("data-turn-id", `t${2000 - V5_THREAD_TAIL}`)
    expect(renderTurn.mock.calls.length).toBeLessThanOrEqual(V5_THREAD_TAIL * 2)
    expect(screen.getByRole("button", { name: `Show earlier messages · ${2000 - V5_THREAD_TAIL} more` })).toBeInTheDocument()

    // Ten streaming ticks on the last reply.
    renderTurn.mockClear()
    let list = turns
    for (let tick = 0; tick < 10; tick++) {
      const last = list[list.length - 1]
      list = [...list.slice(0, -1), { ...last, parts: [{ ...last.parts[0], content: `${last.parts[0].content} more` }] }]
      rerender(list)
    }
    expect(renderTurn.mock.calls.length).toBeLessThanOrEqual(10 * V5_THREAD_TAIL)
    expect(renderTurn.mock.calls.every(([, idx]) => (idx as number) >= 2000 - V5_THREAD_TAIL)).toBe(true)
  })

  it("adds new turns under the window without taking any off its top", () => {
    const { rerender } = setup(make(2000))
    rerender([...make(2000), ...make(3, 2000)])
    expect(rows()).toHaveLength(V5_THREAD_TAIL + 3)
    expect(rows()[0]).toHaveAttribute("data-turn-id", `t${2000 - V5_THREAD_TAIL}`)
  })

  it("Show earlier draws more above and keeps the reader's place", () => {
    setup(make(2000))
    const button = screen.getByTestId("v5-show-earlier")
    const scroller = button.parentElement!.parentElement!.parentElement!
    // jsdom has no layout: every drawn row is 100 px tall.
    Object.defineProperty(scroller, "scrollHeight", { configurable: true, get: () => rows().length * 100 })
    scroller.scrollTop = 250
    fireEvent.click(button)
    expect(rows()).toHaveLength(V5_THREAD_TAIL + V5_THREAD_EARLIER)
    expect(scroller.scrollTop).toBe(250 + V5_THREAD_EARLIER * 100)
    expect(screen.getByTestId("v5-show-earlier")).toHaveTextContent(`${2000 - V5_THREAD_TAIL - V5_THREAD_EARLIER} more`)
  })

  it("a short chat draws everything with no button; another session starts at its own tail", () => {
    const { rerender } = setup(make(12))
    expect(rows()).toHaveLength(12)
    expect(screen.queryByTestId("v5-show-earlier")).toBeNull()
    rerender(make(500, 5000), "s2")
    expect(rows()).toHaveLength(V5_THREAD_TAIL)
    expect(rows()[0]).toHaveAttribute("data-turn-id", `t${5500 - V5_THREAD_TAIL}`)
  })

  it("search can reveal an old turn outside the window", () => {
    setup(make(2000))
    expect(document.querySelector('[data-turn-id="t15"]')).toBeNull()
    act(() => revealThreadTurn("t15"))
    expect(document.querySelector('[data-turn-id="t15"]')).not.toBeNull()
    expect(rows()).toHaveLength(2000 - 15)
  })
})
