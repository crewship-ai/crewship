import type { PersistStorage, StorageValue } from "zustand/middleware"
import { CLIENT_MESSAGE_ID_REUSE_MS } from "@/lib/chat-v5-api"
import { randomUUIDv4 } from "@/lib/random-id"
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
 *
 * A sent message whose own record found no room is held here too (`hold`): it
 * has left the box on screen, but its stored copy stays until `release`.
 */
export interface PersistedComposer {
  modelId: string | null
  drafts: Record<string, string>
  pageContexts: Record<string, DraftPageContext>
}

const EMPTY: PersistedComposer = { modelId: null, drafts: {}, pageContexts: {} }

type DraftIds = Record<string, [string, number]>

function read(name: string): { value: PersistedComposer; version?: number; ids?: DraftIds } | null {
  try {
    const raw = localStorage.getItem(name)
    const parsed = raw ? JSON.parse(raw) as StorageValue<Partial<PersistedComposer>> & { ids?: DraftIds } : null
    if (!parsed?.state) return null
    return { value: { modelId: parsed.state.modelId ?? null, drafts: parsed.state.drafts ?? {}, pageContexts: parsed.state.pageContexts ?? {} }, version: parsed.version, ids: parsed.ids }
  } catch {
    return null
  }
}

// Reserve the send id with the words, while they still fit. Only a change to
// this draft starts a new attempt. Holding its text after Send keeps the id.
function write(name: string, state: PersistedComposer, prior: ReturnType<typeof read>, version?: number) {
  const kept: DraftIds = {}, ids: DraftIds = {}
  for (const [key, text] of Object.entries(state.drafts)) {
    if (!text || !key.startsWith('["user",')) continue
    const id = prior?.ids?.[key]
    if (id && prior?.value.drafts[key]?.trim() === text.trim()) kept[key] = ids[key] = id
    else ids[key] = [randomUUIDv4(), Date.now()]
  }
  const save = (attempts: DraftIds) => {
    const next = JSON.stringify({ state, version, ids: Object.keys(attempts).length ? attempts : undefined })
    // Nothing of this tab's own to add. Another tab may already have stored more than this one can read yet,
    // and writing the same words again would take that back.
    if (localStorage.getItem(name) !== next) localStorage.setItem(name, next)
  }
  try { save(ids) } catch (error) {
    // Never trade an existing id for extra space in a longer draft.
    if (Object.keys(ids).some((key) => prior?.ids?.[key] && !kept[key])) throw error
    // At the quota boundary the text itself may still fit.
    save(kept)
  }
}

export function storedDraftId(name: string, key: string, text: string) {
  const stored = read(name)
  if (!stored) return undefined
  const saved = stored.value.drafts[key]
  if (typeof saved !== "string" || saved.trim() !== text.trim()) return undefined
  const attempt = stored.ids?.[key]
  const now = Date.now()
  if (Array.isArray(attempt) && typeof attempt[0] === "string" && attempt[0] &&
      Number.isFinite(attempt[1]) && now - attempt[1] <= CLIENT_MESSAGE_ID_REUSE_MS) return attempt[0]

  // Renew in the shared record so the next tab sends under the same id.
  // Replacing an expired id usually fits even when storage is full.
  const id = randomUUIDv4()
  const ids = Object.fromEntries([...Object.entries(stored.ids ?? {}), [key, [id, now]]])
  try {
    localStorage.setItem(name, JSON.stringify({ state: stored.value, version: stored.version, ids }))
    return id
  } catch { return null }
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
  // Sent, not confirmed, and stored nowhere else: by id, the box they left and their words.
  const held = new Map<string, { key: string; text: string }>()
  // What the last write put in front of a chat's box for them. It is not in the box of this tab.
  let written = new Map<string, string>()
  // Let go since the last write: their words must not stay stored, also when the box itself does not fit.
  let released: { key: string; text: string }[] = []

  const withHeld = (drafts: Record<string, string>, may: (h: { key: string; text: string }) => boolean = () => true): { drafts: Record<string, string>; added: Map<string, string> } => {
    const next = { ...drafts }, added = new Map<string, string>()
    for (const key of new Set([...held.values()].map((h) => h.key))) {
      const box = drafts[key] ?? ""
      const front = [...held.values()].filter((h) => h.key === key && may(h) && !box.includes(h.text)).map((h) => h.text).join("\n\n")
      if (!front) continue
      next[key] = box ? `${front}\n\n${box}` : front
      added.set(key, front)
    }
    return { drafts: next, added }
  }
  /** The stored record as the boxes show it. */
  const readBoxes = (name: string, stored = read(name)) => {
    if (!stored || !written.size) return stored
    const drafts = { ...stored.value.drafts }
    for (const [key, front] of written) {
      if (drafts[key] === front) delete drafts[key]
      else if (drafts[key]?.startsWith(`${front}\n\n`)) drafts[key] = drafts[key].slice(front.length + 2)
    }
    return { ...stored, value: { ...stored.value, drafts } }
  }

  /**
   * The boxes of this tab do not fit. What is stored then stays, but for the
   * messages let go: those come out, and those still held stay in, or at least
   * the ones that are stored already, which always fits.
   */
  const writeWithoutBoxes = (name: string, state: PersistedComposer): void => {
    const raw = read(name), boxes = readBoxes(name, raw)
    if (!raw || !boxes) return
    const drafts = { ...boxes.value.drafts }
    for (const { key, text } of released) {
      const old = drafts[key]
      // Still as this box had it when the message was sent.
      if (old && old === base.drafts[key] && text.includes(old) && !state.drafts[key]?.includes(old)) delete drafts[key]
    }
    for (const may of [() => true, (h: { key: string; text: string }) => !!raw.value.drafts[h.key]?.includes(h.text)]) {
      const next = withHeld(drafts, may)
      try {
        write(name, { ...raw.value, drafts: next.drafts }, raw, raw.version)
        written = next.added
        released = []
        return
      } catch { /* less, then */ }
    }
  }

  const storage: PersistStorage<PersistedComposer> = {
    getItem: (name) => {
      const stored = read(name)
      if (!stored) return null
      base = stored.value
      return { state: stored.value, version: stored.version }
    },
    setItem: (name, { state, version }) => {
      try {
        const raw = read(name)
        const stored = readBoxes(name, raw)?.value
        // No record (cleared, or unreadable): this tab's copy is all there is.
        const boxes = stored ? rebase(base, state, stored) : state
        const { drafts, added } = withHeld(boxes.drafts)
        write(name, { ...boxes, drafts }, raw, version)
        base = state
        written = added
        released = []
        warned = false
      } catch {
        writeWithoutBoxes(name, state)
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
      const stored = readBoxes(name)?.value ?? EMPTY
      const next = rebase(base, current(), stored)
      base = stored
      // Adopting stores only what is this tab's own, see `write`.
      adopt(next)
    })
  }

  /** Whether this chat's box is stored just as it is in this tab. */
  const isDraftSaved = (name: string, key: string, draft: string | undefined): boolean => (readBoxes(name)?.value.drafts[key] ?? "") === (draft ?? "")

  return {
    storage, watchOtherTabs, isDraftSaved,
    /** Both take effect with the next write. */
    hold: (id: string, key: string, text: string): void => { held.set(id, { key, text }) },
    release: (id: string): boolean => {
      const message = held.get(id)
      if (message) released.push(message)
      return held.delete(id)
    },
  }
}
