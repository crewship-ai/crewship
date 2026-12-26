"use client"

import { useCallback, useId, useLayoutEffect, useRef } from "react"
import { useLeaveQuestion } from "./use-leave-question"
import { registerHistoryNavigationGuard } from "@/lib/navigation-history-guard"
import { useNavigationGuard } from "@/hooks/use-navigation-guard"
import { askConfirm, confirmHostMounted } from "@/components/ui/confirm-host"

const HISTORY_INDEX_KEY = "__crewshipHistoryIndex"

/** Editors pass one confirm() sentence; a leading question becomes the title. */
function splitQuestion(message: string): { title: string; description?: string } {
  const m = /^([^?]{1,120}\?)\s*(.*)$/s.exec(message.trim())
  if (!m) return { title: "Leave without saving?", description: message }
  return { title: m[1], description: m[2] || undefined }
}

/**
 * Protect an editor's unsaved input across links, workspace changes and history.
 *
 * Inside the application shell the question is the in-page ConfirmDialog
 * (Harbor 2, KIT-01): the navigation is refused at once and repeated when the
 * person chooses Leave. Without the shell (a standalone root, a unit test) it
 * falls back to the browser's confirm(). Reload and closing the tab keep the
 * browser's own prompt — a page cannot replace that one.
 */
export function useUnsavedNavigationGuard(enabled: boolean, message: string, prepareLeave?: () => Promise<boolean>) {
  // A traversal repeated after Leave must not be asked about again.
  const passNextTraversal = useRef(false)
  const preparing = useRef(false)
  const prepared = useRef(false)
  const editor = useId()
  const question = useLeaveQuestion(enabled && !prepareLeave)

  const ask = useCallback(
    (retry: () => void): boolean => {
      if (prepareLeave) {
        if (prepared.current) return true
        if (preparing.current) return false
        preparing.current = true
        void prepareLeave().then(ready => {
          preparing.current = false
          if (ready) {
            prepared.current = true
            try { retry() } finally { prepared.current = false }
          }
        }, () => { preparing.current = false })
        return false
      }
      if (!confirmHostMounted()) return window.confirm(message)
      const signal = question.current
      if (!signal) return false
      const { title, description } = splitQuestion(message)
      void askConfirm({
        title,
        description,
        confirmLabel: "Leave",
        cancelLabel: "Keep editing",
        destructive: true,
        signal,
        replaceKey: `leave-editor:${editor}`,
      }).then((ok) => {
        if (ok && !signal.aborted) retry()
      })
      return false
    },
    [message, prepareLeave, editor, question],
  )
  useNavigationGuard(ask, enabled)

  useLayoutEffect(() => {
    if (!enabled) return
    let editorHref = window.location.href
    const beforeUnload = (event: BeforeUnloadEvent) => {
      event.preventDefault()
      event.returnValue = ""
    }
    const onPop = (event: PopStateEvent) => {
      const editor = new URL(editorHref)
      // A fragment or an overlay's same-address history entry leaves the
      // editor mounted. Let that navigation keep its normal behaviour.
      if (window.location.pathname + window.location.search === editor.pathname + editor.search) {
        editorHref = window.location.href
        return true
      }
      if (passNextTraversal.current) {
        passNextTraversal.current = false
        return true
      }
      const target = (event.state as Record<string, unknown> | null)?.[HISTORY_INDEX_KEY]
      // The early dispatcher returns to this existing history entry and
      // suppresses the compensating popstate, preserving Forward history.
      // Leave then repeats the same traversal from wherever the editor is.
      return ask(() => {
        const now = (window.history.state as Record<string, unknown> | null)?.[HISTORY_INDEX_KEY]
        passNextTraversal.current = true
        if (Number.isInteger(target) && Number.isInteger(now)) window.history.go((target as number) - (now as number))
        else window.history.back()
      })
    }
    if (!prepareLeave) window.addEventListener("beforeunload", beforeUnload)
    const unregister = registerHistoryNavigationGuard(onPop)
    return () => {
      window.removeEventListener("beforeunload", beforeUnload)
      unregister()
    }
  }, [enabled, ask, prepareLeave])
}
