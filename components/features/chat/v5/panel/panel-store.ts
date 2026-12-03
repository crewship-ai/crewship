"use client"

import { create } from "zustand"
import { persist, createJSONStorage } from "zustand/middleware"
import { isV5PanelTab, type V5PanelTab, type V5RememberedDocument } from "./types"

/** What one session remembers about its panel (P15). */
export interface V5SessionPanelMemory {
  tab?: V5PanelTab
  document?: V5RememberedDocument | null
}

const KEEP = 100

interface V5PanelMemoryState {
  sessions: Record<string, V5SessionPanelMemory>
  remember: (sessionId: string, patch: V5SessionPanelMemory) => void
  forget: (sessionId: string) => void
}

function validDocument(value: unknown): V5RememberedDocument | null {
  const doc = value as V5RememberedDocument | null | undefined
  return doc && doc.kind === "sheet" && typeof doc.pageId === "string" && doc.pageId ? { kind: "sheet", pageId: doc.pageId } : null
}

/**
 * Per-session memory of the right panel: the last tab and the open document. Kept in this browser (a remembered
 * document is opened again through the server, which decides whether this reader may still see it). The open/closed
 * state and the live tab stay in `useDrawerStore`, which the slash palette and file previews already drive.
 */
export const useV5PanelMemory = create<V5PanelMemoryState>()(
  persist(
    (set, get) => ({
      sessions: {},
      remember: (sessionId, patch) => {
        if (!sessionId) return
        const { [sessionId]: previous, ...others } = get().sessions
        const next = { ...previous, ...patch }
        // Newest last; the oldest fall off.
        const kept = Object.entries(others).slice(-(KEEP - 1))
        set({ sessions: { ...Object.fromEntries(kept), [sessionId]: next } })
      },
      forget: (sessionId) => {
        const { [sessionId]: _gone, ...others } = get().sessions
        set({ sessions: others })
      },
    }),
    {
      name: "crewship-chat-v5-panel",
      storage: createJSONStorage(() => localStorage),
      partialize: (s) => ({ sessions: s.sessions }),
      merge: (persisted, current) => {
        const saved = (persisted as Partial<V5PanelMemoryState> | undefined)?.sessions
        const sessions: Record<string, V5SessionPanelMemory> = {}
        if (saved && typeof saved === "object") for (const [id, memory] of Object.entries(saved)) {
          sessions[id] = { tab: isV5PanelTab(memory?.tab) ? memory.tab : undefined, document: validDocument(memory?.document) }
        }
        return { ...current, sessions }
      },
    },
  ),
)

/** The memory of one session (undefined when it has none). */
export function useV5SessionPanelMemory(sessionId: string | null | undefined): V5SessionPanelMemory | undefined {
  return useV5PanelMemory((s) => (sessionId ? s.sessions[sessionId] : undefined))
}
