"use client"

import { create } from "zustand"
import { persist } from "zustand/middleware"
import { localPersistStorage } from "@/lib/browser-storage"
import { isV5PanelTab, type V5PanelTab, type V5RememberedDocument } from "./types"

/** What one session remembers about its panel (P15). */
export interface V5SessionPanelMemory {
  tab?: V5PanelTab
  document?: V5RememberedDocument | null
  /** What the person closed here (page ids, `app:<slug>`): the agent's later changes do not open it again. */
  closed?: string[]
}

const KEEP = 100
const KEEP_CLOSED = 20
const ID = /^[A-Za-z0-9_-]{1,128}$/

type Id = string | null | undefined

/**
 * One person's memory of one chat: the user, workspace, agent and chat together. Two people can use one browser, and
 * neither may get what the other had open or closed. Null while any of them is not known: then nothing is kept.
 */
export function v5PanelMemoryKey({ userId, workspaceId, agentId, sessionId }: { userId: Id; workspaceId: Id; agentId: Id; sessionId: Id }): string | null {
  return userId && workspaceId && agentId && sessionId ? JSON.stringify([userId, workspaceId, agentId, sessionId]) : null
}

/** Records from before the key named the person are not anybody's, so they are dropped. */
function validKey(key: string): boolean {
  try {
    const parts: unknown = JSON.parse(key)
    return Array.isArray(parts) && parts.length === 4 && parts.every(part => typeof part === "string" && part.length > 0)
  } catch { return false }
}

interface V5PanelMemoryState {
  /** By `v5PanelMemoryKey`. */
  sessions: Record<string, V5SessionPanelMemory>
  remember: (key: string, patch: V5SessionPanelMemory) => void
  forget: (key: string) => void
  /** The person closed the document: nothing here opens it again but the person. */
  close: (key: string, documentKey: string | undefined) => void
  /** The person opened it again. */
  reopen: (key: string, documentKey: string) => void
}

function validDocument(value: unknown): V5RememberedDocument | null {
  const doc = value as { kind?: unknown; pageId?: unknown; attachmentId?: unknown } | null | undefined
  const id = (v: unknown): v is string => typeof v === "string" && ID.test(v)
  if ((doc?.kind === "sheet" || doc?.kind === "page") && id(doc.pageId)) return { kind: doc.kind, pageId: doc.pageId }
  return doc?.kind === "attachment" && id(doc.attachmentId) ? { kind: "attachment", attachmentId: doc.attachmentId } : null
}

const validClosed = (value: unknown) => Array.isArray(value) ? value.filter((key): key is string => typeof key === "string" && key.length > 0 && key.length <= 256).slice(-KEEP_CLOSED) : []

/**
 * Memory of the right panel per person and chat: the last tab and the open document. Kept in this browser (a remembered
 * document is opened again through the server, which decides whether this reader may still see it). The open/closed
 * state and the live tab stay in `useDrawerStore`, which the slash palette and file previews already drive.
 */
export const useV5PanelMemory = create<V5PanelMemoryState>()(
  persist(
    (set, get) => ({
      sessions: {},
      remember: (key, patch) => {
        if (!key) return
        const { [key]: previous, ...others } = get().sessions
        const next = { ...previous, ...patch }
        // Newest last; the oldest fall off.
        const kept = Object.entries(others).slice(-(KEEP - 1))
        set({ sessions: { ...Object.fromEntries(kept), [key]: next } })
      },
      forget: (key) => {
        const { [key]: _gone, ...others } = get().sessions
        set({ sessions: others })
      },
      close: (key, documentKey) => {
        const closed = (get().sessions[key]?.closed ?? []).filter(k => k !== documentKey)
        get().remember(key, { document: null, ...(documentKey ? { closed: [...closed, documentKey].slice(-KEEP_CLOSED) } : {}) })
      },
      reopen: (key, documentKey) => {
        const closed = get().sessions[key]?.closed
        if (closed?.includes(documentKey)) get().remember(key, { closed: closed.filter(k => k !== documentKey) })
      },
    }),
    {
      name: "crewship-chat-v5-panel",
      storage: localPersistStorage(),
      partialize: (s) => ({ sessions: s.sessions }),
      merge: (persisted, current) => {
        const saved = (persisted as Partial<V5PanelMemoryState> | undefined)?.sessions
        const sessions: Record<string, V5SessionPanelMemory> = {}
        if (saved && typeof saved === "object") for (const [id, memory] of Object.entries(saved)) {
          if (!validKey(id)) continue
          const closed = validClosed(memory?.closed)
          sessions[id] = { tab: isV5PanelTab(memory?.tab) ? memory.tab : undefined, document: validDocument(memory?.document), ...(closed.length ? { closed } : {}) }
        }
        return { ...current, sessions }
      },
    },
  ),
)

/** The memory under one key (undefined when it has none). */
export function useV5SessionPanelMemory(key: string | null | undefined): V5SessionPanelMemory | undefined {
  return useV5PanelMemory((s) => (key ? s.sessions[key] : undefined))
}
