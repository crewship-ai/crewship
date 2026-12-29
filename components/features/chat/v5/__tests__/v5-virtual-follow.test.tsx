import { act, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, describe, expect, it, vi } from "vitest"
import React from "react"
import type { ChatTurn } from "@/hooks/use-chat"

// A stand-in for Virtuoso: a scroller, its fixed viewport box with the list and footer, the callbacks the
// thread passes, and the handle methods the jump uses.
const virtuoso = vi.hoisted(() => ({ atBottom: (_: boolean) => {}, opensAt: undefined as unknown, first: undefined as number | undefined, scrollToIndex: vi.fn(), scrollTo: vi.fn() }))
vi.mock("react-virtuoso", async () => {
  const React = await import("react")
  return {
    Virtuoso: React.forwardRef(function FakeVirtuoso(props: { scrollerRef?: (el: HTMLElement | Window | null) => void; atBottomStateChange?: (b: boolean) => void; initialTopMostItemIndex?: unknown; firstItemIndex?: number }, ref) {
      React.useImperativeHandle(ref, () => ({ scrollToIndex: virtuoso.scrollToIndex, scrollTo: virtuoso.scrollTo }))
      virtuoso.opensAt = props.initialTopMostItemIndex
      virtuoso.first = props.firstItemIndex
      virtuoso.atBottom = props.atBottomStateChange ?? (() => {})
      return <div data-testid="scroller" ref={el => { el?.addEventListener("scroll", () => listListener.current?.()); props.scrollerRef?.(el) }}><div data-viewport-type="element" style={{ height: "100%" }}><div data-testid="list" /><div data-testid="footer" /></div></div>
    }),
  }
})

// The list's own scroll listener, added as its scroller mounts.
const listListener = vi.hoisted(() => ({ current: null as null | (() => void) }))
const observers: Array<() => void> = []
const observed: Element[] = []
vi.stubGlobal("ResizeObserver", class { constructor(private cb: () => void) {} observe(el: Element) { observers.push(this.cb); observed.push(el) } disconnect() {} })

import { VirtualConversation } from "../../virtual-conversation"
import { revealThreadTurn } from "../thread/v5-thread-window"
import { MESSAGE_ANCHOR_EVENT } from "@/hooks/use-message-anchor"

afterEach(() => { observers.length = 0; observed.length = 0 })

const turns = [{ id: "u1", role: "user", parts: [], isStreaming: false, timestamp: new Date() }] as unknown as ChatTurn[]
function setup(thread = <VirtualConversation turns={turns} sessionId="s" agentId="a" historyLoading={false} animateAfter={0} onCopy={async () => true} onFileClick={() => {}} resolveAuthorName={() => null} isStreaming renderTurn={() => null} renderJump={({ jump }) => <button type="button" onClick={jump}>Jump</button>} />) {
  const { rerender } = render(thread)
  const scroller = screen.getByTestId("scroller")
  let height = 1000
  Object.defineProperty(scroller, "scrollHeight", { get: () => height })
  Object.defineProperty(scroller, "clientHeight", { get: () => 400 })
  scroller.scrollTop = 600
  const grow = (by: number) => { height += by; act(() => observers.forEach(cb => cb())) }
  return { scroller, grow, rerender }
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

  it("opens at the end when the list's own first jump comes last", () => {
    const { scroller, grow } = setup()
    // As recorded: the thread is drawn at the top, then the list jumps once to
    // where it was told to open. The last reply starts 196 px down.
    scroller.scrollTop = 0
    grow(637)
    const end = scroller.scrollHeight - scroller.clientHeight
    const to = virtuoso.opensAt as number | { index: number | "LAST"; align?: string }
    scroller.scrollTop = typeof to === "object" && to.align === "end" ? end : 196
    fireEvent.scroll(scroller)
    act(() => virtuoso.atBottom(true))
    expect(scroller.scrollTop).toBe(end)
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
    scroller.scrollTop = scroller.scrollHeight - scroller.clientHeight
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

  it("stays at the message a link opened, in its own chat only", () => {
    const { scroller, grow } = setup()
    const anchored = (sessionId: string) => act(() => { window.dispatchEvent(new CustomEvent(MESSAGE_ANCHOR_EVENT, { detail: { sessionId } })) })
    anchored("another")
    grow(100)
    expect(scroller.scrollTop).toBe(scroller.scrollHeight)
    anchored("s")
    scroller.scrollTop = 100
    grow(232)
    expect(scroller.scrollTop).toBe(100)
  })

  it("goes back to the end when the view went up without the reader", () => {
    const { scroller, grow } = setup()
    grow(5930)
    fireEvent.scroll(scroller)
    scroller.scrollTop = scroller.scrollHeight - scroller.clientHeight
    fireEvent.scroll(scroller)
    // As recorded in the running app: the list was empty for 18 ms while it opened, the browser cut the view back, and
    // the rows were there again before anybody heard of it.
    scroller.scrollTop = 1293
    fireEvent.scroll(scroller)
    grow(0)
    expect(scroller.scrollTop).toBe(scroller.scrollHeight)
  })

  it("does not take a reader back for the list's late word that the end was reached", () => {
    const { scroller, grow } = setup()
    fireEvent.wheel(scroller, { deltaY: -300 })
    scroller.scrollTop = 200
    fireEvent.scroll(scroller)
    act(() => virtuoso.atBottom(true))
    grow(48)
    expect(scroller.scrollTop).toBe(200)
  })

  it("follows again once the reader scrolls down to the end, also when more text came with it", () => {
    const { scroller, grow } = setup()
    fireEvent.wheel(scroller, { deltaY: -300 })
    scroller.scrollTop = 200
    fireEvent.scroll(scroller)
    grow(100)
    expect(scroller.scrollTop).toBe(200)
    // Not at the end yet.
    scroller.scrollTop = 500
    fireEvent.scroll(scroller)
    grow(48)
    expect(scroller.scrollTop).toBe(500)
    scroller.scrollTop = scroller.scrollHeight - scroller.clientHeight
    fireEvent.scroll(scroller)
    act(() => virtuoso.atBottom(false))
    grow(48)
    expect(scroller.scrollTop).toBe(scroller.scrollHeight)
  })

  // jsdom scrolls nothing: the list's jump is this.
  const scrolls = () => {
    const before = Object.getOwnPropertyDescriptor(Element.prototype, "scrollTo")
    Object.defineProperty(Element.prototype, "scrollTo", { configurable: true, value(this: HTMLElement, to: ScrollToOptions) { this.scrollTop = to.top! } })
    return () => {
      if (before) Object.defineProperty(Element.prototype, "scrollTo", before)
      else delete (Element.prototype as { scrollTo?: unknown }).scrollTo
    }
  }

  it.each<[string, (scroller: HTMLElement) => void]>([
    ["the wheel", (scroller) => fireEvent.wheel(scroller, { deltaY: -300 })],
    ["a finger", (scroller) => fireEvent.touchMove(scroller)],
    ["Page Up", (scroller) => fireEvent.keyDown(scroller, { key: "PageUp" })],
    ["Shift and Space", (scroller) => fireEvent.keyDown(scroller, { key: " ", shiftKey: true })],
    ["the scrollbar", (scroller) => fireEvent.pointerDown(scroller)],
  ])("drops the jumps the list repeats while text keeps coming, once the reader went up by %s", (_, leave) => {
    const restore = scrolls()
    try {
      const { scroller, grow } = setup()
      fireEvent.scroll(scroller)
      const again = () => scroller.scrollTo({ top: scroller.scrollHeight - scroller.clientHeight, behavior: "auto" })
      const up = () => { leave(scroller); scroller.scrollTop = 200; fireEvent.scroll(scroller); fireEvent.pointerUp(window) }
      up()
      grow(48)
      again()
      expect(scroller.scrollTop).toBe(200)

      // Search and Jump ask the list for a place: its jumps count again, the repeated ones too.
      act(() => revealThreadTurn("u1"))
      again()
      expect(scroller.scrollTop).toBe(648)
      fireEvent.scroll(scroller)
      up()
      again()
      expect(scroller.scrollTop).toBe(200)
      fireEvent.click(screen.getByRole("button", { name: "Jump" }))
      again()
      expect(scroller.scrollTop).toBe(648)

      // So does the end, once the reader is back at it.
      fireEvent.scroll(scroller)
      up()
      scroller.scrollTop = 648
      fireEvent.scroll(scroller)
      grow(52)
      again()
      expect(scroller.scrollTop).toBe(700)
    } finally { restore() }
  })

  it("sees the reader's drag before the list jumps back in its own scroll listener", () => {
    const restore = scrolls()
    try {
      const { scroller } = setup()
      fireEvent.scroll(scroller)
      // The list listens too, from before the thread does.
      const list = () => scroller.scrollTo({ top: 600, behavior: "auto" })
      listListener.current = list
      fireEvent.pointerDown(scroller)
      scroller.scrollTop = 500
      fireEvent.scroll(scroller)
      expect(scroller.scrollTop).toBe(500)
    } finally { listListener.current = null; restore() }
  })

  it.each<[string, (scroller: HTMLElement) => void, (scroller: HTMLElement) => void]>([
    ["Home in a field of a message", () => fireEvent.keyDown(screen.getByTestId("list"), { key: "Home" }), () => {}],
    ["a wheel in a box that scrolls itself", () => fireEvent.wheel(screen.getByTestId("list"), { deltaY: -100 }), () => {}],
    ["a finger pulling at the end", (scroller) => fireEvent.touchMove(scroller), (scroller) => fireEvent.touchEnd(scroller)],
    ["a finger the browser took over", (scroller) => fireEvent.touchMove(scroller), (scroller) => fireEvent.touchCancel(scroller)],
  ])("goes on following after %s, which moved nothing", (_, move, end) => {
    vi.useFakeTimers()
    try {
      const { scroller, grow } = setup()
      grow(0)
      // Twice: the first must not leave the second without an answer.
      for (let i = 0; i < 2; i++) {
        move(scroller)
        grow(48)
        end(scroller)
        act(() => { vi.advanceTimersByTime(200) })
        expect(scroller.scrollTop).toBe(scroller.scrollHeight)
        scroller.scrollTop = scroller.scrollHeight - scroller.clientHeight
        fireEvent.scroll(scroller)
      }
      // One that did move the view: the reader stays. The browser moves it before it tells.
      scroller.scrollTop = 200
      move(scroller)
      fireEvent.scroll(scroller)
      end(scroller)
      act(() => { vi.advanceTimersByTime(200) })
      grow(48)
      expect(scroller.scrollTop).toBe(200)
    } finally { vi.useRealTimers() }
  })

  it("stays at the message a link opened right after a key that moved nothing", () => {
    vi.useFakeTimers()
    try {
      const { scroller, grow } = setup()
      fireEvent.keyDown(screen.getByTestId("list"), { key: "Home" })
      act(() => { window.dispatchEvent(new CustomEvent(MESSAGE_ANCHOR_EVENT, { detail: { sessionId: "s" } })) })
      scroller.scrollTop = 700
      act(() => { vi.advanceTimersByTime(200) })
      grow(48)
      expect(scroller.scrollTop).toBe(700)
    } finally { vi.useRealTimers() }
  })

  it("tells the list how many older turns were put in front, so the reader keeps their place", () => {
    const turn = (id: string) => ({ id, role: "user", parts: [], isStreaming: false, timestamp: new Date() }) as unknown as ChatTurn
    const thread = (ids: string[], sessionId = "s") => <VirtualConversation turns={ids.map(turn)} sessionId={sessionId} agentId="a" historyLoading={false} animateAfter={0} onCopy={async () => true} onFileClick={() => {}} resolveAuthorName={() => null} isStreaming renderTurn={(_, index) => <i>{index}</i>} renderJump={() => null} />
    const { rerender } = render(thread(["c", "d"]))
    const first = virtuoso.first!
    rerender(thread(["c", "d", "e"]))
    expect(virtuoso.first).toBe(first)
    rerender(thread(["a", "b", "c", "d", "e"]))
    expect(virtuoso.first).toBe(first - 2)
    // The live turn that led is saved under another id: the next one tells.
    rerender(thread(["z", "a2", "b", "c", "d", "e"]))
    expect(virtuoso.first).toBe(first - 3)
    // Turns taken away in front, and another chat.
    rerender(thread(["c", "d", "e"]))
    expect(virtuoso.first).toBe(first - 3)
    rerender(thread(["a", "b"], "another"))
    expect(virtuoso.first).toBe(first)
  })

  it("does not take the list's own way to its place, past the end, for the reader coming back", () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] })
    try {
      const turn = (id: string) => ({ id, role: "user", parts: [], isStreaming: false, timestamp: new Date() }) as unknown as ChatTurn
      const thread = (ids: string[]) => <VirtualConversation turns={ids.map(turn)} sessionId="s" agentId="a" historyLoading={false} animateAfter={0} onCopy={async () => true} onFileClick={() => {}} resolveAuthorName={() => null} isStreaming renderTurn={(_, index) => <i>{index}</i>} renderJump={() => null} />
      const { scroller, grow, rerender } = setup(thread(["c", "d"]))
      scroller.scrollTop = 200
      fireEvent.wheel(scroller, { deltaY: -100 })
      fireEvent.scroll(scroller)
      act(() => { vi.advanceTimersByTime(200) })
      rerender(thread(["a", "b", "c", "d"]))
      const end = scroller.scrollHeight - scroller.clientHeight
      scroller.scrollTop = end
      fireEvent.scroll(scroller)
      act(() => virtuoso.atBottom(true))
      // Text comes before the list has corrected itself.
      grow(48)
      expect(scroller.scrollTop).toBe(end)
      scroller.scrollTop = 400
      fireEvent.scroll(scroller)
      grow(48)
      expect(scroller.scrollTop).toBe(400)
      // Later the end is the reader's own doing again.
      act(() => { vi.advanceTimersByTime(400) })
      scroller.scrollTop = scroller.scrollHeight - scroller.clientHeight
      fireEvent.scroll(scroller)
      grow(48)
      expect(scroller.scrollTop).toBe(scroller.scrollHeight)
    } finally { vi.useRealTimers() }
  })
})
