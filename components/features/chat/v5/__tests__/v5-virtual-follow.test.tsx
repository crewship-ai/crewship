import { act, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, describe, expect, it, vi } from "vitest"
import React from "react"
import type { ChatTurn } from "@/hooks/use-chat"

// A stand-in for Virtuoso: a scroller, its fixed viewport box with the list and footer, the callbacks the
// thread passes, and the handle methods the jump uses.
const virtuoso = vi.hoisted(() => ({ atBottom: (_: boolean) => {}, scrollToIndex: vi.fn(), scrollTo: vi.fn() }))
vi.mock("react-virtuoso", async () => {
  const React = await import("react")
  return {
    Virtuoso: React.forwardRef(function FakeVirtuoso(props: { scrollerRef?: (el: HTMLElement | Window | null) => void; atBottomStateChange?: (b: boolean) => void }, ref) {
      React.useImperativeHandle(ref, () => ({ scrollToIndex: virtuoso.scrollToIndex, scrollTo: virtuoso.scrollTo }))
      virtuoso.atBottom = props.atBottomStateChange ?? (() => {})
      return <div data-testid="scroller" ref={el => props.scrollerRef?.(el)}><div data-viewport-type="element" style={{ height: "100%" }}><div data-testid="list" /><div data-testid="footer" /></div></div>
    }),
  }
})

const observers: Array<() => void> = []
const observed: Element[] = []
vi.stubGlobal("ResizeObserver", class { constructor(private cb: () => void) {} observe(el: Element) { observers.push(this.cb); observed.push(el) } disconnect() {} })

import { VirtualConversation } from "../../virtual-conversation"
import { revealThreadTurn } from "../thread/v5-thread-window"

afterEach(() => { observers.length = 0; observed.length = 0 })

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
    // Virtuoso's viewport box stays 100% of the scroller; the growth is in its
    // children (the item list, the footer). Those are watched, and the scroller,
    // which a taller composer or a shorter window shrinks.
    expect(observed).toEqual([screen.getByTestId("list"), screen.getByTestId("footer"), scroller])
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

  it("keeps following when the reader presses the scrollbar at the bottom without moving it", () => {
    const { scroller, grow } = setup()
    // A click on the thumb at the end: the view does not move, Virtuoso still
    // reports the bottom and would never turn following back on.
    fireEvent.pointerDown(scroller)
    grow(232)
    fireEvent.scroll(scroller)
    expect(scroller.scrollTop).toBe(scroller.scrollHeight)
    fireEvent.pointerUp(window)
    // The browser clamps the jump to the end; jsdom does not.
    scroller.scrollTop = scroller.scrollHeight - scroller.clientHeight
    grow(100)
    expect(scroller.scrollTop).toBe(scroller.scrollHeight)
  })

  it("lets go when the reader presses the scrollbar and drags up, not when they press content", () => {
    const { scroller, grow } = setup()
    act(() => virtuoso.atBottom(false))
    // A press on content (a child of the scroller) keeps following.
    fireEvent.pointerDown(screen.getByTestId("list"))
    scroller.scrollTop = 100
    fireEvent.scroll(scroller)
    grow(232)
    expect(scroller.scrollTop).toBe(scroller.scrollHeight)
    fireEvent.pointerUp(window)

    // A press on the scrollbar or its track targets the scroller itself: a drag up then stays put.
    fireEvent.pointerDown(scroller)
    scroller.scrollTop = 100
    fireEvent.scroll(scroller)
    fireEvent.pointerUp(window)
    grow(232)
    expect(scroller.scrollTop).toBe(100)

    // Dragging back to the end follows again.
    act(() => virtuoso.atBottom(true))
    grow(100)
    expect(scroller.scrollTop).toBe(scroller.scrollHeight)
  })

  it("does not let go for a scroll up after the press is released", () => {
    const { scroller, grow } = setup()
    fireEvent.pointerDown(scroller)
    fireEvent.pointerCancel(window)
    scroller.scrollTop = 100
    fireEvent.scroll(scroller)
    grow(232)
    expect(scroller.scrollTop).toBe(scroller.scrollHeight)
  })

  it("stays at the turn search jumped to", () => {
    const { scroller, grow } = setup()
    act(() => revealThreadTurn("u1"))
    expect(virtuoso.scrollToIndex).toHaveBeenLastCalledWith({ index: 0, align: "center" })
    scroller.scrollTop = 100
    grow(232)
    expect(scroller.scrollTop).toBe(100)
  })
})
