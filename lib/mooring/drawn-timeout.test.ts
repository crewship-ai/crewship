import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { drawnTimeout, frameDrawn } from "./drawn-timeout"

beforeEach(() => { vi.useFakeTimers() })
afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks(); document.body.replaceChildren() })

it("expires on time while the editor is drawn, and never once cancelled", () => {
  const expire = vi.fn(), other = vi.fn()
  drawnTimeout(expire, 1_050); const cancel = drawnTimeout(other, 1_050)
  vi.advanceTimersByTime(1_000); expect(expire).not.toHaveBeenCalled(); cancel()
  vi.advanceTimersByTime(50); expect(expire).toHaveBeenCalledOnce()
  vi.advanceTimersByTime(60_000); expect(expire).toHaveBeenCalledOnce(); expect(other).not.toHaveBeenCalled()
})

it("gives an editor that was not drawn its whole time once it is", () => {
  let drawn = true
  const expire = vi.fn(); drawnTimeout(expire, 10_000, () => drawn)
  vi.advanceTimersByTime(9_000); drawn = false
  vi.advanceTimersByTime(600_000); expect(expire).not.toHaveBeenCalled()
  drawn = true
  vi.advanceTimersByTime(9_900); expect(expire).not.toHaveBeenCalled()
  vi.advanceTimersByTime(300); expect(expire).toHaveBeenCalledOnce()
})

it("knows a frame in a closed panel, in a background tab and out of view from one that is drawn", () => {
  const frame = document.body.appendChild(document.createElement("iframe"))
  const at = (top: number) => vi.spyOn(frame, "getBoundingClientRect").mockReturnValue(DOMRect.fromRect?.({ x: 0, y: top, width: 300, height: 200 }) ?? { left: 0, right: 300, top, bottom: top + 200, width: 300, height: 200 } as DOMRect)
  at(10); expect(frameDrawn(frame)).toBe(true)
  at(5_000); expect(frameDrawn(frame)).toBe(false)
  at(10); Object.assign(frame, { checkVisibility: () => false }); expect(frameDrawn(frame)).toBe(false)
  Object.assign(frame, { checkVisibility: () => true }); expect(frameDrawn(frame)).toBe(true)
  vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden"); expect(frameDrawn(frame)).toBe(false)
})
