import { act, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, describe, expect, it, vi } from "vitest"
import React from "react"
import type { ChatTurn } from "@/hooks/use-chat"

// A stand-in for Virtuoso: one scroller with one content box, the callbacks the
// thread passes, and the handle methods the jump uses.
const virtuoso = vi.hoisted(() => ({ atBottom: (_: boolean) => {}, scrollToIndex: vi.fn(), scrollTo: vi.fn() }))
vi.mock("react-virtuoso", async () => {
  const React = await import("react")
  return {
    Virtuoso: React.forwardRef(function FakeVirtuoso(props: { scrollerRef?: (el: HTMLElement | Window | null) => void; atBottomStateChange?: (b: boolean) => void }, ref) {
      React.useImperativeHandle(ref, () => ({ scrollToIndex: virtuoso.scrollToIndex, scrollTo: virtuoso.scrollTo }))
      virtuoso.atBottom = props.atBottomStateChange ?? (() => {})
      return <div data-testid="scroller" ref={el => props.scrollerRef?.(el)}><div data-testid="content" /></div>
    }),
  }
})

const observers: Array<() => void> = []
vi.stubGlobal("ResizeObserver", class { constructor(private cb: () => void) {} observe() { observers.push(this.cb) } disconnect() {} })

import { VirtualConversation } from "../../virtual-conversation"

afterEach(() => { observers.length = 0 })

const turns = [{ id: "u1", role: "user", parts: [], isStreaming: false, timestamp: new Date() }] as unknown as ChatTurn[]
function setup() {
  render(<VirtualConversation turns={turns} sessionId="s" agentId="a" historyLoading={false} animateAfter={0} onCopy={async () => true} onFileClick={() => {}} resolveAuthorName={() => null} isStreaming renderTurn={() => null} renderJump={({ jump }) => <button type="button" onClick={jump}>Jump</button>} />)
  const scroller = screen.getByTestId("scroller")
  let height = 1000
  Object.defineProperty(scroller, "scrollHeight", { get: () => height })
  Object.defineProperty(scroller, "clientHeight", { get: () => 400 })
  scroller.scrollTop = 600
  const grow = (by: number) => { height += by; act(() => observers.forEach(cb => cb())) }
  return { scroller, grow }
}

describe("V12 the virtual thread stays at the end after a jump", () => {
  it("follows growth Virtuoso leaves (rows measured after the jump, the footer) until the reader scrolls up", () => {
    const { scroller, grow } = setup()
    act(() => virtuoso.atBottom(false))
    fireEvent.wheel(scroller, { deltaY: -300 })
    scroller.scrollTop = 100
    grow(232)
    expect(scroller.scrollTop).toBe(100)

    fireEvent.click(screen.getByRole("button", { name: "Jump" }))
    expect(virtuoso.scrollToIndex).toHaveBeenCalledWith({ index: 0, align: "end" })
    scroller.scrollTop = 832
    // The rows it jumped past are measured: 232 px more under the reader.
    grow(232)
    expect(scroller.scrollTop).toBeGreaterThanOrEqual(scroller.scrollHeight - scroller.clientHeight)

    // Scrolling up lets go again.
    fireEvent.wheel(scroller, { deltaY: -100 })
    scroller.scrollTop = 500
    grow(100)
    expect(scroller.scrollTop).toBe(500)
  })
})
