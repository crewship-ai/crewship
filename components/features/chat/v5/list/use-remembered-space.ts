"use client"

import { useCallback, useEffect, useState } from "react"

/** The three spaces of the v5 list (PRD L1). */
export type V5ListSpace = "channels" | "people" | "agents"

export const V5_LIST_SPACES: readonly V5ListSpace[] = ["channels", "people", "agents"]
const DEFAULT_SPACE: V5ListSpace = "agents"

export function rememberedSpaceKey(workspaceId: string | undefined, userId: string | undefined): string {
  return `crewship.chat-v5.space:${workspaceId ?? ""}:${userId ?? ""}`
}

export function readRememberedSpace(key: string): V5ListSpace {
  try {
    const value = localStorage.getItem(key)
    return (V5_LIST_SPACES as readonly string[]).includes(value ?? "") ? (value as V5ListSpace) : DEFAULT_SPACE
  } catch {
    return DEFAULT_SPACE
  }
}

/**
 * The space the person last chose, per workspace and person. A browser
 * preference only: unavailable storage falls back to Agents for this visit.
 */
export function useRememberedSpace(workspaceId: string | undefined, userId: string | undefined): [V5ListSpace, (space: V5ListSpace) => void] {
  const key = rememberedSpaceKey(workspaceId, userId)
  const [space, setSpace] = useState<V5ListSpace>(() => (typeof window === "undefined" ? DEFAULT_SPACE : readRememberedSpace(key)))
  useEffect(() => { setSpace(readRememberedSpace(key)) }, [key])
  const choose = useCallback((next: V5ListSpace) => {
    setSpace(next)
    try { localStorage.setItem(key, next) } catch { /* Works for this visit when storage is unavailable. */ }
  }, [key])
  return [space, choose]
}
