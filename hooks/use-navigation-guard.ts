"use client"

import * as React from "react"
import { useLayoutEffect } from "react"
import { useRouter } from "next/navigation"

/**
 * A place for a surface to say "not yet" to a navigation it does not own.
 *
 * The Pages editor guards its own address — every section change, Page change
 * and Back goes through one function that asks before it moves. Two ways out
 * of it are not on that path, and both lose typed work silently:
 *
 *   - the workspace switcher, which is client state in `use-workspace` with no
 *     navigation and no reload, so the editor was simply re-keyed;
 *   - **every other link in the application**. The global sidebar, the toolbar
 *     and the mobile menu are plain `next/link`, so clicking Routines is a
 *     client-side navigation that is neither a reload nor a popstate: the
 *     editor unmounts and the half-typed form goes with it. Guarding the
 *     switcher alone left that wide open (counter-review R3).
 *
 * So the interception lives here rather than in each navigation component.
 * One capture-phase listener, installed only while a guard is actually
 * registered, covers links this module has never heard of — which is the point:
 * a surface that grows a new way out should not be able to forget about it.
 *
 * A guard returns `false` to refuse, and is handed a `retry` closure that
 * performs the navigation it just refused. Refusing is a plain boolean rather
 * than a promise because the caller must abandon the navigation
 * synchronously, before any state moves; `retry` is how the answer to the
 * question the guard asks gets applied afterwards.
 */
export type NavigationGuard = (retry: () => void) => boolean

// One entry per registration, not per function: a surface that registers again after it agreed may hold new work.
const guards = new Set<{ guard: NavigationGuard; closer?: object | null }>()

/**
 * The Close of the document this is inside of, for a surface that puts something else in that document's place. It runs
 * that Close, which saves and asks by itself: the document's guard is then not asked as well, everyone else's is.
 */
export const DocumentCloser = React.createContext<object | null>(null)

/** Returns an unregister function. */
export function registerNavigationGuard(guard: NavigationGuard, closer?: object | null): () => void {
  const entry = { guard, closer }
  guards.add(entry)
  return () => {
    guards.delete(entry)
  }
}

/**
 * True when every registered guard allows the navigation. A guard that throws
 * is treated as allowing it: a broken guard must not be able to wedge the
 * whole application into a state where nothing can be navigated away from.
 *
 * Two surfaces can hold unsaved work at once. The `retry` a guard gets goes on
 * with the others that are registered by then, and `retry` itself runs only
 * after the last one agreed. Whoever agreed is not asked again.
 *
 * `closers`: whose guards are not asked: the document that `retry` closes through its own Close, see `DocumentCloser`,
 * and one that `retry` only shows again.
 */
export function navigationAllowed(retry: () => void, ...closers: (object | null | undefined)[]): boolean {
  const agreed = new Set<object>()
  const ask = (): boolean => {
    for (const entry of Array.from(guards)) {
      if (agreed.has(entry) || !guards.has(entry) || entry.closer && closers.includes(entry.closer)) continue
      try {
        if (!entry.guard(() => { agreed.add(entry); if (ask()) retry() })) return false
      } catch {
        // Deliberately ignored; see above.
      }
      agreed.add(entry)
    }
    return true
  }
  return ask()
}

/**
 * Run `go` now, or once the person agreed to leave their unsaved edits. For a
 * move that is not a router push: a selection kept in the address or in state.
 */
export function guardNavigation(go: () => void): void {
  if (navigationAllowed(go)) go()
}

/**
 * A router whose `push` asks the same question a link click does.
 *
 * The capture listener only sees anchors, and the dashboard chrome the editor
 * lives inside navigates without one: the command palette, the activity bell
 * and the inbox bell all call `router.push` directly. Closing R3 for links
 * alone left those three walking past the guard — which is exactly the shape
 * of the finding it was meant to close, one layer further in.
 *
 * Use it in place of `useRouter()` anywhere a push can leave a surface that
 * may be holding unsaved work. `replace`, `back` and the rest are passed
 * through untouched; only `push` asks.
 */
export function useGuardedRouter(): ReturnType<typeof useRouter> {
  const router = useRouter()
  return React.useMemo(
    () => ({
      ...router,
      // Forwarded exactly as received. Passing an explicit `undefined` for an
      // omitted second argument changes the observable call and broke two
      // tests that assert the shape of it — a wrapper has no business
      // rewriting what it is asked to pass on.
      push: ((...args: Parameters<typeof router.push>) => {
        if (navigationAllowed(() => router.push(...args))) router.push(...args)
      }) as typeof router.push,
    }),
    [router],
  )
}

/**
 * For a link whose own click handler opens its target inside this page, where what is open is asked before it is
 * replaced. When it leaves the page after all, it has to go through `useGuardedRouter`.
 */
export const OPENS_IN_PAGE = { "data-opens-in-page": "" }

/**
 * Which clicks are this module's business.
 *
 * Deliberately narrow: anything a person could reasonably expect to escape the
 * page entirely — a new tab, a download, another origin — is left alone. A
 * guard exists to protect unsaved work inside this app, not to trap a cursor.
 */
export function interceptableHref(event: MouseEvent): string | null {
  if (event.defaultPrevented) return null
  // Anything but an unmodified primary click is "open this somewhere else".
  if (event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return null
  const target = event.target
  if (!(target instanceof Element)) return null
  const anchor = target.closest("a")
  if (!(anchor instanceof HTMLAnchorElement)) return null
  if (anchor.hasAttribute("download") || anchor.hasAttribute("data-opens-in-page")) return null
  const explicitTarget = anchor.getAttribute("target")
  if (explicitTarget !== null && explicitTarget !== "_self") return null
  const href = anchor.getAttribute("href")
  if (href === null || href === "" || href.startsWith("#")) return null
  let url: URL
  try {
    url = new URL(anchor.href, window.location.href)
  } catch {
    return null
  }
  if (url.origin !== window.location.origin) return null
  // Going where you already are is not leaving.
  if (url.pathname + url.search === window.location.pathname + window.location.search) return null
  return url.pathname + url.search + url.hash
}

type Router = ReturnType<typeof useRouter>

// One listener for the page, however many surfaces registered: with one each, a click both agreed to was asked about twice.
const armed = new Set<{ router: Router }>()

function onLinkClick(event: MouseEvent): void {
  const href = interceptableHref(event)
  if (href === null) return
  const router = Array.from(armed).at(-1)?.router
  if (!router) return
  // The listener is on capture so the decision happens before Next's own
  // handler starts the navigation; `stopPropagation` is what keeps it
  // from starting at all when a guard refuses.
  if (navigationAllowed(() => router.push(href))) return
  event.preventDefault()
  event.stopPropagation()
}

/**
 * Register for the lifetime of a component, and while registered, put the same
 * question in front of every in-app link.
 */
export function useNavigationGuard(guard: NavigationGuard, enabled: boolean, closer?: object | null): void {
  const router = useRouter()
  // With what is drawn, not some time after it: a surface that is gone from the page refuses nothing any more.
  useLayoutEffect(() => {
    if (!enabled) return
    const unregister = registerNavigationGuard(guard, closer), entry = { router }
    armed.add(entry)
    // Adding the same function again changes nothing.
    document.addEventListener("click", onLinkClick, true)
    return () => {
      armed.delete(entry)
      if (armed.size === 0) document.removeEventListener("click", onLinkClick, true)
      unregister()
    }
  }, [guard, enabled, router, closer])
}
