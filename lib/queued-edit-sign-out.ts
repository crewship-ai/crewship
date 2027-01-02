/**
 * Edits of a queued message wait in localStorage until the server has answered,
 * under this prefix and [user, chat, message]. The text must not outlive the
 * person's session in this browser.
 */
const PREFIX = "crewship:queued-edit:v1:"

/** Erases the unfinished edits of the person who signs out, and nobody else's. */
export function forgetQueuedEdits(user: string): void {
  const mine = PREFIX + JSON.stringify([user]).slice(0, -1) + ","
  try {
    for (let i = localStorage.length - 1; i >= 0; i--) {
      const name = localStorage.key(i)
      if (name?.startsWith(mine)) localStorage.removeItem(name)
    }
  } catch { /* storage unavailable */ }
}
