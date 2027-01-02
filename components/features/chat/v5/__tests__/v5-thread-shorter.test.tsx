import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import type { ChatTurn } from "@/hooks/use-chat"
import { MESSAGE_ANCHOR_EVENT } from "@/hooks/use-message-anchor"
import { V5Thread } from "../thread/v5-thread"

afterEach(() => vi.unstubAllGlobals())

// use-stick-to-bottom counts anybody within 70 px of the end as at the bottom, also after they scrolled up.
it.each([0, 40, 60, 200])("a reader %i px above the end, when the window gets shorter", async (up) => {
  const resized = new Map<Element, () => void>()
  vi.stubGlobal("ResizeObserver", class {
    constructor(private run: ResizeObserverCallback) {}
    observe(el: Element) { resized.set(el, () => this.run([{ contentRect: { height: 2000 } } as ResizeObserverEntry], this as unknown as ResizeObserver)) }
    unobserve() {}
    disconnect() {}
  })
  render(<V5Thread sessionId="s" turns={[{ id: "t", role: "assistant", parts: [], timestamp: new Date(0), isStreaming: false }]} turnKeys={["t"]} renderTurn={() => <p>Newest reply</p>} isStreaming pinNonce={0} pinTurnId={null} />)
  const scroller = screen.getByText("Newest reply").parentElement!.parentElement!.parentElement!
  let height = 400
  Object.defineProperties(scroller, { clientHeight: { get: () => height }, scrollHeight: { get: () => 2000 } })
  const settle = () => act(async () => { await new Promise((done) => setTimeout(done, 30)) })
  act(() => resized.get(scroller)?.())
  scroller.scrollTop = 1599
  fireEvent.scroll(scroller)
  await settle()
  if (up) {
    scroller.style.overflow = "auto"
    fireEvent.wheel(scroller, { deltaY: -up })
    scroller.scrollTop = 1599 - up
    fireEvent.scroll(scroller)
    await settle()
  }
  height = 300
  act(() => resized.get(scroller)?.())
  await settle()
  if (up) expect(scroller.scrollTop).toBe(1599 - up)
  else expect(scroller.scrollTop).toBeGreaterThanOrEqual(1699)
})

/** A thread with real sizes: the browser keeps scrollTop in range and tells of every move a moment later, as it does. */
function phoneThread() {
  const runs: { el: Element; run: () => void }[] = []
  vi.stubGlobal("ResizeObserver", class {
    constructor(private run: ResizeObserverCallback) {}
    observe(el: Element) { runs.push({ el, run: () => this.run([{ contentRect: { height: size.content } } as ResizeObserverEntry], this as unknown as ResizeObserver) }) }
    unobserve() {}
    disconnect() {}
  })
  // The padding is not part of what an observer of the content hears about.
  const size = { window: 400, content: 300, padding: 24, spacer: 0 }
  const user: ChatTurn = { id: "u", role: "user", parts: [], timestamp: new Date(0), isStreaming: false }
  const reply: ChatTurn = { id: "a", role: "assistant", parts: [], timestamp: new Date(0), isStreaming: false }
  const thread = (turns: ChatTurn[], isStreaming: boolean) => <V5Thread sessionId="s" turns={turns} turnKeys={turns.map((t) => t.id)} renderTurn={(t) => <p>{t.role}</p>} isStreaming={isStreaming} pinNonce={turns.length ? 1 : 0} pinTurnId={turns.length ? "u" : null} />
  const view = render(thread([], false))
  const spacer = view.container.querySelector<HTMLElement>("[data-pin-spacer]")!
  const content = spacer.parentElement!, scroller = content.parentElement!
  let top = 0
  const range = () => Math.max(0, size.content + size.padding - size.window)
  const put = (to: number) => {
    const next = Math.min(Math.max(0, to), range())
    if (next === top) return
    top = next
    setTimeout(() => fireEvent.scroll(scroller), 0)
  }
  Object.defineProperties(scroller, {
    clientHeight: { get: () => size.window }, scrollHeight: { get: () => Math.max(size.content + size.padding, size.window) },
    scrollTop: { get: () => top, set: put },
    getBoundingClientRect: { value: () => ({ top: 0 }) },
  })
  Object.defineProperties(spacer, {
    offsetHeight: { get: () => size.spacer },
    getBoundingClientRect: { value: () => ({ top: size.content - size.spacer - top }) },
  })
  // A browser tells every observer the first size.
  act(() => { for (const { run } of [...runs]) run() })
  const settle = (ms = 60) => act(async () => { await new Promise((done) => setTimeout(done, ms)) })
  const resize = async (next: Partial<typeof size>, wait?: number) => {
    const was = { ...size }
    Object.assign(size, next)
    act(() => {
      put(top)
      for (const { el, run } of runs) if (el === scroller && size.window !== was.window || el === content && size.content !== was.content) run()
    })
    // The library goes on following for 350 ms after the content grew.
    await settle(wait ?? (size.content !== was.content ? 500 : 60))
  }
  return {
    scroller, size, resize, settle,
    show: (turns: "sent" | "writing" | "done") => act(() => view.rerender(thread(turns === "sent" ? [user] : [user, reply], turns !== "done"))),
    fromEnd: () => size.content + size.padding - size.window - top,
    replyBelow: () => size.content - size.spacer - top - size.window,
  }
}

// Android makes the window shorter. On an iPhone the page gets the same room by --keyboard-inset. Either way the tab
// bar goes first and the keyboard comes a moment later, or both at once.
it.each([["the keyboard a moment after the tab bar", true], ["both at once", false]])("keeps the end of a reply just written: %s", async (_name, first) => {
  const t = phoneThread()
  t.show("sent")
  await t.resize({ content: 700 })
  t.show("writing")
  await t.resize({ content: 1200 })
  t.show("done")
  t.scroller.scrollTop = 9999
  await t.settle()
  expect(t.fromEnd()).toBe(0)
  if (first) await t.resize({ window: 462, padding: 8 })
  await t.resize({ window: 126, padding: 8 })
  expect(t.fromEnd()).toBe(0)
})

// The library reaches the end and the line about the working agent goes in one frame: the scroll that follows says nothing new.
it.each([0, 40])("knows it is at the end when the reply's last change and the library's scroll come together, reader up %i px", async (up) => {
  const t = phoneThread()
  t.show("writing")
  await t.resize({ content: 700 })
  if (up) {
    t.scroller.style.overflow = "auto"
    fireEvent.wheel(t.scroller, { deltaY: -up })
    t.scroller.scrollTop -= up
    await t.settle()
  }
  const place = t.scroller.scrollTop
  await t.resize({ content: 1240 }, 0)
  if (!up) t.scroller.scrollTop = 9999
  t.show("done")
  await t.resize({ content: 1200 })
  await t.resize({ window: 462, padding: 8 })
  await t.resize({ window: 126, padding: 8 })
  if (up) expect(t.scroller.scrollTop).toBe(place)
  else expect(t.fromEnd()).toBe(0)
})

// An opened chat rides to its end. The tab bar goes meanwhile, and the browser puts the taller thread at its end.
it.each([0, 40])("keeps the end when the tab bar goes while the thread is still on its way there, reader up %i px", async (up) => {
  const t = phoneThread()
  t.show("done")
  await t.resize({ content: 1200 }, 0)
  t.scroller.scrollTop = 1200 + 24 - 400 - 30
  await t.settle(5)
  expect(t.fromEnd()).toBeGreaterThan(4)
  if (up) {
    t.scroller.style.overflow = "auto"
    fireEvent.wheel(t.scroller, { deltaY: -up })
    t.scroller.scrollTop -= up
    await t.settle()
  }
  await t.resize({ window: 462, padding: 8 })
  const place = t.scroller.scrollTop
  await t.resize({ window: 126, padding: 8 })
  if (up) expect(t.scroller.scrollTop).toBe(place)
  else expect(t.fromEnd()).toBe(0)
})

it("leaves a reader above the end there, also when the tab bar goes first and shows them the end", async () => {
  const t = phoneThread()
  t.show("done")
  await t.resize({ content: 1200 })
  t.scroller.scrollTop = 9999
  await t.settle()
  t.scroller.style.overflow = "auto"
  fireEvent.wheel(t.scroller, { deltaY: -40 })
  t.scroller.scrollTop = 1200 + 24 - 400 - 40
  await t.settle()
  await t.resize({ window: 462, padding: 8 })
  expect(t.fromEnd()).toBe(0)
  const place = t.scroller.scrollTop
  await t.resize({ window: 126 })
  expect(t.scroller.scrollTop).toBe(place)
})

it("shows the end of a short reply under a pinned message, but not while it is being written", async () => {
  for (const state of ["writing", "done"] as const) {
    const t = phoneThread()
    t.show(state)
    await t.resize({ content: 700, padding: 0, spacer: 200 })
    t.scroller.scrollTop = 9999
    await t.settle()
    expect(t.replyBelow()).toBe(-200)
    const place = t.scroller.scrollTop
    await t.resize({ window: 126 })
    if (state === "done") expect(t.replyBelow()).toBe(0)
    else expect(t.scroller.scrollTop).toBe(place)
  }
})

// An iPhone's keyboard and a turned phone change the height in several steps.
const STEPS = [{ window: 462, padding: 0 }, { window: 360, padding: 0 }, { window: 126, padding: 0 }]
const BAR_STEPS = [{ window: 462, padding: 8 }, { window: 440, padding: 8 }, { window: 360, padding: 8 }, { window: 200, padding: 8 }, { window: 126, padding: 8 }]
it.each([
  ["a short reply under a pinned message", { content: 700, padding: 0, spacer: 200 }, STEPS],
  ["the same after the tab bar went", { content: 700, padding: 24, spacer: 200 }, BAR_STEPS],
  ["a long reply", { content: 1200, padding: 24, spacer: 0 }, BAR_STEPS],
])("keeps the end in view through every step of the keyboard: %s", async (_name, size, steps) => {
  for (const up of [0, 40]) {
    const t = phoneThread()
    t.show("done")
    await t.resize(size)
    t.scroller.scrollTop = 9999
    await t.settle()
    if (up) {
      t.scroller.style.overflow = "auto"
      fireEvent.wheel(t.scroller, { deltaY: -up })
      t.scroller.scrollTop -= up
      await t.settle()
    }
    await t.resize(steps[0])
    const place = t.scroller.scrollTop
    for (const step of steps.slice(1)) {
      await t.resize(step)
      if (up) expect(t.scroller.scrollTop).toBe(place)
      else expect(t.replyBelow()).toBeLessThanOrEqual(0)
    }
  }
})

// Sizes, text and the library's own scrolls in any order. None of them is the reader, so the end stays the end.
it("keeps the end whatever comes before the keyboard, and in whatever order", async () => {
  let seed = 7
  const pick = (n: number) => { seed = (seed * 48271) % 2147483647; return seed % n }
  for (let walk = 0; walk < 25; walk++) {
    const t = phoneThread(), said: string[] = []
    t.show("writing")
    await t.resize({ content: 1200 }, 0)
    t.scroller.scrollTop = 9999
    await t.settle(5)
    for (let i = 0; i < 8; i++) {
      const next = [{ window: 462, padding: 8 }, { window: 400, padding: 24 }, { window: 430 }, { content: t.size.content + 40 }, { content: t.size.content - 30 }, { window: 462, content: t.size.content + 40 }, { window: 430, content: t.size.content - 30 }, null][pick(8)]
      said.push(JSON.stringify(next))
      if (next) await t.resize(next, pick(3) * 4)
      else t.scroller.scrollTop = 9999
      if (pick(4) === 0) t.show("done")
    }
    await t.resize({ window: 126, padding: 8 }, 0)
    expect(t.fromEnd(), said.join(" ")).toBeLessThanOrEqual(4)
    cleanup()
  }
}, 20_000)

it("leaves a reader who goes up while the reply grows and the finger is already gone", async () => {
  const t = phoneThread()
  t.show("writing")
  await t.resize({ content: 1200 })
  t.scroller.scrollTop = 9999
  await t.settle()
  fireEvent.touchMove(t.scroller)
  for (let i = 1; i <= 6; i++) {
    t.scroller.scrollTop -= 60
    await t.resize({ content: 1200 + i * 20 }, 20)
  }
  await t.resize({ window: 462, padding: 8 })
  // Read at once: on a slow machine the library may still be following the new text, and that is not what the keyboard does.
  const place = t.scroller.scrollTop
  const keyboard = t.resize({ window: 126, padding: 8 })
  expect(t.scroller.scrollTop).toBe(place)
  await keyboard
})

it("leaves a reader who came to a message by a link", async () => {
  const t = phoneThread()
  t.show("done")
  await t.resize({ content: 1200 }, 0)
  act(() => { window.dispatchEvent(new CustomEvent(MESSAGE_ANCHOR_EVENT, { detail: { sessionId: "s" } })) })
  t.scroller.scrollTop = 300
  await t.settle()
  await t.resize({ window: 126, padding: 8 })
  expect(t.scroller.scrollTop).toBe(300)
})

// Recorded on a phone-sized window: the message box lost its focus as the reply ended, so the tab bar came back while
// the thread was still 375 px from its end. The browser put it there, it rested, and the keyboard came 1.5 s later.
it("knows it rests at the end when the tab bar came back in the middle of the ride", async () => {
  const t = phoneThread()
  t.show("writing")
  await t.resize({ window: 462, padding: 8, content: 1311 }, 0)
  t.scroller.scrollTop = 727
  await t.settle(5)
  await t.resize({ content: 1622 }, 0)
  for (const top of [736, 765, 808]) { t.scroller.scrollTop = top; await t.settle(5) }
  t.show("done")
  // Its scroll is heard when the window is shorter already, and the observer comes after it.
  t.size.window = 400
  t.scroller.scrollTop = 848
  await t.settle(1)
  t.size.window = 462
  await t.resize({ window: 400, padding: 24, content: 1599 }, 5)
  t.scroller.scrollTop = 1223
  await t.settle(700)
  expect(t.fromEnd()).toBe(0)
  await t.resize({ window: 462, padding: 8 }, 300)
  await t.resize({ window: 126, padding: 8 })
  expect(t.fromEnd()).toBe(0)
})

// Find in page, a screen reader or a script: no wheel, finger or key. The reply grows in the same moment.
it.each(["the scroll", "the new size"])("leaves somebody taken up without any input while the reply grows, %s heard first", async (first) => {
  const resized = new Map<Element, () => void>()
  vi.stubGlobal("ResizeObserver", class {
    constructor(private run: ResizeObserverCallback) {}
    observe(el: Element) { resized.set(el, () => this.run([{ contentRect: { height: 0 } } as ResizeObserverEntry], this as unknown as ResizeObserver)) }
    unobserve() {}
    disconnect() {}
  })
  render(<V5Thread sessionId="s" turns={[{ id: "t", role: "assistant", parts: [], timestamp: new Date(0), isStreaming: false }]} turnKeys={["t"]} renderTurn={() => <p>Newest reply</p>} isStreaming={false} pinNonce={0} pinTurnId={null} />)
  const content = screen.getByText("Newest reply").parentElement!.parentElement!, scroller = content.parentElement!
  let height = 400, full = 1200
  Object.defineProperties(scroller, { clientHeight: { get: () => height }, scrollHeight: { get: () => full } })
  act(() => resized.get(scroller)?.())
  scroller.scrollTop = 800
  fireEvent.scroll(scroller)
  full = 1240
  scroller.scrollTop = 300
  if (first === "the new size") act(() => resized.get(content)?.())
  fireEvent.scroll(scroller)
  act(() => resized.get(content)?.())
  height = 300
  act(() => resized.get(scroller)?.())
  expect(scroller.scrollTop).toBe(300)
})

// The room under a pinned message is measured again and goes: at once with the keyboard, or a moment after it.
it.each([["at once with the keyboard", true], ["after the keyboard", false]])("keeps the end of a short reply when the room under it goes %s", async (_name, together) => {
  for (const up of [0, 40]) {
    const t = phoneThread()
    t.show("done")
    await t.resize({ content: 700, padding: 24, spacer: 200 })
    t.scroller.scrollTop = 9999
    await t.settle()
    if (up) {
      t.scroller.style.overflow = "auto"
      fireEvent.wheel(t.scroller, { deltaY: -up })
      t.scroller.scrollTop -= up
      await t.settle()
    }
    const place = t.scroller.scrollTop
    if (!together) await t.resize({ window: 200, padding: 8 })
    await t.resize({ window: 200, padding: 8, content: 500, spacer: 0 })
    await t.resize({ window: 126 })
    if (up) expect(t.scroller.scrollTop).toBe(place)
    else expect(t.replyBelow()).toBeLessThanOrEqual(0)
    cleanup()
  }
})

it("knows the browser's own move when the tab bar goes and the keyboard comes before anybody hears of it", async () => {
  const t = phoneThread()
  t.show("done")
  await t.resize({ content: 1200 })
  t.scroller.scrollTop = 9999
  await t.settle()
  // Taller for a moment: the browser moves the view up to fit, and only the shorter window is told.
  Object.assign(t.size, { window: 462, padding: 8 })
  t.scroller.scrollTop = 9999
  expect(t.fromEnd()).toBe(0)
  t.size.window = 400
  await t.resize({ window: 126, padding: 8 })
  expect(t.fromEnd()).toBe(0)
})

// The thread kept its end while it was shorter, so the browser moves it up again when the room comes back. The library
// took that for the reader and left what came later under the edge, also in a chat that had only been opened.
it.each([["a notice", 356], ["the keyboard", 126]])("goes on following after %s came and went", async (_name, shorter) => {
  for (const up of [0, 40]) {
    const t = phoneThread()
    t.show("done")
    await t.resize({ content: 1200 })
    t.scroller.scrollTop = 9999
    await t.settle()
    if (up) {
      t.scroller.style.overflow = "auto"
      fireEvent.wheel(t.scroller, { deltaY: -up })
      t.scroller.scrollTop -= up
      await t.settle()
    }
    const place = t.scroller.scrollTop
    await t.resize({ window: shorter })
    await t.resize({ window: 400 })
    await t.resize({ content: 2100 })
    if (up) expect(t.scroller.scrollTop).toBe(place)
    // It rides there, on a slow machine for longer, and stops a pixel short.
    else await waitFor(() => expect(t.fromEnd()).toBeLessThan(2))
    cleanup()
  }
})

// The library ignores a scroll that comes with new text, and took somebody back to the end with the next line.
it("leaves somebody taken up by find in page while the reply goes on", async () => {
  const t = phoneThread()
  t.show("writing")
  await t.resize({ content: 1200 })
  t.scroller.scrollTop = 9999
  await t.settle()
  expect(t.fromEnd()).toBeLessThanOrEqual(1)
  t.scroller.scrollTop = 300
  const growing = t.resize({ content: 1240 })
  expect(t.scroller.scrollTop).toBe(300)
  await growing
  expect(t.scroller.scrollTop).toBe(300)
  await t.resize({ content: 1280 })
  expect(t.scroller.scrollTop).toBe(300)
})

it("goes on following the reply after a tap in the message box took the tab bar away", async () => {
  const t = phoneThread()
  t.show("writing")
  await t.resize({ content: 1200 })
  t.scroller.scrollTop = 9999
  await t.settle()
  await t.resize({ window: 462, padding: 8 })
  expect(t.fromEnd()).toBeLessThan(2)
  for (const content of [1300, 1400]) await t.resize({ content })
  // It rides there, on a slow machine for longer, and the library stops a pixel short.
  await waitFor(() => expect(t.fromEnd()).toBeLessThan(2))
  // The keyboard, and more text above it.
  await t.resize({ window: 126, padding: 8 })
  await t.resize({ content: 1500 })
  await waitFor(() => expect(t.fromEnd()).toBeLessThan(2))
})

it("does not follow the reply for a reader who went up", async () => {
  const t = phoneThread()
  t.show("writing")
  await t.resize({ content: 1200 })
  t.scroller.scrollTop = 9999
  await t.settle()
  fireEvent.wheel(t.scroller, { deltaY: -200 })
  t.scroller.scrollTop -= 200
  await t.settle()
  const place = t.scroller.scrollTop
  await t.resize({ window: 462, padding: 8 })
  await t.resize({ content: 1300 })
  expect(t.scroller.scrollTop).toBe(place)
})
