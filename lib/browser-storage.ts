import { createJSONStorage, type StateStorage } from "zustand/middleware"

/**
 * Writes to the browser's storage for what the page can do without: how it
 * looks, what was open. A full or blocked storage throws, and inside a click
 * or a render that takes the whole page down, so the write is skipped and the
 * page goes on with what it has in memory. False when it was not stored.
 *
 * Not for what a person would lose: that has to say that it was not kept.
 */
export function rememberLocally(key: string, value: string): boolean {
  try { localStorage.setItem(key, value); return true } catch { return false }
}

const local: StateStorage = {
  getItem: (key) => { try { return localStorage.getItem(key) } catch { return null } },
  setItem: (key, value) => { rememberLocally(key, value) },
  removeItem: (key) => { try { localStorage.removeItem(key) } catch { /* storage unavailable */ } },
}

/** The same for a zustand `persist` store. */
export const localPersistStorage = <T>() => createJSONStorage<T>(() => local)
