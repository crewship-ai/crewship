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

export type AskDraft = { text: string } | { lost: "missing" | "someone-else" }

/**
 * Reads the question under `key` and forgets it once its author has it. Another
 * person's question stays where it is: reading it here must not delete it.
 * `lost` tells the caller to say so, instead of an empty message box.
 */
export function takeAskDraft(key: string, userId: string | null | undefined): AskDraft {
  try {
    const raw = sessionStorage.getItem(PREFIX + key)
    if (!raw) return { lost: "missing" }
    const value = JSON.parse(raw) as { text?: unknown; userId?: unknown; at?: unknown }
    const old = typeof value.at !== "number" || Date.now() - value.at > MAX_AGE_MS
    if (!old && (value.userId ?? null) !== (userId ?? null)) return { lost: "someone-else" }
    sessionStorage.removeItem(PREFIX + key)
    if (old || typeof value.text !== "string" || !value.text.trim()) return { lost: "missing" }
    return { text: value.text }
  } catch {
    return { lost: "missing" }
  }
}
