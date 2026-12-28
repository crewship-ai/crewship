/**
 * Hands a question typed beside an artifact ("Ask in chat") to the new chat,
 * in this tab or in one the person opened from the link. The text rides in
 * localStorage (a new tab does not get this tab's sessionStorage) under a
 * one-time key and the URL carries only that key
 * (`/chat/<agent>?…&ask=<key>`), so what a person asked never lands in the
 * address bar, the history or a server log.
 */

const STORE = "crewship.askDrafts"
export const ASK_DRAFT_PARAM = "ask"
/** Long enough to sign in again on the way; a question left behind is erased, not offered later. */
const MAX_AGE_MS = 10 * 60 * 1000

interface Kept { text: string; userId: string | null; at: number }

/** The questions still waiting. Whatever is too old or unreadable is left out. */
function waiting(): Record<string, Kept> {
  const stored: unknown = JSON.parse(localStorage.getItem(STORE) ?? "null")
  if (!stored || typeof stored !== "object") return {}
  return Object.fromEntries(Object.entries(stored as Record<string, Partial<Kept> | null>).filter(([, kept]) => {
    const age = typeof kept?.at === "number" ? Date.now() - kept.at : NaN
    return typeof kept?.text === "string" && kept.text.trim() !== "" && age >= 0 && age <= MAX_AGE_MS
  })) as Record<string, Kept>
}
function change(edit: (kept: Record<string, Kept>) => Record<string, Kept>): void {
  try {
    if (localStorage.getItem(STORE) === null && Object.keys(edit({})).length === 0) return
    const next = edit(waiting())
    if (Object.keys(next).length) localStorage.setItem(STORE, JSON.stringify(next))
    else localStorage.removeItem(STORE)
  } catch {
    // Unreadable or full: nothing may stay behind. The chat opens without the text and says so.
    try { localStorage.removeItem(STORE) } catch { /* storage unavailable */ }
  }
}

/** Keeps the question under `key` for the person who typed it. False when this browser cannot. */
export function keepAskDraft(key: string, text: string, userId: string | null | undefined): boolean {
  change(kept => ({ ...kept, [key]: { text, userId: userId ?? null, at: Date.now() } }))
  return "text" in readAskDraft(key, userId)
}

export type AskDraft = { text: string } | { lost: "missing" | "someone-else" }

/**
 * Reads the question under `key` for its author. It stays kept until the chat
 * holds it (`forgetAskDraft`), because the page can mount again before that.
 * `lost` tells the caller to say so, instead of an empty message box.
 */
export function readAskDraft(key: string, userId: string | null | undefined): AskDraft {
  try {
    const kept = Object.entries(waiting()).find(([name]) => name === key)?.[1]
    if (!kept) return { lost: "missing" }
    return kept.userId === (userId ?? null) ? { text: kept.text } : { lost: "someone-else" }
  } catch {
    return { lost: "missing" }
  }
}

/** The question reached its chat, or the person turned to another one. */
export function forgetAskDraft(key: string): void {
  change(kept => Object.fromEntries(Object.entries(kept).filter(([name]) => name !== key)))
}

/** Erases what is too old and, when somebody signs out, their questions. */
export function sweepAskDrafts(signedOut?: string | null): void {
  change(kept => Object.fromEntries(Object.entries(kept).filter(([, question]) => !signedOut || question.userId !== signedOut)))
}
