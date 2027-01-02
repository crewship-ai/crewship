import { describe, it, expect, vi } from "vitest"
import { HISTORY_NAVIGATION_GUARD_SCRIPT, registerHistoryNavigationGuard } from "../navigation-history-guard"

it("asks registered guards before a later router listener can unmount the editor", () => {
  const isolated = Object.assign(new EventTarget(), {
    history: { state: null, replaceState: vi.fn(), pushState: vi.fn(), go: vi.fn() },
    location: { href: "http://t.test/" },
  })
  // Execute the exact static head script without changing the shared DOM.
  new Function("window", HISTORY_NAVIGATION_GUARD_SCRIPT)(isolated)
  vi.stubGlobal("window", isolated)
  const router = vi.fn()
  window.addEventListener("popstate", router)
  const guard = vi.fn(() => false)
  const unregister = registerHistoryNavigationGuard(guard)
  try {
    window.dispatchEvent(new PopStateEvent("popstate"))
    expect(guard).toHaveBeenCalledOnce()
    expect(router).not.toHaveBeenCalled()
    guard.mockReturnValue(true)
    window.dispatchEvent(new PopStateEvent("popstate"))
    expect(router).toHaveBeenCalledOnce()
    unregister()
    window.dispatchEvent(new PopStateEvent("popstate"))
    expect(router).toHaveBeenCalledTimes(2)
    expect(guard).toHaveBeenCalledTimes(2)
  } finally {
    unregister()
    window.removeEventListener("popstate", router)
    vi.unstubAllGlobals()
  }
})


it.each([-1, -2, 1])("restores a declined traversal (%s) without deleting Forward entries", (delta) => {
  // A real traversal stack: push truncates Forward, go does not. Execute the
  // production bootstrap against it, including the compensating popstate.
  const target = new EventTarget()
  const entries: { state: Record<string, unknown>; url: string }[] = [{ state: {}, url: "/before" }]
  let position = 0
  const fakeWindow = Object.assign(target, {
    setTimeout: window.setTimeout.bind(window),
    clearTimeout: window.clearTimeout.bind(window),
    location: { get href() { return entries[position].url } },
    history: {
      get state() { return entries[position].state },
      replaceState(state: Record<string, unknown>, _title: string, url?: string) {
        entries[position] = { state, url: url ?? entries[position].url }
      },
      pushState(state: Record<string, unknown>, _title: string, url: string) {
        entries.splice(position + 1)
        entries.push({ state, url })
        position++
      },
      go(amount: number) {
        position += amount
        target.dispatchEvent(new PopStateEvent("popstate", { state: entries[position].state }))
      },
    },
    __crewshipHistoryGuards: undefined as Set<(event: PopStateEvent) => boolean> | undefined,
  })
  new Function("window", HISTORY_NAVIGATION_GUARD_SCRIPT)(fakeWindow)
  fakeWindow.history.pushState({ retained: "middle" }, "", "/middle")
  fakeWindow.history.pushState({ retained: "editor" }, "", "/editor")
  fakeWindow.history.pushState({ retained: "future" }, "", "/future")
  fakeWindow.history.go(-1)
  const router = vi.fn()
  target.addEventListener("popstate", router)
  const guard = vi.fn(() => false)
  fakeWindow.__crewshipHistoryGuards!.add(guard)
  const originalEntries = structuredClone(entries)
  fakeWindow.history.go(delta)
  expect(guard).toHaveBeenCalledOnce()
  expect(guard).toHaveBeenCalledWith(expect.anything(), { index: 2, href: "/editor" })
  expect(router).not.toHaveBeenCalled()
  expect(position).toBe(2)
  expect(entries).toEqual(originalEntries)
  guard.mockReturnValue(true)
  fakeWindow.history.go(1)
  expect(entries[position].url).toBe("/future")
  expect(entries[position].state.retained).toBe("future")
  expect(router).toHaveBeenCalledOnce()
})


describe("a page that writes to the history while a held step is undone", () => {
  // Traversals answer later, like in a browser: the page can run in between.
  function page() {
    const target = new EventTarget()
    let entries: { state: Record<string, unknown>; url: string }[] = [{ state: {}, url: "/start" }]
    let position = 0
    const going: number[] = []
    const fake = Object.assign(target, {
      setTimeout: window.setTimeout.bind(window),
      clearTimeout: window.clearTimeout.bind(window),
      location: { get href() { return entries[position].url } },
      history: {
        get state() { return entries[position].state },
        replaceState(state: Record<string, unknown>, _title: string, url?: string) {
          entries[position] = { state, url: url ?? entries[position].url }
        },
        pushState(state: Record<string, unknown>, _title: string, url: string) {
          entries = [...entries.slice(0, position + 1), { state, url }]
          position++
        },
        go(amount: number) { going.push(amount) },
      },
      __crewshipHistoryGuards: undefined as Set<(event: PopStateEvent) => boolean> | undefined,
    })
    new Function("window", HISTORY_NAVIGATION_GUARD_SCRIPT)(fake)
    fake.history.pushState({}, "", "/list")
    fake.history.pushState({}, "", "/edit")
    let dirty = true
    fake.__crewshipHistoryGuards!.add(() => !dirty)
    const step = () => {
      position = Math.min(entries.length - 1, Math.max(0, position + going.shift()!))
      target.dispatchEvent(new PopStateEvent("popstate", { state: entries[position].state }))
    }
    return {
      history: fake.history,
      urls: () => entries.map((entry) => entry.url),
      at: () => entries[position].url,
      saved: () => { dirty = false },
      step,
      /** Runs every step asked for, and says how many there were. */
      settle() {
        let steps = 0
        while (going.length && steps < 100) { step(); steps++ }
        return steps
      },
      loseEntriesAbove() { entries = entries.slice(0, position + 1) },
    }
  }

  it.each(["pushState", "replaceState"] as const)("puts a %s where the page was, and the next Back ends", (write) => {
    const p = page()
    p.history.go(-1)
    p.step() // held: the step back to /edit is under way
    p.history[write]({}, "", "/saved")
    p.settle()
    expect(p.urls()).toEqual(["/start", "/list", ...(write === "pushState" ? ["/edit"] : []), "/saved"])
    expect(p.at()).toBe("/saved")

    p.history.go(-1)
    expect(p.settle(), "the next held Back did not return in one step").toBe(2)
    expect(p.at()).toBe("/saved")

    p.saved()
    p.history.go(-1)
    p.settle()
    expect(p.at()).toBe(write === "pushState" ? "/edit" : "/list")
  })

  it("stops when the entry to return to is gone", () => {
    const p = page()
    p.history.go(-1)
    p.step()
    p.loseEntriesAbove()
    expect(p.settle()).toBeLessThan(15)
    p.history.pushState({}, "", "/next")
    expect(p.at(), "the history stayed blocked").toBe("/next")
  })
})
