/** An editor opened this recently is not replaced again before the versions pause. */
const RECENT_MS = 5_000
/** Versions pause when none came for this long. */
const QUIET_MS = 2_000
/** Versions that never pause are shown at least this often. */
const LONGEST_MS = 8_000

/**
 * An agent saves a version with every step, often one right after another. The first opens at once;
 * those that follow closely are opened together, as the newest one, when they pause.
 */
export function createAgentVersionPace(now: () => number = Date.now) {
  let opened = -Infinity, saved = -Infinity
  const recent = () => now() - opened < RECENT_MS
  return {
    /** A newer version exists. */
    saved() { saved = now() },
    /** The editor started or finished opening one. */
    opened() { opened = now() },
    recent,
    /** Resolves when the next version may be opened: at once unless one was opened recently. */
    async settled(signal: AbortSignal): Promise<void> {
      if (!recent()) return
      const longest = now() + LONGEST_MS
      while (!signal.aborted) {
        const left = Math.min(Math.max(opened, saved) + QUIET_MS, longest) - now()
        if (left <= 0) return
        await new Promise<void>(resolve => {
          const done = () => { clearTimeout(timer); signal.removeEventListener("abort", done); resolve() }
          const timer = setTimeout(done, left)
          signal.addEventListener("abort", done, { once: true })
        })
      }
    },
  }
}
