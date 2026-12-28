/**
 * Hands a question typed beside an artifact ("Ask in chat") to the new chat,
 * in this tab or in one the person opened from the link. The text rides in
 * localStorage (a new tab does not get this tab's sessionStorage) under a
 * one-time key and the URL carries only that key
 * (`/chat/<agent>?…&ask=<key>`), so what a person asked never lands in the
 * address bar, the history or a server log.
 */

const STORE = "crewship.askDrafts."
export const ASK_DRAFT_PARAM = "ask"
/** Long enough to sign in again on the way; a question left behind is erased, not offered later. */
const MAX_AGE_MS = 10 * 60 * 1000

interface Kept { text: string; userId: string | null; at: number }

// Each link owns one entry. Reading or removing it cannot overwrite another tab's question.
function waiting(name: string): Kept | null {
  try {
    const kept: Partial<Kept> | null = JSON.parse(localStorage.getItem(name) ?? "null")
    const age = typeof kept?.at === "number" ? Date.now() - kept.at : NaN
    if (typeof kept?.text !== "string" || !kept.text.trim() || !(age >= 0 && age <= MAX_AGE_MS)) return null
    if (kept.userId !== null && typeof kept.userId !== "string") return null
    return kept as Kept
  } catch {
    return null
  }
}

/** Keeps the question under `key` for the person who typed it. False when this browser cannot. */
export function keepAskDraft(key: string, text: string, userId: string | null | undefined): boolean {
  try {
    const value = JSON.stringify({ text, userId: userId ?? null, at: Date.now() })
    localStorage.setItem(STORE + key, value)
    return localStorage.getItem(STORE + key) === value
  } catch {
    return false
  }
}

export type AskDraft = { text: string } | { lost: "missing" | "someone-else" }

/**
 * Reads the question under `key` for its author. It stays kept until the chat
 * holds it (`forgetAskDraft`), because the page can mount again before that.
 * `lost` tells the caller to say so, instead of an empty message box.
 */
export function readAskDraft(key: string, userId: string | null | undefined): AskDraft {
  const kept = waiting(STORE + key)
  if (!kept) return { lost: "missing" }
  return kept.userId === (userId ?? null) ? { text: kept.text } : { lost: "someone-else" }
}

export function forgetAskDraft(key: string): void {
  try { localStorage.removeItem(STORE + key) } catch { /* storage unavailable */ }
}

/** Erases what is too old and, when somebody signs out, their questions. */
export function sweepAskDrafts(signedOut?: string | null): void {
  try {
    for (let i = localStorage.length - 1; i >= 0; i--) {
      const name = localStorage.key(i)
      if (!name?.startsWith(STORE)) continue
      const question = waiting(name)
      if (!question || (signedOut && question.userId === signedOut)) localStorage.removeItem(name)
    }
  } catch { /* storage unavailable */ }
}
