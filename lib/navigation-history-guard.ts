/** Must run in the document head before the router registers popstate handlers. */
export const HISTORY_NAVIGATION_GUARD_SCRIPT = `(() => {
  if (window.__crewshipHistoryGuards) return;
  const guards = window.__crewshipHistoryGuards = new Set();
  const history = window.history;
  const key = "__crewshipHistoryIndex";
  let current = Number.isInteger(history.state?.[key]) ? history.state[key] : 0;
  let href = window.location.href;
  let restoring = null;
  let stepsLeft = 0;
  // One entry at a time: after a pushState that raced with a traversal, Chromium
  // counts one entry too few until the next step and drops a longer one.
  const restoreFrom = index => history.go(restoring > index ? 1 : -1);
  // A write on the way back would land on an entry the page is only passing, or
  // remove the one it returns to. It waits for the arrival, a few milliseconds.
  const held = [];
  const restored = () => {
    window.clearTimeout(overdue);
    restoring = null;
    for (const write of held.splice(0)) write();
  };
  let overdue;
  const push = history.pushState.bind(history);
  const replace = history.replaceState.bind(history);
  replace({ ...history.state, [key]: current }, "");
  history.pushState = (state, title, url) => {
    if (restoring !== null) return void held.push(() => history.pushState(state, title, url));
    push({ ...state, [key]: current + 1 }, title, url);
    current += 1;
    href = window.location.href;
  };
  history.replaceState = (state, title, url) => {
    if (restoring !== null) return void held.push(() => history.replaceState(state, title, url));
    replace({ ...state, [key]: current }, title, url);
    href = window.location.href;
  };
  window.addEventListener("popstate", event => {
    const target = event.state?.[key];
    if (restoring !== null) {
      event.stopImmediatePropagation();
      if (Number.isInteger(target) && target !== restoring && stepsLeft-- > 0) restoreFrom(target);
      else {
        if (Number.isInteger(target)) current = target;
        href = window.location.href;
        restored();
      }
      return;
    }
    const left = { index: current, href };
    const arrive = () => {
      if (Number.isInteger(target)) current = target;
      href = window.location.href;
    };
    for (const guard of Array.from(guards).reverse()) {
      const answer = guard(event, left);
      if (answer === "quiet") {
        event.stopImmediatePropagation();
        arrive();
        return;
      }
      if (answer === false) {
        event.stopImmediatePropagation();
        if (Number.isInteger(target) && target !== current) {
          restoring = current;
          // Room for a few more Back presses on the way, and an end if the entry is gone.
          stepsLeft = Math.abs(current - target) + 8;
          overdue = window.setTimeout(restored, 1000);
          restoreFrom(target);
        }
        return;
      }
    }
    arrive();
  }, true);
})();`

/** true lets the traversal go, false undoes it, "quiet" keeps it and tells nobody, the router included. */
type HistoryGuard = (event: PopStateEvent, left?: HistoryPlace) => boolean | "quiet"

/** Where the page stood when the traversal arrived. Only the dispatcher in the document head knows it. */
type HistoryPlace = { index: number; href: string }

declare global {
  interface Window {
    __crewshipHistoryGuards?: Set<HistoryGuard>
  }
}

export function registerHistoryNavigationGuard(guard: HistoryGuard): () => void {
  const guards = window.__crewshipHistoryGuards
  if (guards) {
    guards.add(guard)
    return () => { guards.delete(guard) }
  }
  // Standalone component roots do not render the application's head. The
  // application itself installs the dispatcher before hydration: a listener
  // added by an editor after the router mounted can be removed by that
  // router's unmount before it ever gets to handle the same popstate.
  const onPop = (event: PopStateEvent) => {
    if (guard(event) !== true) event.stopImmediatePropagation()
  }
  window.addEventListener("popstate", onPop, true)
  return () => window.removeEventListener("popstate", onPop, true)
}

export const HISTORY_INDEX_KEY = "__crewshipHistoryIndex"

/**
 * Put `ask` in front of Back and Forward, for as long as it is registered.
 *
 * `ask(retry)` answers true to let the traversal go, or false to hold it and
 * call `retry` later, once the person agreed. `pass` lives with the caller, so
 * a repeated traversal is let through even when the guard was registered anew.
 *
 * `placeKeys` are the query parameters that name what is being edited: moving
 * between addresses of this path that agree on all of them keeps the edits, so
 * nothing is asked. Without it the whole query has to be the same. A fragment
 * or an overlay's own entry at the same address always goes.
 */
export function guardTraversal(
  ask: (retry: () => void) => boolean,
  pass: { current: boolean },
  placeKeys?: readonly string[],
): () => void {
  let from = new URL(window.location.href)
  return registerHistoryNavigationGuard((event) => {
    const to = new URL(window.location.href)
    const same = to.pathname === from.pathname && (placeKeys
      ? placeKeys.every((key) => to.searchParams.get(key) === from.searchParams.get(key))
      : to.search === from.search)
    if (same) {
      from = to
      return true
    }
    if (pass.current) {
      pass.current = false
      return true
    }
    const target = (event.state as Record<string, unknown> | null)?.[HISTORY_INDEX_KEY]
    // The early dispatcher returns to this existing history entry and
    // suppresses the compensating popstate, preserving Forward history.
    // The retry then repeats the same traversal from wherever the editor is.
    return ask(() => {
      const now = (window.history.state as Record<string, unknown> | null)?.[HISTORY_INDEX_KEY]
      pass.current = true
      if (Number.isInteger(target) && Number.isInteger(now)) window.history.go((target as number) - (now as number))
      else window.history.back()
    })
  })
}
