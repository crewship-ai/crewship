import { create } from "zustand"
import type { ChatMemorySaveItem, MemoryReviewScope } from "@/lib/chat-v5-api"

/**
 * The bridge between "Remember from this chat" entry points that do not sit
 * in the chat panel (the Memory tab's "Suggest from this chat") and the chat
 * that sends the request, and the lines just saved for the Memory tab's
 * "Added just now". Keyed by agent: the Memory tab shows one agent.
 */
export interface RememberRequest {
  agentId: string
  chatId: string
  run: (scope?: MemoryReviewScope) => boolean | Promise<boolean>
}

export interface JustSavedMemory {
  agentId: string
  chatId: string
  saveId: string
  /** For the destination labels ("About Scout"). */
  agentName: string
  items: ChatMemorySaveItem[]
}

interface RememberStore {
  request: RememberRequest | null
  justSaved: JustSavedMemory | null
  /** Moves on every save and Undo from a card, so the Memory tab reads memory again. */
  revision: number
  bump: () => void
  setRequest: (request: RememberRequest | null) => void
  setJustSaved: (saved: JustSavedMemory | null) => void
}

export const useRememberStore = create<RememberStore>((set) => ({
  request: null,
  justSaved: null,
  revision: 0,
  bump: () => set((s) => ({ revision: s.revision + 1 })),
  setRequest: (request) => set({ request }),
  setJustSaved: (justSaved) => set({ justSaved }),
}))
