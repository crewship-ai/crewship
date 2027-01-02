"use client"

import { useCallback, useLayoutEffect, useRef, useState } from "react"

import { useSessionSafe } from "@/hooks/use-auth"
import { requestSessionTag } from "@/lib/workspace-availability"

// This tab's memory only: nothing is written to disk, and a reload forgets it.
const kept = new Map<string, unknown>()

/**
 * Keeps an unsaved edit when the page is drawn anew because the session of this browser changed, for the person who
 * typed it. Anybody else who signs in is told nothing. Leaving the form in any other way drops the edit as before.
 *
 * `place` names what is edited (workspace and item). `unsaved` is the edit, or null when there is none.
 */
export function useKeptEdit<T>(place: readonly string[] | null, unsaved: T | null): { edit: T | null; settle: () => void } {
  const human = useSessionSafe().data?.user.id
  const key = human && place ? JSON.stringify([human, ...place]) : null
  const last = useRef<{ key: string | null; unsaved: T | null; tag: string | null }>({ key: null, unsaved: null, tag: null })
  useLayoutEffect(() => { last.current = { key, unsaved, tag: requestSessionTag() } })
  useLayoutEffect(() => () => {
    const { key, unsaved, tag } = last.current
    if (key && unsaved !== null && tag !== requestSessionTag()) kept.set(key, unsaved)
  }, [])
  const [, redraw] = useState(0)
  // Drawn anew in one step, this form is rendered before the one it replaces has left its edit.
  useLayoutEffect(() => { if (key && kept.has(key)) redraw(n => n + 1) }, [key])
  const settle = useCallback(() => { if (key && kept.delete(key)) redraw(n => n + 1) }, [key])
  return { edit: key ? (kept.get(key) as T | undefined) ?? null : null, settle }
}
