"use client"

import { useCallback, useId, useLayoutEffect, useRef } from "react"
import { useLeaveQuestion } from "./use-leave-question"
import { guardTraversal } from "@/lib/navigation-history-guard"
import { useNavigationGuard } from "@/hooks/use-navigation-guard"
import { askConfirm, confirmHostMounted } from "@/components/ui/confirm-host"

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
 *
 * `done`: set once the editor has agreed to close. It is still registered until React takes it away, and what opens in
 * its place at that moment must not be refused by it, nor ask an editor that is going away. `closer`: see
 * `DocumentCloser`.
 */
export function useUnsavedNavigationGuard(enabled: boolean, message: string, prepareLeave?: () => Promise<boolean>, { done, closer }: { done?: { readonly current: boolean }; closer?: object | null } = {}) {
  // A traversal repeated after Leave must not be asked about again.
  const passNextTraversal = useRef(false)
  const preparing = useRef(false)
  const prepared = useRef(false)
  const editor = useId()
  const question = useLeaveQuestion(enabled && !prepareLeave)

  const ask = useCallback(
    (retry: () => void): boolean => {
      if (done?.current) return true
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
    [message, prepareLeave, editor, question, done],
  )
  useNavigationGuard(ask, enabled, closer)

  useLayoutEffect(() => {
    if (!enabled) return
    const beforeUnload = (event: BeforeUnloadEvent) => {
      event.preventDefault()
      event.returnValue = ""
    }
    if (!prepareLeave) window.addEventListener("beforeunload", beforeUnload)
    const unregister = guardTraversal(ask, passNextTraversal)
    return () => {
      window.removeEventListener("beforeunload", beforeUnload)
      unregister()
    }
  }, [enabled, ask, prepareLeave])
}
