"use client"

import { useCallback, useEffect, useRef } from "react"
import { useDrawerStore } from "@/stores/drawer-store"
import { panelHasUnsavedWork } from "./use-top-document"

/** How long the open document stays saved before a file that waited for it takes its place. */
export const HELD_OPEN_SETTLE_MS = 1_500

/**
 * A file the agent made opens beside the chat by itself, but never over unsaved work. Then the last such file waits
 * and opens once, after the work was saved. It is forgotten when the person moves on: another document or chat
 * (`surface` changes), or the panel closed.
 */
export function useHeldOpen<T>(surface: string, open: (file: T) => void) {
  const latest = useRef(open)
  latest.current = open
  const stop = useRef<(() => void) | null>(null)
  const drop = useCallback(() => { stop.current?.(); stop.current = null }, [])
  useEffect(() => drop, [surface, drop])
  return useCallback((file: T) => {
    drop()
    if (!panelHasUnsavedWork()) { latest.current(file); return }
    const panelWasOpen = useDrawerStore.getState().open
    let dirty = true
    let timer: ReturnType<typeof setTimeout> | undefined
    const observer = new MutationObserver(() => {
      const now = panelHasUnsavedWork()
      if (now === dirty) return
      dirty = now
      clearTimeout(timer)
      if (dirty) return
      timer = setTimeout(() => {
        drop()
        if (panelWasOpen && !useDrawerStore.getState().open) return
        latest.current(file)
      }, HELD_OPEN_SETTLE_MS)
    })
    observer.observe(window.document.body, { subtree: true, childList: true, attributes: true, attributeFilter: ["data-dirty"] })
    stop.current = () => { observer.disconnect(); clearTimeout(timer) }
  }, [drop])
}
