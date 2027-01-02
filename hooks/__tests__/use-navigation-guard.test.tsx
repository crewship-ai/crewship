import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, cleanup, render, renderHook } from "@testing-library/react"
import * as React from "react"

const push = vi.fn()
vi.mock("next/navigation", () => ({ useRouter: () => ({ push, replace: vi.fn(), prefetch: vi.fn(), back: vi.fn() }) }))

import {
  OPENS_IN_PAGE,
  useGuardedRouter,
  guardNavigation,
  interceptableHref,
  navigationAllowed,
  registerNavigationGuard,
  useNavigationGuard,
  type NavigationGuard,
} from "@/hooks/use-navigation-guard"

/**
 * The counter-review's R3: the editor guarded its own address, Back, reload and
 * the workspace switcher, and every other link in the application walked
 * straight past it. The global sidebar is plain `next/link`, so clicking
 * Routines is a client-side navigation — not a reload, not a popstate — and the
 * editor unmounted with the half-typed form inside it.
 *
 * These tests pin both halves: the question is asked for an in-app link, and it
 * is *not* asked for the clicks a person means as "take me out of here".
 */

/**
 * Dispatches a click and reports what the interceptor made of it.
 *
 * The verdict is taken *during* dispatch, the way the real listener sees it:
 * an event's `target` does not outlive its dispatch here, so asking afterwards
 * answers null for every click and would have made this whole file pass
 * vacuously.
 */
function clickLink(attrs: Record<string, string>, init: MouseEventInit = {}) {
  const a = document.createElement("a")
  for (const [k, v] of Object.entries(attrs)) a.setAttribute(k, v)
  a.textContent = "go"
  document.body.appendChild(a)
  let verdict: string | null = null
  const probe = (e: Event) => {
    verdict = interceptableHref(e as MouseEvent)
  }
  document.addEventListener("click", probe, true)
  const event = new MouseEvent("click", { bubbles: true, cancelable: true, button: 0, ...init })
  a.dispatchEvent(event)
  document.removeEventListener("click", probe, true)
  a.remove()
  return { event, verdict: verdict as string | null }
}

beforeEach(() => {
  push.mockReset()
  window.history.replaceState(null, "", "/pages/operations-lab?mode=edit")
})
afterEach(cleanup)

describe("interceptableHref", () => {
  it("leaves a link that opens inside this page to its own handler, and only that one", () => {
    expect(clickLink({ href: "/artifacts/a1", ...OPENS_IN_PAGE }).verdict).toBeNull()
    expect(clickLink({ href: "/artifacts/a2" }).verdict).toBe("/artifacts/a2")
  })
  it("claims an ordinary in-app link", () => {
    expect(clickLink({ href: "/routines" }).verdict).toBe("/routines")
  })

  const ignored: Array<{ name: string; attrs: Record<string, string>; init?: MouseEventInit }> = [
    { name: "a new tab", attrs: { href: "/routines", target: "_blank" } },
    { name: "a download", attrs: { href: "/export.yaml", download: "" } },
    { name: "another origin", attrs: { href: "https://example.invalid/x" } },
    { name: "an in-page anchor", attrs: { href: "#section" } },
    { name: "a command-click", attrs: { href: "/routines" }, init: { metaKey: true } },
    { name: "a control-click", attrs: { href: "/routines" }, init: { ctrlKey: true } },
    { name: "a middle click", attrs: { href: "/routines" }, init: { button: 1 } },
    { name: "the address already open", attrs: { href: "/pages/operations-lab?mode=edit" } },
  ]
  for (const c of ignored) {
    it(`leaves ${c.name} alone`, () => {
      expect(clickLink(c.attrs, c.init).verdict).toBeNull()
    })
  }

  it("leaves a click something else already handled alone", () => {
    const a = document.createElement("a")
    a.setAttribute("href", "/routines")
    document.body.appendChild(a)
    // Prevented in the capture phase, so it is already handled by the time the
    // interceptor is asked.
    a.addEventListener("click", (e) => e.preventDefault(), true)
    let verdict: string | null = "unset"
    const probe = (e: Event) => {
      verdict = interceptableHref(e as MouseEvent)
    }
    document.addEventListener("click", probe)
    a.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, button: 0 }))
    document.removeEventListener("click", probe)
    a.remove()
    expect(verdict).toBeNull()
  })
})

describe("navigationAllowed", () => {
  it("is true with nothing registered", () => {
    expect(navigationAllowed(vi.fn())).toBe(true)
  })

  it("treats a guard that throws as allowing, so one broken guard cannot wedge the app", () => {
    const off = registerNavigationGuard(() => {
      throw new Error("boom")
    })
    expect(navigationAllowed(vi.fn())).toBe(true)
    off()
  })

  it("hands the refusing guard the retry that performs what it refused", () => {
    const retry = vi.fn()
    let captured: (() => void) | null = null
    const off = registerNavigationGuard((r) => {
      captured = r
      return false
    })
    expect(navigationAllowed(retry)).toBe(false)
    expect(captured).not.toBeNull()
    captured!()
    expect(retry).toHaveBeenCalledTimes(1)
    off()
  })
})

describe("useGuardedRouter over programmatic navigation", () => {
  // The capture listener only ever sees anchors. The dashboard chrome the
  // editor lives inside navigates without one — the command palette, the
  // activity bell and the inbox bell all call `router.push` — so closing R3
  // for links alone left the same hole one layer further in.
  it("asks before a push, and does not navigate when refused", () => {
    const off = registerNavigationGuard(() => false)
    const { result } = renderHook(() => useGuardedRouter())
    act(() => result.current.push("/routines"))
    expect(push).not.toHaveBeenCalled()
    off()
  })

  it("performs the push once the guard's retry is called", () => {
    let retry: (() => void) | null = null
    const off = registerNavigationGuard(r => {
      retry = r
      return false
    })
    const { result } = renderHook(() => useGuardedRouter())
    act(() => result.current.push("/routines"))
    expect(push).not.toHaveBeenCalled()
    act(() => retry!())
    expect(push).toHaveBeenCalledWith("/routines")
    off()
  })

  it("pushes straight through when nothing is guarding", () => {
    const { result } = renderHook(() => useGuardedRouter())
    act(() => result.current.push("/routines"))
    expect(push).toHaveBeenCalledWith("/routines")
  })
})

describe("useNavigationGuard over application links", () => {
  function arm(guard: NavigationGuard, enabled = true) {
    return renderHook(({ g, e }: { g: NavigationGuard; e: boolean }) => useNavigationGuard(g, e), {
      initialProps: { g: guard, e: enabled },
    })
  }

  it("stops an in-app link when the guard refuses, and does not navigate", () => {
    arm(() => false)
    expect(clickLink({ href: "/routines" }).event.defaultPrevented).toBe(true)
    expect(push).not.toHaveBeenCalled()
  })

  it("performs the refused navigation once the guard's retry is called", () => {
    let retry: (() => void) | null = null
    arm((r) => {
      retry = r
      return false
    })
    clickLink({ href: "/routines" })
    expect(push).not.toHaveBeenCalled()
    retry!()
    expect(push).toHaveBeenCalledWith("/routines")
  })

  it("lets the link through when the guard allows", () => {
    arm(() => true)
    expect(clickLink({ href: "/routines" }).event.defaultPrevented).toBe(false)
    // Next's own handler navigates; this module does not push in that case.
    expect(push).not.toHaveBeenCalled()
  })

  it("never claims a new tab, even while refusing everything", () => {
    arm(() => false)
    expect(clickLink({ href: "/routines", target: "_blank" }).event.defaultPrevented).toBe(false)
  })

  it("stops asking once the guard is disarmed", () => {
    const { rerender } = arm(() => false)
    expect(clickLink({ href: "/routines" }).event.defaultPrevented).toBe(true)
    rerender({ g: () => false, e: false })
    expect(clickLink({ href: "/routines" }).event.defaultPrevented).toBe(false)
  })

  it("stops asking once the component unmounts", () => {
    const { unmount } = arm(() => false)
    expect(clickLink({ href: "/routines" }).event.defaultPrevented).toBe(true)
    unmount()
    expect(clickLink({ href: "/routines" }).event.defaultPrevented).toBe(false)
  })

  it("asks before Next's own click handler gets to start the navigation", () => {
    // Capture phase is the whole mechanism: a bubble-phase listener would run
    // after the framework had already begun, and preventDefault would be a
    // promise kept too late.
    const inner = vi.fn()
    arm(() => false)
    function Nav() {
      return (
        <a href="/routines" onClick={inner}>
          Routines
        </a>
      )
    }
    const { container } = render(<Nav />)
    act(() => {
      container.querySelector("a")!.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, button: 0 }))
    })
    expect(inner).not.toHaveBeenCalled()
  })
})

describe("two surfaces with unsaved work", () => {
  /** A surface that holds the navigation and asks; `answers` are the retries it was given. */
  const surface = () => {
    const answers: Array<() => void> = []
    const guard = vi.fn((retry: () => void) => { answers.push(retry); return false })
    return { guard, leave: () => answers.at(-1)!() }
  }
  const setup = () => {
    const first = surface(), second = surface()
    return { first, second, off: [registerNavigationGuard(first.guard), registerNavigationGuard(second.guard)] }
  }
  const ways = [
    ["a link", () => { clickLink({ href: "/routines" }) }, () => push],
    ["a push", () => { const { result, unmount } = renderHook(() => useGuardedRouter()); result.current.push("/routines"); unmount() }, () => push],
    ["a move kept in state", () => guardNavigation(moved), () => moved],
  ] as const
  const moved = vi.fn()
  beforeEach(() => { moved.mockReset() })

  it.each(ways)("%s goes only after both agreed, each asked once", (way, go, gone) => {
    const listener = way === "a link" ? renderHook(() => useNavigationGuard(() => true, true)) : undefined
    const { first, second, off } = setup()
    try {
      go()
      expect(first.guard).toHaveBeenCalledOnce()
      expect(second.guard).not.toHaveBeenCalled()
      first.leave()
      expect(second.guard).toHaveBeenCalledOnce()
      expect(gone()).not.toHaveBeenCalled()
      second.leave()
      expect(gone()).toHaveBeenCalledOnce()
      expect(first.guard).toHaveBeenCalledOnce()
      expect(second.guard).toHaveBeenCalledOnce()
    } finally { off.forEach(end => end()); listener?.unmount() }
  })

  // Every surface brings its own hook, so there is more than one of them on the page.
  describe("each with its own hook", () => {
    const arm = (guard: NavigationGuard) => renderHook(() => useNavigationGuard(guard, true))

    it("asks each once when both agree at once", () => {
      const guards = [vi.fn(() => true), vi.fn(() => true)], hooks = guards.map(arm)
      try {
        expect(clickLink({ href: "/routines" }).event.defaultPrevented).toBe(false)
        for (const guard of guards) expect(guard).toHaveBeenCalledOnce()
        expect(push).not.toHaveBeenCalled()
      } finally { hooks.forEach(hook => hook.unmount()) }
    })

    it.each([0, 1])("asks each once and goes once when %i has to save first", waits => {
      const slow = surface(), quick = vi.fn(() => true)
      const hooks = (waits === 0 ? [slow.guard, quick] : [quick, slow.guard]).map(arm)
      try {
        expect(clickLink({ href: "/routines" }).event.defaultPrevented).toBe(true)
        expect(push).not.toHaveBeenCalled()
        slow.leave()
        expect(push).toHaveBeenCalledOnce()
        expect(slow.guard).toHaveBeenCalledOnce()
        expect(quick).toHaveBeenCalledOnce()
      } finally { hooks.forEach(hook => hook.unmount()) }
    })

    it("asks each once and goes once when both have to save first", () => {
      const first = surface(), second = surface(), hooks = [first.guard, second.guard].map(arm)
      try {
        expect(clickLink({ href: "/routines" }).event.defaultPrevented).toBe(true)
        first.leave()
        expect(push).not.toHaveBeenCalled()
        second.leave()
        expect(push).toHaveBeenCalledExactlyOnceWith("/routines")
        expect(first.guard).toHaveBeenCalledOnce()
        expect(second.guard).toHaveBeenCalledOnce()
      } finally { hooks.forEach(hook => hook.unmount()) }
    })

    it.each([0, 1])("still asks the other once %i is gone", gone => {
      const guards = [vi.fn(() => false), vi.fn(() => false)], hooks = guards.map(arm)
      try {
        hooks[gone].unmount()
        expect(clickLink({ href: "/routines" }).event.defaultPrevented).toBe(true)
        expect(guards[gone]).not.toHaveBeenCalled()
        expect(guards[1 - gone]).toHaveBeenCalledOnce()
      } finally { hooks.forEach(hook => hook.unmount()) }
      expect(clickLink({ href: "/routines" }).event.defaultPrevented).toBe(false)
    })
  })

  it.each([0, 1])("goes nowhere when one of them stays (%i)", stays => {
    const { first, second, off } = setup()
    try {
      expect(navigationAllowed(moved)).toBe(false)
      if (stays === 1) { first.leave(); expect(second.guard).toHaveBeenCalledOnce() }
      expect(moved).not.toHaveBeenCalled()
      // Asked for again, everybody is asked anew.
      expect(navigationAllowed(moved)).toBe(false)
      expect(first.guard).toHaveBeenCalledTimes(2)
    } finally { off.forEach(end => end()) }
  })

  it("asks nobody who is gone by then, and whoever came meanwhile", () => {
    const { first, second, off } = setup(), late = surface()
    try {
      navigationAllowed(moved)
      off[1]()
      const end = registerNavigationGuard(late.guard)
      try {
        first.leave()
        expect(second.guard).not.toHaveBeenCalled()
        expect(late.guard).toHaveBeenCalledOnce()
        expect(moved).not.toHaveBeenCalled()
        late.leave()
        expect(moved).toHaveBeenCalledOnce()
      } finally { end() }
    } finally { off.forEach(end => end()) }
  })

  it("asks a surface again that registered anew after it agreed", () => {
    const { first, second, off } = setup()
    try {
      navigationAllowed(moved)
      first.leave()
      off[0]()
      off[0] = registerNavigationGuard(first.guard)
      second.leave()
      expect(first.guard).toHaveBeenCalledTimes(2)
      expect(moved).not.toHaveBeenCalled()
      first.leave()
      expect(moved).toHaveBeenCalledOnce()
    } finally { off.forEach(end => end()) }
  })
})

describe("a surface that is taken away", () => {
  it("refuses nothing from the moment it is gone from the page", () => {
    const refuse: NavigationGuard = () => false
    const Editor = () => { useNavigationGuard(refuse, true); return null }
    const seen: boolean[] = []
    const Page = ({ open }: { open: boolean }) => {
      // Runs with the paint that no longer has the editor; effects that wait until after it come later.
      React.useLayoutEffect(() => { seen.push(navigationAllowed(() => {})) }, [open])
      return open ? <Editor /> : null
    }
    const view = render(<Page open />)
    view.rerender(<Page open={false} />)
    expect(seen).toEqual([false, true])
  })
})
