import type { PersistStorage, StorageValue } from "zustand/middleware"
import { toast } from "@/lib/toast"
import type { DraftPageContext } from "@/stores/composer-store"

/**
 * How unsent chat messages reach localStorage (stores/composer-store.ts).
 *
 * All chats share one record, and every tab keeps its own copy of it. Writing
 * that copy back whole deleted what another tab had typed since this one was
 * opened, and brought back messages the other tab had already sent. So a write
 * puts only what THIS tab changed onto whatever is stored now, and a change
 * made elsewhere is read back into this tab (`watchOtherTabs`).
 *
 * A browser with no room left refuses the write. The message then lives in
 * this tab only: the write must not throw (it runs inside typing and sending),
 * the person is told once, and the change is written with the next one that fits.
 */
export interface PersistedComposer {
  modelId: string | null
  drafts: Record<string, string>
  pageContexts: Record<string, DraftPageContext>
}

const EMPTY: PersistedComposer = { modelId: null, drafts: {}, pageContexts: {} }

function read(name: string): { value: PersistedComposer; version?: number } | null {
  try {
    const raw = localStorage.getItem(name)
    const parsed = raw ? JSON.parse(raw) as StorageValue<Partial<PersistedComposer>> : null
    if (!parsed?.state) return null
    return { value: { modelId: parsed.state.modelId ?? null, drafts: parsed.state.drafts ?? {}, pageContexts: parsed.state.pageContexts ?? {} }, version: parsed.version }
  } catch {
    return null
  }
}

/** `onto` with every key that differs between `from` and `to` set as in `to`. */
function applyChanges<T>(from: Record<string, T>, to: Record<string, T>, onto: Record<string, T>): Record<string, T> {
  const next = { ...onto }
  for (const key of new Set([...Object.keys(from), ...Object.keys(to)])) {
    if (from[key] === to[key]) continue
    if (key in to) next[key] = to[key]
    else delete next[key]
  }
  return next
}

function rebase(from: PersistedComposer, to: PersistedComposer, onto: PersistedComposer): PersistedComposer {
  return {
    modelId: from.modelId === to.modelId ? onto.modelId : to.modelId,
    drafts: applyChanges(from.drafts, to.drafts, onto.drafts),
    pageContexts: applyChanges(from.pageContexts, to.pageContexts, onto.pageContexts),
  }
}

export function createComposerPersistence() {
  // This tab's copy as of its last successful read or write: what differs from it is this tab's own, unsaved change.
  let base = EMPTY
  let warned = false

  const storage: PersistStorage<PersistedComposer> = {
    getItem: (name) => {
      const stored = read(name)
      if (!stored) return null
      base = stored.value
      return { state: stored.value, version: stored.version }
    },
    setItem: (name, { state, version }) => {
      try {
        const stored = read(name)?.value
        // No record (cleared, or unreadable): this tab's copy is all there is.
        localStorage.setItem(name, JSON.stringify({ state: stored ? rebase(base, state, stored) : state, version }))
        base = state
        warned = false
      } catch {
        if (warned) return
        warned = true
        toast.warning("This browser has no room to save your unsent message.", {
          description: "Keep this tab open until you send it.",
        })
      }
    },
    removeItem: (name) => {
      try { localStorage.removeItem(name) } catch { /* storage unavailable */ }
    },
  }

  /** Brings what other tabs wrote into this one, keeping this tab's own unsaved changes. */
  function watchOtherTabs(name: string, current: () => PersistedComposer, adopt: (next: PersistedComposer) => void): void {
    if (typeof window === "undefined") return
    window.addEventListener("storage", (event) => {
      // Not the null key of a cleared storage: that must not empty the message on screen.
      if (event.key !== name) return
      const stored = read(name)?.value ?? EMPTY
      const next = rebase(base, current(), stored)
      base = stored
      // Adopting writes too, but the same bytes, which wakes no other tab.
      adopt(next)
    })
  }

  return { storage, watchOtherTabs }
}
