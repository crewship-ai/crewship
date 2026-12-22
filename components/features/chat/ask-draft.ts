/**
 * Hands a question typed beside an artifact ("Ask in chat") to the new chat.
 * The text rides in this tab's sessionStorage under a one-time key and the
 * URL carries only that key (`/chat/<agent>?…&ask=<key>`), so what a person
 * asked never lands in the address bar, the history or a server log.
 */

const PREFIX = "crewship.askDraft."
export const ASK_DRAFT_PARAM = "ask"
/** A question left behind (a sign-in that never finished) is not offered later. */
const MAX_AGE_MS = 30 * 60 * 1000

/** Keeps the question under `key` for the person who typed it. */
export function keepAskDraft(key: string, text: string, userId: string | null | undefined): void {
  try { sessionStorage.setItem(PREFIX + key, JSON.stringify({ text, userId: userId ?? null, at: Date.now() })) } catch { /* the chat opens without the text */ }
}

/** Reads and forgets the question under `key`; null when it is gone, old, malformed or someone else's. */
export function takeAskDraft(key: string, userId: string | null | undefined): string | null {
  try {
    const raw = sessionStorage.getItem(PREFIX + key)
    sessionStorage.removeItem(PREFIX + key)
    if (!raw) return null
    const value = JSON.parse(raw) as { text?: unknown; userId?: unknown; at?: unknown }
    if (typeof value.text !== "string" || !value.text.trim()) return null
    if (typeof value.at !== "number" || Date.now() - value.at > MAX_AGE_MS) return null
    if ((value.userId ?? null) !== (userId ?? null)) return null
    return value.text
  } catch {
    return null
  }
}
